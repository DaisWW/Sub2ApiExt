package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestScheduleLibraryReferences(t *testing.T) {
	s, request := scheduleFixture(t)
	ctx := context.Background()
	save := func(v Suite) Suite {
		t.Helper()
		w := request("POST", "/account-eval/api/suites", "admin", v)
		var saved Suite
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &saved) != nil {
			t.Fatal(w.Code, w.Body)
		}
		return saved
	}
	suite := save(Suite{Name: "题库", Questions: []Question{
		{Name: "摘要", Prompt: "private-text", Format: "text"},
		{Name: "结构", Prompt: "private-json", Format: "json"},
	}})
	textID, jsonID := suite.Questions[0].ID, suite.Questions[1].ID
	if !validID.MatchString(textID) || !validID.MatchString(jsonID) || textID == jsonID {
		t.Fatal("missing or duplicate question ids")
	}
	copy := suite
	copy.ID = ""
	copy = save(copy)
	if copy.Questions[0].ID == textID {
		t.Fatal("copied questions kept their ids")
	}
	foreign := Suite{ID: copy.ID, Name: copy.Name, Questions: suite.Questions}
	if w := request("POST", "/account-eval/api/suites", "admin", foreign); w.Code != 400 {
		t.Fatal("accepted reference from another suite", w.Code)
	}
	p := samplePlan()
	p.Settings.Fingerprint = nil
	set := func(id int, ids ...string) int {
		t.Helper()
		p.QuestionIDs = ids
		return request("PUT", plansPath, "admin", map[string]any{"group_ids": []int{id}, "schedule": p}).Code
	}
	if set(1, textID, textID) != 400 || set(1, newID()) != 400 || set(1, jsonID, sampleQuestionID, textID) != 200 {
		t.Fatal("invalid question selection handling")
	}
	p.Settings.Models["anthropic"] = "claude"
	if set(2, copy.Questions[0].ID) != 200 {
		t.Fatal("second group")
	}
	at := time.Date(2026, 1, 2, 8, 0, 0, 0, beijing)
	dispatch := func(hour int) {
		t.Helper()
		ok, err := s.dispatchChecks(ctx, at.Add(time.Duration(hour)*time.Hour), 0, runOperation{})
		if !ok || err != nil {
			t.Fatal(ok, err)
		}
	}
	dispatch(0)
	runs, err := s.store.runs(ctx)
	// The shared OpenAI text prompt is requested only once, even through a copy.
	if err != nil || len(runs) != 4 {
		t.Fatal("overlapping selections were not deduplicated", len(runs), err)
	}
	db := s.store.db
	if _, err := db.ExecContext(ctx, `UPDATE runs SET status='completed';
        UPDATE results SET status='completed',data='{"html":"<svg>private-unexpected</svg>","answer":"隐文"}';
        UPDATE results SET data=json_object('answer',json_object('private-value',1)||'') WHERE run_id IN (SELECT run_id FROM check_items WHERE format='json');
        UPDATE results SET data='{"html":"<svg>animation</svg>"}' WHERE run_id IN (SELECT run_id FROM check_items WHERE format='html')`); err != nil {
		t.Fatal(err)
	}
	var textCell int64
	if err := db.QueryRowContext(ctx, `SELECT x.id FROM results x JOIN check_items i ON x.run_id=i.run_id AND x.account_id=i.account_id WHERE i.format='text' LIMIT 1`).Scan(&textCell); err != nil {
		t.Fatal(err)
	}
	if w := request("GET", fmt.Sprintf("/internal/checks/preview/%d", textCell), "", nil); w.Code != 404 {
		t.Fatal("text became public HTML", w.Code)
	}
	suite.Questions[0].Name = "新名称"
	suite.Questions[0].Prompt = "private-revised"
	suite.Questions[0], suite.Questions[1] = suite.Questions[1], suite.Questions[0]
	suite = save(suite)
	if suite.Questions[1].ID != textID {
		t.Fatal("reordered id changed")
	}
	dispatch(2)
	history, err := s.store.checkGroups(ctx, checkFilter{groupID: 1, accountID: 1})
	if err != nil || len(history) != 1 || len(history[0].Rounds) != 2 {
		t.Fatal(history, err)
	}
	w := request("GET", "/internal/checks?group_id=1&account_id=1", "", nil)
	if w.Code != 200 || strings.Contains(w.Body.String(), "private-") || strings.Contains(w.Body.String(), "隐文") || strings.Contains(w.Body.String(), "<svg") {
		t.Fatal("unexpected public content", w.Code)
	}
	latest := history[0].Rounds[0].Accounts[0].Questions
	old := history[0].Rounds[1].Accounts[0].Questions
	if len(latest) != 3 || latest[2].Name != "新名称" || len(old) != 3 || old[2].Name != "摘要" || old[2].Characters != 2 || old[2].Preview != 0 || old[0].JSONValid == nil || !*old[0].JSONValid || old[1].Preview == 0 {
		t.Fatal(latest, old)
	}
	runs, err = s.store.runs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var original, revised bool
	for _, run := range runs {
		q := run.Suite.Questions[0]
		original = original || q.Prompt == "private-text"
		revised = revised || q.Prompt == "private-revised"
	}
	if !original || !revised {
		t.Fatal("snapshot changed or new prompt not used")
	}
	if _, err := db.ExecContext(ctx, "UPDATE runs SET status='completed'"); err != nil {
		t.Fatal(err)
	}
	suite.Questions = suite.Questions[:1]
	save(suite)
	if w := request("POST", plansPath+"/1/run", "admin", struct{}{}); w.Code != 409 || !strings.Contains(w.Body.String(), "已删除") {
		t.Fatal(w.Code, w.Body)
	}
	dispatch(4)
	groups, err := s.store.checkGroups(ctx, checkFilter{})
	if err != nil || len(groups) != 2 || groups[0].QuestionError == "" || groups[0].Next != nil || groups[0].Rounds[0].At.Hour() != 10 || groups[1].Rounds[0].At.Hour() != 12 {
		t.Fatal(groups, err)
	}
	p.Enabled = false
	if set(1, textID) != 200 {
		t.Fatal("missing question prevented disabling")
	}
}

