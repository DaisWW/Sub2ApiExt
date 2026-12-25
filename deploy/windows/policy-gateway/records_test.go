package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
)

func TestLatestInput(t *testing.T) {
	var p previewParser
	defer p.close()
	cases := []struct{ input, text, kind string }{
		{`{"input":[{"role":"user","content":"历史"},{"role":"assistant","content":"回复"},{"role":"user","content":[{"type":"input_image","image_url":"file"},{"type":"input_text","text":"当前, \"]}"}]}]}`, `当前, "]}`, "user"},
		{`{"messages":[{"role":"user","content":"旧问题"},{"role":"tool","content":"stdout"}]}`, "", "continuation"},
		{`{"input":[{"role":"user","content":"旧问题"},{"type":"function_call_output","output":"tool"}]}`, "", "continuation"},
		{`{"messages":[{"role":"user","content":[{"type":"tool_result","content":"result"}]}]}`, "", "continuation"},
		{`{"input":"# AGENTS.md instructions for project"}`, "", previewNoText},
		{`{"input":"这次用了多少 token？怎么修改密码？API Key 在哪设置？"}`, "这次用了多少 token？怎么修改密码？API Key 在哪设置？", previewUser},
		{`{"input":"Bearer synthetic"}`, "Bearer ***", previewUser},
		{`{"input":"password example"}`, "password ***", previewUser},
		{`{"input":"打开 https://name:pass@example.org 测试"}`, "打开 https://***@example.org 测试", previewUser},
		{`{"input":"sk-synthetic-value"}`, "***", previewUser},
		{`{"input":[]}`, "", previewNoText},
		{`{"input":[{"role":"user","content":[] }]}`, "", previewNoText},
		{`{"input":[{"role":"user","content":[{"type":"text","text":"本轮输入"},{"type":"input_text","text":"<environment_context>忽略"}]}]}`, "本轮输入", "user"},
		{`{"input":"<system-reminder>## My request: 不应记录"}`, "", previewNoText},
		{`{"input":"## My request: <system-reminder>忽略"}`, "", previewNoText},
		{`{"input":"` + strings.Repeat("测", 200) + ` password=example"}`, strings.Repeat("测", 200), previewUser},
		{`{"input":"简单测试"}`, "简单测试", "user"},
		{`{"input":{"unexpected":"shape"}}`, "", previewUnrecognized},
		{`{"INPUT":"大小写兼容"}`, "大小写兼容", "user"},
		{`{"input":null}`, "", previewNoText},
		{`{"input":[{"role":"user","content":{"type":"text","text":"对象内容"}}]}`, "对象内容", "user"},
		{`{"messages":[{"role":"user","content":[` + strings.Repeat(`{"type":"text","text":"历史"},`, 32) + `{"type":"text","text":"当前"}]}]}`, "当前", "user"},
		{`{"messages":[{"role":"user","content":[` + strings.Repeat(`{"type":"text","text":"上下文"},`, 32) + `{"type":"tool_result"}]}]}`, "", "continuation"},
		{`{"input":"# Files mentioned by the user:\nexample.txt\n## My request:\n请看一下"}`, "请看一下", "user"},
		{`{"input":"` + strings.Repeat("测", 220) + `"}`, strings.Repeat("测", 200), "user"},
	}
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
	if err != nil {
		t.Fatal(err)
	}
	defer enc.Close()
	for _, tc := range cases {
		for _, encoding := range []string{"", "zstd"} {
			payload := []byte(tc.input)
			if encoding == "zstd" {
				payload = enc.EncodeAll(payload, nil)
			}
			got := p.parse(payload, encoding)
			if got.kind != tc.kind || got.text != tc.text {
				t.Errorf("%s: %.80s %+v", encoding, tc.input, got)
			}
		}
	}
}

