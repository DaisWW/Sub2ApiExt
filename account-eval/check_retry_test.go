package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	lmfpd "github.com/Ikaleio/dubias/sdk/go"
)

func TestRetryClassification(t *testing.T) {
	for _, code := range []int{400, 401, 403, 404, 429, 500, 502, 503, 504} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Retry-After", "120")
				http.Error(w, "private-upstream", code)
			}))
			defer up.Close()
			a := CredentialAccount{Account: Account{Platform: "openai", Type: "apikey"}, Credentials: map[string]any{"base_url": up.URL, "api_key": "fixture"}}
			now := time.Now()
			out := (&Evaluator{allowPrivate: true}).evaluate(context.Background(), a, testRun("http").Settings, Question{Prompt: "private"})
			want := code == 429 || code == 502 || code == 503 || code == 504
			if out.issue.retryable != want || !strings.Contains(out.issue.reason, fmt.Sprint(code)) || strings.Contains(out.issue.reason, "private") {
				t.Fatalf("failure: %+v", out.issue)
			}
			if code == 429 && out.issue.notBefore.Before(now.Add(120*time.Second)) {
				t.Fatal("ignored Retry-After")
			}
		})
	}
	now := time.Now().UTC().Truncate(time.Second)
	if !retryAfter(now.Format(http.TimeFormat), now).Equal(now) || !retryAfter("invalid", now).IsZero() {
		t.Fatal("HTTP date")
	}
	var out Result
	readAnswer(strings.NewReader("data: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\n"), true, "responses", &out, 0)
	if !out.issue.retryable {
		t.Fatal("disconnect not retryable")
	}
}

