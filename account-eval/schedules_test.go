package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const sampleQuestionID = "0123456789abcdef0123456789abcdef"

func samplePlan() Schedule {
	p := Schedule{Enabled: true, Start: "08:00", End: "22:00", Interval: 120, Weekdays: []int{1, 2, 3, 4, 5}, Settings: testRun("test").Settings,
		QuestionIDs: []string{sampleQuestionID}}
	p.Settings.Fingerprint = &FingerprintOptions{Count: 3, Rounds: 1, Parallel: 3}
	return p
}

func TestScheduleTimeWindow(t *testing.T) {
	p := samplePlan()
	if err := p.validate(); err != nil {
		t.Fatal(err)
	}
	// Friday. The next slot after 20:00 is Monday morning.
	day := time.Date(2026, 1, 2, 0, 0, 0, 0, beijing)
	for _, tc := range []struct{ from, want int }{{0, 8}, {8, 8}, {9, 10}, {20, 20}, {21, 80}, {22, 80}, {23, 80}} {
		at, end := p.next(day.Add(time.Duration(tc.from) * time.Hour).UTC())
		if !at.Equal(day.Add(time.Duration(tc.want)*time.Hour)) || end.Hour() != 22 {
			t.Fatal(tc, at, end)
		}
	}
	p.Enabled = false
	if at, _ := p.next(day); !at.IsZero() {
		t.Fatal(at)
	}
	for _, change := range []func(*Schedule){
		func(p *Schedule) { p.End = p.Start }, func(p *Schedule) { p.Interval = 0 }, func(p *Schedule) { p.Weekdays = []int{0} },
		func(p *Schedule) { p.Weekdays = nil }, func(p *Schedule) { p.QuestionIDs = []string{"bad"} }, func(p *Schedule) { p.Settings.Fingerprint = nil; p.QuestionIDs = nil },
	} {
		p := samplePlan()
		change(&p)
		if p.validate() == nil {
			t.Fatal("invalid plan accepted")
		}
	}
}

