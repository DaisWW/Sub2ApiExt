package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"
)

const scheduleSchema = `
CREATE TABLE IF NOT EXISTS schedules(group_id INTEGER PRIMARY KEY,name TEXT NOT NULL,data TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS check_rounds(
  id INTEGER PRIMARY KEY,group_id INTEGER NOT NULL REFERENCES schedules(group_id),at INTEGER NOT NULL,
  manual INTEGER NOT NULL,deadline INTEGER NOT NULL, UNIQUE(group_id,at,manual));
CREATE TABLE IF NOT EXISTS check_members(
  round_id INTEGER NOT NULL REFERENCES check_rounds(id),account_id INTEGER NOT NULL,name TEXT NOT NULL,
  model TEXT NOT NULL,skipped TEXT NOT NULL,PRIMARY KEY(round_id,account_id));
CREATE TABLE IF NOT EXISTS check_items(
  round_id INTEGER NOT NULL,account_id INTEGER NOT NULL,position INTEGER NOT NULL,
  run_id TEXT NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
  name TEXT NOT NULL DEFAULT '',format TEXT NOT NULL DEFAULT '',
  FOREIGN KEY(round_id,account_id) REFERENCES check_members(round_id,account_id) ON DELETE CASCADE,
  PRIMARY KEY(round_id,account_id,position));
CREATE INDEX IF NOT EXISTS check_group_round ON check_rounds(group_id,id);
CREATE INDEX IF NOT EXISTS check_group_time ON check_rounds(group_id,at,id);
CREATE INDEX IF NOT EXISTS check_round_time ON check_rounds(at);
CREATE INDEX IF NOT EXISTS check_item_run ON check_items(run_id,account_id);`

