package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestDialPublicAddresses(t *testing.T) {
	ips := []net.IPAddr{{IP: net.ParseIP("192.0.2.1")}, {IP: net.ParseIP("192.0.2.2")}}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	conn, peer := net.Pipe()
	defer conn.Close()
	defer peer.Close()
	var calls int
	dial := func(attempt context.Context, network, address string) (net.Conn, error) {
		calls++
		if calls > 2 || network != "tcp" || address != fmt.Sprintf("192.0.2.%d:443", calls) {
			t.Fatalf("unexpected dial %d: %s %s", calls, network, address)
		}
		if calls == 1 {
			end, _ := ctx.Deadline()
			if limit, ok := attempt.Deadline(); !ok || !limit.Before(end) {
				t.Fatal("first IP consumed entire budget")
			}
			return nil, context.DeadlineExceeded
		}
		return conn, nil
	}
	if got, err := dialPublicAddresses(ctx, "tcp", "443", ips, dial); err != nil || got != conn || calls != 2 {
		t.Fatalf("fallback failed after %d calls: %v", calls, err)
	}
	cancel()
	if _, err := dialPublicAddresses(ctx, "tcp", "443", ips, dial); err != context.Canceled || calls != 2 {
		t.Fatalf("dial after cancellation: %d, %v", calls, err)
	}
}

func TestBatchReusesConnectionsOnlyWithinAccount(t *testing.T) {
	requests := make(chan string, 8)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		requests <- r.RemoteAddr
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n")
	}))
	defer up.Close()
	store := testStore(t)
	run := testRun("reuse")
	run.Settings.Concurrency = 1
	addRun(t, store, run)
	e := Engine{store: store, allowPrivate: true, load: func(ctx context.Context, id int64) (CredentialAccount, error) {
		return CredentialAccount{Account: Account{ID: id, Platform: "openai", Type: "apikey"},
			Credentials: map[string]any{"base_url": up.URL, "api_key": "fixture"}}, nil
	}}
	if err := e.runBatch(context.Background(), run.ID); err != nil {
		t.Fatal(err)
	}
	if len(requests) != 4 {
		t.Fatalf("got %d requests, want four", len(requests))
	}
	a, b, c, d := <-requests, <-requests, <-requests, <-requests
	if a != b || c != d || a == c {
		t.Fatalf("unexpected connections: %s %s %s %s", a, b, c, d)
	}
}
