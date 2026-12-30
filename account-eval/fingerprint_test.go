package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	lmfpd "github.com/Ikaleio/dubias/sdk/go"
)

func TestFingerprintOptionsAndProtocol(t *testing.T) {
	ctx := context.Background()
	f := FingerprintOptions{Count: 3, Parallel: 2, Rounds: 2, ServiceTier: "fast", NoStream: true}
	suite, challenges, err := f.plan()
	if err != nil || len(challenges) != 2 || len(suite.Questions) != 2 {
		t.Fatal("missing rounds", err)
	}
	ids := map[string]bool{}
	for _, round := range challenges {
		if len(round) != 3 {
			t.Fatal("wrong sample count")
		}
		for _, c := range round {
			if ids[c.ID] || c.ExpectedCount < 292 || c.ExpectedCount > 332 || c.Prompt == "" {
				t.Fatal("invalid challenge")
			}
			ids[c.ID] = true
		}
	}
	s := Settings{Fingerprint: &f, Models: map[string]string{"openai": "m"}, Concurrency: 1, Timeout: 10}
	a := CredentialAccount{Account: Account{ID: 1, Platform: "openai", Type: "apikey"}, Credentials: map[string]any{"api_key": "fixture"}}
	if err := s.validate([]Account{a.Account}); err != nil {
		t.Fatal(err)
	}
	req, _, _, err := buildRequest(ctx, a, s, "prompt")
	if err != nil {
		t.Fatal(err)
	}
	defer req.Body.Close()
	var body map[string]any
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body["stream"] != false || body["service_tier"] != "fast" || req.Header.Get("Accept") != "application/json" {
		t.Fatal("request options lost", err)
	}
	a.Type = "oauth"
	if s.validate([]Account{a.Account}) == nil {
		t.Fatal("JSON accepted for Codex OAuth")
	}
	for _, invalid := range []FingerprintOptions{{Count: 1, Rounds: 1, Parallel: 2}, {Count: 2, Rounds: 1, Parallel: 1, Strict: true}, {Count: 3, Rounds: 21, Parallel: 3}, {Count: 3, Rounds: 1, Parallel: 1, ServiceTier: "invalid"}} {
		if invalid.validate() == nil {
			t.Fatal("accepted invalid settings", invalid)
		}
	}
}

func TestFingerprintVerdict(t *testing.T) {
	for _, tc := range []struct {
		requested string
		p         float64
		verdict   string
	}{
		{"gpt-6-astra", .749, "low"},
		{"gpt-6-astra", .75, "match"},
		{"gpt-6.1-sol", .8, "match"},
		{"claude-sonnet-4-6", .8, "mismatch"},
		{"missing", .99, "unknown"},
	} {
		a := &lmfpd.Analysis{Decision: "scored", Probability: &tc.p, Prediction: "gpt-6-astra", Results: []lmfpd.AnalysisResult{{Model: "gpt-6-astra"}, {Model: "claude-sonnet-4.6"}}}
		f := FingerprintResult{Analysis: a}
		f.classify(tc.requested)
		if f.Verdict != tc.verdict || f.Leader != a.Prediction {
			t.Fatalf("%s %.3f: %s", tc.requested, tc.p, f.Verdict)
		}
	}
}

func TestFingerprintCappedStream(t *testing.T) {
	stream := "data: {\"type\":\"response.output_text.delta\",\"delta\":\"1 2 3\"}\n\n" +
		"data: {\"type\":\"response.output_text.delta\",\"delta\":\"42,\"}\n\n" +
		"data: {\"type\":\"response.output_text.delta\",\"delta\":\"12\"}\n\n"
	var limited, normal Result
	readAnswer(strings.NewReader(stream), true, "responses", &limited, 3)
	readAnswer(strings.NewReader(stream), true, "responses", &normal, 0)
	if limited.Status != "completed" || limited.Answer != "1 2 342," || !limited.capped || limited.OutputKnown || normal.Status != "incomplete" || normal.capped {
		t.Fatal(limited, normal)
	}
}