func TestPreviewMasksValues(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{"请检查 token 用量和 API Key 配置", "请检查 token 用量和 API Key 配置"},
		{"查询 token 费用，检查 password=reset", "查询 token 费用，检查 password=***"},
		{"Authorization: Token demo123", "Authorization: Token ***"},
		{"设置 token=`example`，再重试", "设置 token=***，再重试"},
		{"密码是`example with spaces`，可用吗？", "密码是***，可用吗？"},
		{"检查 Authorization Bearer demo123 再试", "检查 Authorization Bearer *** 再试"},
		{"设置 token=Bearer demo123 再试", "设置 token=Bearer *** 再试"},
		{"请检查 task-preview 代码", "请检查 task-preview 代码"},
		{"密码是什么？token 是怎么计算的？", "密码是什么？token 是怎么计算的？"},
		{"How do I change my password in Windows?", "How do I change my password in Windows?"},
		{"API Key 是多少？token 用了多少？", "API Key 是多少？token 用了多少？"},
		{"API Key example123，token demo456 请测试", "API Key ***，token *** 请测试"},
		{"导出\nDB_PASSWORD='two words'\nACCESS_TOKEN=demo\n结束", "导出\nDB_PASSWORD=***\nACCESS_TOKEN=***\n结束"},
		{"密码 is quoted123. 请重试", "密码 is ***. 请重试"},
		{"请检查 `token=demo` 可否使用", "请检查 `token=***` 可否使用"},
		{"发送 password=\"demo with spaces\"，请核对", "发送 password=***，请核对"},
		{"检查 Authorization: Basic ZGVtbw== 和 Cookie 设置", "检查 Authorization: Basic *** 和 Cookie 设置"},
		{"测试连接 https://example.test/?api_key=demo&n=2 保留", "测试连接 https://example.test/?api_key=***&n=2 保留"},
		{"记录\napi_key=-----BEGIN PRIVATE KEY-----\npartial contents", "记录\napi_key=***"},
		{"密码是示例123，请检查。令牌：demo456。", "密码是***，请检查。令牌：***。"},
		{"检查 api_key=demo&token=other 再试", "检查 api_key=***&token=*** 再试"},
		{`配置 {"password":"two words","name":"test"}`, `配置 {"password":***,"name":"test"}`},
		{"Authorization: Bearer demo\nCookie: id=one; sid=two\n重试", "Authorization: Bearer ***\nCookie: ***\n重试"},
		{"看下 sk-synthetic-value 是否过期", "看下 *** 是否过期"},
		{"配置\n-----BEGIN PRIVATE KEY-----\ndemo\n-----END PRIVATE KEY-----\n完成", "配置\n***\n完成"},
		{"图片 data:image/png;base64,ZXhhbXBsZQ== 说明", "图片 *** 说明"},
		{strings.Repeat("测", 196) + "sk-synthetic-value", strings.Repeat("测", 196) + "***"},
		{strings.Repeat("测", 198) + strings.Repeat("a", 40), strings.Repeat("测", 198) + "**"},
	} {
		if got := previewText(tc.input); got.kind != previewUser || got.text != tc.want {
			t.Errorf("got %q (%s), want %q", got.text, got.kind, tc.want)
		}
	}
}

func TestLastItemMatchesDecoder(t *testing.T) {
	for _, value := range []any{"a,b", "a\\\",b", "a\\\\", "{}], \"", nil, []int{1, 2}, []string{"\\\"\\\\,", ",{}"}, map[string]any{"a": "\\\",", "b": []string{"]", "{}"}}} {
		want, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		for _, head := range []string{"[ ", `[1, "foo",{"nested":[0]}, `} {
			data := append(append([]byte(head), want...), ' ', ']')
			if !bytes.Equal(lastItem(data), want) {
				t.Fatalf("last item of %s: want %s", data, want)
			}
		}
	}
}

