package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const maxCapture = 2 << 20

// The request path never waits for the parser, socket or database.
type recorder struct {
	enabled atomic.Bool
	dropped atomic.Uint64
	buffers chan []byte
	inputs  chan *capture
	results chan record
}

type record struct {
	ID, Thread, Turn, Preview, Kind, Outcome string
	Started, Duration                        int64
	Status                                   int
	Dropped                                  uint64
	preview                                  <-chan snippet
}

func newRecorder() *recorder {
	s := &recorder{buffers: make(chan []byte, 4), inputs: make(chan *capture, 4), results: make(chan record, 256)}
	for i := 0; i < cap(s.buffers); i++ {
		s.buffers <- nil
	}
	return s
}

func recordable(r *http.Request) bool {
	if r.Method != http.MethodPost || r.Body == nil {
		return false
	}
	switch strings.TrimSuffix(r.URL.Path, "/") {
	case "/v1/responses", "/responses", "/v1/chat/completions", "/chat/completions", "/v1/messages", "/messages":
		return true
	}
	return false
}

func (s *recorder) run(ctx context.Context, recordSocket string) {
	addr := &net.UnixAddr{Name: recordSocket, Net: "unixgram"}
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Net: "unixgram"})
	if err != nil {
		log.Print("request records unavailable")
		return
	}
	defer conn.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		parser := newParser()
		defer parser.close()
		for {
			select {
			case <-ctx.Done():
				return
			case c := <-s.inputs:
				c.ready <- parser.parse(c.pending, c.encoding)
				clear(c.pending)
				s.buffers <- c.pending[:0]
			}
		}
	}()
	defer func() { <-done }()
	tick := time.NewTicker(3 * time.Second)
	defer tick.Stop()
	send := func(v record) {
		v.Dropped = s.dropped.Load()
		b, _ := json.Marshal(v)
		conn.SetWriteDeadline(time.Now().Add(10 * time.Millisecond))
		_, err := conn.WriteToUnix(b, addr)
		if err != nil && v.Outcome != "" {
			s.dropped.Add(1)
		}
		if v.Outcome == "" {
			s.enabled.Store(err == nil)
		}
	}
	check := func() {
		if _, err := os.Stat(recordSocket); err != nil {
			s.enabled.Store(false)
			return
		}
		send(record{})
	}
	check()
	var previous uint64
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			check()
			if n := s.dropped.Load(); n != previous {
				log.Printf("request records dropped: %d", n)
				previous = n
			}
		case v := <-s.results:
			if v.preview != nil {
				select {
				case snippet := <-v.preview:
					v.Preview = snippet.text
					v.Kind = snippet.kind
				case <-ctx.Done():
					return
				}
			}
			send(v)
		}
	}
}

// A transport may still be reading the upload after the response arrives.
// Only the owner of buf may publish it to the parser.
type capture struct {
	io.ReadCloser
	pool         *recorder
	encoding     string
	length       int64
	mu           sync.Mutex
	buf, pending []byte
	ready        chan snippet
}

func (c *capture) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.buf != nil {
		if n > cap(c.buf)-len(c.buf) || (err != nil && err != io.EOF) {
			c.release()
		} else {
			c.buf = append(c.buf, p[:n]...)
			if err == io.EOF || int64(len(c.buf)) == c.length {
				c.pending, c.buf = c.buf, nil
				c.pool.inputs <- c // one queue slot reserved per buffer
			}
		}
	}
	return n, err
}

func (c *capture) release() {
	if c.buf != nil {
		clear(c.buf)
		c.pool.buffers <- c.buf[:0]
		c.buf = nil
		c.ready <- snippet{kind: "skipped"}
	}
}

type observedResponse struct {
	http.ResponseWriter
	pool                  *recorder
	record                record
	start                 time.Time
	input                 *capture
	stream, wrote, broken bool
	jsonBody              bool
	eventName, pending    string
	line                  [1024]byte
	used                  int
	last                  byte
	overflow              bool
}

func correlation(values ...string) string {
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" && len(v) <= 256 {
			sum := sha256.Sum256([]byte(v))
			return hex.EncodeToString(sum[:16])
		}
	}
	return ""
}

func (s *recorder) observe(w http.ResponseWriter, r *http.Request) *observedResponse {
	now := time.Now()
	v := record{Started: now.UnixMilli(), Kind: "skipped"}
	var meta struct {
		Thread string `json:"thread_id"`
		Turn   string `json:"turn_id"`
	}
	if m := r.Header.Get("X-Codex-Turn-Metadata"); len(m) > 0 && len(m) <= 4096 {
		_ = json.Unmarshal([]byte(m), &meta)
	}
	v.Thread = correlation(meta.Thread, r.Header.Get("Thread-Id"), r.Header.Get("Conversation_Id"), r.Header.Get("Conversation-Id"), r.Header.Get("Session_Id"), r.Header.Get("X-Session-Id"), r.Header.Get("Session-Id"), r.Header.Get("X-Claude-Code-Session-Id"))
	v.Turn = correlation(meta.Turn)
	t := &observedResponse{ResponseWriter: w, pool: s, start: now, record: v}
	if r.ContentLength > maxCapture {
		return t
	}
	select {
	case buf := <-s.buffers:
		if buf == nil {
			buf = make([]byte, 0, maxCapture)
		}
		c := &capture{ReadCloser: r.Body, encoding: strings.ToLower(r.Header.Get("Content-Encoding")), length: r.ContentLength, pool: s, buf: buf, ready: make(chan snippet, 1)}
		r.Body = c
		t.input = c
		t.record.preview = c.ready
	default:
	}
	return t
}

