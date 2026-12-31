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
  model TEXT NOT NULL,skipped TEXT NOT NULL,fp TEXT REFERENCES runs(id) ON DELETE SET NULL,
  pelican TEXT REFERENCES runs(id) ON DELETE SET NULL,PRIMARY KEY(round_id,account_id));
CREATE INDEX IF NOT EXISTS check_group_round ON check_rounds(group_id,id);
CREATE INDEX IF NOT EXISTS check_fp ON check_members(fp,account_id);
CREATE INDEX IF NOT EXISTS check_pelican ON check_members(pelican,account_id);`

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
		if _, err = tx.ExecContext(ctx, `UPDATE check_rounds SET deadline=0
            WHERE id=(SELECT MAX(id) FROM check_rounds WHERE group_id=?1) AND manual=0
            AND EXISTS (SELECT 1 FROM schedules WHERE group_id=?1 AND data<>?2)`, id, string(data)); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO schedules(group_id,name,data) VALUES(?,?,?)
            ON CONFLICT(group_id) DO UPDATE SET name=excluded.name,data=excluded.data`, id, *name, string(data))
		if err != nil {
			return err
		}
	}
	return tx.Commit()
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
        AND NOT EXISTS (SELECT 1 FROM check_members m JOIN runs r ON r.id IN (m.fp,m.pelican)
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
	for _, slot := range slots {
		round, err := slot.claim(ctx, tx)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return false, err
		}
		for _, a := range slot.accounts {
			members = append(members, batches.addMember(round, slot.plan, *a, now))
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
		if _, err = tx.ExecContext(ctx, `INSERT INTO check_members(round_id,account_id,name,model,skipped,fp,pelican)
            VALUES(?,?,?,?,?,?,?)`, m.round, m.account, m.name, m.model, m.skipped, m.fp, m.pelican); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return len(batches.order) > 0, nil
}

// Check again for every sample after waiting for a worker slot. Requests already
// in flight keep their original timeout. Explicit admin runs ignore the window.
func (s *Store) permitCheck(ctx context.Context, run string, a Account, now func() time.Time) bool {
	rows, err := s.db.QueryContext(ctx, `SELECT c.group_id,c.manual,c.at,c.deadline
        FROM check_members m JOIN check_rounds c ON c.id=m.round_id
        WHERE (m.fp=?1 OR m.pelican=?1) AND m.account_id=?2`, run, a.ID)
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