func TestScheduleQuestionMigration(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	run := testRun(newID())
	run.Suite.Questions = run.Suite.Questions[:1]
	run.Scheduled = true
	addRun(t, s, run)
	p := samplePlan()
	p.GroupID = 1
	p.QuestionIDs = nil
	legacy, _ := json.Marshal(struct {
		Schedule
		Question Question `json:"pelican"`
	}{p, Question{Name: "旧快照", Prompt: "private-original", Format: "html"}})
	if _, err := s.db.ExecContext(ctx, `DROP TABLE check_items;
        ALTER TABLE check_members ADD COLUMN fp TEXT REFERENCES runs(id) ON DELETE SET NULL;
        ALTER TABLE check_members ADD COLUMN pelican TEXT REFERENCES runs(id) ON DELETE SET NULL;
        CREATE INDEX check_fp ON check_members(fp,account_id);
        CREATE INDEX check_pelican ON check_members(pelican,account_id);
        INSERT INTO suites(id,data) VALUES('old','{"id":"old","name":"old","questions":[{"name":"old","format":"text","prompt":"private-library"}]}');
        INSERT INTO schedules VALUES(1,'old',?1);
        INSERT INTO check_rounds VALUES(1,1,100,0,200);
        INSERT INTO check_members VALUES(1,1,'test','model','',NULL,?2);
        UPDATE results SET status='completed',data='{"html":"<svg/>"}';
        UPDATE runs SET status='completed';
        PRAGMA user_version=0;`+scheduleSchema, string(legacy), run.ID); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := migrateQuestions(ctx, s.db); err != nil {
			t.Fatal(err)
		}
	}
	suites, err := s.suites(ctx)
	if err != nil || len(suites) != 2 || suites[0].Questions[0].ID == "" || suites[1].Questions[0].Prompt != "private-original" {
		t.Fatal(suites, err)
	}
	plans, err := s.schedules(ctx)
	if err != nil || len(plans) != 1 || len(plans[0].QuestionIDs) != 1 || plans[0].QuestionIDs[0] != suites[1].Questions[0].ID {
		t.Fatal(plans, err)
	}
	history, err := s.checkGroups(ctx, checkFilter{})
	if err != nil || len(history) != 1 || history[0].QuestionError != "" {
		t.Fatal(history, err)
	}
	questions := history[0].Rounds[0].Accounts[0].Questions
	if len(questions) != 1 || questions[0].Name != "one" || questions[0].Preview == 0 {
		t.Fatal(questions)
	}
	if err := s.deleteRuns(ctx, []string{run.ID}); err != nil {
		t.Fatal(err)
	}
}