func TestFingerprintReplaceAbnormalOnly(t *testing.T) {
	round := []FingerprintChallenge{{ExpectedCount: 300}, {ExpectedCount: 310}, {ExpectedCount: 320}}
	report := &FingerprintResult{Samples: []FingerprintSample{
		{Status: "completed", Text: strings.Repeat("199 ", 165)},
		{Status: "completed", Text: strings.Repeat("200 ", 310)},
		{Status: "completed", Text: strings.Repeat("11 ", 175)},
	}, Analysis: &lmfpd.Analysis{Diagnostics: []lmfpd.Diagnostic{{Accepted: true}, {Accepted: true}, {}}}}
	if !report.detectAbnormal() || !report.Samples[1].Abnormal || report.Samples[0].Abnormal {
		t.Fatal("abnormal threshold")
	}
	next, err := reusableSamples(report, round)
	if err != nil || next.Collected != 1 || !next.Samples[0].Reused || next.Samples[2].Reused {
		t.Fatal("wrong retry", err)
	}
	ch := next.Samples[1].Replacement
	if ch == nil || ch.Prompt == "" || ch.ExpectedCount == 300 || ch.ExpectedCount == 320 {
		t.Fatal("invalid replacement")
	}
}

func TestFingerprintRecheckQueue(t *testing.T) {
	ctx := context.Background()
	for _, status := range []string{"running", "cancelling"} {
		s := testStore(t)
		server := &Server{store: s, source: browserSource{}, engine: &Engine{store: s}}
		body := `{"account_ids":[1,2],"settings":{"models":{"openai":"fixture"},"concurrency":2,"timeout_seconds":10,"fingerprint":{"count":3,"rounds":1,"parallel":3,"recheck":true}}}`
		req := httptest.NewRequest("POST", "/api/runs", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		server.createRun(rec, req)
		var run Run
		if rec.Code != 201 || json.Unmarshal(rec.Body.Bytes(), &run) != nil || run.Total != 2 || len(run.Challenges) != 3 {
			t.Fatal("unexpected first round", rec.Body.String())
		}
		if _, err := s.db.ExecContext(ctx, "UPDATE runs SET status=? WHERE id=?", status, run.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.ExecContext(ctx, "UPDATE results SET status='running' WHERE account_id=1"); err != nil {
			t.Fatal(err)
		}
		rows, err := s.results(ctx, run.ID, false)
		if err != nil || len(rows) != 2 {
			t.Fatal(err)
		}
		first := rows[0]
		first.Status = "completed"
		first.Fingerprint = &FingerprintResult{Verdict: "mismatch", Leader: "other"}
		next, err := s.queueRechecks(ctx, first)
		if err != nil {
			t.Fatal(err)
		}
		want := 2
		if status == "cancelling" {
			want = 0
		}
		if len(next) != want {
			t.Fatalf("%s queued %d", status, len(next))
		}
		for i, r := range next {
			if r.Question != i+1 || r.AccountID != first.AccountID || r.ID == 0 {
				t.Fatal(r)
			}
		}
		rows, err = s.results(ctx, run.ID, false)
		if err != nil || len(rows) != 2+want || rows[0].Fingerprint.Leader != "other" || rows[0].Status != "completed" {
			t.Fatal(err)
		}
		if _, err = s.queueRechecks(ctx, first); err == nil {
			t.Fatal("first round saved twice")
		}
	}
}

func TestConcurrentFingerprintPreparationCanCancelWaiter(t *testing.T) {
	requests := make(chan struct{}, 2)
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- struct{}{}
		<-r.Context().Done()
	}))
	defer source.Close()
	f := fingerprintLibrary{cache: filepath.Join(t.TempDir(), "data.bin"), sources: []string{source.URL + "/"}}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	done := make(chan struct{})
	go func() { defer close(done); f.prepare(ctx) }()
	defer func() {
		cancel()
		<-done
		if state := f.status().State; state != "missing" {
			t.Errorf("cancelled download left the reference bank %s", state)
		}
	}()
	select {
	case <-requests:
	case <-ctx.Done():
		t.Fatal("first batch did not request the reference bank")
	}
	waitCtx, stop := context.WithTimeout(ctx, 100*time.Millisecond)
	defer stop()
	if _, err := f.prepare(waitCtx); err == nil || len(requests) != 0 || f.status().State != "preparing" {
		t.Fatal("second batch interfered with the active reference download")
	}
}

