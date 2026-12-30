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
		{1, false, false, 1, reportStatusSkipped},
		{14, false, false, 1, reportStatusSkipped},
		{15, false, false, 2, reportStatusStable},
		{16, true, false, 3, reportStatusStable},
		{17, true, true, 4, reportStatusFailed},
		{18, false, false, 4, reportStatusSkipped},
		{19, false, false, 5, reportStatusStable},
		{20, false, false, 5, reportStatusSkipped},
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
		return s.ruleStateFor(ch, "account").logWait(at, ch, true) != ""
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
	if first.logWait(next, &channels[0], false) != "" {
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