func recordingProxy(t *testing.T, reply http.Handler) (*policyHandler, *net.UnixConn) {
	t.Helper()
	backend := httptest.NewServer(reply)
	t.Cleanup(backend.Close)
	addr := t.TempDir() + "/test.sock"
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: addr, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	s := newRecorder()
	done := make(chan struct{})
	go func() { s.run(ctx, addr); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	for i := 0; i < 100 && !s.enabled.Load(); i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if !s.enabled.Load() {
		t.Fatal("heartbeat missing")
	}
	target, _ := url.Parse(backend.URL)
	return &policyHandler{proxy: httputil.NewSingleHostReverseProxy(target), records: s}, conn
}

func TestCompressedPreviewLimits(t *testing.T) {
	var p previewParser
	defer p.close()
	for _, n := range []int{maxCapture + 1, 16} {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		if _, err := fmt.Fprintf(gz, `{"input":"%s"}`, strings.Repeat("测", n/3)); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
		got := p.parse(buf.Bytes(), "gzip")
		if n > maxCapture && got.kind != previewTooLarge || n <= maxCapture && got.kind != previewUser {
			t.Fatalf("gzip size %d: %s", n, got.kind)
		}
	}
}

func TestPreviewFailureReasons(t *testing.T) {
	var p previewParser
	defer p.close()
	for _, tc := range []struct{ body, encoding, want string }{
		{`{"prompt":"legacy format"}`, "", previewUnrecognized},
		{`{"input":`, "", previewInvalidJSON},
		{"not JSON", "", previewInvalidJSON},
		{"", "", previewInvalidJSON},
		{`{"input":""}`, "", previewNoText},
		{`{"input":null}`, "", previewNoText},
		{`{"input":123}`, "", previewUnrecognized},
		{`{"input":"hello"}`, "br", previewEncoding},
		{"not gzip", "gzip", previewDecode},
		{"[]", "", previewUnrecognized},
	} {
		if got := p.parse([]byte(tc.body), tc.encoding); got.kind != tc.want {
			t.Errorf("encoding=%q body=%q got %q, want %q", tc.encoding, tc.body, got.kind, tc.want)
		}
	}
}

func TestAbortedResponse(t *testing.T) {
	s := newRecorder()
	r := httptest.NewRequest("POST", "/v1/responses", nil)
	trace := s.observe(httptest.NewRecorder(), r)
	defer func() {
		if recover() != http.ErrAbortHandler {
			t.Fatal("proxy abort must propagate")
		}
		if v := <-s.results; v.Outcome != "interrupted" {
			t.Fatalf("partial HTTP 200: %s", v.Outcome)
		}
	}()
	defer trace.finish(r.Context())
	io.WriteString(trace, "partial")
	panic(http.ErrAbortHandler)
}

func TestRecordStream(t *testing.T) {
	const body = `{"input":"检查 token=synthetic-value 再试"}`
	h, conn := recordingProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got, err := io.ReadAll(r.Body); err != nil || string(got) != body {
			t.Error("forwarded input changed")
		}
		w.Header().Set("X-Client-Request-ID", "00000000-0000-0000-0000-000000000001")
		w.Header().Set("Content-Type", "text/event-stream")
		if r.URL.Query().Get("case") == "reject" {
			w.WriteHeader(429)
			return
		}
		io.WriteString(w, "data: {\"type\":\"response.")
		w.(http.Flusher).Flush()
		switch r.URL.Query().Get("case") {
		case "good":
			io.WriteString(w, "completed\"}\n\n")
		case "bad":
			io.WriteString(w, "failed\"}\n\ndata: [DONE]\n\n")
		case "cut":
			io.WriteString(w, "output_text.delta\"}\n\n")
		case "partial":
			io.WriteString(w, "output_text.delta\"}\n\nevent: response.completed\ndata: {")
		case "long":
			io.WriteString(w, "completed\",\"response\":{\"output\":\""+strings.Repeat("x", 4096)+"\"}}\n\n")
		}
	}))
	for name, want := range map[string]string{"good": "success", "long": "success", "bad": "failed", "cut": "interrupted", "partial": "interrupted", "reject": "failed"} {
		r := httptest.NewRequest("POST", "/v1/responses?case="+name, strings.NewReader(body))
		r.Header.Set("Session_Id", "test-session")
		r.Header.Set("Authorization", "Bearer synthetic-secret")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		var v record
		conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		for v.Outcome == "" {
			buf := make([]byte, 4096)
			n, _, err := conn.ReadFromUnix(buf)
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(buf[:n], []byte("synthetic-secret")) || bytes.Contains(buf[:n], []byte("test-session")) || json.Unmarshal(buf[:n], &v) != nil {
				t.Fatal("invalid wire record")
			}
		}
		if v.Outcome != want || v.Kind != previewUser || v.Preview != "检查 token=*** 再试" || v.Thread != correlation("test-session") || v.ID == "" {
			t.Errorf("%s %+v", name, v)
		}
	}
}