func scheduleFixture(t *testing.T) (*Server, func(string, string, string, any) *httptest.ResponseRecorder) {
	t.Helper()
	auth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		role := "user"
		if r.Header.Get("Authorization") == "Bearer admin-fixture" {
			role = "admin"
		}
		fmt.Fprintf(w, `{"code":0,"data":{"role":%q,"status":"active","id":1}}`, role)
	}))
	t.Cleanup(auth.Close)
	store := testStore(t)
	suite := Suite{ID: newID(), Name: "示例题组", Questions: []Question{{ID: sampleQuestionID, Name: "动画", Format: "html", Prompt: "private-prompt"}}}
	data, err := json.Marshal(suite)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(context.Background(), "INSERT INTO suites(id,data) VALUES(?,?)", suite.ID, string(data)); err != nil {
		t.Fatal(err)
	}
	e := &Engine{store: store, wake: make(chan struct{}, 1)}
	s := &Server{store: store, engine: e, source: browserSource{}, gateway: &Gateway{base: auth.URL, client: auth.Client()}}
	h := s.handler()
	return s, func(method, path, role string, body any) *httptest.ResponseRecorder {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(method, path, strings.NewReader(string(raw)))
		r.Header.Set("Content-Type", "application/json")
		if role != "" {
			r.Header.Set("Authorization", "Bearer "+role+"-fixture")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
}

const plansPath = "/account-eval/api/schedules"

func TestScheduleTargets(t *testing.T) {
	s, request := scheduleFixture(t)
	p := samplePlan()
	save := func(ids ...int) int {
		return request("PUT", plansPath, "admin", map[string]any{"group_ids": ids, "schedule": p}).Code
	}
	if code := save(1, 2); code != 400 {
		t.Fatalf("group with missing model accepted: %d", code)
	}
	if code := save(1, 1); code != 200 {
		t.Fatalf("unselected account blocked save: %d", code)
	}
	// An existing plan can still be stopped after the group disappears.
	ctx := context.Background()
	if _, err := s.store.db.ExecContext(ctx, "UPDATE schedules SET group_id=99,data=json_set(data,'$.group_id',99)"); err != nil {
		t.Fatal(err)
	}
	if code := save(99); code != 400 {
		t.Fatalf("enabled missing group: %d", code)
	}
	p.Enabled = false
	if code := save(99, 100); code != 400 {
		t.Fatalf("created plan for nonexistent group: %d", code)
	}
	check := func(want bool) {
		t.Helper()
		groups, err := s.store.checkGroups(ctx, checkFilter{groupID: 99})
		if err != nil || len(groups) != 1 || groups[0].Enabled != want || groups[0].Name != "逻辑测试组" {
			t.Fatalf("saved group: %+v %v", groups, err)
		}
	}
	check(true)
	if code := save(99); code != 200 {
		t.Fatalf("could not disable missing group: %d", code)
	}
	check(false)
}

type repeatedMembership struct{ browserSource }

func (src repeatedMembership) catalog(ctx context.Context) ([]Account, []Group, error) {
	accounts, groups, err := src.browserSource.catalog(ctx)
	accounts[0].GroupIDs = []int64{1, 1, 2}
	return accounts, groups, err
}

func TestScheduleAdminAndDispatch(t *testing.T) {
	s, request := scheduleFixture(t)
	s.source = repeatedMembership{}
	ctx := context.Background()
	plan := samplePlan()
	plan.Settings.Models["anthropic"] = "claude"
	save := func(ids ...int) *httptest.ResponseRecorder {
		return request("PUT", plansPath, "admin", map[string]any{"group_ids": ids, "schedule": plan})
	}
	for _, role := range []string{"", "user"} {
		want := 403
		if role == "" {
			want = 401
		}
		for _, method := range []string{"GET", "PUT", "POST"} {
			path := plansPath
			if method == "POST" {
				path += "/1/run"
			}
			if w := request(method, path, role, nil); w.Code != want {
				t.Fatal(w.Code, w.Body)
			}
		}
	}
	if w := save(1, 999); w.Code != 400 {
		t.Fatal(w.Code, w.Body)
	}
	if plans, err := s.store.schedules(ctx); err != nil || len(plans) != 0 {
		t.Fatal("partial update", err)
	}
	if w := save(1, 2); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	plan.End = "09:00"
	plan.Settings.Concurrency = 1
	if w := save(1); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	at := time.Date(2026, 1, 2, 8, 0, 27, 0, beijing)
	dispatch := func(now time.Time, want bool) {
		t.Helper()
		if ok, err := s.dispatchChecks(ctx, now, 0, runOperation{}); err != nil || ok != want {
			t.Fatalf("dispatch %v: %v %v", now, ok, err)
		}
	}
	clock := func(after time.Duration) func() time.Time { return func() time.Time { return at.Add(after) } }
	dispatch(at.Add(-time.Minute), false)
	dispatch(at, true)
	dispatch(at, false)
	dispatch(at.Add(2*time.Hour), false)
	runs, err := s.store.runs(ctx)
	if err != nil || len(runs) != 4 {
		t.Fatalf("expected one batch per platform and test, got %d: %v", len(runs), err)
	}
	for _, run := range runs {
		if !run.Scheduled || len(run.Accounts) != 1 || run.Total != 1 {
			t.Fatal("unexpected batch", run.Name)
		}
		id := run.Accounts[0].ID
		if id == 1 && run.Settings.Concurrency != 1 {
			t.Fatal("shared batch did not honor the lower concurrency")
		}
		if id != 1 && id != 3 {
			t.Fatal("ineligible", id)
		}
		if !s.store.permitCheck(ctx, run.ID, run.Accounts[0], clock(2*time.Hour), 0) || s.store.permitCheck(ctx, run.ID, run.Accounts[0], clock(14*time.Hour), 0) {
			t.Fatal("shared deadline")
		}
	}
	if w := request("POST", plansPath+"/1/run", "admin", struct{}{}); w.Code != 409 {
		t.Fatal(w.Code, w.Body)
	}
	plan.End = "08:30"
	if w := save(2); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	for _, run := range runs {
		if s.store.permitCheck(ctx, run.ID, run.Accounts[0], clock(2*time.Hour), 0) {
			t.Fatal("edited schedule still permits old requests")
		}
	}
	plan.Enabled = false
	if w := save(2); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	for _, run := range runs {
		if s.store.permitCheck(ctx, run.ID, run.Accounts[0], clock(2*time.Hour), 0) {
			t.Fatal("disabled group still active")
		}
	}
	manual := testRun("manual")
	addRun(t, s.store, manual)
	id, _, err := s.engine.claimBatch(ctx)
	if err != nil || id != "manual" {
		t.Fatal("manual priority", id, err)
	}
	s.engine.active[id]()
	if _, err = s.store.db.ExecContext(ctx, "UPDATE runs SET status='completed'"); err != nil {
		t.Fatal(err)
	}
	dispatch(at, false)
	if w := request("POST", plansPath+"/2/run", "admin", struct{}{}); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
}

func TestCheckFingerprintTarget(t *testing.T) {
	const data = `{"leader":"first","verdict":"low","reference_model":"alias",
		"analysis":{"probability":0.62,"results":[{"model":"first","probability":0.62},
		{"model":"requested"},{"model":"third"},{"model":"fourth"},{"model":"fifth"},
		{"model":"alias","probability":0}]}}`
	var r checkResult
	r.Status = "completed"
	if err := r.readFingerprint([]byte(data), "requested"); err != nil {
		t.Fatal(err)
	}
	if r.Verdict != "low" || len(r.Ranking) != 5 || r.Ranking[4].Name != "fifth" ||
		r.TargetModel != "alias" || r.TargetProbability == nil || *r.TargetProbability != 0 {
		t.Fatalf("target outside top five: %+v", r)
	}
	for _, input := range []string{
		`{"verdict":"unknown","analysis":{"probability":0.9,"results":[{"model":"other","probability":0.9}]}}`,
		`{"verdict":"low","analysis":{"probability":0.6,"results":[{"model":"requested","score":1}]}}`,
		`{"analysis":{"results":[{"model":"requested","score":1}]}}`,
		`{"verdict":"abnormal","analysis":{"probability":0.9,"results":[{"model":"requested","probability":0.9}]}}`,
	} {
		var result checkResult
		result.Status = "completed"
		if err := result.readFingerprint([]byte(input), "requested"); err != nil || result.TargetProbability != nil {
			t.Fatalf("unexpected target probability for %s: %+v %v", input, result, err)
		}
	}
}

func TestCheckListConfidence(t *testing.T) {
	s, request := scheduleFixture(t)
	_, err := s.store.db.ExecContext(context.Background(), `
		INSERT INTO schedules VALUES(1,'A','{}'),(2,'B','{}');
		WITH RECURSIVE ids(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM ids WHERE n<22)
		INSERT INTO check_rounds SELECT n,CASE WHEN n=22 THEN 2 ELSE 1 END,1767312000+n-CASE WHEN n=1 THEN 86400 ELSE 0 END,0,0 FROM ids;
		INSERT INTO check_members SELECT id,1,'A','M',CASE WHEN id=20 THEN 'skipped' ELSE '' END FROM check_rounds;
		INSERT INTO check_members VALUES(21,2,'B','M',''),(21,3,'C','M','');
		INSERT INTO runs(id,status,data) SELECT 'run'||id,'completed','{}' FROM check_rounds;
		INSERT INTO check_items(round_id,account_id,position,run_id)
			SELECT round_id,account_id,0,'run'||round_id FROM check_members WHERE account_id<>3;
		INSERT INTO results(run_id,account_id,question,status,data)
			SELECT run_id,account_id,0,CASE WHEN round_id=21 THEN 'running' ELSE 'completed' END,
				'{"fingerprint":{"verdict":"match","leader":"M","analysis":{"probability":0.9,"results":[{"model":"M","probability":0.9}]}}}'
			FROM check_items;
		UPDATE results SET data='{"fingerprint":{"verdict":"mismatch","leader":"other","analysis":{"probability":0.99,
			"results":[{"model":"other","probability":0.99},{"model":"M","probability":0.01}]}}}' WHERE run_id='run22';
		UPDATE results SET data='{"fingerprint":{"verdict":"abnormal","analysis":{"probability":1,"results":[{"model":"M","probability":1}]}}}' WHERE run_id='run19';
		UPDATE results SET data='{}' WHERE run_id='run18';
		UPDATE results SET data='{"fingerprint":{"verdict":"match","leader":"M","analysis":{"probability":0.75,"results":[{"model":"M","probability":0.75}]}}}' WHERE run_id='run2';
		INSERT INTO results(run_id,account_id,question,status,data) VALUES
			('run2',1,1,'completed','{"fingerprint":{"verdict":"match","leader":"M","analysis":{"probability":0.75001,"results":[{"model":"M","probability":0.75001}]}}}'),
			('run2',1,2,'completed','{"fingerprint":{"verdict":"match","leader":"M","analysis":{"probability":1.1,"results":[{"model":"M","probability":1.1}]}}}'),
			('run2',1,3,'failed','{"fingerprint":{"verdict":"match","leader":"M","analysis":{"probability":0.99,"results":[{"model":"M","probability":0.99}]}}}'),
			('run2',1,4,'completed','{"model":"mapped","fingerprint":{"verdict":"mismatch","leader":"other","reference_model":"alias",
				"analysis":{"probability":1,"results":[{"model":"other","probability":1},{"model":"B"},{"model":"C"},{"model":"D"},{"model":"E"},{"model":"alias","probability":0}]}}}'),
			('run2',1,5,'completed','{"model":"mapped","fingerprint":{"verdict":"low","leader":"other",
				"analysis":{"probability":0.6,"results":[{"model":"other","probability":0.6},{"model":"mapped","probability":0.4}]}}}'),
			('run2',1,6,'completed','{"fingerprint":{"verdict":"unknown","leader":"other","analysis":{"probability":0.99,"results":[{"model":"other","probability":0.99}]}}}'),
			('run2',1,7,'completed','{"fingerprint":{"verdict":"mismatch","leader":"other","analysis":{"probability":0.99,"results":[{"model":"M"}]}}}');`)
	if err != nil {
		t.Fatal(err)
	}
	read := func(query string) []checkGroup {
		t.Helper()
		w := request("GET", "/internal/checks"+query, "", nil)
		var data struct{ Groups []checkGroup }
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &data) != nil {
			t.Fatal(w.Code, w.Body)
		}
		return data.Groups
	}
	// The most recent 20 visits include skipped/pending visits. Within that
	// window 3..17 and .75001 pass. The target scores .75, 0 and .4 do not.
	want := checkConfidence{Rounds: 20, Passed: 16, Total: 19}
	latest := read("")
	if len(latest) != 2 || len(latest[0].Rounds) != 1 || len(latest[1].Rounds) != 1 {
		t.Fatal("expected one latest round per group", latest)
	}
	if got := latest[0].ConfidenceByModel["M"]; len(got) != 2 || got[1] != want || got[2] != (checkConfidence{Rounds: 1}) {
		t.Fatal("wrong confidence by account", got)
	}
	if other := latest[1].ConfidenceByModel["M"][1]; other != (checkConfidence{Rounds: 1, Total: 1}) {
		t.Fatal("same account in other group", other)
	}
	dated := read("?group_id=1&date=2026-01-02")[0]
	if len(dated.Rounds) != 20 || len(dated.ConfidenceByModel["M"]) != 2 || dated.ConfidenceByModel["M"][1] != want {
		t.Fatal("expected one recent summary per account across dated rounds", dated.ConfidenceByModel["M"])
	}
	older := read("?date=2026-01-01")
	if len(older[0].Rounds) != 1 || len(older[0].ConfidenceByModel["M"]) != 1 || older[0].ConfidenceByModel["M"][1] != want ||
		len(older[1].Rounds) != 0 || len(older[1].ConfidenceByModel["M"]) != 0 {
		t.Fatal("old dates must use the latest window for visible accounts only", older)
	}
	history := read("?group_id=1&account_id=1")[0]
	if len(history.Rounds) != 20 || len(history.ConfidenceByModel["M"]) != 1 || history.ConfidenceByModel["M"][1] != want {
		t.Fatal("history must use the same window and exclude other accounts", history.ConfidenceByModel["M"])
	}
	if _, err := s.store.db.ExecContext(context.Background(), "UPDATE results SET status='completed' WHERE run_id='run21' AND account_id=1"); err != nil {
		t.Fatal(err)
	}
	want.Passed++
	want.Total++
	if got := read("?group_id=1&account_id=1")[0].ConfidenceByModel["M"][1]; got != want {
		t.Fatal("history must reflect newly completed results", got)
	}

	// Switch the last visit to N. Its high-scoring prediction is M. The
	// previous M result stays in history but must not count towards N.
	if _, err := s.store.db.ExecContext(context.Background(), `
		UPDATE check_members SET model='N' WHERE round_id=21 AND account_id=1;
		UPDATE results SET data='{"fingerprint":{"verdict":"mismatch","leader":"M","analysis":{"probability":0.9,
			"results":[{"model":"M","probability":0.9},{"model":"N","probability":0.1}]}}}' WHERE run_id='run21' AND account_id=1;`); err != nil {
		t.Fatal(err)
	}
	newModel := checkConfidence{Rounds: 1, Total: 1}
	latest = read("")
	if got := latest[0].ConfidenceByModel; got["N"][1] != newModel || got["M"][1].Rounds != 0 {
		t.Fatal("latest card mixed models", got)
	}
	want = checkConfidence{Rounds: 19, Passed: 16, Total: 19}
	for _, query := range []string{"?group_id=1&date=2026-01-02", "?group_id=1&account_id=1"} {
		g := read(query)[0]
		if len(g.Rounds) != 20 || g.ConfidenceByModel["M"][1] != want || g.ConfidenceByModel["N"][1] != newModel {
			t.Fatal("expected separate models in the same 20 visits", query, g.ConfidenceByModel)
		}
	}
}

