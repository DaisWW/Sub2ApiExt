package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	_ "modernc.org/sqlite"
)

type Store struct{ db *sql.DB }

var errRunActive = errors.New("请等待所选任务结束后再删除")

func openStore(ctx context.Context, path string) (*Store, error) {
	// Foreign key cascades must stay enabled when database/sql replaces a connection.
	db, err := sql.Open("sqlite", path+"?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	_, err = db.ExecContext(ctx, `PRAGMA journal_mode=WAL;
	CREATE TABLE IF NOT EXISTS suites(id TEXT PRIMARY KEY,data TEXT NOT NULL);
	CREATE TABLE IF NOT EXISTS runs(seq INTEGER PRIMARY KEY AUTOINCREMENT,id TEXT UNIQUE NOT NULL,status TEXT NOT NULL,data TEXT NOT NULL);
	CREATE TABLE IF NOT EXISTS results(id INTEGER PRIMARY KEY AUTOINCREMENT,run_id TEXT NOT NULL REFERENCES runs(id),account_id INTEGER NOT NULL,question INTEGER NOT NULL,status TEXT NOT NULL,data TEXT NOT NULL DEFAULT '{}',mark TEXT NOT NULL DEFAULT '',UNIQUE(run_id,account_id,question));
	CREATE TABLE IF NOT EXISTS run_operations(key TEXT PRIMARY KEY,digest TEXT NOT NULL,run_id TEXT NOT NULL REFERENCES runs(id) ON DELETE CASCADE);
	CREATE INDEX IF NOT EXISTS operation_run ON run_operations(run_id);
	CREATE INDEX IF NOT EXISTS result_run ON results(run_id);
	`+scheduleSchema+`
	CREATE INDEX IF NOT EXISTS pending_retry ON results(json_extract(data,'$.retry_at_ms')) WHERE status='waiting_retry';
	UPDATE results SET status='cancelled' WHERE status='waiting_retry' AND run_id IN (SELECT id FROM runs WHERE status='cancelling');
	UPDATE results SET status='interrupted' WHERE status IN ('queued','running') AND run_id IN (SELECT id FROM runs WHERE status IN ('running','cancelling'));
	UPDATE runs SET status='queued' WHERE status='running' AND id IN (SELECT run_id FROM results WHERE status='waiting_retry');
	UPDATE runs SET status='interrupted' WHERE status IN ('running','cancelling');`)
	if err == nil {
		err = migrateQuestions(ctx, db)
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

func (s *Store) suites(ctx context.Context) ([]Suite, error) {
	return readSuites(s.db.QueryContext(ctx, "SELECT data FROM suites ORDER BY rowid"))
}

func readSuites(rows *sql.Rows, err error) ([]Suite, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Suite{}
	for rows.Next() {
		var raw string
		var v Suite
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(raw), &v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

var errQuestionID = errors.New("题目编号重复或已失效，请刷新题库")

func (s *Store) saveSuite(ctx context.Context, v *Suite) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Only the current suite can retain an ID. Copies and new questions always
	// get fresh IDs so they cannot take over another schedule's references.
	var raw []byte
	err = tx.QueryRowContext(ctx, "SELECT data FROM suites WHERE id=?", v.ID).Scan(&raw)
	existing := err == nil
	ids := make(map[string]bool)
	if existing {
		var saved Suite
		if err := json.Unmarshal(raw, &saved); err != nil {
			return err
		}
		for _, q := range saved.Questions {
			ids[q.ID] = true
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	for i := range v.Questions {
		q := &v.Questions[i]
		if !existing || q.ID == "" {
			q.ID = newID()
		} else if !ids[q.ID] {
			return errQuestionID
		}
		delete(ids, q.ID)
	}
	if err := writeSuite(ctx, tx, *v); err != nil {
		return err
	}
	return tx.Commit()
}

func writeSuite(ctx context.Context, tx *sql.Tx, v Suite) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO suites(id,data) VALUES(?,?) ON CONFLICT(id) DO UPDATE SET data=excluded.data`, v.ID, string(b))
	return err
}

func (s *Store) createRun(ctx context.Context, r Run, cells []Result) error {
	return s.insertRun(ctx, r, cells, runOperation{})
}

