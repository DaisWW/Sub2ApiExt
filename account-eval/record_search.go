package main

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"
)

type conversation struct {
	Thread, Preview                              string
	First, Latest, Count, Failures, Tokens       int64
	Cost                                         float64
	UserInputs, Continuations, Redacted, Skipped int64
}

type recordUser struct {
	UID      int64
	Username string
}

type recordCursor struct {
	Started, ID int64
}

type requestDetail struct {
	ID, Started, Duration, KeyID, Tokens                          int64
	TurnRequests, TurnFailures                                    int64
	TurnKinds                                                     map[string]int64
	Status                                                        int
	Cost                                                          float64
	Kind, Preview, Model, Account, KeyName, Outcome, Thread, Turn string
}

func (s *Server) recordSettings(w http.ResponseWriter, r *http.Request) {
	a := s.records
	if r.Method == http.MethodPut {
		var cfg struct {
			Enabled *bool
			Days    int64
		}
		if !decode(w, r, &cfg) {
			return
		}
		if cfg.Enabled == nil {
			bad(w, 400, errRecordSettings.Error())
			return
		}
		if err := a.configure(r.Context(), *cfg.Enabled, cfg.Days); err != nil {
			if errors.Is(err, errRecordSettings) {
				bad(w, 400, err.Error())
			} else {
				bad(w, 500, "保存设置失败")
			}
			return
		}
	}
	cfg := a.settings.Load()
	jsonReply(w, 200, map[string]any{
		"days": cfg.days, "enabled": cfg.enabled,
		"connected": cfg.enabled && time.Now().Unix()-a.seen.Load() < 10,
		"dropped":   a.lost.Load() + a.gatewayLost.Load(),
	})
}