func TestCheckHistoryAndPreviewBoundary(t *testing.T) {
	s, request := scheduleFixture(t)
	ctx := context.Background()
	plan := samplePlan()
	if w := request("PUT", plansPath, "admin", map[string]any{"group_ids": []int{1}, "schedule": plan}); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	at := time.Date(2026, 1, 2, 8, 0, 0, 0, beijing)
	if ok, err := s.dispatchChecks(ctx, at, 0, runOperation{}); err != nil || !ok {
		t.Fatal(ok, err)
	}
	manual := testRun("private")
	addRun(t, s.store, manual)
	db := s.store.db
	if _, err := db.ExecContext(ctx, `UPDATE results SET status='completed',data='{"html":"<svg>private-manual</svg>","answer":"private-answer"}';
        UPDATE results SET data='{"html":"<svg>public-pelican</svg>","answer":"private-answer","error":"private-error"}' WHERE run_id IN (SELECT run_id FROM check_items WHERE position>0);
        UPDATE results SET data='{"model":"mapped","fingerprint":{"leader":"candidate","verdict":"low","samples":[{"text":"private-sample"}],"analysis":{"probability":0.6361,"used_outputs":1,"results":[{"model":"candidate","probability":0.6361},{"model":"mapped","probability":0.2813}]}}}' WHERE run_id IN (SELECT run_id FROM check_items WHERE position=0);
        UPDATE runs SET status='completed'`); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.dispatchChecks(ctx, at.Add(2*time.Hour), 0, runOperation{}); err != nil || !ok {
		t.Fatal(ok, err)
	}
	latest, err := s.store.checkGroups(ctx, checkFilter{})
	if err != nil || len(latest) != 1 || len(latest[0].Rounds) != 1 || latest[0].Rounds[0].At.Hour() != 10 {
		t.Fatal(latest, err)
	}
	queued := latest[0].Rounds[0].Accounts
	if len(queued) != 3 || len(queued[0].Fingerprints) != 1 || queued[0].Fingerprints[0].Status != "queued" ||
		len(queued[0].Questions) != 1 || queued[0].Questions[0].Status != "queued" || queued[0].Questions[0].Preview != 0 ||
		len(queued[1].Questions) != 0 || len(queued[1].Fingerprints) != 0 {
		t.Fatalf("queued and skipped projections: %+v", queued)
	}
	if prev := queued[0].Previous; prev == nil || !prev.At.Equal(at) || len(prev.Questions) != 1 || prev.Questions[0].Preview == 0 || len(prev.Fingerprints) != 1 || prev.Fingerprints[0].Verdict != "low" || prev.Fingerprints[0].TargetModel != "mapped" || queued[1].Previous != nil {
		t.Fatalf("missing or misplaced previous check: %+v", prev)
	}
	w := request("GET", "/internal/checks?date=2026-01-02&group_id=1", "", nil)
	history := request("GET", "/internal/checks?group_id=1&account_id=1", "", nil)
	if history.Code != 200 || strings.Count(history.Body.String(), `"account_id":1`) != 2 || strings.Contains(history.Body.String(), `"account_id":2`) {
		t.Fatal("account history", history.Body)
	}
	if w.Code != 200 || strings.Contains(w.Body.String(), "private-") || strings.Contains(w.Body.String(), "<svg") {
		t.Fatal(w.Code, w.Body)
	}
	var result struct {
		Groups []checkGroup `json:"groups"`
	}
	if err = json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	rounds := result.Groups[0].Rounds
	if len(rounds) != 2 || len(rounds[1].Accounts) != 3 || rounds[1].Accounts[1].Skipped == "" {
		t.Fatal(rounds)
	}
	a := rounds[1].Accounts[0]
	if len(a.Questions) != 1 || a.Questions[0].Preview == 0 || len(a.Fingerprints) != 1 || len(a.Fingerprints[0].Ranking) != 2 {
		t.Fatal(a)
	}
	fp := a.Fingerprints[0]
	if fp.Probability == nil || *fp.Probability != .6361 || fp.TargetModel != "mapped" || fp.TargetProbability == nil || *fp.TargetProbability != .2813 {
		t.Fatalf("first and target probabilities: %+v", fp)
	}
	preview := func(id int64) *httptest.ResponseRecorder {
		return request("GET", fmt.Sprintf("/internal/checks/preview/%d", id), "", nil)
	}
	w = preview(a.Questions[0].Preview)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "public-pelican") || !strings.Contains(w.Header().Get("Content-Security-Policy"), "sandbox allow-scripts") {
		t.Fatal(w.Code, w.Body)
	}
	cells, err := s.store.results(ctx, manual.ID, false)
	if err != nil || preview(cells[0].ID).Code != 404 {
		t.Fatal("private result leaked", err)
	}
	var run string
	if err = db.QueryRowContext(ctx, "SELECT run_id FROM results WHERE id=?", a.Questions[0].Preview).Scan(&run); err != nil {
		t.Fatal(err)
	}
	if err := s.store.deleteRuns(ctx, []string{run}); err != nil || preview(a.Questions[0].Preview).Code != 404 {
		t.Fatal("deleted preview", err)
	}
}

