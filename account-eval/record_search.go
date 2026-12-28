package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/lib/pq"
)

type conversation struct {
	Thread, Preview                              string
	Recent                                       []string
	First, Latest, Count, Failures, Tokens       int64
	LastInput                                    int64
	Cost                                         float64
	UserInputs, Continuations, Redacted, Skipped int64
}

type recordUser struct {
	UID      int64
	Username string
}

type recentConversation struct {
	recordUser
	Thread, Preview             string
	Recent                      []string
	Latest, UserInputs, Threads int64
	First, Count, Tokens        int64
	Cost                        float64
}

type recordCursor struct {
	Started, ID int64
}

type requestDetail struct {
	recordCursor
	Duration, KeyID, Tokens                int64
	Status                                 int
	Cost                                   float64
	Kind, Model, Account, KeyName, Outcome string
}

type turnKey struct{ Thread, Turn string }

type turnSummary struct {
	TurnRequests, TurnFailures int64
	TurnKinds                  map[string]int64
}

type timelineRequest struct {
	requestDetail
	turnKey
	turnSummary
	Preview string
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
	case q.View == "activity" && q.UID == nil:
		data, err = s.records.activity(ctx)
	case q.View == "conversations" && q.UID != nil:
		data, err = s.records.conversations(ctx, *q.UID, q.Page)
	case q.View == "messages" && q.UID != nil && *q.UID > 0:
		data, err = s.records.messages(ctx, *q.UID, q.Thread, q.After)
	case q.View == "requests" && q.UID != nil && *q.UID > 0 && q.Thread == nil &&
		q.Message != nil && q.Message.ID > 0 && q.Message.Started > 0:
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

// Drain and close the result before the caller issues its next query.
// The record database has a single connection.
func readRecords[T any](rows *sql.Rows, scan func(*T) error) ([]T, error) {
	defer rows.Close()
	items := []T{}
	for rows.Next() {
		var item T
		if err := scan(&item); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (s *requestLog) users(ctx context.Context, query string) ([]recordUser, error) {
	query = strings.TrimSpace(query)
	rows, err := s.pg.QueryContext(ctx, `SELECT id,COALESCE(NULLIF(username,''),email) FROM users
 WHERE deleted_at IS NULL AND ($1='' OR strpos(lower(username),lower($1))>0
 OR strpos(lower(email),lower($1))>0 OR id::text=$2) ORDER BY id LIMIT 51`, query, strings.TrimPrefix(query, "#"))
	if err != nil {
		return nil, err
	}
	items, err := readRecords(rows, func(v *recordUser) error {
		return rows.Scan(&v.UID, &v.Username)
	})
	if err != nil {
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

// Sample only stored user text, after limiting the number of conversations.
// The first input gives context even when the last messages are short replies.
const conversationExcerpts = `
 coalesce((SELECT substr(r.preview,1,64) FROM requests r WHERE r.uid=g.uid AND r.thread=g.thread
 AND r.started>=?1 AND r.uid>0 AND r.kind='user' AND r.preview<>'' ORDER BY r.started,r.id LIMIT 1),''),
 (SELECT json_group_array(sample) FROM (
 SELECT substr(r.preview,1,100) sample FROM requests r WHERE r.uid=g.uid AND r.thread=g.thread
 AND r.started>=?1 AND r.uid>0 AND r.kind='user' AND r.preview<>'' ORDER BY r.started DESC,r.id DESC LIMIT 3))`

func (s *requestLog) activity(ctx context.Context) ([]recentConversation, error) {
	rows, err := s.db.QueryContext(ctx, `WITH threads AS (
 SELECT uid,thread,max(started) latest,count(*) inputs FROM requests
 WHERE started>=?1 AND uid>0 AND kind='user' AND preview<>'' GROUP BY uid,thread
 ), people AS (
 SELECT uid,max(latest) active,count(*) total FROM threads GROUP BY uid ORDER BY active DESC,uid LIMIT 20
 ), ranked AS (
 SELECT t.*,p.active,p.total,row_number() OVER (PARTITION BY t.uid ORDER BY t.latest DESC,t.thread) pos
 FROM threads t JOIN people p USING(uid))
 SELECT g.uid,g.thread,g.latest,g.inputs,g.total,min(r.started),count(*),sum(r.tokens),sum(r.cost),`+conversationExcerpts+`
 FROM ranked g JOIN requests r ON r.uid=g.uid AND r.thread=g.thread AND r.started>=?1
 WHERE g.pos<=3 GROUP BY g.uid,g.thread ORDER BY g.active DESC,g.uid,g.pos`, s.settings.Load().cutoff())
	if err != nil {
		return nil, err
	}
	var ids []int64
	items, err := readRecords(rows, func(v *recentConversation) error {
		var samples string
		if err := rows.Scan(&v.UID, &v.Thread, &v.Latest, &v.UserInputs, &v.Threads, &v.First, &v.Count, &v.Tokens, &v.Cost, &v.Preview, &samples); err != nil {
			return err
		}
		if len(ids) == 0 || ids[len(ids)-1] != v.UID {
			ids = append(ids, v.UID)
		}
		return json.Unmarshal([]byte(samples), &v.Recent)
	})
	if err != nil || len(items) == 0 {
		return items, err
	}
	// Resolve all names in one read. Do not surface deleted users or stale names.
	rows, err = s.pg.QueryContext(ctx, `SELECT id,COALESCE(NULLIF(username,''),email)
 FROM users WHERE deleted_at IS NULL AND id=ANY($1)`, pq.Array(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names := make(map[int64]string)
	for rows.Next() {
		var u recordUser
		if err := rows.Scan(&u.UID, &u.Username); err != nil {
			return nil, err
		}
		names[u.UID] = u.Username
	}
	visible := items[:0]
	for _, item := range items {
		if name, ok := names[item.UID]; ok {
			item.Username = name
			visible = append(visible, item)
		}
	}
	return visible, rows.Err()
}

func (s *requestLog) conversations(ctx context.Context, uid int64, page int) ([]conversation, error) {
	rows, err := s.db.QueryContext(ctx, `WITH matched AS NOT MATERIALIZED (
 SELECT * FROM requests WHERE uid=?2 AND started>=?1
 ), groups AS (
 SELECT uid,thread,min(started) first,max(started) latest,count(*) n,sum(outcome IN ('failed','interrupted')) failures,
 max(CASE WHEN kind='user' AND preview<>'' THEN started ELSE 0 END) last_input,
 sum(tokens) tokens,sum(cost) cost,
 sum(kind='user') user_inputs,sum(kind='continuation') continuations,sum(kind='redacted') redacted,
 sum(kind='skipped' OR kind LIKE 'skipped_%') skipped
 FROM matched GROUP BY thread ORDER BY last_input DESC,latest DESC,thread LIMIT 41 OFFSET ?)
 SELECT g.thread,g.first,g.latest,g.last_input,g.n,g.failures,g.tokens,g.cost,g.user_inputs,g.continuations,g.redacted,g.skipped,`+conversationExcerpts+`
 FROM groups g ORDER BY g.last_input DESC,g.latest DESC,g.thread`, s.settings.Load().cutoff(), uid, page*40)
	if err != nil {
		return nil, err
	}
	return readRecords(rows, func(v *conversation) error {
		var samples string
		if err := rows.Scan(&v.Thread, &v.First, &v.Latest, &v.LastInput, &v.Count, &v.Failures, &v.Tokens, &v.Cost, &v.UserInputs, &v.Continuations, &v.Redacted, &v.Skipped, &v.Preview, &samples); err != nil {
			return err
		}
		return json.Unmarshal([]byte(samples), &v.Recent)
	})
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
	return readRecords(rows, func(m *messageSummary) error {
		return rows.Scan(&m.ID, &m.Started, &m.Thread, &m.Kind, &m.Preview, &m.Count, &m.Success, &m.Failed, &m.Interrupted, &m.Tokens, &m.Cost)
	})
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
	rows, err := s.db.QueryContext(ctx, query+requestOrder, args...)
	if err != nil {
		return nil, err
	}
	return readRecords(rows, func(v *requestDetail) error {
		return v.scan(rows)
	})
}

const requestColumns = `SELECT r.id,r.started,r.duration,r.key_id,r.key_name,r.tokens,r.cost,r.status,
 r.kind,r.model,r.account,r.outcome`

const requestOrder = " ORDER BY r.started,r.id LIMIT 101"

func (r *requestDetail) scan(rows *sql.Rows, extra ...any) error {
	fields := []any{&r.ID, &r.Started, &r.Duration, &r.KeyID, &r.KeyName, &r.Tokens, &r.Cost, &r.Status,
		&r.Kind, &r.Model, &r.Account, &r.Outcome}
	return rows.Scan(append(fields, extra...)...)
}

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

func (s *requestLog) timeline(ctx context.Context, uid int64, thread *string, after *recordCursor) ([]timelineRequest, error) {
	cutoff := s.settings.Load().cutoff()
	where, args := recordScope(uid, cutoff, thread, after)
	query := requestColumns + ",r.preview,r.thread,r.turn FROM requests r WHERE " + where + requestOrder
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	items, err := readRecords(rows, func(v *timelineRequest) error {
		return v.scan(rows, &v.Preview, &v.Thread, &v.Turn)
	})
	if err != nil {
		return nil, err
	}
	if err := s.addTurnSummaries(ctx, uid, cutoff, items); err != nil {
		return nil, err
	}
	return items, nil
}

// Use the page to select turns, then count each turn across the retention window.
func (s *requestLog) addTurnSummaries(ctx context.Context, uid, cutoff int64, items []timelineRequest) error {
	totals := make(map[turnKey]turnSummary)
	args := []any{uid, cutoff}
	for i := range items {
		key := items[i].turnKey
		if _, seen := totals[key]; key.Turn == "" || seen {
			continue
		}
		totals[key] = turnSummary{TurnKinds: make(map[string]int64)}
		args = append(args, key.Thread, key.Turn)
	}
	if len(totals) == 0 {
		return nil
	}
	// With a single turn the two IDs are constant. Group only by kind.
	scope := "thread=? AND turn=? GROUP BY kind"
	if len(totals) > 1 {
		scope = "(thread,turn) IN (VALUES (?,?)" + strings.Repeat(",(?,?)", len(totals)-1) + ") GROUP BY thread,turn,kind"
	}
	rows, err := s.db.QueryContext(ctx, `SELECT thread,turn,kind,count(*),sum(outcome IN ('failed','interrupted'))
 FROM requests WHERE uid=? AND started>=? AND `+scope, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key turnKey
		var kind string
		var count, failures int64
		if err := rows.Scan(&key.Thread, &key.Turn, &kind, &count, &failures); err != nil {
			return err
		}
		total := totals[key]
		total.TurnRequests += count
		total.TurnFailures += failures
		total.TurnKinds[kind] = count
		totals[key] = total
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i := range items {
		items[i].turnSummary = totals[items[i].turnKey]
	}
	return nil
}