func TestRecordTerminalEvents(t *testing.T) {
	long := strings.Repeat("x", 4096)
	for _, tc := range []struct{ mime, body, want string }{
		{"text/event-stream", "event: response.completed\ndata: {\n\n", "interrupted"},
		{"text/event-stream", "event: response.completed\ndata: {}\n", "interrupted"},
		{"text/event-stream", "event: response.completed\ndata: {\"type\":\"response.failed\"}\n\ndata: [DONE]\n\n", "failed"},
		{"text/event-stream", "data: {\"type\":\"response.completed\",\"text\":\"" + long + "\n\n", "interrupted"},
		{"text/event-stream", "data: {\"error\":{\"message\":\"" + long + "\"}}\r\n\r\ndata: [DONE]\r\n\r\n", "failed"},
		{"text/event-stream", "data: {\"type\":\"message_stop\"}\r\n\r\n", "success"},
		{"text/event-stream", "data: {\"delta\":\"response.failed\"}\n\ndata: [DONE]\n\n", "success"},
		{"application/json", `{"error":{"message":"aborted"}}`, "failed"},
		{"application/json", `{"status":"incomplete","output":[]}`, "failed"},
		{"application/json", `{"status":"completed","output":"failed"}`, "success"},
		{"application/json", `{"status":`, "interrupted"},
	} {
		s := newRecorder()
		r := httptest.NewRequest("POST", "/v1/responses", nil)
		w := httptest.NewRecorder()
		trace := s.observe(w, r)
		trace.Header().Set("Content-Type", tc.mime)
		for i := 0; i < len(tc.body); i += 7 {
			io.WriteString(trace, tc.body[i:min(i+7, len(tc.body))])
		}
		trace.finish(r.Context())
		if v := <-s.results; v.Outcome != tc.want || w.Body.String() != tc.body {
			t.Errorf("%.60q: got %s, want %s, forwarded %v", tc.body, v.Outcome, tc.want, w.Body.String() == tc.body)
		}
	}
}

func TestCompletedBeforeDisconnect(t *testing.T) {
	s := newRecorder()
	ctx, cancel := context.WithCancel(context.Background())
	r := httptest.NewRequest("POST", "/v1/responses", nil).WithContext(ctx)
	w := httptest.NewRecorder()
	trace := s.observe(w, r)
	trace.Header().Set("Content-Type", "text/event-stream")
	io.WriteString(trace, "event: response.completed\ndata: {}\n\n")
	cancel()
	trace.finish(r.Context())
	if v := <-s.results; v.Outcome != "success" {
		t.Errorf("client closed after completed event: %s", v.Outcome)
	}
}

func TestCaptureHandoff(t *testing.T) {
	s := newRecorder()
	// Do not start a worker. Finishing the HTTP request must not wait for it.
	for _, tc := range []struct {
		payload string
		limit   int64
		kind    string
	}{
		{`{"input":"complete"}`, 100, previewIncomplete},
		{`{"input":"partial"}`, 5, previewIncomplete},
		{strings.Repeat("x", maxCapture+1), maxCapture + 1, previewTooLarge},
	} {
		r := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(tc.payload))
		r.ContentLength = -1
		trace := s.observe(httptest.NewRecorder(), r)
		if _, err := io.Copy(io.Discard, io.LimitReader(r.Body, tc.limit)); err != nil {
			t.Fatal(err)
		}
		trace.finish(r.Context())
		result := <-s.results
		if tc.limit > int64(len(tc.payload)) {
			if len(s.inputs) != 1 || len(s.buffers) != cap(s.buffers)-1 {
				t.Fatal("completed body released before parsing")
			}
			job := <-s.inputs
			if string(job.data) != tc.payload || job.ready != result.preview {
				t.Fatal("lost payload or completion channel")
			}
			s.recycle(job.data)
		} else if len(s.inputs) != 0 || len(result.preview) != 1 || (<-result.preview).kind != tc.kind {
			t.Fatal("incomplete body published")
		}
		if len(s.buffers) != cap(s.buffers) {
			t.Fatal("leaked capture buffer")
		}
	}
}