func TestQueuedCheckRevalidatesAccount(t *testing.T) {
	s, request := scheduleFixture(t)
	ctx := context.Background()
	p := samplePlan()
	p.Settings.Fingerprint = nil
	if w := request("PUT", plansPath, "admin", map[string]any{"group_ids": []int{1}, "schedule": p}); w.Code != 200 {
		t.Fatal(w.Body)
	}
	if w := request("POST", plansPath+"/1/run", "admin", struct{}{}); w.Code != 200 {
		t.Fatal(w.Body)
	}
	runs, err := s.store.runs(ctx)
	if err != nil || len(runs) != 1 {
		t.Fatal(err, len(runs))
	}
	a := runs[0].Accounts[0]
	s.engine.load = func(context.Context, int64) (CredentialAccount, error) { return CredentialAccount{Account: a}, nil }
	calls := 0
	s.engine.evaluate = func(context.Context, CredentialAccount, Settings, Question) Result {
		calls++
		return Result{Status: "completed"}
	}
	worker := accountWorker{Engine: s.engine, scheduledRun: runs[0].ID}
	ask := func() string { return worker.ask(ctx, a.ID, p.Settings, runs[0].Suite.Questions[0]).Status }
	a.Schedulable = false
	if ask() != "interrupted" {
		t.Error("request reached stopped account")
	}
	a.Schedulable = true
	until := time.Now().Add(time.Hour)
	a.RateLimitResetAt = &until
	if ask() != "interrupted" {
		t.Error("request reached rate-limited account")
	}
	a.RateLimitResetAt = nil
	a.GroupIDs = []int64{2}
	if ask() != "interrupted" {
		t.Error("request reached removed member")
	}
	a.GroupIDs = []int64{1}
	if ask() != "completed" || calls != 1 {
		t.Errorf("upstream calls = %d, want 1", calls)
	}
}