func (t *observedResponse) Unwrap() http.ResponseWriter { return t.ResponseWriter }

func (t *observedResponse) WriteHeader(status int) {
	if status >= 200 && t.record.Status == 0 {
		t.record.Status = status
		mime, _, _ := strings.Cut(t.Header().Get("Content-Type"), ";")
		t.stream = strings.EqualFold(mime, "text/event-stream")
		t.jsonBody = strings.EqualFold(mime, "application/json") && t.Header().Get("Content-Encoding") == ""
		if id := t.Header().Get("X-Client-Request-ID"); len(id) == 36 {
			t.record.ID = id
		}
	}
	t.ResponseWriter.WriteHeader(status)
}

func (t *observedResponse) Write(p []byte) (int, error) {
	if t.record.Status == 0 {
		t.WriteHeader(200)
	}
	n, err := t.ResponseWriter.Write(p)
	if err != nil {
		t.broken = true
	}
	if n > 0 {
		t.wrote = true
	}
	if t.jsonBody {
		t.appendLine(p[:n])
	} else if t.stream {
		for p = p[:n]; len(p) > 0; {
			line, rest, complete := bytes.Cut(p, []byte{'\n'})
			t.appendLine(line)
			if complete {
				t.event()
				t.used = 0
				t.last = 0
				t.overflow = false
			}
			p = rest
		}
	}
	return n, err
}

func (t *observedResponse) appendLine(p []byte) {
	n := copy(t.line[t.used:], p)
	t.used += n
	if n < len(p) {
		t.overflow = true
	}
	if tail := bytes.TrimRight(p, " \r\t\n"); len(tail) > 0 {
		t.last = tail[len(tail)-1]
	}
}

func terminal(name string) string {
	switch name {
	case "response.completed", "message_stop":
		return "success"
	case "response.failed", "response.incomplete", "error":
		return "failed"
	}
	return ""
}

// Keep only the prefix of large responses, never buffer the generated answer.
func (t *observedResponse) objectOutcome(value []byte, fallback string) string {
	if len(value) == 0 || value[0] != '{' || t.last != '}' {
		return ""
	}
	var e struct {
		Type, Status string
		Error        json.RawMessage
	}
	if !t.overflow {
		if json.Unmarshal(value, &e) != nil {
			return ""
		}
	} else {
		d := json.NewDecoder(bytes.NewReader(value))
		if _, err := d.Token(); err != nil {
			return ""
		}
		key, err := d.Token()
		if err != nil {
			return ""
		}
		switch key {
		case "type":
			if d.Decode(&e.Type) != nil {
				return ""
			}
		case "status":
			if d.Decode(&e.Status) != nil {
				return ""
			}
		case "error":
			if token, err := d.Token(); err == nil && token != nil {
				return "failed"
			}
		}
	}
	if len(e.Error) > 0 && string(e.Error) != "null" || e.Status == "incomplete" || e.Status == "failed" {
		return "failed"
	}
	if outcome := terminal(e.Type); outcome != "" {
		return outcome
	}
	return fallback
}

func (t *observedResponse) event() {
	if t.record.Outcome == "failed" {
		return
	}
	line := bytes.TrimSuffix(t.line[:t.used], []byte{'\r'})
	if len(line) == 0 {
		// SSE dispatches only after a blank line. EOF discards partial events.
		if t.pending != "" {
			t.record.Outcome = t.pending
		}
		t.eventName, t.pending = "", ""
		return
	}
	key, value, found := bytes.Cut(line, []byte{':'})
	if !found {
		return
	}
	value = bytes.TrimSpace(value)
	switch string(key) {
	case "event":
		t.eventName = terminal(string(value))
	case "data":
		if t.pending == "failed" {
			return
		}
		if !t.overflow && bytes.Equal(value, []byte("[DONE]")) {
			t.pending = "success"
			return
		}
		// Avoid decoding ordinary token deltas on the response path.
		if t.eventName == "" && !bytes.Contains(value, []byte("completed")) && !bytes.Contains(value, []byte("message_stop")) &&
			!bytes.Contains(value, []byte("error")) && !bytes.Contains(value, []byte("failed")) && !bytes.Contains(value, []byte("incomplete")) {
			return
		}
		t.pending = t.objectOutcome(value, t.eventName)
	}
}

func (t *observedResponse) finish(r *http.Request) {
	if cause := recover(); cause != nil {
		t.broken = true
		defer panic(cause)
	}
	if t.input != nil {
		t.input.mu.Lock()
		t.input.release()
		t.input.mu.Unlock()
	}
	v := t.record
	v.Duration = time.Since(t.start).Milliseconds()
	switch {
	case v.Status >= 400 || v.Outcome == "failed":
		v.Outcome = "failed"
	case t.broken || v.Status == 0:
		v.Outcome = "interrupted"
	case v.Outcome == "success":
		// A client may close immediately after receiving the terminal event.
	case r.Context().Err() != nil:
		v.Outcome = "interrupted"
	case v.Status < 200 || v.Status >= 300 || !t.wrote:
		v.Outcome = "unknown"
	case t.jsonBody:
		v.Outcome = t.objectOutcome(bytes.TrimSpace(t.line[:t.used]), "success")
		if v.Outcome == "" {
			v.Outcome = "interrupted"
		}
	case !t.stream:
		v.Outcome = "success"
	case v.Outcome == "":
		v.Outcome = "interrupted"
	}
	select {
	case t.pool.results <- v:
	default:
		t.pool.dropped.Add(1)
	}
}
