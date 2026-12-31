package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestBenchmarkCatalogAndKeys(t *testing.T) {
	if len(benchmarks[0].Questions) != 30 || len(benchmarks[1].Questions) != 12 {
		t.Fatal("benchmark catalog size")
	}
	for _, q := range benchmarks[0].Questions {
		if !validKey(q.Benchmark, q.Expected) || !*q.grade("steps\n\\boxed{" + q.Expected + "}") || *q.grade(q.Expected + "?") {
			t.Fatal(q.ID, q.Expected)
		}
	}
	if !*benchmarks[0].Questions[0].grade("steps\n070") {
		t.Fatal("AIME leading zero")
	}
	plain := Question{Expected: "A"}
	if *plain.grade("B\nA") || !*plain.grade(" A ") || (Question{}).grade("A") != nil {
		t.Fatal("custom answers must match the entire response")
	}
	var catalog questionCatalog
	store := testStore(t)
	a, err := catalog.resolve(context.Background(), store.db, []string{"logic-01"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := catalog.resolve(context.Background(), store.db, []string{"logic-01"})
	if err != nil || a[0] != b[0] || a[0].Expected == "" || !*a[0].grade("推理\n" + a[0].Expected) || benchmarks[1].Questions[0].Expected != "" {
		t.Fatal("generated question must be shared within this dispatch only", err)
	}
	for _, ids := range [][]string{{"aime25-01", "aime25-01"}, {"logic-13"}, {"aime25-31"}, make([]string, 101)} {
		if validateSelection(ids) == nil {
			t.Fatal("bad selection accepted", len(ids))
		}
	}
}

func TestBenchmarkPreview(t *testing.T) {
	_, request := scheduleFixture(t)
	const path = "/account-eval/api/benchmark-preview"
	for _, tc := range []struct{ kind, body, answer string }{
		{"gpqa", "Question,Correct Answer,Incorrect Answer 1,Incorrect Answer 2,Incorrect Answer 3,Explanation\nQ,right,two,three,four,hidden", ""},
		{"medqa", `{"question":"Q","options":{"B":"right","D":"4","A":"1","C":"3"},"answer_idx":"B"}`, "B"},
		{"scalr", "question\tchoice_0\tchoice_1\tchoice_2\tchoice_3\tchoice_4\tanswer\nQ\t1\t2\t3\tright\t5\t3", "3"},
	} {
		body := map[string]any{"kind": tc.kind, "content": "\ufeff" + tc.body, "count": 2, "start": 1}
		if w := request("POST", path, "user", body); w.Code != 403 {
			t.Fatal(w.Code)
		}
		w := request("POST", path, "admin", body)
		var suite Suite
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &suite) != nil || len(suite.Questions) != 1 || suite.ID != "" {
			t.Fatal(w.Code, w.Body)
		}
		q := suite.Questions[0]
		if tc.answer != "" && q.Expected != tc.answer || !strings.Contains(q.Prompt, q.Expected+". right") || strings.Contains(q.Prompt, "hidden") || !*q.grade("analysis\n" + strings.ToLower(q.Expected)) {
			t.Fatal(q)
		}
	}
	if w := request("GET", "/account-eval/api/suites", "admin", nil); strings.Contains(w.Body.String(), "right") {
		t.Fatal("preview saved without approval")
	}
	for _, tc := range []struct{ kind, raw string }{
		{"medqa", `{"options":{"A":"only"}}`}, {"scalr", "a\tb\n1\t2"}, {"gpqa", "Question\nempty"}, {"llmmap", `["one"]`}, {"llmmap", `["a","b","c","d","e","f","g","h"]`},
	} {
		if _, err := importBenchmark(tc.kind, tc.raw, 1, 10); err == nil {
			t.Fatal(tc.kind)
		}
	}
}

func TestMixedMethodsRun(t *testing.T) {
	s, request := scheduleFixture(t)
	const path = "/account-eval/api/runs"
	settings := samplePlan().Settings
	settings.Reasoning, settings.SwapLow, settings.METReference = "high", "low", 1
	post := func(ids []string, accounts ...int64) (int, []byte) {
		w := request("POST", path, "admin", map[string]any{"account_ids": accounts, "question_ids": ids, "settings": settings})
		return w.Code, w.Body.Bytes()
	}
	for _, ids := range [][]string{{sampleQuestionID}, {"aime25-01", "aime25-01"}, {newID()}} {
		if code, _ := post(ids, 1, 2); code != 400 {
			t.Fatal("bad selection", code)
		}
	}
	for _, ids := range [][]int64{{1}, {2, 4}, {1, 3}} {
		if code, _ := post([]string{"logic-01"}, ids...); code != 400 {
			t.Fatal("bad reference", ids, code)
		}
	}
	settings.SwapLow = "high"
	if code, _ := post([]string{"logic-01"}, 1, 2); code != 400 {
		t.Fatal("invalid low effort")
	}
	settings.SwapLow = "low"
	code, raw := post([]string{"aime25-01", sampleQuestionID, "logic-01"}, 1, 1, 2)
	var run Run
	if code != 201 || json.Unmarshal(raw, &run) != nil || run.Total != 20 || len(run.Accounts) != 2 {
		t.Fatal(code, string(raw))
	}
	for _, path := range []string{path + "?summary=1", path + "?active=1&summary=1"} {
		w := request("GET", path, "admin", nil)
		var list []struct {
			ID        string
			Total     int
			Accounts  int `json:"account_count"`
			Questions int `json:"question_count"`
			Settings  Settings
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &list) != nil || len(list) != 1 ||
			list[0].ID != run.ID || list[0].Total != 20 || list[0].Accounts != 2 || list[0].Questions != 3 ||
			list[0].Settings.METReference != 1 || list[0].Settings.SwapLow != "low" ||
			strings.Contains(w.Body.String(), `"prompt"`) || strings.Contains(w.Body.String(), `"expected"`) {
			t.Fatal("invalid compact run list", w.Code, list)
		}
	}
	s.engine.fingerprints.sources = []string{t.TempDir()}
	s.engine.load = func(_ context.Context, id int64) (CredentialAccount, error) {
		return CredentialAccount{Account: Account{ID: id}}, nil
	}
	s.engine.evaluate = func(_ context.Context, a CredentialAccount, cfg Settings, q Question) Result {
		if cfg.Fingerprint != nil || (cfg.Reasoning == "low") != (q.Trial == "low") {
			t.Error("wrong settings", cfg, q.Trial)
		}
		if q.Format == "html" {
			return Result{Status: "failed"}
		}
		answer := q.Expected
		if q.Trial == "low" || a.ID == 2 {
			answer = "wrong"
		}
		return Result{Status: "completed", Model: "same", Answer: "private-response\n" + answer}
	}
	if err := s.engine.runBatch(context.Background(), run.ID); err != nil {
		t.Fatal(err)
	}
	w := request("GET", path+"/"+run.ID, "admin", nil)
	var detail struct {
		Results     []Result
		Comparisons []comparison
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &detail) != nil || len(detail.Comparisons) != 2 || strings.Contains(w.Body.String(), "private-response") {
		t.Fatal("review projection", w.Code, w.Body)
	}
	a, b := detail.Comparisons[0], detail.Comparisons[1]
	if a.Correct != 2 || a.Graded != 2 || a.Swap.Wins != 2 || b.Graded != 2 || b.Correct != 0 || b.Swap.Ties != 2 || b.MET.Prompts != 2 || b.MET.MMD <= 0 || b.MET.ReferenceCorrect != 2 {
		t.Fatalf("reports %+v %+v", a, b)
	}
	w = request("POST", path+"/"+run.ID+"/retry", "admin", nil)
	var retry Run
	if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &retry) != nil || retry.Total != 4 {
		t.Fatal("retry should include only failed fingerprint and HTML", w.Code, w.Body)
	}
	rows, err := s.store.results(context.Background(), retry.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.Fingerprint != nil || !retry.isFingerprint(row.Question) && retry.Suite.Questions[row.Question].Format != "html" {
			t.Fatal("wrong retry payload", row)
		}
	}
}