func TestDeletedChecksDoNotLeaveGhostResults(t *testing.T) {
	s, request := scheduleFixture(t)
	ctx := context.Background()
	p := samplePlan()
	if w := request("PUT", plansPath, "admin", map[string]any{"group_ids": []int{1}, "schedule": p}); w.Code != 200 {
		t.Fatal(w.Body)
	}
	at := time.Date(2026, 1, 2, 8, 0, 0, 0, beijing)
	if ok, err := s.dispatchChecks(ctx, at, 0, runOperation{}); !ok || err != nil {
		t.Fatal(ok, err)
	}
	runs, err := s.store.runs(ctx)
	if err != nil || len(runs) != 2 {
		t.Fatal(err, len(runs))
	}
	if _, err := s.store.db.ExecContext(ctx, "UPDATE runs SET status='completed'"); err != nil {
		t.Fatal(err)
	}
	for i, r := range runs {
		if err := s.store.deleteRuns(ctx, []string{r.ID}); err != nil {
			t.Fatal(err)
		}
		groups, err := s.store.checkGroups(ctx, checkFilter{groupID: 1})
		if err != nil || len(groups) != 1 || len(groups[0].Rounds) != 1-i {
			t.Fatalf("rounds after deletion %d: %+v %v", i, groups, err)
		}
	}
	if ok, err := s.dispatchChecks(ctx, at, 0, runOperation{}); ok || err != nil {
		t.Fatal("deleted slot replayed", ok, err)
	}
}

