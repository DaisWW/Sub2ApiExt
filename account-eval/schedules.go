package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strconv"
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

var beijing = time.FixedZone("Asia/Shanghai", 8*3600)

type Schedule struct {
	GroupID  int64     `json:"group_id"`
	Enabled  bool      `json:"enabled"`
	Weekdays []int     `json:"weekdays"`
	Start    string    `json:"start"`
	End      string    `json:"end"`
	Interval int       `json:"interval_minutes"`
	Settings Settings  `json:"settings"`
	Pelican  *Question `json:"pelican,omitempty"`
}

func (p Schedule) validate() error {
	for _, value := range []string{p.Start, p.End} {
		if _, err := time.Parse("15:04", value); err != nil || len(value) != 5 {
			return errors.New("时间格式须为 HH:MM")
		}
	}
	if p.Start >= p.End || p.Interval < 1 || p.Interval > 1440 {
		return errors.New("开始时间须早于结束时间，间隔须为 1–1440 分钟")
	}
	days := map[int]bool{}
	for _, d := range p.Weekdays {
		if d < 1 || d > 7 || days[d] {
			return errors.New("执行日期无效或重复")
		}
		days[d] = true
	}
	if len(days) == 0 {
		return errors.New("请至少选择一天")
	}
	if f := p.Settings.Fingerprint; f != nil {
		if f.Tokenizer || f.Recheck {
			return errors.New("定时检测不支持额外探测")
		}
	} else if p.Pelican == nil {
		return errors.New("请至少选择一项检测")
	}
	if p.Pelican != nil {
		suite := Suite{Name: "鹈鹕", Questions: []Question{*p.Pelican}}
		if p.Pelican.Format != "html" || suite.validate() != nil {
			return errors.New("请选择有效的 HTML 鹈鹕题目")
		}
	}
	return p.Settings.validate(nil)
}