func TestComparisonReferenceForUngradedPrompts(t *testing.T) {
	r := testRun("test")
	r.Settings.METReference = 1
	r.Status = "completed_with_errors"
	r.Suite.Questions = r.Settings.trials([]Question{{ID: "prompt", Format: "text"}})
	reports := r.compare(nil)
	if len(reports) != 2 || reports[0].AccountID != 1 || reports[0].MET != nil ||
		reports[1].MET == nil || reports[1].MET.Planned != 1 || reports[1].MET.Prompts != 0 {
		t.Fatal("report must identify the reference even with no answer key", reports)
	}
}

func TestComparisonEvidence(t *testing.T) {
	r := testRun("test")
	r.Status = "completed"
	r.Settings.METReference = 1
	r.Settings.SwapLow = "low"
	var qs []Question
	for i := range 12 {
		qs = append(qs, Question{ID: fmt.Sprint(i), Format: "text", Expected: "yes"})
	}
	r.Suite.Questions = r.Settings.trials(qs)
	var rows []Result
	for _, a := range r.Accounts {
		for i, q := range r.Suite.Questions {
			answer := "yes"
			if q.Trial == "low" {
				answer = "no"
			}
			rows = append(rows, Result{AccountID: a.ID, Question: i, Status: "completed", Model: "m", Answer: answer, Correct: q.grade(answer)})
		}
	}
	c := r.compare(rows)[1]
	if c.MET.P != 1 || c.MET.MMD != 0 || c.MET.Prompts != 12 || c.Swap.Wins != 12 || c.Swap.Peak < 20 {
		t.Fatal(c.MET, c.Swap)
	}
	for i := range rows {
		if rows[i].AccountID == 2 {
			rows[i].Answer = "other"
			rows[i].Correct = qs[0].grade("other")
		}
	}
	c = r.compare(rows)[1]
	if c.MET.P >= 0.05 || c.MET.MMD <= 0 || c.Swap.Ties != 12 {
		t.Fatal(c.MET, c.Swap)
	}
	rows[3].Status = "failed"
	rows[7].Model = "changed"
	c = r.compare(rows)[1]
	if c.MET.Prompts != 10 || c.MET.Planned != 12 || c.Graded != 12 {
		t.Fatal(c.MET, c.Graded)
	}
	r.Status = "cancelled"
	if r.compare(rows) != nil {
		t.Fatal("cancelled batch should have no report")
	}
	r.Status = "completed"
	r.ParentID = "earlier"
	if r.compare(rows) != nil {
		t.Fatal("no recombining manual retries")
	}
}