func (s *Store) insertRun(ctx context.Context, r Run, cells []Result, op runOperation) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := insertRunTx(ctx, tx, r, cells, op); err != nil {
		return err
	}
	return tx.Commit()
}

func insertRunTx(ctx context.Context, tx *sql.Tx, r Run, cells []Result, op runOperation) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO runs(id,status,data) VALUES(?,'queued',?)`, r.ID, string(b)); err != nil {
		return err
	}
	if op.Implicit {
		_, err = tx.ExecContext(ctx, `DELETE FROM run_operations WHERE key=? AND EXISTS
			(SELECT 1 FROM runs WHERE id=run_operations.run_id AND status NOT IN ('queued','running','cancelling'))`, op.Key)
		if err != nil {
			return err
		}
	}
	if op.Key != "" {
		res, err := tx.ExecContext(ctx, `INSERT INTO run_operations(key,digest,run_id) VALUES(?,?,?) ON CONFLICT(key) DO NOTHING`, op.Key, op.Digest, r.ID)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return errOperationExists
		}
	}
	for _, c := range cells {
		data := "{}"
		if c.Fingerprint != nil {
			raw, err := json.Marshal(c)
			if err != nil {
				return err
			}
			data = string(raw)
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO results(run_id,account_id,question,status,data) VALUES(?,?,?,'queued',?)`, r.ID, c.AccountID, c.Question, data); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) runs(ctx context.Context) ([]Run, error) {
	return s.listRuns(ctx, false)
}

func (s *Store) queryRuns(ctx context.Context, activeOnly bool, fields string) (*sql.Rows, error) {
	filter := ""
	if activeOnly {
		filter = " WHERE r.status IN ('queued','running','cancelling')"
	}
	return s.db.QueryContext(ctx, `SELECT `+fields+`,r.status,COUNT(x.id),
		COALESCE(SUM(x.status NOT IN ('queued','running','waiting_retry')),0)
		FROM runs r LEFT JOIN results x ON x.run_id=r.id`+filter+` GROUP BY r.id ORDER BY r.seq DESC`)
}

type runSummary struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	CreatedAt string          `json:"created_at"`
	ParentID  string          `json:"parent_id,omitempty"`
	Settings  json.RawMessage `json:"settings"`
	Accounts  int             `json:"account_count"`
	Questions int             `json:"question_count"`
	Status    string          `json:"status"`
	Total     int             `json:"total"`
	Done      int             `json:"done"`
}

// Keep repeated prompts, answer keys and account snapshots out of list polling.
func (s *Store) runSummaries(ctx context.Context, activeOnly bool) ([]runSummary, error) {
	rows, err := s.queryRuns(ctx, activeOnly, `r.id,json_extract(r.data,'$.name'),json_extract(r.data,'$.created_at'),
		COALESCE(json_extract(r.data,'$.parent_id'),''),json_extract(r.data,'$.settings'),json_array_length(r.data,'$.accounts'),
		(SELECT COUNT(*) FROM json_each(r.data,'$.suite.questions') q WHERE json_extract(q.value,'$.trial') IS NULL)
		- COALESCE(json_extract(r.data,'$.settings.fingerprint.rounds'),0)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []runSummary{}
	for rows.Next() {
		var r runSummary
		var settings []byte
		if err := rows.Scan(&r.ID, &r.Name, &r.CreatedAt, &r.ParentID, &settings, &r.Accounts, &r.Questions, &r.Status, &r.Total, &r.Done); err != nil {
			return nil, err
		}
		r.Settings = settings
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) listRuns(ctx context.Context, activeOnly bool) ([]Run, error) {
	rows, err := s.queryRuns(ctx, activeOnly, `json_remove(r.data,'$.fingerprint_challenges')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Run{}
	for rows.Next() {
		var raw, status string
		var r Run
		var total, done int
		if err := rows.Scan(&raw, &status, &total, &done); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(raw), &r); err != nil {
			return nil, err
		}
		r.Status = status
		r.Total = total
		r.Done = done
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) run(ctx context.Context, id string) (Run, error) {
	var r Run
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT data,status FROM runs WHERE id=?`, id).Scan(&raw, &r.Status)
	if err != nil {
		return r, err
	}
	status := r.Status
	err = json.Unmarshal([]byte(raw), &r)
	r.Status = status
	return r, err
}

func (s *Store) deleteRuns(ctx context.Context, ids []string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, id := range ids {
		var status string
		if err := tx.QueryRowContext(ctx, `SELECT status FROM runs WHERE id=?`, id).Scan(&status); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return fmt.Errorf("读取待删除任务: %w", err)
		}
		if status == "queued" || status == "running" || status == "cancelling" {
			return errRunActive
		}
		// Remove the member snapshot when the final shared batch is deleted.
		// Keep the slot itself to prevent a restart from charging it again.
		if _, err := tx.ExecContext(ctx, `DELETE FROM check_members AS m
            WHERE m.round_id IN (SELECT round_id FROM check_items WHERE run_id=?1)
            AND NOT EXISTS (SELECT 1 FROM check_items i WHERE i.round_id=m.round_id
                AND (m.skipped<>'' OR i.account_id=m.account_id) AND i.run_id<>?1)`, id); err != nil {
			return fmt.Errorf("删除定时检测快照: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM results WHERE run_id=?`, id); err != nil {
			return fmt.Errorf("删除任务结果: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM runs WHERE id=?`, id); err != nil {
			return fmt.Errorf("删除任务: %w", err)
		}
	}
	return tx.Commit()
}

