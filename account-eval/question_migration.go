package main

import (
	"context"
	"database/sql"
	"encoding/json"
)

// Old schedules stored a private HTML snapshot. Import it as an editable
// question without guessing which library entry it may have come from.
func migrateQuestions(ctx context.Context, db *sql.DB) error {
	var version int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version >= 1 {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	suites, err := readSuites(tx.QueryContext(ctx, "SELECT data FROM suites"))
	if err != nil {
		return err
	}
	for _, suite := range suites {
		for i := range suite.Questions {
			suite.Questions[i].ID = newID()
		}
		if err := writeSuite(ctx, tx, suite); err != nil {
			return err
		}
	}
	var legacy bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pragma_table_info('check_members') WHERE name='pelican')").Scan(&legacy); err != nil {
		return err
	}
	if legacy {
		if err := importCheckSnapshots(ctx, tx); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, "PRAGMA user_version=1"); err != nil {
		return err
	}
	return tx.Commit()
}

func importCheckSnapshots(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, "SELECT data FROM schedules")
	if err != nil {
		return err
	}
	defer rows.Close()
	type oldPlan struct {
		Schedule
		Snapshot *Question `json:"pelican"`
	}
	var plans []oldPlan
	for rows.Next() {
		var raw []byte
		var p oldPlan
		if err := rows.Scan(&raw); err != nil {
			return err
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return err
		}
		plans = append(plans, p)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	imported := map[Question]string{}
	for _, p := range plans {
		if p.Snapshot != nil {
			q := *p.Snapshot
			if imported[q] == "" {
				q.ID = newID()
				imported[*p.Snapshot] = q.ID
				if err := writeSuite(ctx, tx, Suite{ID: newID(), Name: "定时检测 · " + q.Name, Questions: []Question{q}}); err != nil {
					return err
				}
			}
			p.QuestionIDs = []string{imported[*p.Snapshot]}
		}
		data, err := json.Marshal(p.Schedule)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE schedules SET data=? WHERE group_id=?", string(data), p.GroupID); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO check_items(round_id,account_id,position,run_id)
        SELECT round_id,account_id,0,fp FROM check_members WHERE fp IS NOT NULL;
        INSERT INTO check_items(round_id,account_id,position,run_id,name,format)
        SELECT m.round_id,m.account_id,1,m.pelican,json_extract(r.data,'$.suite.questions[0].name'),'html'
        FROM check_members m JOIN runs r ON r.id=m.pelican;
        DROP INDEX IF EXISTS check_fp;
        DROP INDEX IF EXISTS check_pelican;
        ALTER TABLE check_members DROP COLUMN fp;
        ALTER TABLE check_members DROP COLUMN pelican;`)
	return err
}