type comparisonSource struct{ browserSource }

func (src comparisonSource) catalog(ctx context.Context) ([]Account, []Group, error) {
	accounts, groups, err := src.browserSource.catalog(ctx)
	accounts[1].Schedulable = true
	accounts[1].GroupIDs = []int64{1, 2}
	return accounts[:2], groups, err
}

func TestScheduledComparisons(t *testing.T) {
	s, request := scheduleFixture(t)
	ctx := context.Background()
	s.source = comparisonSource{}
	p := samplePlan()
	p.Settings.Fingerprint = nil
	p.Settings.METReference, p.Settings.Reasoning, p.Settings.SwapLow = 1, "high", "low"
	p.QuestionIDs = []string{"logic-01", "aime25-01"}
	save := func() int {
		return request("PUT", plansPath, "admin", map[string]any{"group_ids": []int{1, 2}, "schedule": p}).Code
	}
	if code := save(); code != 200 {
		t.Fatal(code)
	}
	queued, err := s.dispatchChecks(ctx, time.Date(2026, 1, 2, 8, 0, 0, 0, beijing), 0, runOperation{})
	if !queued || err != nil {
		t.Fatal(queued, err)
	}
	runs, err := s.store.listRuns(ctx, false)
	if err != nil || len(runs) != 1 || runs[0].Total != 16 {
		t.Fatal("overlapping group comparison", len(runs), err)
	}
	r := runs[0]
	if len(r.Suite.Questions) != 8 || r.Settings.METReference != 1 {
		t.Fatal(r)
	}
	for _, a := range r.Accounts {
		for i, q := range r.Suite.Questions {
			answer := "private-answer"
			if _, err := s.store.db.ExecContext(ctx, `UPDATE results SET data=json_object('answer',?,'correct',json('false')),status='completed' WHERE run_id=? AND account_id=? AND question=?`, answer, r.ID, a.ID, i); err != nil {
				t.Fatal(err)
			}
			if q.Expected == "" {
				t.Fatal("empty key")
			}
		}
	}
	groups, err := s.store.checkGroups(ctx, checkFilter{})
	if err != nil || len(groups) != 2 {
		t.Fatal("group projection", err)
	}
	raw, _ := json.Marshal(groups)
	for _, secret := range []string{"private-answer", "Give your reasoning", "expected", "met_reference_id", "question_error"} {
		if strings.Contains(string(raw), secret) {
			t.Fatal("unexpected monitor content", secret)
		}
	}
	for _, g := range groups {
		if len(g.Rounds) != 1 || len(g.Rounds[0].Accounts) != 2 || len(g.Rounds[0].Accounts[0].Questions) != 8 {
			t.Fatal("missing results")
		}
		for _, q := range g.Rounds[0].Accounts[0].Questions {
			if q.Correct == nil || *q.Correct || q.Name == "" || q.Format != "text" {
				t.Fatal(q)
			}
		}
	}
	p.Settings.METReference = 42
	if save() != 400 {
		t.Fatal("invalid reference saved")
	}
}

func TestUnavailableScheduledReference(t *testing.T) {
	s, request := scheduleFixture(t)
	p := samplePlan()
	p.QuestionIDs = []string{"aime25-01"}
	p.Settings.METReference = 2 // a current member whose scheduler is off
	w := request("PUT", plansPath, "admin", map[string]any{"group_ids": []int{1}, "schedule": p})
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	ctx := context.Background()
	queued, err := s.dispatchChecks(ctx, time.Date(2026, 1, 2, 8, 0, 0, 0, beijing), 0, runOperation{})
	if queued || err != nil {
		t.Fatal(queued, err)
	}
	groups, err := s.store.checkGroups(ctx, checkFilter{})
	if err != nil || len(groups) != 1 || len(groups[0].Rounds) != 1 || len(groups[0].Rounds[0].Accounts) == 0 {
		t.Fatal("missing skipped round", err)
	}
	for _, a := range groups[0].Rounds[0].Accounts {
		if !strings.Contains(a.Skipped, "MET") || len(a.Questions) != 0 || len(a.Fingerprints) != 0 {
			t.Fatal("incomplete reference", a)
		}
	}
	if w := request("POST", plansPath+"/1/run", "admin", struct{}{}); w.Code != 409 || !strings.Contains(w.Body.String(), errMethods.Error()) {
		t.Fatal(w.Code, w.Body)
	}
}