func TestManualScheduleReplayAfterCompletion(t *testing.T) {
	s, request := scheduleFixture(t)
	ctx := context.Background()
	p := samplePlan()
	if w := request("PUT", plansPath, "admin", map[string]any{"group_ids": []int{1}, "schedule": p}); w.Code != 200 {
		t.Fatal(w.Body)
	}
	post := func() string {
		r := httptest.NewRequest("POST", plansPath+"/1/run", strings.NewReader("{}"))
		r.Header.Set("Authorization", "Bearer admin-fixture")
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Idempotency-Key", "manual-check")
		w := httptest.NewRecorder()
		s.handler().ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatal(w.Code, w.Body)
		}
		var receipt Run
		if err := json.Unmarshal(w.Body.Bytes(), &receipt); err != nil || receipt.ID == "" {
			t.Fatal("missing manual receipt", err)
		}
		return receipt.ID
	}
	first := post()
	if post() != first {
		t.Fatal("in-flight check duplicated")
	}
	if _, err := s.store.db.ExecContext(ctx, "UPDATE runs SET status='completed'; UPDATE check_rounds SET at=at-60"); err != nil {
		t.Fatal(err)
	}
	if post() != first {
		t.Fatal("receipt changed")
	}
	runs, err := s.store.runs(ctx)
	if err != nil || len(runs) != 2 {
		t.Fatal("manual request replayed", err, len(runs))
	}
}
