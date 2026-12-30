package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestAccountBillingScopeSelectsMarketplaceEvidence(t *testing.T) {
	for _, test := range []struct {
		name         string
		scope        string
		group        string
		billingRate  float64
		wantRate     float64
		wantTemplate string
		wantLogCalls int
	}{
		{"marketplace", "token", "market:seller-42", 1, 0.225, templateNewAPIRatio, 1},
		{"non_default_token_rate", "token", "market:seller-42", 0.8, 0.225, templateNewAPIRatio, 1},
		{"normalized_metadata", " TOKEN ", " MARKET:seller-42 ", 1, 0.225, templateNewAPIRatio, 1},
		{"ordinary_token", "token", "default", 1, 0.9, templateSub2APIBilling, 0},
		{"ordinary_billing", "key", "market:seller-42", 1, 0.9, templateSub2APIBilling, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			logCalls := 0
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/sub2api/billing":
					writeJSON(t, w, map[string]any{
						"object": "sub2api.key_billing", "billing_scope": test.scope,
						"group": test.group, "resolved_rate_multiplier": test.billingRate,
					})
				case "/api/pricing":
					writeJSON(t, w, groupRatioResponse{Success: true, GroupRatio: map[string]float64{"default": 1}})
				case "/api/log/token":
					logCalls++
					writeJSON(t, w, newAPITokenLogResponse{Success: true, Data: []newAPITokenLog{
						{ID: 2, CreatedAt: 200, Type: newAPIConsumeLogType, Group: "seller-standard", Other: `{"group_ratio":0.25}`},
						{ID: 1, CreatedAt: 100, Type: newAPIConsumeLogType, Group: "seller-previous", Other: `{"group_ratio":0.5}`},
					}})
				default:
					t.Errorf("unexpected request: %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer upstream.Close()

			channel := testChannel(upstream.URL, 0.5)
			putCount, updatedRate := 0, 0.0
			admin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPut || r.URL.Path != "/api/v1/admin/accounts/18" {
					t.Errorf("unexpected update: %s %s", r.Method, r.URL.Path)
				}
				var payload accountUpdate
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Errorf("decode account update: %v", err)
				}
				putCount++
				updatedRate = payload.RateMultiplier
				writeJSON(t, w, map[string]any{"code": 0})
			}))
			defer admin.Close()
			syncer := newAccountTestSyncer(t, &staticChannelSource{}, admin.URL, false, upstream.URL, 0.9)
			state := &RuleState{Template: templateSub2APIBilling, CandidateUpstreamRate: 1, CandidateCount: 1}
			report := newSyncReport("account", []Channel{channel})
			if err := syncer.syncChannel(context.Background(), &channel, state, time.Now(), report); err != nil {
				t.Fatal(err)
			}
			if putCount != 1 || updatedRate != test.wantRate || state.Template != test.wantTemplate || logCalls != test.wantLogCalls {
				t.Fatalf("puts=%d rate=%v template=%q log calls=%d state=%+v", putCount, updatedRate, state.Template, logCalls, state)
			}
			if test.wantLogCalls > 0 && state.PriceKey != "seller-standard" {
				t.Fatalf("price key=%q, want latest billed group", state.PriceKey)
			}
		})
	}
}