func TestCancelledFingerprintBatchKeepsReadyStatus(t *testing.T) {
	f := fingerprintLibrary{env: fingerprintEnvironment{State: "ready"}, sources: []string{t.TempDir()}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := f.prepare(ctx); err != context.Canceled || f.status().State != "ready" {
		t.Fatalf("cancelled batch changed reference status: %v, %+v", err, f.status())
	}
}

func TestFingerprintProgressSaveFailureStopsPeers(t *testing.T) {
	peer, stopPeer := context.WithCancel(context.Background())
	defer stopPeer()
	e := &Engine{store: testStore(t), active: map[string]context.CancelFunc{"peer": stopPeer}}
	worker := accountWorker{Engine: e}
	// Without a matching running row, the sample cannot be persisted.
	err := worker.saveFingerprintProgress(Result{Status: "running"})
	if err == nil || peer.Err() == nil {
		t.Fatalf("peer still active after progress save failed: %v", err)
	}
}

func TestFingerprintPreparationFailureRetainsRetryableRounds(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	e := &Engine{store: s, wake: make(chan struct{}, 1), fingerprints: fingerprintLibrary{sources: []string{t.TempDir()}}}
	server := &Server{source: browserSource{}, store: s, engine: e}
	request := httptest.NewRequest("POST", "/api/runs", strings.NewReader(`{"account_ids":[1,2,1],"settings":{"models":{"openai":"fixture"},"concurrency":2,"timeout_seconds":10,"fingerprint":{"count":3,"rounds":2,"parallel":2}}}`))
	request.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	server.createRun(w, request)
	var run Run
	if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &run) != nil || run.Total != 4 || len(run.Challenges) != 2 {
		t.Fatal("invalid batch", w.Code, w.Body.String())
	}
	if err := e.runBatch(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	rows, err := s.results(ctx, run.ID, true)
	if err != nil || len(rows) != 4 || e.fingerprints.status().State != "failed" {
		t.Fatal("missing environment failure", err)
	}
	for _, row := range rows {
		if row.Status != "failed" || !strings.Contains(row.Error, "参考库") {
			t.Fatal("missing per-round error", row.Status)
		}
	}
	w = httptest.NewRecorder()
	request = httptest.NewRequest("POST", "/retry", nil)
	request.SetPathValue("id", run.ID)
	server.retryRun(w, request)
	var retry Run
	if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &retry) != nil || retry.ParentID != run.ID || retry.Total != 4 || retry.Challenges[1][1] != run.Challenges[1][1] {
		t.Fatal("retry lost original parameters or challenges")
	}
}

