package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestLogRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 30, 3, 12, 0, 0, time.UTC)
	until := now.Add(68 * time.Second)
	for _, header := range []string{"68", until.Format(http.TimeFormat)} {
		if retryAfter(header, now) != until.UnixMilli() {
			t.Fatalf("wrong deadline for %q", header)
		}
	}
	for _, header := range []string{"", "-10", "invalid"} {
		if retryAfter(header, now) != 0 {
			t.Fatalf("invalid header %q deferred the next cycle", header)
		}
	}
}

func TestMarketLogSchedule(t *testing.T) {
	start := time.Date(2026, 12, 30, 3, 0, 0, 0, time.UTC)
	calls := 0
	limited := false
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/sub2api/billing":
			fmt.Fprint(w, `{"billing_scope":"token","group":"market:item","resolved_rate_multiplier":1}`)
		case "/api/pricing":
			fmt.Fprint(w, `{"success":true,"group_ratio":{}}`)
		case "/api/log/token":
			calls++
			if limited {
				w.Header().Set("Retry-After", start.Add(17*time.Minute+68*time.Second).Format(http.TimeFormat))
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			fmt.Fprint(w, `{"success":true,"data":[{"type":2,"group":"item","other":"{\"group_ratio\":0.05}"}]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	ch := testChannel(upstream.URL, 1)
	ch.AccountRateMultiplier = 0.05
	source := &staticChannelSource{channels: []Channel{ch, ch}}
	s := newAccountTestSyncer(t, source, "http://admin.invalid", false, "", 1)
	for _, step := range []struct {
		minute     int
		newRequest bool
		limit      bool
		wantCalls  int
		wantStatus string
	}{
		{0, false, false, 1, reportStatusStable},
		{1, false, false, 1, "已核价待复查"},
		{14, false, false, 1, "已核价待复查"},
		{15, false, false, 2, reportStatusStable},
		{16, true, false, 3, reportStatusStable},
		{17, true, true, 4, "上游限流待重试"},
		{18, false, false, 4, "上游限流待重试"},
		{19, false, false, 5, reportStatusStable},
		{20, false, false, 5, "已核价待复查"},
	} {
		now := start.Add(time.Duration(step.minute) * time.Minute)
		if step.newRequest {
			used := now.Add(-time.Second)
			for i := range source.channels {
				source.channels[i].LastUsedAt = &used
			}
		}
		limited = step.limit
		report := newSyncReport("account", source.channels)
		s.syncDiscoveredChannels(context.Background(), source.channels, now, report)
		row := report.rows[channelStateKey(&ch)]
		if calls != step.wantCalls || row.status != step.wantStatus || row.hasExpected != (step.wantStatus == reportStatusStable) {
			t.Fatalf("minute %d calls=%d status=%s expected=%t", step.minute, calls, row.status, row.hasExpected)
		}
		if report.healthy() != row.hasExpected || row.hasUpstream != row.hasExpected || !strings.Contains(report.tableLines()[2], step.wantStatus) {
			t.Fatalf("minute %d incorrect health or billing evidence: %s", step.minute, report.tableLines()[2])
		}
		if err := s.store.Save(s.state); err != nil {
			t.Fatal(err)
		}
		state, err := s.store.Load()
		if err != nil {
			t.Fatal(err)
		}
		s = NewSyncer(s.config, source, s.client, s.store, state, s.logger)
	}
}

func TestSharedMarketLogLimit(t *testing.T) {
	now := time.Date(2026, 12, 30, 3, 0, 0, 0, time.UTC)
	used := now.Add(-time.Second)
	idle := testChannel("https://market.invalid", 1)
	active := idle
	active.AccountID++
	active.LastUsedAt = &used
	other := active
	other.AccountID++
	other.BaseURL = "https://other.invalid"
	channels := []Channel{idle, active, active, other}
	s := newAccountTestSyncer(t, &staticChannelSource{}, "http://admin.invalid", false, "", 1)
	for i := range channels {
		s.ruleStateFor(&channels[i], "account").MarketLogCheckedAt = now.Add(-16 * time.Minute).UnixMilli()
	}
	wait := func(index int, at time.Time) bool {
		ch := &channels[index]
		return s.ruleStateFor(ch, "account").logWait(at, ch, true) != nil
	}
	first := s.ruleStateFor(&idle, "account")
	first.LogRetryAt = now.Add(time.Minute).UnixMilli()
	s.planMarketLogs(channels)
	if !wait(0, now) || !wait(1, now) || wait(3, now) {
		t.Fatal("Retry-After must cover the limited market site only")
	}
	next := now.Add(time.Minute)
	if !wait(0, next) || wait(1, next) || wait(2, next) || wait(3, next) {
		t.Fatal("active account should get the first turn after cooldown")
	}
	// A failed request goes to the back of the queue, without claiming a successful check.
	s.ruleStateFor(&active, "account").MarketLogQueuedAt = next.UnixMilli()
	s.planMarketLogs(channels)
	if wait(0, next) || !wait(1, next) {
		t.Fatal("an overdue idle account was starved by a failed active account")
	}
	if first.logWait(next, &channels[0], false) != nil {
		t.Fatal("ordinary keys must not share the market queue")
	}
	channels[0].APIKey = "changed"
	s.planMarketLogs(channels)
	if wait(1, next) {
		t.Fatal("credential changes must discard old scheduling evidence")
	}
}

func TestBillingGroupDenial(t *testing.T) {
	for _, code := range []string{"GROUP_DELETED", "GROUP_NOT_ALLOWED"} {
		t.Run(code, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/sub2api/billing" {
					t.Errorf("unexpected request %s", r.URL.Path)
				}
				w.WriteHeader(http.StatusForbidden)
				fmt.Fprintf(w, `{"code":%q,"message":"sensitive"}`, code)
			}))
			defer upstream.Close()
			ch := testChannel(upstream.URL, 1)
			s := newAccountTestSyncer(t, &staticChannelSource{}, "http://admin.invalid", false, "", 1)
			state := &RuleState{CandidateCount: 1, CandidateUpstreamRate: 0.1}
			err := s.syncChannel(context.Background(), &ch, state, time.Now(), nil)
			if err == nil || !strings.Contains(err.Error(), code) || strings.Contains(err.Error(), "sensitive") || state.CandidateCount != 0 {
				t.Fatalf("group denial: %v candidate=%d", err, state.CandidateCount)
			}
		})
	}
}

func TestAccountSyncStatus(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected write to %s", r.URL.Path)
		}
		key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		switch {
		case key == "normal" && r.URL.Path == "/v1/sub2api/billing":
			w.WriteHeader(http.StatusForbidden)
		case key == "normal" && r.URL.Path == "/v1/usage":
			fmt.Fprint(w, `{"usage":{"today":{"cost":10,"actual_cost":0.5}}}`)
		case key == "deleted" && r.URL.Path == "/v1/sub2api/billing":
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"code":"GROUP_DELETED","message":"sensitive"}`)
		case key == "denied" && r.URL.Path == "/v1/usage":
			w.WriteHeader(http.StatusForbidden)
		case key == "empty" && r.URL.Path == "/api/pricing":
			fmt.Fprint(w, `{"success":true}`)
		case key == "empty" && r.URL.Path == "/api/log/token":
			fmt.Fprint(w, `{"success":true,"data":[]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()
	var channels []Channel
	for i, name := range []string{"normal", "deleted", "denied", "empty", "unknown", "manual"} {
		ch := testChannel(upstream.URL, 1)
		ch.AccountID += int64(i)
		ch.AccountName, ch.APIKey = name, name
		ch.AccountRateMultiplier = 0.05
		if name == "manual" {
			ch.BaseURL = "https://manual.invalid"
		}
		channels = append(channels, ch)
		ch.Group.ID++
		channels = append(channels, ch)
	}
	s := newAccountTestSyncer(t, &staticChannelSource{channels: channels}, upstream.URL, false, "", 1)
	s.config.ManualAccountBaseURLs = map[string]bool{"https://manual.invalid": true}
	var output strings.Builder
	t.Setenv("RATE_SYNC_LOG_COLOR", "never")
	s.logger = newStatusLogger(&output)
	healthy, err := s.runCycle(context.Background(), time.Now())
	if err != nil || !healthy {
		t.Fatalf("healthy=%v err=%v", healthy, err)
	}
	logs := output.String()
	for _, want := range []string{"[FAIL] 同步检查完成: 可用绑定=12 已检查=6 自动同步正常=1", "等待首次计费=1",
		"上游分组已删除=1", "上游权限异常=1", "尚未支持取价=1", "手动维护=1", "上游分组已删除｜原 0.0500", "上游权限异常｜原 0.0500", "稳定｜请求计算"} {
		if !strings.Contains(logs, want) {
			t.Errorf("missing %q in logs:\n%s", want, logs)
			break
		}
	}
	if strings.Contains(logs, "sensitive") || strings.Contains(logs, "暂不自动") || strings.Contains(logs, "[FAIL] [empty") {
		t.Fatalf("misleading or unsafe status:\n%s", logs)
	}
}