func retryFixture(t *testing.T, p Schedule, deadline time.Time) (*Engine, Run) {
	t.Helper()
	ctx := context.Background()
	s, _ := scheduleFixture(t)
	accounts, _, _ := s.source.catalog(ctx)
	a := accounts[0]
	p.GroupID = 1
	name := "group"
	if err := s.store.saveSchedules(ctx, p, map[int64]*string{1: &name}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Truncate(time.Second)
	slot := &checkSlot{plan: p, name: name, at: now, deadline: deadline, accounts: []*Account{&a}}
	if ok, err := s.store.enqueueChecks(ctx, []*checkSlot{slot}, now, runOperation{}); err != nil || !ok {
		t.Fatal(ok, err)
	}
	runs, err := s.store.runs(ctx)
	if err != nil || len(runs) != 1 {
		t.Fatalf("runs: %d, %v", len(runs), err)
	}
	e := s.engine
	e.load = func(context.Context, int64) (CredentialAccount, error) { return CredentialAccount{Account: a}, nil }
	e.evaluate = func(context.Context, CredentialAccount, Settings, Question) Result {
		return Result{Status: "failed", Error: "private-error", Answer: "private-answer", DurationMS: 20, InputTokens: 4, issue: connectionFailure(context.DeadlineExceeded)}
	}
	run, err := e.store.run(ctx, runs[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	return e, run
}

func runNext(t *testing.T, e *Engine, run Run) Result {
	t.Helper()
	ctx := context.Background()
	id, batch, err := e.claimBatch(ctx)
	if err != nil || id != run.ID {
		t.Fatal("claim", id, err)
	}
	if err := e.runBatch(batch, id); err != nil {
		t.Fatal(err)
	}
	cells, err := e.store.results(ctx, id, true)
	if err != nil || len(cells) != 1 {
		t.Fatal(len(cells), err)
	}
	return cells[0]
}

func makeRetryDue(t *testing.T, e *Engine) {
	t.Helper()
	if _, err := e.store.db.ExecContext(context.Background(), `UPDATE results SET data=json_set(data,'$.retry_at_ms',1) WHERE status='waiting_retry'`); err != nil {
		t.Fatal(err)
	}
}

func TestRetryHistoryAndResume(t *testing.T) {
	ctx := context.Background()
	p := samplePlan()
	p.Settings.Fingerprint = nil
	e, r := retryFixture(t, p, time.Now().Add(time.Hour))
	first := runNext(t, e, r)
	if first.Status != "waiting_retry" || len(first.Attempts) != 1 || first.RetryAtMS-first.Attempts[0].At.UnixMilli() != 60000 {
		t.Fatalf("first: %+v", first)
	}
	if id, _, err := e.claimBatch(ctx); err != nil || id != "" || len(e.active) != 0 || len(e.accountSlots) != 0 {
		t.Fatal("claimed before due", id, err)
	}
	if runs, err := e.store.runs(ctx); err != nil || runs[0].Done != 0 || runs[0].Status != "queued" {
		t.Fatal("waiting counted as final", err)
	}
	if err := e.store.deleteRuns(ctx, []string{r.ID}); err != errRunActive {
		t.Fatal("deleted waiting batch", err)
	}
	view := func() questionResult {
		t.Helper()
		groups, err := e.store.checkGroups(ctx, checkFilter{groupID: 1, accountID: 1})
		if err != nil || len(groups) != 1 || len(groups[0].Rounds) != 1 {
			t.Fatal("history", err)
		}
		raw, _ := json.Marshal(groups)
		if strings.Contains(string(raw), "private-") {
			t.Fatal("raw answer, prompt or error escaped")
		}
		return groups[0].Rounds[0].Accounts[0].Questions[0]
	}
	q := view()
	if q.NextRetry == nil || q.NextRetry.UnixMilli() != first.RetryAtMS || q.Attempts[0].Reason != "网络超时" {
		t.Fatal(q)
	}
	var path string
	if err := e.store.db.QueryRowContext(ctx, "SELECT file FROM pragma_database_list WHERE name='main'").Scan(&path); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.db.ExecContext(ctx, "UPDATE runs SET status='running'"); err != nil {
		t.Fatal(err)
	}
	if err := e.store.db.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := openStore(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.db.Close()
	e.store = store
	makeRetryDue(t, e)
	e.evaluate = func(context.Context, CredentialAccount, Settings, Question) Result {
		return Result{Status: "completed", HTML: "<svg/>", DurationMS: 30, InputTokens: 8}
	}
	last := runNext(t, e, r)
	q = view()
	if last.InputTokens != 12 || q.Duration != 50 || len(q.Attempts) != 2 || q.Attempts[1].Duration != 30 || q.Status != "completed" || q.NextRetry != nil || q.Preview != first.ID {
		t.Fatalf("resume: %+v", q)
	}
	if id, _, err := e.claimBatch(ctx); err != nil || id != "" {
		t.Fatal("duplicate", id, err)
	}
}

func TestRetryPolicy(t *testing.T) {
	ctx := context.Background()
	p := samplePlan()
	p.Settings.Fingerprint = nil
	for _, v := range []int{-1, 4} {
		p.RetryCount = &v
		if p.validate() == nil {
			t.Fatal("retry count accepted", v)
		}
	}
	limit := 3
	p.RetryCount = &limit
	for _, v := range []int{-1, 0, 3601} {
		p.RetryDelay = &v
		if p.validate() == nil {
			t.Fatal("delay accepted", v)
		}
	}
	delay := 15
	p.RetryDelay = &delay
	e, r := retryFixture(t, p, time.Now().Add(time.Hour))
	for i := range 4 {
		out := runNext(t, e, r)
		if len(out.Attempts) != i+1 {
			t.Fatal("attempts", len(out.Attempts))
		}
		if i == 3 {
			if out.Status != "failed" || out.RetryAtMS != 0 {
				t.Fatal("not exhausted")
			}
		} else if out.RetryAtMS-out.Attempts[i].At.UnixMilli() != 15000<<i {
			t.Fatal("wrong backoff", i)
		}
		makeRetryDue(t, e)
	}
	for _, tc := range []struct {
		name     string
		deadline time.Time
		count    int
	}{
		{"manual", time.Time{}, 1}, {"disabled", time.Now().Add(time.Hour), 0}, {"window", time.Now().Add(time.Second), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p.RetryCount = &tc.count
			e, r := retryFixture(t, p, tc.deadline)
			if out := runNext(t, e, r); out.Status == "waiting_retry" {
				t.Fatal("invalid retry")
			}
		})
	}
	e, r = retryFixture(t, p, time.Now().Add(time.Hour))
	runNext(t, e, r)
	if err := e.cancelRun(ctx, r.ID); err != nil {
		t.Fatal(err)
	}
	makeRetryDue(t, e)
	if id, _, err := e.claimBatch(ctx); err != nil || id != "" {
		t.Fatal("cancelled retry", err)
	}
	if err := e.store.deleteRuns(ctx, []string{r.ID}); err != nil {
		t.Fatal(err)
	}
}

func TestRetryRechecksEligibility(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []string{"limit", "moved", "stopped", "edited"} {
		t.Run(mode, func(t *testing.T) {
			p := samplePlan()
			p.Settings.Fingerprint = nil
			e, r := retryFixture(t, p, time.Now().Add(time.Hour))
			runNext(t, e, r)
			a := r.Accounts[0]
			reset := time.Now().Add(5 * time.Minute)
			switch mode {
			case "limit":
				a.RateLimitResetAt = &reset
			case "moved":
				a.GroupIDs = []int64{2}
			case "stopped":
				a.Schedulable = false
			case "edited":
				p.Interval++
				if err := e.store.saveSchedules(ctx, p, map[int64]*string{1: &a.Name}); err != nil {
					t.Fatal(err)
				}
				if run, err := e.store.run(ctx, r.ID); err != nil || run.Status != "completed_with_errors" {
					t.Fatal("stale plan still busy", run.Status, err)
				}
				return
			}
			e.load = func(context.Context, int64) (CredentialAccount, error) { return CredentialAccount{Account: a}, nil }
			e.evaluate = func(context.Context, CredentialAccount, Settings, Question) Result {
				t.Error("unexpected request")
				return Result{}
			}
			makeRetryDue(t, e)
			out := runNext(t, e, r)
			if mode == "limit" {
				if out.Status != "waiting_retry" || len(out.Attempts) != 1 || out.RetryAtMS != reset.UnixMilli() {
					t.Fatal("reset not respected", out.Status, out.RetryAtMS)
				}
			} else if out.Status != "interrupted" {
				t.Fatal("not interrupted", out.Status)
			}
		})
	}
}

func TestRetryTimerAndMissingPreview(t *testing.T) {
	count, delay := 1, 1
	p := samplePlan()
	p.Settings.Fingerprint = nil
	p.RetryCount, p.RetryDelay = &count, &delay
	e, r := retryFixture(t, p, time.Now().Add(time.Minute))
	var calls atomic.Int32
	e.evaluate = func(context.Context, CredentialAccount, Settings, Question) Result {
		calls.Add(1)
		return Result{Status: "completed", Answer: "no html"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	done := make(chan error, 1)
	go func() { done <- e.loop(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	for {
		run, err := e.store.run(ctx, r.ID)
		if err != nil {
			t.Fatal(err)
		}
		if run.Status == "completed_with_errors" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	out, err := e.store.results(ctx, r.ID, false)
	if err != nil || calls.Load() != 2 || out[0].Status != "incomplete" || len(out[0].Attempts) != 2 {
		t.Fatal("empty preview", calls.Load(), err)
	}
}

type testScorer struct{}

func (testScorer) BuiltAt() string { return "fixture" }
func (testScorer) Analyze(out []lmfpd.Output, _ bool) (*lmfpd.Analysis, error) {
	a := &lmfpd.Analysis{Decision: "scored"}
	for _, item := range out {
		ok := len(item.Text) > 500
		a.Diagnostics = append(a.Diagnostics, lmfpd.Diagnostic{Accepted: ok})
		if ok {
			a.UsedOutputs++
		}
	}
	return a, nil
}

func TestScheduledFingerprintRepair(t *testing.T) {
	ctx := context.Background()
	p := samplePlan()
	p.QuestionIDs = nil
	p.Settings.Fingerprint.Parallel = 1
	e, run := retryFixture(t, p, time.Now().Add(time.Hour))
	challenges := run.Challenges[0]
	calls := map[string]int{}
	e.evaluate = func(_ context.Context, _ CredentialAccount, _ Settings, q Question) Result {
		calls[q.Prompt]++
		if q.Prompt == challenges[1].Prompt && calls[q.Prompt] == 1 {
			return Result{Status: "completed", Answer: "bad sample"}
		}
		return Result{Status: "completed", Answer: strings.Repeat("42 ", 330), Model: "test"}
	}
	w := accountWorker{Engine: e, scheduledRun: run.ID}
	for i := range 2 {
		results, err := e.store.results(ctx, run.ID, true)
		if err != nil {
			t.Fatal(err)
		}
		cell := results[0]
		if _, err := e.store.db.ExecContext(ctx, "UPDATE results SET status='running' WHERE id=?", cell.ID); err != nil {
			t.Fatal(err)
		}
		w.retry = i
		out, err := w.fingerprintRound(ctx, testScorer{}, cell, p.Settings, challenges)
		if err != nil {
			t.Fatal(err)
		}
		out.recordAttempt(cell, "json", time.Now())
		if err := e.store.finish(ctx, out); err != nil {
			t.Fatal(err)
		}
		if i == 0 && !out.issue.retryable {
			t.Fatal("invalid sample was not retryable")
		}
	}
	after, err := e.store.results(ctx, run.ID, true)
	if err != nil || after[0].Status != "completed" || len(after[0].Attempts) != 2 || calls[challenges[0].Prompt] != 1 || calls[challenges[1].Prompt] != 2 || calls[challenges[2].Prompt] != 1 {
		t.Fatal("unexpected sample requests or outcome", after[0].Status, err)
	}
}

func TestSharedRetryPermission(t *testing.T) {
	ctx := context.Background()
	p := samplePlan()
	p.Settings.Fingerprint = nil
	e, r := retryFixture(t, p, time.Now().Add(time.Hour))
	name := "other"
	zero := 0
	q := p
	q.RetryCount = &zero
	if err := e.store.saveSchedules(ctx, q, map[int64]*string{2: &name}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.db.ExecContext(ctx, `INSERT INTO check_rounds(group_id,at,manual,deadline) SELECT 2,at,0,deadline FROM check_rounds WHERE id=1;
		INSERT INTO check_members SELECT 2,account_id,name,model,skipped FROM check_members WHERE round_id=1;
		INSERT INTO check_items SELECT 2,account_id,position,run_id,name,format FROM check_items WHERE round_id=1`); err != nil {
		t.Fatal(err)
	}
	if first := runNext(t, e, r); first.Status != "waiting_retry" {
		t.Fatal(first.Status)
	}
	a := r.Accounts[0]
	a.GroupIDs = []int64{2}
	if e.store.permitCheck(ctx, r.ID, a, time.Now, 1) {
		t.Fatal("group opted out")
	}
	q.Enabled = false
	if err := e.store.saveSchedules(ctx, q, map[int64]*string{2: &name}); err != nil {
		t.Fatal(err)
	}
	makeRetryDue(t, e)
	if next := runNext(t, e, r); next.Status != "failed" || len(next.Attempts) != 2 {
		t.Fatal("shared retry lost", next.Status)
	}
}