// Anchor each day to its configured start, independent of the previous run's duration.
func (p Schedule) next(from time.Time) (time.Time, time.Time) {
	if !p.Enabled {
		return time.Time{}, time.Time{}
	}
	from = from.In(beijing)
	start, _ := time.Parse("15:04", p.Start)
	end, _ := time.Parse("15:04", p.End)
	step := time.Duration(p.Interval) * time.Minute
	for i := 0; i <= 7; i++ {
		day := from.AddDate(0, 0, i)
		if !slices.Contains(p.Weekdays, (int(day.Weekday())+6)%7+1) {
			continue
		}
		at := time.Date(day.Year(), day.Month(), day.Day(), start.Hour(), start.Minute(), 0, 0, beijing)
		deadline := time.Date(day.Year(), day.Month(), day.Day(), end.Hour(), end.Minute(), 0, 0, beijing)
		if at.Before(from) {
			at = at.Add((1 + (from.Sub(at)-1)/step) * step)
		}
		if at.Before(deadline) {
			return at, deadline
		}
	}
	return time.Time{}, time.Time{}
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

func (s *Server) listSchedules(w http.ResponseWriter, r *http.Request) {
	items, err := s.store.schedules(r.Context())
	if err != nil {
		bad(w, 500, "无法读取检测设置")
		return
	}
	jsonReply(w, 200, map[string]any{"items": items})
}

func (s *Server) saveSchedules(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Groups []int64  `json:"group_ids"`
		Plan   Schedule `json:"schedule"`
	}
	if !decode(w, r, &req) {
		return
	}
	if len(req.Groups) == 0 {
		bad(w, 400, "请选择分组")
		return
	}
	p := req.Plan
	if err := p.validate(); err != nil {
		bad(w, 400, err.Error())
		return
	}
	ctx := r.Context()
	accounts, groups, err := s.source.catalog(ctx)
	if err != nil {
		bad(w, 503, "无法读取主服务分组")
		return
	}
	catalog := map[int64]Group{}
	for _, g := range groups {
		catalog[g.ID] = g
	}
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		bad(w, 500, "无法保存检测设置")
		return
	}
	defer tx.Rollback()
	for _, id := range req.Groups {
		g, ok := catalog[id]
		if !ok && !p.Enabled {
			ok = tx.QueryRowContext(ctx, "SELECT name FROM schedules WHERE group_id=?", id).Scan(&g.Name) == nil
		}
		if !ok || (g.Disabled && p.Enabled) {
			bad(w, 400, "分组已停用或不存在")
			return
		}
		if p.Enabled {
			for _, a := range accounts {
				if slices.Contains(a.GroupIDs, id) && skipAccount(a, time.Now()) == "" {
					if err := p.Settings.validate([]Account{a}); err != nil {
						bad(w, 400, err.Error())
						return
					}
				}
			}
		}
		p.GroupID = id
		data, err := json.Marshal(p)
		if err != nil {
			bad(w, 500, "无法保存检测设置")
			return
		}
		// Only the last round can still be in flight. Retire this group's
		// permission, leaving shared batches available to unchanged plans.
		if _, err = tx.ExecContext(ctx, `UPDATE check_rounds SET deadline=0
            WHERE id=(SELECT MAX(id) FROM check_rounds WHERE group_id=?) AND manual=0
            AND EXISTS (SELECT 1 FROM schedules WHERE group_id=? AND data<>?)`, id, id, string(data)); err != nil {
			bad(w, 500, "无法更新检测计划")
			return
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO schedules(group_id,name,data) VALUES(?,?,?)
            ON CONFLICT(group_id) DO UPDATE SET name=excluded.name,data=excluded.data`, id, g.Name, string(data))
		if err != nil {
			bad(w, 500, "无法保存检测设置")
			return
		}
	}
	if err := tx.Commit(); err != nil {
		bad(w, 500, "无法保存检测设置")
		return
	}
	jsonReply(w, 200, map[string]bool{"ok": true})
}

func (s *Server) runSchedule(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	var req struct{}
	if err != nil || id < 1 {
		bad(w, 400, "无效的分组")
		return
	}
	if !decode(w, r, &req) {
		return
	}
	op, ok := s.runOperation(w, r, []string{"schedule", r.PathValue("id")})
	if !ok {
		return
	}
	if op.Implicit {
		op = runOperation{}
	}
	queued, err := s.dispatchChecks(r.Context(), time.Now(), id, op)
	if op.Key != "" && (err == nil || errors.Is(err, errOperationExists)) && s.replayRun(w, r, op) {
		return
	}
	if err != nil {
		bad(w, 503, "定时检测创建失败")
		return
	}
	if !queued {
		bad(w, 409, "计划不存在、分组已停用、上一轮未结束或没有可检测账户")
		return
	}
	jsonReply(w, 200, map[string]bool{"ok": true})
}

func (s *Server) scheduleLoop(ctx context.Context) {
	for ctx.Err() == nil {
		now := time.Now()
		tick, cancel := context.WithTimeout(ctx, 30*time.Second)
		_, err := s.dispatchChecks(tick, now, 0, runOperation{})
		cancel()
		if err != nil && ctx.Err() == nil {
			log.Print("定时检测调度失败，本次未补跑")
		}
		timer := time.NewTimer(time.Until(now.Truncate(time.Minute).Add(time.Minute)))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func skipAccount(a Account, now time.Time) string {
	switch {
	case a.Unsupported != "":
		return "协议不支持"
	case a.Status != "active" || !a.Schedulable:
		return "未启用或已停调"
	case a.TempUnschedulableUntil != nil && a.TempUnschedulableUntil.After(now):
		return "临时停调"
	case a.RateLimitResetAt != nil && a.RateLimitResetAt.After(now):
		return "限流中"
	}
	return ""
}

// Each member points at up to two shared runs. A run is never created outside
// the transaction that records its slot and group membership.
type checkMember struct {
	round, account       int64
	name, model, skipped string
	fp, pelican          *checkBatch
}
type checkBatch struct {
	id       string
	settings Settings
	question *Question
	accounts []Account
	seen     map[int64]bool
}

// Group, display label and account concurrency do not affect the request.
// Use comparable values so matching a member never serializes the entire prompt.
type checkKey struct {
	platform, model, protocol, reasoning, prompt string
	timeout, maxTokens                           int
	fingerprint                                  FingerprintOptions
}
type checkBatches struct {
	byKey map[checkKey]*checkBatch
	order []*checkBatch
}

func (all *checkBatches) add(a Account, cfg Settings, q *Question) *checkBatch {
	k := checkKey{platform: a.Platform, model: cfg.Models[a.Platform], protocol: cfg.Protocols[a.Platform],
		reasoning: cfg.Reasoning, timeout: cfg.Timeout, maxTokens: cfg.MaxTokens}
	if k.protocol == "" {
		k.protocol = "auto"
	}
	if q != nil {
		k.prompt = q.Prompt
		cfg.Fingerprint = nil
	} else {
		k.fingerprint = *cfg.Fingerprint
	}
	b := all.byKey[k]
	if b == nil {
		cfg.Models = map[string]string{a.Platform: k.model}
		cfg.Protocols = map[string]string{a.Platform: k.protocol}
		b = &checkBatch{settings: cfg, question: q, seen: map[int64]bool{}}
		all.byKey[k] = b
		all.order = append(all.order, b)
	}
	b.settings.Concurrency = min(b.settings.Concurrency, cfg.Concurrency)
	if !b.seen[a.ID] {
		b.accounts = append(b.accounts, a)
		b.seen[a.ID] = true
	}
	return b
}

func (b *checkBatch) runID() any {
	if b == nil {
		return nil
	}
	return b.id
}

func (b *checkBatch) enqueue(ctx context.Context, tx *sql.Tx, op runOperation) error {
	var suite Suite
	var challenges [][]FingerprintChallenge
	if b.question != nil {
		suite = Suite{Name: "鹈鹕", Questions: []Question{*b.question}}
	} else {
		var err error
		suite, challenges, err = b.settings.Fingerprint.plan()
		if err != nil {
			return err
		}
	}
	run, cells := buildRun("定时检测 · "+suite.Name, suite, b.accounts, b.settings, challenges)
	run.Scheduled = true
	b.id = run.ID
	return insertRunTx(ctx, tx, run, cells, op)
}

func (s *Server) dispatchChecks(ctx context.Context, now time.Time, manualGroup int64, op runOperation) (bool, error) {
	plans, err := s.store.schedules(ctx)
	if err != nil {
		return false, err
	}
	manual := manualGroup != 0
	slot := now.Truncate(time.Minute)
	if manual {
		slot = now.Truncate(time.Second)
	}
	due := map[int64]time.Time{}
	for _, p := range plans {
		if manual {
			if manualGroup == p.GroupID {
				due[p.GroupID] = time.Time{}
			}
		} else if at, deadline := p.next(slot); at.Equal(slot) {
			due[p.GroupID] = deadline
		}
	}
	if len(due) == 0 {
		return false, nil
	}
	accounts, groups, err := s.source.catalog(ctx)
	if err != nil {
		return false, err
	}
	active := map[int64]string{}
	for _, g := range groups {
		if !g.Disabled {
			active[g.ID] = g.Name
		}
	}
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	batches := checkBatches{byKey: make(map[checkKey]*checkBatch)}
	var members []checkMember
	for _, p := range plans {
		deadline, ok := due[p.GroupID]
		name, enabled := active[p.GroupID]
		if !ok || !enabled {
			continue
		}
		// Recheck the snapshot after the PostgreSQL lookup. Concurrent edits
		// take precedence and a busy group never accumulates queued rounds.
		raw, err := json.Marshal(p)
		if err != nil {
			return false, err
		}
		var round int64
		err = tx.QueryRowContext(ctx, `INSERT INTO check_rounds(group_id,at,manual,deadline)
            SELECT group_id,?,?,? FROM schedules WHERE group_id=? AND data=?
            AND NOT EXISTS (SELECT 1 FROM check_members m JOIN runs r ON r.id IN (m.fp,m.pelican)
                WHERE m.round_id=(SELECT MAX(id) FROM check_rounds WHERE group_id=?)
                AND r.status IN ('queued','running','cancelling'))
            ON CONFLICT DO NOTHING RETURNING id`, slot.Unix(), manual, deadline.Unix(), p.GroupID, string(raw), p.GroupID).Scan(&round)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return false, err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE schedules SET name=? WHERE group_id=?", name, p.GroupID); err != nil {
			return false, err
		}
		for _, a := range accounts {
			if !slices.Contains(a.GroupIDs, p.GroupID) {
				continue
			}
			m := checkMember{round: round, account: a.ID, name: a.Name, model: p.Settings.Models[a.Platform], skipped: skipAccount(a, now)}
			if m.skipped == "" && p.Settings.validate([]Account{a}) != nil {
				m.skipped = "检测参数不兼容"
			}
			if m.skipped == "" {
				if p.Settings.Fingerprint != nil {
					m.fp = batches.add(a, p.Settings, nil)
				}
				if p.Pelican != nil {
					m.pelican = batches.add(a, p.Settings, p.Pelican)
				}
			}
			members = append(members, m)
		}
	}
	if manual && len(batches.order) == 0 {
		return false, nil
	}
	for _, b := range batches.order {
		if err := b.enqueue(ctx, tx, op); err != nil {
			return false, fmt.Errorf("创建定时测评: %w", err)
		}
		// One operation creates the entire round atomically. Its first run
		// is the receipt for the workbench's existing replay mechanism.
		op = runOperation{}
	}
	for _, m := range members {
		if _, err = tx.ExecContext(ctx, `INSERT INTO check_members(round_id,account_id,name,model,skipped,fp,pelican)
            VALUES(?,?,?,?,?,?,?)`, m.round, m.account, m.name, m.model, m.skipped, m.fp.runID(), m.pelican.runID()); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	if len(batches.order) > 0 {
		s.engine.notify()
	}
	return len(batches.order) > 0, nil
}

// Check again for every sample after waiting for a worker slot. Requests already
// in flight keep their original timeout. Explicit admin runs ignore the window.
func (s *Store) permitCheck(ctx context.Context, run string, a Account, now func() time.Time) bool {
	rows, err := s.db.QueryContext(ctx, `SELECT c.group_id,c.manual,c.at,c.deadline
        FROM check_members m JOIN check_rounds c ON c.id=m.round_id
        WHERE (m.fp=? OR m.pelican=?) AND m.account_id=?`, run, run, a.ID)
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