func (s *Server) recordSearch(w http.ResponseWriter, r *http.Request) {
	var q struct {
		View, User string
		UID        *int64
		Thread     *string
		Page       int
		After      *recordCursor
	}
	if !decode(w, r, &q) {
		return
	}
	if q.Page < 0 || q.Page > 100000 || len(q.User) > 256 || q.UID != nil && *q.UID < 0 ||
		q.Thread != nil && *q.Thread != "" && !validID.MatchString(*q.Thread) ||
		q.After != nil && (q.After.Started < 0 || q.After.ID < 1) {
		bad(w, 400, "筛选条件无效")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
	defer cancel()
	var data any
	var err error
	switch {
	case q.View == "users":
		data, err = s.records.users(ctx, q.User)
	case q.View == "conversations" && q.UID != nil:
		data, err = s.records.conversations(ctx, *q.UID, q.Page)
	case q.View == "" && q.UID != nil:
		data, err = s.records.timeline(ctx, *q.UID, q.Thread, q.After)
	default:
		bad(w, 400, "查询范围无效")
		return
	}
	if err != nil {
		bad(w, 503, "请求记录查询失败，请稍后重试")
		return
	}
	jsonReply(w, 200, data)
}

func (s *requestLog) users(ctx context.Context, query string) ([]recordUser, error) {
	query = strings.TrimSpace(query)
	rows, err := s.pg.QueryContext(ctx, `SELECT id,COALESCE(NULLIF(username,''),email) FROM users
 WHERE deleted_at IS NULL AND ($1='' OR strpos(lower(username),lower($1))>0
 OR strpos(lower(email),lower($1))>0 OR id::text=$2) ORDER BY id LIMIT 51`, query, strings.TrimPrefix(query, "#"))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []recordUser{}
	for rows.Next() {
		var v recordUser
		if err := rows.Scan(&v.UID, &v.Username); err != nil {
			return nil, err
		}
		items = append(items, v)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if query == "0" || query == "#0" || strings.Contains("未识别用户", query) {
		var unknown bool
		if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM requests WHERE uid=0 AND started>=?)`, s.settings.Load().cutoff()).Scan(&unknown); err != nil {
			return nil, err
		}
		if unknown {
			items = append([]recordUser{{UID: 0}}, items...)
		}
	}
	return items, nil
}

func (s *requestLog) conversations(ctx context.Context, uid int64, page int) ([]conversation, error) {
	rows, err := s.db.QueryContext(ctx, `WITH matched AS NOT MATERIALIZED (
 SELECT * FROM requests WHERE uid=? AND started>=?
 ), groups AS (
 SELECT thread,min(started) first,max(started) latest,count(*) n,sum(outcome IN ('failed','interrupted')) failures,
 sum(tokens) tokens,sum(cost) cost,
 sum(kind='user') user_inputs,sum(kind='continuation') continuations,sum(kind='redacted') redacted,
 sum(kind='skipped' OR kind LIKE 'skipped_%') skipped
 FROM matched GROUP BY thread ORDER BY latest DESC,thread LIMIT 41 OFFSET ?)
 SELECT g.thread,g.first,g.latest,g.n,g.failures,g.tokens,g.cost,g.user_inputs,g.continuations,g.redacted,g.skipped,
	coalesce((SELECT substr(r.preview,1,64) FROM matched r WHERE r.thread=g.thread AND r.preview<>'' ORDER BY r.started,r.id LIMIT 1),'')
 FROM groups g ORDER BY g.latest DESC,g.thread`, uid, s.settings.Load().cutoff(), page*40)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []conversation{}
	for rows.Next() {
		var v conversation
		if err := rows.Scan(&v.Thread, &v.First, &v.Latest, &v.Count, &v.Failures, &v.Tokens, &v.Cost, &v.UserInputs, &v.Continuations, &v.Redacted, &v.Skipped, &v.Preview); err != nil {
			return nil, err
		}
		items = append(items, v)
	}
	return items, rows.Err()
}

func (s *requestLog) timeline(ctx context.Context, uid int64, thread *string, after *recordCursor) ([]requestDetail, error) {
	cutoff := s.settings.Load().cutoff()
	where := "uid=? AND started>=?"
	args := []any{uid, cutoff}
	if thread != nil {
		where += " AND thread=?"
		args = append(args, *thread)
	}
	if after != nil {
		where += " AND (started,id)>(?,?)"
		args = append(args, after.Started, after.ID)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id,started,duration,key_id,key_name,tokens,cost,status,kind,preview,model,account,outcome,thread,turn
 FROM requests WHERE `+where+` ORDER BY started,id LIMIT 101`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []requestDetail{}
	for rows.Next() {
		var v requestDetail
		if err := rows.Scan(&v.ID, &v.Started, &v.Duration, &v.KeyID, &v.KeyName, &v.Tokens, &v.Cost, &v.Status, &v.Kind, &v.Preview, &v.Model, &v.Account, &v.Outcome, &v.Thread, &v.Turn); err != nil {
			return nil, err
		}
		items = append(items, v)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	type turnKey struct{ thread, turn string }
	turns := map[turnKey]struct{}{}
	for _, item := range items {
		if item.Turn != "" {
			turns[turnKey{thread: item.Thread, turn: item.Turn}] = struct{}{}
		}
	}
	if len(turns) == 0 {
		return items, nil
	}
	placeholders := make([]string, 0, len(turns))
	countsArgs := []any{uid, cutoff}
	if thread != nil {
		countsArgs = append(countsArgs, *thread)
	}
	for turn := range turns {
		placeholders = append(placeholders, "(thread=? AND turn=?)")
		countsArgs = append(countsArgs, turn.thread, turn.turn)
	}
	countQuery := `SELECT thread,turn,kind,count(*),sum(outcome IN ('failed','interrupted'))
 FROM requests WHERE uid=? AND started>=?`
	if thread != nil {
		countQuery += " AND thread=?"
	}
	countQuery += " AND (" + strings.Join(placeholders, " OR ") + ") GROUP BY thread,turn,kind"
	counts, err := s.db.QueryContext(ctx, countQuery, countsArgs...)
	if err != nil {
		return nil, err
	}
	defer counts.Close()
	type turnCount struct {
		requests, failures int64
		kinds              map[string]int64
	}
	byTurn := make(map[turnKey]turnCount, len(turns))
	for counts.Next() {
		var turn turnKey
		var kind string
		var count, failures int64
		if err := counts.Scan(&turn.thread, &turn.turn, &kind, &count, &failures); err != nil {
			return nil, err
		}
		v := byTurn[turn]
		v.requests += count
		v.failures += failures
		if v.kinds == nil {
			v.kinds = make(map[string]int64)
		}
		v.kinds[kind] = count
		byTurn[turn] = v
	}
	if err := counts.Err(); err != nil {
		return nil, err
	}
	for i := range items {
		if count, ok := byTurn[turnKey{thread: items[i].Thread, turn: items[i].Turn}]; ok {
			items[i].TurnRequests, items[i].TurnFailures = count.requests, count.failures
			if items[i].TurnKinds == nil {
				items[i].TurnKinds = count.kinds
			}
		}
	}
	return items, nil
}