func TestNewAPIUsesLogRateWhenPublicGroupIsMissing(t *testing.T) {
	for _, test := range []struct {
		name     string
		ratios   map[string]float64
		wantRate float64
		wantErr  bool
	}{
		{"unlisted", map[string]float64{"default": 1}, 0.14, false},
		{"listed", map[string]float64{"private-standard": 0.2}, 0.2, false},
		{"empty_table", map[string]float64{}, 0.14, false},
		{"missing_table", nil, 0.14, false},
		{"invalid_listed", map[string]float64{"private-standard": 0}, 0, true},
		{"rounded_zero_listed", map[string]float64{"private-standard": 0.000001}, 0, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			logCalls := 0
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/pricing":
					writeJSON(t, w, groupRatioResponse{Success: true, GroupRatio: test.ratios})
				case "/api/log/token":
					logCalls++
					writeJSON(t, w, newAPITokenLogResponse{Success: true, Data: []newAPITokenLog{
						{ID: 1, CreatedAt: 100, Type: newAPIConsumeLogType, Group: "private-standard", Other: `{"group_ratio":0.14}`},
					}})
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer upstream.Close()

			channel := testChannel(upstream.URL, 0.5)
			syncer := newAccountTestSyncer(t, &staticChannelSource{}, "http://admin.invalid", true, "", 1)
			state := &RuleState{CandidateUpstreamRate: 0.5, CandidateCount: 1}
			matched, err := syncer.applyNewAPITemplate(context.Background(), &channel, state)
			if !matched || (err != nil) != test.wantErr || state.CandidateUpstreamRate != test.wantRate || logCalls != 1 {
				t.Fatalf("matched=%t err=%v log calls=%d state=%+v", matched, err, logCalls, state)
			}
			if test.wantErr {
				if state.CandidateCount != 0 {
					t.Fatalf("invalid price retained a candidate: %+v", state)
				}
			} else if state.PriceKey != "private-standard" || state.CandidateCount != 1 {
				t.Fatalf("unexpected billing evidence: %+v", state)
			}
		})
	}
}

func TestMarketplaceDoesNotReuseCandidateWithoutValidBillingLog(t *testing.T) {
	for _, test := range []struct {
		name   string
		status int
		logs   []newAPITokenLog
	}{
		{"no_consumption", http.StatusOK, []newAPITokenLog{{Type: 5, Group: "private-standard"}}},
		{"missing_group", http.StatusOK, []newAPITokenLog{{Type: newAPIConsumeLogType, Other: `{"group_ratio":0.25}`}}},
		{"missing_rate", http.StatusOK, []newAPITokenLog{{Type: newAPIConsumeLogType, Group: "private-standard", Other: `{}`}}},
		{"invalid_rate", http.StatusOK, []newAPITokenLog{{Type: newAPIConsumeLogType, Group: "private-standard", Other: `{"group_ratio":0}`}}},
		{"malformed_rate", http.StatusOK, []newAPITokenLog{{Type: newAPIConsumeLogType, Group: "private-standard", Other: `{`}}},
		{"invalid_latest", http.StatusOK, []newAPITokenLog{
			{CreatedAt: 200, Type: newAPIConsumeLogType, Group: "private-standard", Other: `{}`},
			{CreatedAt: 100, Type: newAPIConsumeLogType, Group: "old-standard", Other: `{"group_ratio":0.25}`},
		}},
		{"rate_limited", http.StatusTooManyRequests, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/sub2api/billing":
					writeJSON(t, w, map[string]any{
						"object": "sub2api.key_billing", "billing_scope": "token",
						"group": "market:seller-42", "resolved_rate_multiplier": 1,
					})
				case "/api/pricing":
					writeJSON(t, w, groupRatioResponse{Success: true, GroupRatio: map[string]float64{"default": 1}})
				case "/api/log/token":
					w.WriteHeader(test.status)
					if test.status == http.StatusOK {
						writeJSON(t, w, newAPITokenLogResponse{Success: true, Data: test.logs})
					}
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer upstream.Close()

			channel := testChannel(upstream.URL, 0.5)
			putCount := 0
			admin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				putCount++
				writeJSON(t, w, map[string]any{"code": 0})
			}))
			defer admin.Close()
			syncer := newAccountTestSyncer(t, &staticChannelSource{}, admin.URL, false, "", 1)
			for _, template := range []string{templateSub2APIBilling, templateNewAPIRatio} {
				state := &RuleState{Template: template, PriceKey: "old-standard", CandidateUpstreamRate: 0.25, CandidateCount: 1}
				report := newSyncReport("account", []Channel{channel})
				err := syncer.syncChannel(context.Background(), &channel, state, time.Now(), report)
				if err == nil || state.CandidateUpstreamRate != 0 || state.CandidateCount != 0 || putCount != 0 {
					t.Fatalf("template=%q err=%v puts=%d stale state=%+v", template, err, putCount, state)
				}
			}
		})
	}
}

