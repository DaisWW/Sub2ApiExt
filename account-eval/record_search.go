package main

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"
)

type recordFilter struct {
	Since, Until int64
}

type conversation struct {
	Thread, Preview                string
	First, Latest, Count, Failures int64
}

type recordUser struct {
	UID           int64
	Username      string
	Latest, Count int64
}

type recordCursor struct {
	Started, ID int64
}

type requestDetail struct {
	ID, Started, Duration, KeyID, Tokens                    int64
	Status                                                  int
	Cost                                                    float64
	Kind, Preview, Model, Account, KeyName, Outcome, Thread string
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
		recordFilter
		View, User string
		UID        *int64
		Thread     *string
		Page       int
		After      *recordCursor
	}
	if !decode(w, r, &q) {
		return
	}
	if q.Page < 0 || q.Page > 100000 || len(q.User) > 256 || q.Since < 0 || q.Until < 0 ||
		q.Until > 0 && q.Until <= q.Since || q.UID != nil && *q.UID < 0 ||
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
		data, err = s.records.conversations(ctx, *q.UID, q.recordFilter, q.Page)
	case q.View == "" && q.UID != nil:
		data, err = s.records.timeline(ctx, *q.UID, q.Thread, q.recordFilter, q.After)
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
	where := "started>=?"
	args := []any{s.settings.Load().cutoff()}
	if query != "" {
		where += " AND (instr(lower(username),lower(?))>0 OR CAST(uid AS TEXT)=?)"
		args = append(args, query, strings.TrimPrefix(query, "#"))
	}
	// SQLite selects the bare username from the row supplying max(started).
	rows, err := s.db.QueryContext(ctx, `SELECT uid,username,max(started),count(*)
 FROM requests WHERE `+where+` GROUP BY uid ORDER BY max(started) DESC,uid LIMIT 51`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []recordUser{}
	for rows.Next() {
		var v recordUser
		if err := rows.Scan(&v.UID, &v.Username, &v.Latest, &v.Count); err != nil {
			return nil, err
		}
		items = append(items, v)
	}
	return items, rows.Err()
}

func (s *requestLog) recordRange(uid int64, q recordFilter) (string, []any) {
	where := "uid=? AND started>=?"
	args := []any{uid, max(s.settings.Load().cutoff(), q.Since)}
	if q.Until > 0 {
		where += " AND started<?"
		args = append(args, q.Until)
	}
	return where, args
}

func (s *requestLog) conversations(ctx context.Context, uid int64, q recordFilter, page int) ([]conversation, error) {
	where, args := s.recordRange(uid, q)
	args = append(args, page*40)
	rows, err := s.db.QueryContext(ctx, `WITH matched AS NOT MATERIALIZED (
 SELECT * FROM requests WHERE `+where+`
 ), groups AS (
 SELECT thread,min(started) first,max(started) latest,count(*) n,sum(outcome IN ('failed','interrupted')) failures
 FROM matched GROUP BY thread ORDER BY latest DESC,thread LIMIT 41 OFFSET ?)
 SELECT g.thread,g.first,g.latest,g.n,g.failures,
 coalesce((SELECT substr(preview,1,64) FROM matched r WHERE r.thread=g.thread AND r.preview<>'' ORDER BY started,id LIMIT 1),'')
 FROM groups g ORDER BY latest DESC,thread`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []conversation{}
	for rows.Next() {
		var v conversation
		if err := rows.Scan(&v.Thread, &v.First, &v.Latest, &v.Count, &v.Failures, &v.Preview); err != nil {
			return nil, err
		}
		items = append(items, v)
	}
	return items, rows.Err()
}

func (s *requestLog) timeline(ctx context.Context, uid int64, thread *string, q recordFilter, after *recordCursor) ([]requestDetail, error) {
	where, args := s.recordRange(uid, q)
	if thread != nil {
		where += " AND thread=?"
		args = append(args, *thread)
	}
	if after != nil {
		where += " AND (started,id)>(?,?)"
		args = append(args, after.Started, after.ID)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id,started,duration,key_id,key_name,tokens,cost,status,kind,preview,model,account,outcome,thread
 FROM requests WHERE `+where+` ORDER BY started,id LIMIT 101`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []requestDetail{}
	for rows.Next() {
		var v requestDetail
		if err := rows.Scan(&v.ID, &v.Started, &v.Duration, &v.KeyID, &v.KeyName, &v.Tokens, &v.Cost, &v.Status, &v.Kind, &v.Preview, &v.Model, &v.Account, &v.Outcome, &v.Thread); err != nil {
			return nil, err
		}
		items = append(items, v)
	}
	return items, rows.Err()
}
