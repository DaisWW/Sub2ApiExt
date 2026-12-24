package main

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"
)

type recordFilter struct {
	User, Model, Keyword, Outcome string
	Since, Until                  int64
	Page                          int
}

type conversation struct {
	UID                       int64
	Username, Thread, Preview string
	Latest, Count, Failures   int64
}

type requestDetail struct {
	Started, Duration, KeyID, Tokens                      int64
	Status                                                int
	Cost                                                  float64
	Turn, Kind, Preview, Model, Account, KeyName, Outcome string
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
		UID    *int64
		Thread string
	}
	if !decode(w, r, &q) {
		return
	}
	if q.Page < 0 || q.Page > 100000 || len(q.User) > 256 || len(q.Keyword) > 1024 || len(q.Model) > 256 || len(q.Outcome) > 24 || q.Thread != "" && !validID.MatchString(q.Thread) {
		bad(w, 400, "筛选条件无效")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
	defer cancel()
	var data any
	var err error
	if q.UID == nil {
		data, err = s.records.conversations(ctx, q.recordFilter)
	} else {
		data, err = s.records.timeline(ctx, *q.UID, q.Thread, q.Page)
	}
	if err != nil {
		bad(w, 503, "请求记录查询失败，请缩小时间范围")
		return
	}
	jsonReply(w, 200, data)
}

// Filters select conversations. Opening one always returns the full sequence
// within retention, including the requests that did not match the filters.
func (s *requestLog) conversations(ctx context.Context, q recordFilter) ([]conversation, error) {
	where := []string{"started>=?"}
	args := []any{max(s.settings.Load().cutoff(), q.Since)}
	add := func(condition string, values ...any) {
		where = append(where, condition)
		args = append(args, values...)
	}
	if q.Until > 0 {
		add("started<?", q.Until)
	}
	if q.User != "" {
		add("instr(lower(username),lower(?))>0 OR CAST(uid AS TEXT)=?", q.User, strings.TrimPrefix(q.User, "#"))
	}
	if q.Model != "" {
		add("instr(lower(model),lower(?))>0", q.Model)
	}
	if q.Keyword != "" {
		add("instr(lower(preview),lower(?))>0", q.Keyword)
	}
	if q.Outcome != "" {
		add("outcome=?", q.Outcome)
	}
	args = append(args, 40*q.Page)
	rows, err := s.db.QueryContext(ctx, `WITH matched AS NOT MATERIALIZED (
 SELECT * FROM requests WHERE (`+strings.Join(where, ") AND (")+`)
 ), groups AS (
 SELECT uid,thread,username,max(started) latest,count(*) n,sum(outcome IN ('failed','interrupted')) failures
 FROM matched
 GROUP BY uid,thread ORDER BY latest DESC,uid,thread LIMIT 41 OFFSET ?)
 SELECT g.uid,g.thread,g.username,g.latest,g.n,g.failures,
 coalesce((SELECT substr(preview,1,64) FROM matched r WHERE r.uid=g.uid AND r.thread=g.thread AND r.preview<>'' ORDER BY started DESC,id DESC LIMIT 1),'')
 FROM groups g ORDER BY latest DESC,uid,thread`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []conversation{}
	for rows.Next() {
		var v conversation
		if err := rows.Scan(&v.UID, &v.Thread, &v.Username, &v.Latest, &v.Count, &v.Failures, &v.Preview); err != nil {
			return nil, err
		}
		items = append(items, v)
	}
	return items, rows.Err()
}

func (s *requestLog) timeline(ctx context.Context, uid int64, thread string, page int) ([]requestDetail, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT started,duration,key_id,key_name,tokens,cost,status,turn,kind,preview,model,account,outcome
 FROM requests WHERE uid=? AND thread=? AND started>=? ORDER BY started DESC,id DESC LIMIT 101 OFFSET ?`, uid, thread, s.settings.Load().cutoff(), page*100)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []requestDetail{}
	for rows.Next() {
		var v requestDetail
		if err := rows.Scan(&v.Started, &v.Duration, &v.KeyID, &v.KeyName, &v.Tokens, &v.Cost, &v.Status, &v.Turn, &v.Kind, &v.Preview, &v.Model, &v.Account, &v.Outcome); err != nil {
			return nil, err
		}
		items = append(items, v)
	}
	return items, rows.Err()
}
