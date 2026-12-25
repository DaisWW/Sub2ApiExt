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
		Message    *recordCursor
	}
	if !decode(w, r, &q) {
		return
	}
	if q.Message != nil && q.View != "requests" ||
		q.Page < 0 || q.Page > 100000 || len(q.User) > 256 || q.UID != nil && *q.UID < 0 ||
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
	case q.View == "messages" && q.UID != nil && *q.UID > 0:
		data, err = s.records.messages(ctx, *q.UID, q.Thread, q.After)
	case q.View == "requests" && q.UID != nil && *q.UID > 0 && q.Message != nil && q.Message.ID > 0 && q.Message.Started > 0 && q.Thread == nil:
		data, err = s.records.messageRequests(ctx, *q.UID, *q.Message, q.After)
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

type messageSummary struct {
	recordCursor
	Count, Success, Failed, Interrupted, Tokens int64
	Cost                                        float64
	Thread, Kind, Preview                       string
}

const messageInput = "kind IN ('user','redacted')"

// Requests finish out of order. The input itself is included, the next input
// in the same turn is excluded, even when both started in the same millisecond.
const messageRange = `r.thread=p.thread AND r.turn=p.turn
 AND (r.started,r.id)>=(p.started,p.id) AND (r.started,r.id)<(p.next_start,p.next_id)`

func (s *requestLog) messages(ctx context.Context, uid int64, thread *string, after *recordCursor) ([]messageSummary, error) {
	where, args := recordScope(uid, s.settings.Load().cutoff(), thread, after)
	// Find the next input before paging. Only materialize requests in the
	// selected turns and time range. Inputs without a turn count themselves.
	rows, err := s.db.QueryContext(ctx, `WITH page AS MATERIALIZED (
 SELECT id,started,thread,turn,
 lead(started,1,9223372036854775807) OVER w next_start,lead(id) OVER w next_id
 FROM requests WHERE `+where+` AND `+messageInput+`
 WINDOW w AS (PARTITION BY thread,turn ORDER BY started,id)
 ORDER BY started,id LIMIT 41
 ), members AS MATERIALIZED (
 SELECT id,started,thread,turn,outcome,tokens,cost FROM requests
 WHERE uid=?1 AND started BETWEEN (SELECT min(started) FROM page) AND (SELECT max(next_start) FROM page)
 AND (thread,turn) IN (SELECT thread,turn FROM page WHERE thread<>'' AND turn<>'')
 UNION ALL
 SELECT m.id,m.started,m.thread,m.turn,m.outcome,m.tokens,m.cost
 FROM page p JOIN requests m ON m.id=p.id WHERE p.thread='' OR p.turn=''
 )
 SELECT p.id,p.started,p.thread,m.kind,m.preview,count(*),
 sum(r.outcome='success'),sum(r.outcome='failed'),sum(r.outcome='interrupted'),sum(r.tokens),sum(r.cost)
 FROM page p JOIN members r ON `+messageRange+`
 JOIN requests m ON m.id=p.id GROUP BY p.id ORDER BY p.started,p.id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []messageSummary{}
	for rows.Next() {
		var m messageSummary
		if err := rows.Scan(&m.ID, &m.Started, &m.Thread, &m.Kind, &m.Preview, &m.Count, &m.Success, &m.Failed, &m.Interrupted, &m.Tokens, &m.Cost); err != nil {
			return nil, err
		}
		items = append(items, m)
	}
	return items, rows.Err()
}

func (s *requestLog) messageRequests(ctx context.Context, uid int64, message recordCursor, after *recordCursor) ([]requestDetail, error) {
	// A purge can free an ID for reuse. Resolve the original input by both
	// cursor fields and find its boundary independently of the detail cursor.
	query := `WITH page AS MATERIALIZED (
 SELECT a.id,a.started,a.thread,a.turn,ifnull(n.started,9223372036854775807) next_start,n.id next_id
 FROM requests a LEFT JOIN requests n ON n.id=(
 SELECT id FROM requests WHERE uid=a.uid AND thread=a.thread AND turn=a.turn
 AND (started,id)>(a.started,a.id) AND ` + messageInput + ` ORDER BY started,id LIMIT 1)
 WHERE a.uid=? AND a.started>=? AND a.id=? AND a.started=? AND a.` + messageInput + `
 ) ` + requestColumns + `
 FROM page p JOIN requests r ON ` + messageRange + `
 WHERE r.uid=?1 AND (r.id=p.id OR (p.thread<>'' AND p.turn<>''))`
	args := []any{uid, s.settings.Load().cutoff(), message.ID, message.Started}
	if after != nil {
		query += " AND (r.started,r.id)>(?,?)"
		args = append(args, after.Started, after.ID)
	}
	return s.requestPage(ctx, query, args)
}

const requestColumns = `SELECT r.id,r.started,r.duration,r.key_id,r.key_name,r.tokens,r.cost,r.status,
 r.kind,r.preview,r.model,r.account,r.outcome,r.thread,r.turn`

func recordScope(uid, cutoff int64, thread *string, after *recordCursor) (string, []any) {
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
	return where, args
}

func (s *requestLog) requestPage(ctx context.Context, query string, args []any) ([]requestDetail, error) {
	rows, err := s.db.QueryContext(ctx, query+" ORDER BY r.started,r.id LIMIT 101", args...)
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
	return items, rows.Err()
}

func (s *requestLog) timeline(ctx context.Context, uid int64, thread *string, after *recordCursor) ([]requestDetail, error) {
	cutoff := s.settings.Load().cutoff()
	where, args := recordScope(uid, cutoff, thread, after)
	items, err := s.requestPage(ctx, requestColumns+" FROM requests r WHERE "+where, args)
	if err != nil {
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