// Opt-in direct worker smoke test. The selected accounts consume upstream usage;
// their credentials stay in the existing read-only account transport.
func TestLiveFingerprintWorker(t *testing.T) {
	selected, model := os.Getenv("EVAL_FINGERPRINT_ACCOUNT_IDS"), os.Getenv("EVAL_FINGERPRINT_MODEL")
	if selected == "" || model == "" {
		t.Skip("explicit live accounts and model required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	pg, err := sql.Open("postgres", "connect_timeout=10 options='-c default_transaction_read_only=on'")
	if err != nil {
		t.Fatal("cannot configure PostgreSQL")
	}
	defer pg.Close()
	source := &Source{db: pg}
	s := testStore(t)
	dir := os.Getenv("EVAL_FINGERPRINT_QA_DIR")
	if dir == "" {
		dir = t.TempDir()
	}
	cache := filepath.Join(dir, "lmfpd", "data.bin")
	e := &Engine{store: s, load: source.credential, allowPrivate: os.Getenv("EVAL_ALLOW_PRIVATE_HOSTS") == "true",
		fingerprints: fingerprintLibrary{cache: cache}, wake: make(chan struct{}, 1)}
	var ids []int64
	for _, raw := range strings.Split(selected, ",") {
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || id <= 0 {
			t.Fatal("invalid account ID")
		}
		ids = append(ids, id)
	}
	catalog, _, err := source.catalog(ctx)
	if err != nil {
		t.Fatal("cannot read account catalog")
	}
	models := map[string]string{}
	for _, a := range catalog {
		for _, id := range ids {
			if a.ID == id {
				models[a.Platform] = model
			}
		}
	}
	settings := Settings{Models: models, Reasoning: "low", Concurrency: 2, Timeout: 180, Fingerprint: &FingerprintOptions{Count: 3, Rounds: 1, Parallel: 1}}
	data, err := json.Marshal(map[string]any{"name": "指纹识别 · 真实账户验收", "account_ids": ids, "settings": settings})
	if err != nil {
		t.Fatal(err)
	}
	server := Server{store: s, source: source, engine: e}
	req := httptest.NewRequest("POST", "/api/runs", strings.NewReader(string(data))).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	server.createRun(w, req)
	var run Run
	if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &run) != nil {
		t.Fatalf("create run: %d %s", w.Code, w.Body.String())
	}
	if err := e.runBatch(ctx, run.ID); err != nil {
		t.Fatal("worker failed")
	}
	rows, err := s.results(ctx, run.ID, true)
	if err != nil || len(rows) != len(ids) {
		t.Fatal("missing persisted account results")
	}
	offline, err := lmfpd.Load(ctx, lmfpd.LoadOptions{Cache: cache, Sources: []string{"http://127.0.0.1:1/"}, TTL: 365 * 24 * time.Hour})
	if err != nil {
		t.Fatal("offline cache reload failed")
	}
	for _, r := range rows {
		if r.Status != "completed" || r.Fingerprint == nil || r.Fingerprint.Analysis == nil || len(r.Fingerprint.Analysis.Results) == 0 || r.Fingerprint.Analysis.UsedOutputs != 3 {
			t.Errorf("account %d: %s %s", r.AccountID, r.Status, r.Error)
			if r.Fingerprint != nil {
				for i, sample := range r.Fingerprint.Samples {
					t.Logf("sample %d: %s %s (%d integers)", i+1, sample.Status, sample.Error, sample.Count)
				}
			}
			continue
		}
		a := r.Fingerprint.Analysis
		outputs := make([]lmfpd.Output, len(r.Fingerprint.Samples))
		for i, sample := range r.Fingerprint.Samples {
			outputs[i] = lmfpd.Output{Text: sample.Text, ExpectedCount: run.Challenges[r.Question][i].ExpectedCount}
		}
		replay, err := offline.Analyze(outputs, settings.Fingerprint.Strict)
		if err != nil || !reflect.DeepEqual(a, replay) {
			t.Fatal("offline replay differs from stored analysis")
		}
		p := "unavailable"
		if a.Probability != nil {
			p = fmt.Sprintf("%.2f%%", *a.Probability*100)
		}
		t.Logf("account=%d model=%s candidate=%s confidence=%s samples=%d bank=%s", r.AccountID, r.Model, a.Prediction, p, a.UsedOutputs, r.Fingerprint.Build)
	}
	if !t.Failed() && os.Getenv("EVAL_FINGERPRINT_QA_DIR") != "" {
		if _, err := s.db.ExecContext(ctx, "VACUUM INTO ?", filepath.Join(dir, "eval.db")); err != nil {
			t.Fatal("cannot export into a fresh QA database")
		}
	}
}
