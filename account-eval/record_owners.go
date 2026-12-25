package main

import (
	"context"
	"database/sql"
	"log"
	"time"
)

const (
	ownerFirstDelay  = 10 * time.Second
	ownerSecondDelay = 30 * time.Second
	ownerLastDelay   = 120 * time.Second
	maxPendingInputs = 512
	ownerBatchSize   = 128
)

// Zero makes legacy unassigned rows eligible once. NULL ends the schedule,
// including across restarts. Only the local request log changes.
func initOwnerRetries(ctx context.Context, db *sql.DB) error {
	var exists bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pragma_table_info('requests') WHERE name='owner_due')`).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		if _, err := db.ExecContext(ctx, "ALTER TABLE requests ADD COLUMN owner_due INTEGER DEFAULT 0"); err != nil {
			return err
		}
	}
	_, err := db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS requests_owner_due ON requests(uid,owner_due)
 WHERE uid=0 AND rid IS NOT NULL AND owner_due IS NOT NULL`)
	return err
}

// Keep slow PostgreSQL lookups off the ingestion worker. At most one batch
// can be in flight, and SQLite is released before the network call.
func (s *requestLog) retryOwners(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var lastWarn time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-tick.C:
			if err := s.resolveOwners(ctx, now.UnixMilli()); err != nil && ctx.Err() == nil && time.Since(lastWarn) >= time.Minute {
				log.Print("请求记录归属补查失败")
				lastWarn = time.Now()
			}
		}
	}
}

type ownerCheck struct {
	id    string
	ended int64
}

func (c ownerCheck) next(now int64) any {
	for _, delay := range [...]time.Duration{ownerFirstDelay, ownerSecondDelay, ownerLastDelay} {
		if due := c.ended + delay.Milliseconds(); due > now {
			return due
		}
	}
	return nil
}

func (s *requestLog) dueOwners(ctx context.Context, now, cutoff int64) ([]ownerCheck, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT rid,started+duration FROM requests
 WHERE uid=0 AND rid IS NOT NULL AND owner_due<=? AND started>=? ORDER BY owner_due,id LIMIT ?`, now, cutoff, ownerBatchSize)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var batch []ownerCheck
	for rows.Next() {
		var item ownerCheck
		if err := rows.Scan(&item.id, &item.ended); err != nil {
			return nil, err
		}
		batch = append(batch, item)
	}
	return batch, rows.Err()
}

func (s *requestLog) resolveOwners(ctx context.Context, now int64) error {
	cfg := s.settings.Load()
	if !cfg.enabled {
		return nil
	}
	cutoff := cfg.cutoff()
	s.mu.Lock()
	for id, input := range s.pendingInputs {
		if input.Started < cutoff || now > input.Started+input.Duration+(ownerLastDelay+5*time.Second).Milliseconds() {
			delete(s.pendingInputs, id)
		}
	}
	s.mu.Unlock()
	batch, err := s.dueOwners(ctx, now, cutoff)
	if err != nil || len(batch) == 0 {
		return err
	}
	ids := make([]string, len(batch))
	for i, item := range batch {
		ids[i] = item.id
	}
	users, lookupErr := s.owners(ctx, ids)
	if lookupErr != nil {
		// Never apply a partial result. Failed lookups consume a scheduled
		// attempt too, so a broken source cannot tie up the first batch.
		if ctx.Err() != nil {
			return ctx.Err()
		}
		users = nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.settings.Load() != cfg {
		return nil
	}
	cutoff = cfg.cutoff()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var done []string
	for _, item := range batch {
		u := users[item.id]
		if u.user == 0 {
			next := item.next(now)
			if _, err := tx.ExecContext(ctx, `UPDATE requests SET owner_due=?
 WHERE rid=? AND uid=0 AND owner_due<=? AND started>=?`, next, item.id, now, cutoff); err != nil {
				return err
			}
			if next != nil {
				continue
			}
		} else {
			input := s.pendingInputs[item.id]
			if _, err := tx.ExecContext(ctx, `UPDATE requests SET uid=?,username=?,key_id=?,key_name=?,model=?,account=?,tokens=?,cost=?,
 thread=?,turn=?,preview=?,kind=CASE WHEN kind='unassigned' OR (kind='user' AND ?='') THEN 'skipped_unassigned' ELSE kind END,owner_due=NULL
 WHERE rid=? AND uid=0 AND owner_due<=? AND started>=?`,
				u.user, u.name, u.key, u.keyName, u.model, u.account, u.tokens, u.cost,
				input.Thread, input.Turn, input.Preview, input.Preview, item.id, now, cutoff); err != nil {
				return err
			}
		}
		done = append(done, item.id)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for _, id := range done {
		delete(s.pendingInputs, id)
	}
	return lookupErr
}
