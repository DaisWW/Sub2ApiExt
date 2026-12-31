package web

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type checkRoundTrip func(*http.Request) (*http.Response, error)

func (f checkRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestChecksOnlyAllowPublicQueriesAndIsolatedPreviews(t *testing.T) {
	const path = "/api/v1/monitor/checks"
	server := New(nil, "https://main.test")
	if server.checkClient.Transport.(*http.Transport).Proxy != nil || server.checkClient.Timeout <= 0 {
		t.Fatal("internal requests require a direct connection and a deadline")
	}
	handler := server.Handler()
	var upstream string
	status := http.StatusOK
	server.checkClient.Transport = checkRoundTrip(func(r *http.Request) (*http.Response, error) {
		if upstream != "" || r.Header.Get("Authorization")+r.Header.Get("Cookie") != "" || r.Method != http.MethodGet {
			t.Fatalf("unexpected redirect, forwarded credentials or method")
		}
		upstream = r.URL.String()
		media, body := "application/json", `{"groups":[]}`
		if strings.Contains(upstream, "/preview/") {
			media, body = "text/html", "<script>draw()</script>"
		}
		headers := http.Header{"Content-Type": {media + "; charset=utf-8"}, "Set-Cookie": {"private"}}
		if status != http.StatusOK {
			headers.Set("Location", "https://example.test/")
			body = "private upstream error"
		}
		return &http.Response{StatusCode: status, Header: headers, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	request := func(method, suffix string) *httptest.ResponseRecorder {
		upstream = ""
		recorder := httptest.NewRecorder()
		req := httptest.NewRequest(method, path+suffix, nil)
		req.Header.Set("Authorization", "private")
		req.Header.Set("Cookie", "private")
		handler.ServeHTTP(recorder, req)
		return recorder
	}

	for _, suffix := range []string{"", "?date=2026-12-31&group_id=7", "?account_id=1&group_id=7", "/preview/42"} {
		resp := request("GET", suffix)
		if resp.Code != 200 || upstream != checksURL+suffix || resp.Header().Get("Set-Cookie") != "" {
			t.Fatalf("unexpected response %d from %q", resp.Code, upstream)
		}
		policy := resp.Header().Get("Content-Security-Policy")
		if suffix == "/preview/42" {
			for _, expected := range []string{"sandbox allow-scripts;", "default-src 'none'", "frame-ancestors 'self' https://main.test", "form-action 'none'"} {
				if !strings.Contains(policy, expected) || strings.Contains(policy, "allow-same-origin") {
					t.Fatalf("unsafe preview CSP %s", policy)
				}
			}
		} else if strings.Contains(policy, "script-src 'unsafe-inline'") || resp.Body.String() != `{"groups":[]}` {
			t.Fatal("list response should retain the main CSP and contain only the public projection")
		}
	}
	for _, suffix := range []string{"?token=x", "?date=2026-02-29", "?group_id=0", "?group_id=1&group_id=2", "/preview/-1", "/preview/1%2f2", "/preview/1?url=x"} {
		if resp := request("GET", suffix); resp.Code != 400 || upstream != "" {
			t.Fatalf("accepted invalid query %s", suffix)
		}
	}
	if resp := request("POST", ""); resp.Code != 405 || upstream != "" {
		t.Fatal("write request not blocked")
	}
	status = http.StatusFound
	if resp := request("GET", ""); resp.Code != 502 || strings.Contains(resp.Body.String(), "private") {
		t.Fatal("upstream redirects must be blocked and errors sanitized")
	}
}
