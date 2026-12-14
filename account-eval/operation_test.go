package main

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRetryIsIdempotentAndReusesOnlyCompleteSamples(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	s := Server{store: store, engine: &Engine{store: store, wake: make(chan struct{}, 1)}, source: browserSource{}}
	create := func(body string, status int) Run {
		req := httptest.NewRequest("POST", "/api/runs", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", "create")
		w := httptest.NewRecorder()
		s.createRun(w, req)
		if w.Code != status {
			t.Fatalf("create: %d %s", w.Code, w.Body)
		}
		var v Run
		if status < 300 && json.Unmarshal(w.Body.Bytes(), &v) != nil {
			t.Fatal("bad run")
		}
		return v
	}
	body := `{"account_ids":[1],"settings":{"models":{"openai":"fixture"},"concurrency":1,"timeout_seconds":10,"fingerprint":{"count":3,"rounds":1,"parallel":2}}}`
	parent := create(body, 201)
	if create(body, 200).ID != parent.ID {
		t.Fatal("duplicate create")
	}
	create(strings.Replace(body, "fixture", "other", 1), 409)
	sample := FingerprintSample{
		Status: "completed", Text: strings.Repeat("12 ", parent.Challenges[0][0].ExpectedCount),
		OutputTokens: 12,
	}
	data, err := json.Marshal(Result{Fingerprint: &FingerprintResult{Samples: []FingerprintSample{sample, {Status: "failed"}, {Status: "completed", Text: "bad"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, "UPDATE results SET status='incomplete',data=? WHERE run_id=?", string(data), parent.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, "UPDATE runs SET status='completed_with_errors' WHERE id=?", parent.ID); err != nil {
		t.Fatal(err)
	}
	retry := func(key, query string, status int) Run {
		req := httptest.NewRequest("POST", "/retry"+query, nil)
		req.SetPathValue("id", parent.ID)
		req.Header.Set("Idempotency-Key", key)
		w := httptest.NewRecorder()
		s.retryRun(w, req)
		var v Run
		if w.Code != status || json.Unmarshal(w.Body.Bytes(), &v) != nil {
			t.Fatalf("retry: %d %s", w.Code, w.Body)
		}
		return v
	}
	child := retry("retry", "", 201)
	if retry("retry", "", 200).ID != child.ID {
		t.Fatal("duplicate retry")
	}
	round := retry("round", "?mode=round", 201)
	if err := store.deleteRuns(ctx, []string{parent.ID}); err != nil {
		t.Fatal(err)
	}
	rows, err := store.results(ctx, child.ID, true)
	if err != nil || len(rows) != 1 || rows[0].Fingerprint == nil {
		t.Fatal("missing snapshot", err)
	}
	fp := rows[0].Fingerprint
	if fp.Collected != 1 || !fp.Samples[0].Reused || fp.Samples[0].Text != sample.Text || fp.Samples[1].Reused || fp.Samples[2].Reused || rows[0].OutTokens != 0 {
		t.Fatalf("bad snapshot %+v", fp)
	}
	rows, err = store.results(ctx, round.ID, true)
	if err != nil || len(rows) != 1 || rows[0].Fingerprint != nil {
		t.Fatal("full round reused samples")
	}
}

func TestUsageUnknownAndExplicitZero(t *testing.T) {
	var result Result
	usage(nil, &result)
	if result.OutputKnown {
		t.Fatal("missing usage")
	}
	usage(map[string]any{"completion_tokens": float64(0)}, &result)
	if !result.OutputKnown || result.OutTokens != 0 {
		t.Fatal("explicit zero")
	}
}

func TestLegacyRetriesCoalesceOnlyWhileActive(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	parent := testRun("legacy")
	addRun(t, store, parent)
	if _, err := store.db.ExecContext(ctx, "UPDATE runs SET status='interrupted' WHERE id=?", parent.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, "UPDATE results SET status='interrupted' WHERE run_id=?", parent.ID); err != nil {
		t.Fatal(err)
	}
	s := Server{store: store, engine: &Engine{store: store, wake: make(chan struct{}, 1)}}
	retry := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/retry", nil)
		req.SetPathValue("id", parent.ID)
		w := httptest.NewRecorder()
		s.retryRun(w, req)
		return w
	}
	results := make(chan *httptest.ResponseRecorder, 2)
	for i := 0; i < 2; i++ {
		go func() { results <- retry() }()
	}
	created := 0
	var id string
	for i := 0; i < 2; i++ {
		w := <-results
		if w.Code == 201 {
			created++
		} else if w.Code != 200 {
			t.Fatalf("retry failed: %d", w.Code)
		}
		var run Run
		if json.Unmarshal(w.Body.Bytes(), &run) != nil || run.ID == "" || (id != "" && id != run.ID) {
			t.Fatal("duplicate child batches")
		}
		id = run.ID
	}
	active, err := store.listRuns(ctx, true)
	if err != nil || created != 1 || len(active) != 1 || active[0].ID != id {
		t.Fatal("incorrect active list", err)
	}
	if _, err := store.db.ExecContext(ctx, "UPDATE runs SET status='completed' WHERE id=?", id); err != nil {
		t.Fatal(err)
	}
	if next := retry(); next.Code != 201 {
		t.Fatalf("new retry refused: %d", next.Code)
	}
}

func TestRetryProjectionSkipsCompletedAnswersAndUnneededFields(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	parent := testRun("projection")
	addRun(t, store, parent)
	// An older response with a different schema must not affect replay of other rows.
	if _, err := store.db.ExecContext(ctx, `UPDATE results SET status='completed',data='{"answer":123}' WHERE run_id=?`, parent.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE results SET status='interrupted',data='{"answer":123,"fingerprint":{"samples":[{"status":"completed","text":"42"}],"analysis":"legacy"}}' WHERE id=(SELECT min(id) FROM results WHERE run_id=?)`, parent.ID); err != nil {
		t.Fatal(err)
	}
	for _, samples := range []bool{false, true} {
		rows, err := store.retryResults(ctx, parent.ID, samples)
		if err != nil || len(rows) != 1 || rows[0].Status != "interrupted" {
			t.Fatalf("rows=%d err=%v", len(rows), err)
		}
		report := rows[0].Fingerprint
		if samples && (report == nil || len(report.Samples) != 1 || report.Samples[0].Text != "42") {
			t.Fatal("missing sample")
		}
		if !samples && report != nil {
			t.Fatal("unneeded samples")
		}
	}
}

func TestFingerprintUsageExcludesReusedAndRequiresAllNewSamples(t *testing.T) {
	for _, missing := range []int{-1, 1, 2} {
		report := &FingerprintResult{Collected: 1, Samples: make([]FingerprintSample, 3)}
		report.Samples[0] = FingerprintSample{Reused: true, OutputTokens: 23}
		cell := Result{Fingerprint: report, OutputKnown: true}
		for i := 1; i <= 2; i++ {
			sample := Result{Status: "completed"}
			if i != missing {
				sample.OutputKnown = true
				sample.OutTokens = 5
			}
			cell.recordFingerprintSample(i, sample)
		}
		want := int64(10)
		if missing != -1 {
			want = 5
		}
		if cell.OutputKnown != (missing == -1) || cell.OutTokens != want || report.Collected != 3 {
			t.Fatalf("missing=%d known=%t tokens=%d collected=%d", missing, cell.OutputKnown, cell.OutTokens, report.Collected)
		}
	}
}