func TestCaptureReasonWhenBusyOrTooLarge(t *testing.T) {
	s := newRecorder()
	for range cap(s.buffers) {
		<-s.buffers
	}
	r := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"input":"hello"}`))
	trace := s.observe(httptest.NewRecorder(), r)
	trace.finish(r.Context())
	if got := <-s.results; got.Kind != previewCaptureBusy {
		t.Fatalf("busy capture reason = %q", got.Kind)
	}

	r = httptest.NewRequest("POST", "/v1/responses", strings.NewReader(""))
	r.ContentLength = maxCapture + 1
	trace = s.observe(httptest.NewRecorder(), r)
	trace.finish(r.Context())
	if got := <-s.results; got.Kind != previewTooLarge {
		t.Fatalf("large capture reason = %q", got.Kind)
	}
}

func TestCaptureReasonForEmptyBody(t *testing.T) {
	for _, tc := range []struct{ encoding, want string }{
		{"", previewInvalidJSON},
		{"gzip", previewDecode},
		{"br", previewEncoding},
	} {
		s := newRecorder()
		r := httptest.NewRequest("POST", "/v1/responses", nil)
		r.Header.Set("Content-Encoding", tc.encoding)
		trace := s.observe(httptest.NewRecorder(), r)
		trace.finish(r.Context())
		if got := <-s.results; got.Kind != tc.want {
			t.Errorf("encoding %q empty body reason = %q, want %q", tc.encoding, got.Kind, tc.want)
		}
	}
}

func TestSaturationDoesNotChangeResponse(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.Copy(w, r.Body) }))
	defer backend.Close()
	target, _ := url.Parse(backend.URL)
	s := newRecorder()
	s.enabled.Store(true)
	for i := 0; i < cap(s.results); i++ {
		s.results <- record{}
	}
	h := &policyHandler{proxy: httputil.NewSingleHostReverseProxy(target), records: s}
	for i := 0; i < 6; i++ {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("POST", "/v1/responses", strings.NewReader("some data")))
		if w.Body.String() != "some data" || w.Code != 200 {
			t.Fatal("forwarding changed")
		}
	}
	if s.dropped.Load() != 6 {
		t.Fatal("overflow not counted")
	}
}

// Explicit opt-in local comparison. No real credentials, user payloads or model calls.
func TestRecordLatency(t *testing.T) {
	if os.Getenv("RECORD_BENCH") != "1" {
		t.Skip("set RECORD_BENCH=1")
	}
	h, conn := recordingProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"type\":\"response.output_text.delta\"}\n\n")
		w.(http.Flusher).Flush()
		io.WriteString(w, "event: response.completed\ndata: {}\n\n")
	}))
	go func() {
		var buf [4096]byte
		for {
			if _, _, err := conn.ReadFromUnix(buf[:]); err != nil {
				return
			}
		}
	}()
	plain := &policyHandler{proxy: h.proxy}
	off, on := httptest.NewServer(plain), httptest.NewServer(h)
	defer off.Close()
	defer on.Close()
	for _, kb := range []int{16, 512, 1536} {
		body := []byte(`{"input":[{"role":"assistant","content":"` + strings.Repeat("x", kb*1024) + `"},{"role":"user","content":"test input"}]}`)
		var samples [2][]int
		for i := 0; i < 130; i++ {
			for j := 0; j < 2; j++ {
				idx := (i + j) % 2
				url := []string{off.URL, on.URL}[idx] + "/v1/responses"
				start := time.Now()
				resp, err := http.Post(url, "application/json", bytes.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				var first [1]byte
				_, err = io.ReadFull(resp.Body, first[:])
				elapsed := time.Since(start)
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if err != nil {
					t.Fatal(err)
				}
				if i >= 10 {
					samples[idx] = append(samples[idx], int(elapsed.Microseconds()))
				}
			}
			time.Sleep(time.Duration(5+kb/90) * time.Millisecond)
		}
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		for i, a := range samples {
			slices.Sort(a)
			fmt.Printf("%dKiB on=%d n=%d p50=%d us p95=%d us\n", kb, i, len(a), a[len(a)/2], a[113])
		}
		fmt.Printf("combined live heap %.1f MiB, dropped %d\n", float64(m.HeapAlloc)/(1<<20), h.records.dropped.Load())
	}
}
