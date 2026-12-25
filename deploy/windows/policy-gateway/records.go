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
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	maxCapture   = 2 << 20
	captureSlots = 4
)

// The request path never waits for the parser, socket or database.
type recorder struct {
	enabled atomic.Bool
	dropped atomic.Uint64
	buffers chan []byte
	inputs  chan previewJob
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
	s := &recorder{
		buffers: make(chan []byte, captureSlots),
		inputs:  make(chan previewJob, captureSlots),
		results: make(chan record, 256),
	}
	for range captureSlots {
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

type previewJob struct {
	data     []byte
	encoding string
	ready    chan snippet
}

func (s *recorder) recycle(data []byte) {
	clear(data)
	s.buffers <- data[:0]
}

func (s *recorder) parseInputs(ctx context.Context) {
	var parser previewParser
	defer parser.close()
	for {
		select {
		case <-ctx.Done():
			return
		case job := <-s.inputs:
			job.ready <- parser.parse(job.data, job.encoding)
			s.recycle(job.data)
		}
	}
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
	go func() { defer close(done); s.parseInputs(ctx) }()
	defer func() { <-done }()
	tick := time.NewTicker(3 * time.Second)
	defer tick.Stop()
	send := func(v record) bool {
		v.Dropped = s.dropped.Load()
		b, _ := json.Marshal(v)
		conn.SetWriteDeadline(time.Now().Add(10 * time.Millisecond))
		_, err := conn.WriteToUnix(b, addr)
		return err == nil
	}
	s.enabled.Store(send(record{}))
	var previous uint64
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			s.enabled.Store(send(record{}))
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
			if !send(v) {
				s.dropped.Add(1)
			}
		}
	}
}

// A transport may still be reading the upload after the response arrives.
// Read and finish transfer ownership of job.data exactly once.
type capture struct {
	io.ReadCloser
	pool   *recorder
	length int64
	mu     sync.Mutex
	job    previewJob
}

func (c *capture) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	c.mu.Lock()
	defer c.mu.Unlock()
	buf := c.job.data
	if buf == nil {
		return n, err
	}
	if n > cap(buf)-len(buf) {
		c.discard(previewTooLarge)
		return n, err
	}
	if err != nil && err != io.EOF {
		c.discard(previewIncomplete)
		return n, err
	}
	c.job.data = append(buf, p[:n]...)
	if err == io.EOF || int64(len(c.job.data)) == c.length {
		c.pool.inputs <- c.job // one queue slot reserved per buffer
		c.job.data = nil
	}
	return n, err
}

func (c *capture) finish() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.discard(previewIncomplete)
}

func (c *capture) discard(kind string) {
	if c.job.data != nil {
		c.pool.recycle(c.job.data)
		c.job.data = nil
		c.job.ready <- snippet{kind: kind}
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
	eventOutcome, pending string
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
	v := record{Started: now.UnixMilli(), Kind: previewCaptureBusy}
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
		t.record.Kind = previewTooLarge
		return t
	}
	if r.ContentLength == 0 {
		switch strings.ToLower(r.Header.Get("Content-Encoding")) {
		case "", "identity":
			t.record.Kind = previewInvalidJSON
		case "gzip", "zstd":
			t.record.Kind = previewDecode
		default:
			t.record.Kind = previewEncoding
		}
		return t
	}
	select {
	case buf := <-s.buffers:
		if buf == nil {
			buf = make([]byte, 0, maxCapture)
		}
		c := &capture{
			ReadCloser: r.Body, length: r.ContentLength, pool: s,
			job: previewJob{data: buf, encoding: strings.ToLower(r.Header.Get("Content-Encoding")), ready: make(chan snippet, 1)},
		}
		r.Body = c
		t.input = c
		t.record.preview = c.job.ready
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
		t.eventOutcome, t.pending = "", ""
		return
	}
	key, value, found := bytes.Cut(line, []byte{':'})
	if !found {
		return
	}
	value = bytes.TrimSpace(value)
	switch string(key) {
	case "event":
		t.eventOutcome = terminal(string(value))
	case "data":
		if t.pending == "failed" {
			return
		}
		if !t.overflow && bytes.Equal(value, []byte("[DONE]")) {
			t.pending = "success"
			return
		}
		// Avoid decoding ordinary token deltas on the response path.
		if t.eventOutcome == "" && !bytes.Contains(value, []byte("completed")) && !bytes.Contains(value, []byte("message_stop")) &&
			!bytes.Contains(value, []byte("error")) && !bytes.Contains(value, []byte("failed")) && !bytes.Contains(value, []byte("incomplete")) {
			return
		}
		t.pending = t.objectOutcome(value, t.eventOutcome)
	}
}

func (t *observedResponse) outcome(ctx context.Context) string {
	switch {
	case t.record.Status >= 400 || t.record.Outcome == "failed":
		return "failed"
	case t.broken || t.record.Status == 0:
		return "interrupted"
	case t.record.Outcome == "success":
		return "success" // A client may close as soon as it receives the terminal event.
	case ctx.Err() != nil:
		return "interrupted"
	case t.record.Status >= 300 || !t.wrote:
		return "unknown"
	case t.jsonBody:
		if outcome := t.objectOutcome(bytes.TrimSpace(t.line[:t.used]), "success"); outcome != "" {
			return outcome
		}
	case !t.stream:
		return "success"
	}
	return "interrupted"
}

func (t *observedResponse) finish(ctx context.Context) {
	if cause := recover(); cause != nil {
		t.broken = true
		defer panic(cause)
	}
	if t.input != nil {
		t.input.finish()
	}
	v := t.record
	v.Duration = time.Since(t.start).Milliseconds()
	v.Outcome = t.outcome(ctx)
	select {
	case t.pool.results <- v:
	default:
		t.pool.dropped.Add(1)
	}
}