func TestMarketplaceRefreshesEvidenceAfterRestart(t *testing.T) {
	logStatus, other := http.StatusOK, `{"group_ratio":0.25}`
	logCalls := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/sub2api/billing":
			writeJSON(t, w, map[string]any{
				"object": "sub2api.key_billing", "billing_scope": "token",
				"group": "market:seller-42", "resolved_rate_multiplier": 1,
			})
		case "/api/pricing":
			writeJSON(t, w, groupRatioResponse{Success: true, GroupRatio: map[string]float64{"default": 1}})
		case "/api/log/token":
			logCalls++
			w.WriteHeader(logStatus)
			if logStatus == http.StatusOK {
				writeJSON(t, w, newAPITokenLogResponse{Success: true, Data: []newAPITokenLog{
					{ID: 1, CreatedAt: 100, Type: newAPIConsumeLogType, Group: "private-standard", Other: other},
				}})
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	channel := testChannel(upstream.URL, 1)
	channel.AccountRateMultiplier = 1
	source := &staticChannelSource{channels: []Channel{channel}}
	adminStatus, putCount := http.StatusOK, 0
	admin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload accountUpdate
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode account update: %v", err)
		}
		putCount++
		w.WriteHeader(adminStatus)
		if adminStatus == http.StatusOK {
			source.channels[0].AccountRateMultiplier = payload.RateMultiplier
			writeJSON(t, w, map[string]any{"code": 0})
		}
	}))
	defer admin.Close()

	syncer := newAccountTestSyncer(t, source, admin.URL, false, upstream.URL, 0.9)
	for i, step := range []struct {
		logStatus     int
		adminStatus   int
		other         string
		wantRate      float64
		wantCandidate float64
		wantPuts      int
	}{
		{http.StatusOK, http.StatusServiceUnavailable, `{"group_ratio":0.25}`, 1, 0.25, 1},
		{http.StatusTooManyRequests, http.StatusOK, "", 1, 0, 1},
		{http.StatusOK, http.StatusOK, `{"group_ratio":0.14}`, 0.126, 0.14, 2},
		{http.StatusOK, http.StatusOK, `{"group_ratio":0.14}`, 0.126, 0.14, 2},
		{http.StatusOK, http.StatusOK, `{}`, 0.126, 0, 2},
		{http.StatusOK, http.StatusOK, `{"group_ratio":0.066}`, 0.0594, 0.066, 3},
	} {
		logStatus, adminStatus, other = step.logStatus, step.adminStatus, step.other
		now := time.Now().Add(time.Duration(i) * time.Minute)
		source.channels[0].LastUsedAt = &now
		if err := syncer.RunOnce(context.Background(), now); err != nil {
			t.Fatal(err)
		}
		state, err := syncer.store.Load()
		if err != nil {
			t.Fatal(err)
		}
		rule := state.Rules["account:18"]
		wantCount := 0
		if step.wantCandidate > 0 {
			wantCount = 1
		}
		if rule == nil || rule.Template != templateNewAPIRatio || rule.CandidateUpstreamRate != step.wantCandidate || rule.CandidateCount != wantCount ||
			source.channels[0].AccountRateMultiplier != step.wantRate || putCount != step.wantPuts || logCalls != i+1 {
			t.Fatalf("step=%d puts=%d log calls=%d rate=%v rule=%+v", i, putCount, logCalls, source.channels[0].AccountRateMultiplier, rule)
		}
		persisted, err := os.ReadFile(syncer.store.Path)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(persisted), source.channels[0].APIKey) {
			t.Fatal("upstream API key persisted in state")
		}
		syncer = NewSyncer(syncer.config, source, syncer.client, syncer.store, state, syncer.logger)
	}
}