// Release the single SQLite connection between rounds when catching up after downtime.
func (s *Store) purgeExpiredChecks(ctx context.Context, now time.Time) error {
	cutoff := now.Add(-7 * 24 * time.Hour).Unix()
	for {
		err := s.purgeCheckRound(ctx, cutoff)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func (s *Store) purgeCheckRound(ctx context.Context, cutoff int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var round int64
	err = tx.QueryRowContext(ctx, `SELECT c.id FROM check_rounds c
		WHERE c.at<? AND NOT EXISTS (
			SELECT 1 FROM check_items i JOIN runs r ON r.id=i.run_id
			WHERE i.round_id=c.id AND r.status IN ('queued','running','cancelling'))
		ORDER BY c.at,c.id LIMIT 1`, cutoff).Scan(&round)
	if err != nil {
		return err
	}
	// A batch belongs to every round that references it. Only its last
	// round may remove the results and the batch itself.
	const exclusiveRuns = `SELECT r.id FROM runs r
		WHERE r.id IN (SELECT run_id FROM check_items WHERE round_id=?1)
		AND NOT EXISTS (SELECT 1 FROM check_items i WHERE i.run_id=r.id AND i.round_id<>?1)`
	for _, stmt := range []string{
		`DELETE FROM results WHERE run_id IN (` + exclusiveRuns + `)`,
		`DELETE FROM runs WHERE id IN (` + exclusiveRuns + `)`,
		`DELETE FROM check_members WHERE round_id=?`,
		`DELETE FROM check_rounds WHERE id=?`,
	} {
		if _, err := tx.ExecContext(ctx, stmt, round); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Resolve all due plans against the same library snapshot, inside the write
// transaction. Fingerprint-only plans need no library read.
type questionCatalog map[string]Question

func (catalog *questionCatalog) resolve(ctx context.Context, tx *sql.Tx, ids []string) ([]Question, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	if *catalog == nil {
		suites, err := readSuites(tx.QueryContext(ctx, "SELECT data FROM suites"))
		if err != nil {
			return nil, err
		}
		*catalog = make(questionCatalog)
		for _, suite := range suites {
			for _, q := range suite.Questions {
				(*catalog)[q.ID] = q
			}
		}
	}
	out := make([]Question, 0, len(ids))
	for _, id := range ids {
		q, ok := (*catalog)[id]
		if !ok {
			return nil, errMissingQuestion
		}
		out = append(out, q)
	}
	return out, nil
}

func (s *Store) schedules(ctx context.Context) ([]Schedule, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT data FROM schedules ORDER BY group_id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []Schedule{}
	for rows.Next() {
		var raw []byte
		var p Schedule
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		items = append(items, p)
	}
	return items, rows.Err()
}

func (s *Store) saveSchedules(ctx context.Context, p Schedule, targets map[int64]*string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if p.Enabled {
		var catalog questionCatalog
		if _, err := catalog.resolve(ctx, tx, p.QuestionIDs); err != nil {
			return err
		}
	}
	for id, name := range targets {
		// A deleted group can only have its existing schedule disabled.
		if name == nil {
			name = new(string)
			err := tx.QueryRowContext(ctx, "SELECT name FROM schedules WHERE group_id=?", id).Scan(name)
			if errors.Is(err, sql.ErrNoRows) {
				return errScheduleGroup
			}
			if err != nil {
				return err
			}
		}
		p.GroupID = id
		data, err := json.Marshal(p)
		if err != nil {
			return err
		}
		// Only the last round can still be in flight. Retire this group's
		// permission, leaving shared batches available to unchanged plans.
		retired, err := tx.ExecContext(ctx, `UPDATE check_rounds SET deadline=0
            WHERE id=(SELECT MAX(id) FROM check_rounds WHERE group_id=?1) AND manual=0
            AND EXISTS (SELECT 1 FROM schedules WHERE group_id=?1 AND data<>?2)`, id, string(data))
		if err != nil {
			return err
		}
		if n, err := retired.RowsAffected(); err != nil {
			return err
		} else if n > 0 {
			if err := stopRetiredRetries(ctx, tx, id); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO schedules(group_id,name,data) VALUES(?,?,?)
            ON CONFLICT(group_id) DO UPDATE SET name=excluded.name,data=excluded.data`, id, *name, string(data))
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Release a waiting batch immediately when the last authorizing plan changes.
// A running batch finishes under the engine's cancellation/commit guard.
func stopRetiredRetries(ctx context.Context, tx *sql.Tx, group int64) error {
	const affected = `SELECT run_id FROM check_items WHERE round_id=(SELECT MAX(id) FROM check_rounds WHERE group_id=?)`
	res, err := tx.ExecContext(ctx, `UPDATE results AS x SET status='interrupted'
		WHERE status='waiting_retry' AND run_id IN (`+affected+`)
		AND NOT EXISTS (SELECT 1 FROM check_items i JOIN check_rounds c ON c.id=i.round_id
			JOIN schedules p ON p.group_id=c.group_id
			WHERE i.run_id=x.run_id AND i.account_id=x.account_id
			AND c.deadline*1000>json_extract(x.data,'$.retry_at_ms')
			AND COALESCE(json_extract(p.data,'$.retry_count'),1)>=json_array_length(x.data,'$.attempts'))`, group)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE runs SET status='completed_with_errors'
		WHERE status='queued' AND id IN (`+affected+`)
		AND NOT EXISTS(SELECT 1 FROM results x WHERE x.run_id=runs.id AND x.status IN ('queued','waiting_retry'))`, group)
	return err
}

// Recheck the snapshot after the PostgreSQL lookup. Concurrent edits
// take precedence and a busy group never accumulates queued rounds.
func (slot *checkSlot) claim(ctx context.Context, tx *sql.Tx) (int64, error) {
	raw, err := json.Marshal(slot.plan)
	if err != nil {
		return 0, err
	}
	var id int64
	err = tx.QueryRowContext(ctx, `INSERT INTO check_rounds(group_id,at,manual,deadline)
        SELECT group_id,?1,?2,?3 FROM schedules WHERE group_id=?4 AND data=?5
        AND NOT EXISTS (SELECT 1 FROM check_items m JOIN runs r ON r.id=m.run_id
            WHERE m.round_id=(SELECT MAX(id) FROM check_rounds WHERE group_id=?4)
            AND r.status IN ('queued','running','cancelling'))
        ON CONFLICT DO NOTHING RETURNING id`, slot.at.Unix(), slot.deadline.IsZero(), slot.deadline.Unix(), slot.plan.GroupID, string(raw)).Scan(&id)
	if err != nil {
		return 0, err
	}
	_, err = tx.ExecContext(ctx, "UPDATE schedules SET name=? WHERE group_id=?", slot.name, slot.plan.GroupID)
	return id, err
}

func (s *Store) enqueueChecks(ctx context.Context, slots []*checkSlot, now time.Time, op runOperation) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	batches := checkBatches{byKey: make(map[checkKey]*checkBatch)}
	var members []checkMember
	var catalog questionCatalog
	for _, slot := range slots {
		slot.questions, err = catalog.resolve(ctx, tx, slot.plan.QuestionIDs)
		if errors.Is(err, errMissingQuestion) && !slot.deadline.IsZero() {
			continue
		}
		if err != nil {
			return false, err
		}
		round, err := slot.claim(ctx, tx)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return false, err
		}
		for _, a := range slot.accounts {
			members = append(members, batches.addMember(round, slot, *a, now))
		}
		// A manual request targets exactly one group and must queue real work.
		if slot.deadline.IsZero() && len(batches.order) == 0 {
			return false, nil
		}
	}
	for _, run := range batches.order {
		if f := run.Settings.Fingerprint; f != nil {
			run.Suite, run.Challenges, err = f.plan()
			if err != nil {
				return false, fmt.Errorf("生成指纹挑战: %w", err)
			}
		}
		run.Name = "定时检测 · " + run.Suite.Name
		cells := run.prepareQueue()
		if err := insertRunTx(ctx, tx, *run, cells, op); err != nil {
			return false, fmt.Errorf("创建定时测评: %w", err)
		}
		// The first run is the receipt for the entire atomic operation.
		op = runOperation{}
	}
	for _, m := range members {
		if _, err = tx.ExecContext(ctx, `INSERT INTO check_members(round_id,account_id,name,model,skipped)
            VALUES(?,?,?,?,?)`, m.round, m.account, m.name, m.model, m.skipped); err != nil {
			return false, err
		}
		for _, item := range m.items {
			if _, err = tx.ExecContext(ctx, `INSERT INTO check_items(round_id,account_id,position,run_id,name,format)
                VALUES(?,?,?,?,?,?)`, m.round, m.account, item.position, item.runID, item.name, item.format); err != nil {
				return false, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return len(batches.order) > 0, nil
}

// Check again for every sample after waiting for a worker slot. Requests already
// in flight keep their original timeout. Explicit admin runs ignore the window.
func (s *Store) permitCheck(ctx context.Context, run string, a Account, now func() time.Time, retry int) bool {
	rows, err := s.db.QueryContext(ctx, `SELECT c.group_id,c.manual,c.at,c.deadline
        FROM check_items m JOIN check_rounds c ON c.id=m.round_id
        JOIN schedules p ON p.group_id=c.group_id
        WHERE m.run_id=? AND m.account_id=? AND COALESCE(json_extract(p.data,'$.retry_count'),1)>=?`, run, a.ID, retry)
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var group, at, end int64
		var manual bool
		if rows.Scan(&group, &manual, &at, &end) != nil {
			return false
		}
		// Read the clock after acquiring SQLite's connection, which may have
		// been busy with a history read across the end of the window.
		t := now().Unix()
		if slices.Contains(a.GroupIDs, group) && (manual || at <= t && t < end) {
			return true
		}
	}
	return false
}
