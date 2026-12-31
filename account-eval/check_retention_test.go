package main

import (
	"context"
	"fmt"
	"testing"
	"time"
)

func TestPurgeExpiredChecks(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	cutoff := now.Add(-7 * 24 * time.Hour).Unix()
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO schedules VALUES (1,'A','{}'),(2,'B','{}'),(3,'Q','{}'),(4,'R','{}'),(5,'C','{}');
		INSERT INTO check_rounds VALUES
			(1,1,?1-1,0,0),(2,2,?1,0,0),(3,1,?1-1,1,0),(4,1,?1-2,0,0),(5,1,?1-3,0,0),
			(6,3,?1-1,0,0),(7,4,?1-1,0,0),(8,5,?1-1,0,0);
		INSERT INTO check_members SELECT id,1,'A','M',CASE WHEN id=4 THEN 'skipped' ELSE '' END
			FROM check_rounds WHERE id<>5;
		INSERT INTO runs(id,status,data) VALUES
			('shared','completed','{}'),('expired','completed','{}'),('manual','completed','{}'),
			('ordinary','completed','{}'),('sibling','completed','{}'),('retry','queued','{}'),
			('running','running','{}'),('cancelling','cancelling','{}');
		UPDATE runs SET data='{"scheduled":true}' WHERE id<>'ordinary';
		INSERT INTO results(run_id,account_id,question,status)
			SELECT id,1,0,CASE status WHEN 'queued' THEN 'waiting_retry' WHEN 'cancelling' THEN 'running' ELSE status END FROM runs;
		INSERT INTO run_operations SELECT id,'digest',id FROM runs;
		INSERT INTO check_items(round_id,account_id,position,run_id) VALUES
			(1,1,0,'shared'),(1,1,1,'expired'),(2,1,0,'shared'),(3,1,0,'manual'),
			(6,1,0,'retry'),(6,1,1,'sibling'),(7,1,0,'running'),(8,1,0,'cancelling');`, cutoff)
	if err != nil {
		t.Fatal(err)
	}

	// A cancelled transaction can cause database/sql to replace the connection.
	s.db.SetMaxIdleConns(0)
	s.db.SetMaxIdleConns(1)
	purge := func(wantRounds, wantItems, wantRuns string) {
		t.Helper()
		if err := s.purgeExpiredChecks(ctx, now); err != nil {
			t.Fatal(err)
		}
		var rounds, members, items, runs, results, receipts string
		err := s.db.QueryRowContext(ctx, `SELECT
			(SELECT group_concat(id) FROM (SELECT id FROM check_rounds ORDER BY id)),
			(SELECT group_concat(round_id) FROM (SELECT round_id FROM check_members ORDER BY round_id)),
			(SELECT group_concat(run_id) FROM (SELECT run_id FROM check_items ORDER BY run_id)),
			(SELECT group_concat(id) FROM (SELECT id FROM runs ORDER BY id)),
			(SELECT group_concat(run_id) FROM (SELECT run_id FROM results ORDER BY run_id)),
			(SELECT group_concat(run_id) FROM (SELECT run_id FROM run_operations ORDER BY run_id))`).
			Scan(&rounds, &members, &items, &runs, &results, &receipts)
		if err != nil {
			t.Fatal(err)
		}
		if rounds != wantRounds || members != wantRounds || items != wantItems {
			t.Fatalf("rounds=%q members=%q items=%q, want rounds/members=%q items=%q", rounds, members, items, wantRounds, wantItems)
		}
		if runs != wantRuns || results != wantRuns || receipts != wantRuns {
			t.Fatalf("runs=%q results=%q receipts=%q, want %q", runs, results, receipts, wantRuns)
		}
	}
	purge("2,6,7,8", "cancelling,retry,running,shared,sibling", "cancelling,ordinary,retry,running,shared,sibling")
	if _, err := s.db.ExecContext(ctx, `UPDATE runs SET status='completed'; UPDATE results SET status='completed'`); err != nil {
		t.Fatal(err)
	}
	purge("2", "shared", "ordinary,shared")
	purge("2", "shared", "ordinary,shared")
}

func TestCheckExpiryRollbackAndPreview(t *testing.T) {
	ctx := context.Background()
	s, request := scheduleFixture(t)
	if w := request("PUT", plansPath, "admin", map[string]any{"group_ids": []int{1}, "schedule": samplePlan()}); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	at := time.Date(2026, 1, 2, 8, 0, 0, 0, beijing)
	if ok, err := s.dispatchChecks(ctx, at, 0, runOperation{}); err != nil || !ok {
		t.Fatal(ok, err)
	}
	db := s.store.db
	if _, err := db.ExecContext(ctx, `UPDATE runs SET status='completed';
		UPDATE results SET status='completed',data='{"html":"<svg/>"}';
		CREATE TEMP TRIGGER fail_purge BEFORE DELETE ON check_rounds
		BEGIN SELECT RAISE(ABORT,'fail after deleting results'); END`); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.dispatchChecks(ctx, at.Add(2*time.Hour), 0, runOperation{}); err != nil || !ok {
		t.Fatal(ok, err)
	}
	previous := func() *previousCheck {
		t.Helper()
		groups, err := s.store.checkGroups(ctx, checkFilter{groupID: 1})
		if err != nil || len(groups) != 1 || len(groups[0].Rounds) != 1 || len(groups[0].Rounds[0].Accounts) == 0 {
			t.Fatal("missing current round", groups, err)
		}
		return groups[0].Rounds[0].Accounts[0].Previous
	}
	old := previous()
	if old == nil || len(old.Questions) != 1 {
		t.Fatal("missing previous result", old)
	}
	preview := fmt.Sprintf("/internal/checks/preview/%d", old.Questions[0].Preview)
	now := at.Add(7*24*time.Hour + time.Minute)
	if err := s.store.purgeExpiredChecks(ctx, now); err == nil || request("GET", preview, "", nil).Code != 200 {
		t.Fatal("expected rollback with preview intact", err)
	}
	if _, err := db.ExecContext(ctx, "DROP TRIGGER fail_purge"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.purgeExpiredChecks(ctx, now); err != nil || request("GET", preview, "", nil).Code != 404 {
		t.Fatal("expired preview", err)
	}
	if previous() != nil {
		t.Fatal("retained an expired reference")
	}
}