const summaryFields = "json_remove(data,'$.answer','$.html','$.fingerprint.samples','$.fingerprint.analysis','$.fingerprint.tokenizer.counts')"

func (s *Store) results(ctx context.Context, id string, full bool) ([]Result, error) {
	projection := summaryFields
	if full {
		projection = "data"
	}
	return s.readResults(ctx, id, projection, "")
}

func (s *Store) resultSummaries(ctx context.Context, r Run) ([]Result, error) {
	if !r.reportReady() || r.Settings.METReference == 0 {
		return s.results(ctx, r.ID, false)
	}
	// MET needs only a prefix per response. It is removed before sending summaries.
	return s.readResults(ctx, r.ID, `json_set(`+summaryFields+`,'$.answer',substr(json_extract(data,'$.answer'),1,200))`, "")
}

func (s *Store) retryResults(ctx context.Context, id string, reuseSamples bool) ([]Result, error) {
	projection := "'{}'"
	if reuseSamples {
		projection = "json_object('fingerprint',json_object('samples',json_extract(data,'$.fingerprint.samples')))"
	}
	return s.readResults(ctx, id, projection, " AND status <> 'completed'")
}

func (s *Store) readResults(ctx context.Context, id, projection, filter string) ([]Result, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,account_id,question,status,`+projection+`,mark FROM results WHERE run_id=?`+filter+` ORDER BY account_id,question`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Result{}
	for rows.Next() {
		var r Result
		var raw, status, mark string
		var rid, aid int64
		var q int
		if err := rows.Scan(&rid, &aid, &q, &status, &raw, &mark); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(raw), &r); err != nil {
			return nil, err
		}
		r.ID = rid
		r.RunID = id
		r.AccountID = aid
		r.Question = q
		r.Status = status
		r.Mark = mark
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) result(ctx context.Context, id int64) (Result, error) {
	var r Result
	var raw, status, mark string
	err := s.db.QueryRowContext(ctx, `SELECT run_id,account_id,question,status,data,mark FROM results WHERE id=?`, id).Scan(&r.RunID, &r.AccountID, &r.Question, &status, &raw, &mark)
	if err != nil {
		return r, err
	}
	run, aid, q := r.RunID, r.AccountID, r.Question
	err = json.Unmarshal([]byte(raw), &r)
	r.ID = id
	r.RunID = run
	r.AccountID = aid
	r.Question = q
	r.Status = status
	r.Mark = mark
	return r, err
}

func (s *Store) finish(ctx context.Context, r Result) error {
	exec := s.db.ExecContext
	var tx *sql.Tx
	if r.issue.retryable && len(r.Attempts) > 0 && r.Status != "running" {
		var err error
		tx, err = s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err := r.scheduleRetry(ctx, tx); err != nil {
			return err
		}
		exec = tx.ExecContext
	}
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	res, err := exec(ctx, `UPDATE results SET status=?,data=? WHERE id=? AND status='running'`, r.Status, string(b), r.ID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n != 1 {
		return fmt.Errorf("结果状态已变化")
	}
	if err == nil && tx != nil {
		return tx.Commit()
	}
	return err
}
