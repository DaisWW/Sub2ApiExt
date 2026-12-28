package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func seedConversations(t *testing.T, s *requestLog) {
	t.Helper()
	for i, row := range []struct {
		id                                  int
		name, thread, kind, prompt, outcome string
		status                              int
	}{
		{1, "林一", "a", "user", "帮我看一下登录为什么慢", "success", 200},
		{2, "陈思", "a", "user", "整理今天的测试报告", "success", 200},
		{1, "林一", "b", "user", "把报表改成按周显示", "interrupted", 200},
		{1, "林一", "a", "continuation", "", "success", 200},
		{1, "林一", "a", "user", "先只改缓存，别动数据库", "failed", 429},
		{1, "林一", "a", "user", "再测一下冷启动", "success", 200},
		{1, "林一", "a", "skipped", "", "success", 200},
	} {
		_, err := s.db.ExecContext(context.Background(), `INSERT INTO requests VALUES(NULL,?,NULL,?,?,2,'工作',?,'',?,?,'gpt-6.3','通用渠道',1250,0.023,?,?,1204,NULL)`, time.Now().Add(time.Duration(i-7)*time.Minute).UnixMilli(), row.id, row.name, strings.Repeat(row.thread, 32), row.kind, row.prompt, row.outcome, row.status)
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestConversationRetentionAndSearch(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	open := func() *requestLog {
		s, err := openRecords(ctx, dir+"/r.db", dir+"/r.sock", nil)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	if cfg := s.settings.Load(); cfg.enabled || cfg.days != 7 {
		t.Fatal("unsafe initial settings")
	}
	seedConversations(t, s)
	items, err := s.timeline(ctx, 1, nil, nil)
	if err != nil || len(items) != 6 || items[0].Preview != "帮我看一下登录为什么慢" || items[1].Thread != strings.Repeat("b", 32) || items[4].Preview != "再测一下冷启动" {
		t.Fatalf("user chronology: %+v %v", items, err)
	}
	thread := strings.Repeat("a", 32)
	filtered, err := s.timeline(ctx, 1, &thread, nil)
	if err != nil || len(filtered) != 5 || filtered[1].Kind != "continuation" {
		t.Fatalf("thread isolation: %+v %v", filtered, err)
	}
	conversations, err := s.conversations(ctx, 1, 0)
	if err != nil || len(conversations) != 2 || conversations[0].Thread != thread || conversations[0].Count != 5 ||
		conversations[0].Preview != items[0].Preview || strings.Join(conversations[0].Recent, "|") != "再测一下冷启动|先只改缓存，别动数据库|帮我看一下登录为什么慢" ||
		conversations[0].First != items[0].Started || conversations[0].LastInput != items[4].Started || conversations[0].Latest != items[5].Started || conversations[0].Failures != 1 ||
		conversations[0].Tokens != 6250 || math.Abs(conversations[0].Cost-0.115) > 1e-9 || conversations[0].UserInputs != 3 ||
		conversations[0].Continuations != 1 || conversations[0].Skipped != 1 {
		t.Fatalf("conversation summary: %+v %v", conversations, err)
	}
	if err = s.configure(ctx, true, 0); err == nil {
		t.Fatal("invalid retention accepted")
	}
	if err = s.configure(ctx, true, 2); err != nil {
		t.Fatal(err)
	}
	s.close()
	s = open()
	defer s.close()
	if cfg := s.settings.Load(); !cfg.enabled || cfg.days != 2 {
		t.Fatal("settings lost")
	}
	if _, err = s.db.ExecContext(ctx, "UPDATE requests SET started=? WHERE uid=2", time.Now().Add(-49*time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if items, err = s.timeline(ctx, 2, nil, nil); err != nil || len(items) != 0 {
		t.Fatalf("expired visible: %+v %v", items, err)
	}
	if conversations, err = s.conversations(ctx, 2, 0); err != nil || len(conversations) != 0 {
		t.Fatalf("expired conversation visible: %+v %v", conversations, err)
	}
	if err = s.configure(ctx, false, 7); err != nil {
		t.Fatal(err)
	}
	if items, err = s.timeline(ctx, 2, nil, nil); err != nil || len(items) != 0 {
		t.Errorf("extending retention recovered expired inputs: %+v %v", items, err)
	}
	if err = s.purge(ctx); err != nil {
		t.Fatal(err)
	}
	var n int
	if err = s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM requests").Scan(&n); err != nil || n != 6 {
		t.Fatalf("purge: %d %v", n, err)
	}
	if err = s.configure(ctx, true, 7); err != nil {
		t.Fatal(err)
	}
	old := incomingRecord{Started: time.Now().Add(-time.Minute).UnixMilli(), Outcome: "success"}
	if _, err = s.save(ctx, []incomingRecord{old}); err != nil {
		t.Fatal(err)
	}
	if err = s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM requests").Scan(&n); err != nil || n != 6 {
		t.Fatalf("queued input survived toggle: %d %v", n, err)
	}
}

func TestRecordTimelineCursorAndUnknownThread(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := openRecords(ctx, dir+"/r.db", dir+"/r.sock", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	now := time.Now().UnixMilli()
	const insert = `INSERT INTO requests VALUES(NULL,?,NULL,7,'同名',2,'工作',?,'','user',?,'gpt','渠道',2,0,'success',200,1,NULL)`
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for i := 0; i < 203; i++ {
		thread := ""
		if i < 202 {
			thread = strings.Repeat(string(rune('a'+i%2)), 32)
		}
		if _, err := tx.ExecContext(ctx, insert, now, thread, fmt.Sprint(i)); err != nil {
			t.Fatal(err)
		}
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var after *recordCursor
	seen := map[int64]bool{}
	for page := 0; page < 3; page++ {
		items, err := s.timeline(ctx, 7, nil, after)
		if err != nil {
			t.Fatal(err)
		}
		n := min(100, len(items))
		for _, item := range items[:n] {
			if seen[item.ID] || after != nil && (item.Started < after.Started || item.Started == after.Started && item.ID <= after.ID) {
				t.Fatalf("duplicate or unordered cursor: %+v", item)
			}
			seen[item.ID] = true
			after = &recordCursor{Started: item.Started, ID: item.ID}
		}
		if page == 0 {
			if _, err := s.db.ExecContext(ctx, insert, now, strings.Repeat("a", 32), "arrived while paging"); err != nil {
				t.Fatal(err)
			}
		}
	}
	if len(seen) != 204 {
		t.Fatalf("paging lost requests: %d", len(seen))
	}
	thread := ""
	items, err := s.timeline(ctx, 7, &thread, nil)
	if err != nil || len(items) != 1 || items[0].Preview != "202" {
		t.Fatalf("empty thread must stay separate from all threads: %+v %v", items, err)
	}
	items, err = s.timeline(ctx, 8, nil, nil)
	if err != nil || len(items) != 0 {
		t.Fatalf("user isolation: %+v %v", items, err)
	}
}

func TestRecordTimelineCountsRequestsByThreadAndTurn(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := openRecords(ctx, dir+"/r.db", dir+"/r.sock", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()

	now := time.Now().UnixMilli()
	const insert = `INSERT INTO requests(started,uid,username,key_id,key_name,thread,turn,kind,preview,model,account,tokens,cost,outcome,status,duration)
	 VALUES(?,7,'用户',2,'工作',?,?,?,?,'gpt','渠道',2,0,?,200,1)`
	entries := []struct {
		thread, turn, kind, preview, outcome string
	}{
		{"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "same-turn", "user", "a1", "success"},
		{"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "same-turn", "skipped_too_large", "a2", "failed"},
		{"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "same-turn", "continuation", "a3", "interrupted"},
		{"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "same-turn", "user", "b1", "success"},
		{"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "same-turn", "redacted", "b2", "success"},
		{"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "other-turn", "user", "a4", "success"},
		{"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "", "user", "a5", "success"},
	}
	for _, entry := range entries {
		if _, err := s.db.ExecContext(ctx, insert, now, entry.thread, entry.turn, entry.kind, entry.preview, entry.outcome); err != nil {
			t.Fatal(err)
		}
	}

	items, err := s.timeline(ctx, 7, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][2]int64{
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa/same-turn":  {3, 2},
		"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb/same-turn":  {2, 0},
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa/other-turn": {1, 0},
	}
	seen := map[string]bool{}
	for _, item := range items {
		if item.Turn == "" {
			if item.TurnRequests != 0 || item.TurnFailures != 0 {
				t.Fatalf("request without turn was grouped: %+v", item)
			}
			continue
		}
		key := item.Thread + "/" + item.Turn
		if got := [2]int64{item.TurnRequests, item.TurnFailures}; got != want[key] {
			t.Errorf("%s counts = %v, want %v", key, got, want[key])
		}
		if key == "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa/same-turn" &&
			(item.TurnKinds["user"] != 1 || item.TurnKinds["continuation"] != 1 || item.TurnKinds["skipped_too_large"] != 1) {
			t.Errorf("turn categories were not summarized: %+v", item.TurnKinds)
		}
		seen[key] = true
	}
	for key := range want {
		if !seen[key] {
			t.Errorf("missing turn group: %s", key)
		}
	}

	thread := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	items, err = s.timeline(ctx, 7, &thread, nil)
	if err != nil || len(items) != 2 || items[0].TurnRequests != 2 || items[0].TurnFailures != 0 {
		t.Fatalf("selected conversation counts were mixed: %+v %v", items, err)
	}

	for i := 0; i < 105; i++ {
		if _, err := s.db.ExecContext(ctx, insert, now+1000, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "many-turn", "user", fmt.Sprint(i), "success"); err != nil {
			t.Fatal(err)
		}
	}
	items, err = s.timeline(ctx, 7, nil, nil)
	if err != nil || len(items) != 101 || items[99].Turn != "many-turn" || items[99].TurnRequests != 105 {
		t.Fatalf("first page did not include the full turn total: %+v %v", items, err)
	}
	after := recordCursor{Started: items[99].Started, ID: items[99].ID}
	items, err = s.timeline(ctx, 7, nil, &after)
	if err != nil || len(items) != 12 || items[0].Turn != "many-turn" || items[0].TurnRequests != 105 {
		t.Fatalf("later page did not include the full turn total: %+v %v", items, err)
	}
}

func TestRecordMessages(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := openRecords(ctx, dir+"/r.db", dir+"/r.sock", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	now := time.Now().UnixMilli()
	a, b := strings.Repeat("a", 32), strings.Repeat("b", 32)
	add := func(start int64, uid int, thread, turn, kind, preview, outcome string) int64 {
		t.Helper()
		res, err := s.db.ExecContext(ctx, `INSERT INTO requests VALUES(NULL,?,NULL,?,'',2,'',?,?,?,?,'','',3,0.1,?,200,1,NULL)`,
			start, uid, thread, turn, kind, preview, outcome)
		if err != nil {
			t.Fatal(err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	expired := add(now-8*86400000, 7, a, "t", "user", "expired", "success")
	add(now-1, 7, a, "t", "skipped", "", "failed")
	// The first input finished after the follow-up and has a larger ID.
	second := add(now+1, 7, a, "t", "user", "same", "interrupted")
	first := add(now, 7, a, "t", "user", "same", "success")
	other := add(now, 7, b, "t", "user", "other", "success")
	add(now, 8, a, "t", "user", "private", "success")
	orphan := add(now, 7, a, "another", "continuation", "", "failed")
	add(now, 7, a, "t", "skipped_too_large", "", "failed")
	add(now+1, 7, a, "t", "continuation", "", "success")
	hidden := add(now+1, 7, a, "t", "redacted", "", "success")
	add(now+1, 7, a, "t", "continuation", "", "unknown")
	add(now+1, 7, a, "", "user", "no turn", "success")
	add(now+1, 7, a, "", "continuation", "", "success")
	add(now+1, 7, "", "t", "user", "no thread", "success")
	add(now+1, 7, "", "t", "continuation", "", "success")

	items, err := s.messages(ctx, 7, nil, nil)
	if err != nil || len(items) != 6 || items[0].ID != first || items[1].ID != other || items[2].ID != second ||
		items[3].ID != hidden || items[3].Kind != "redacted" || items[3].Preview != "" {
		t.Fatalf("input ordering: %+v %v", items, err)
	}
	for i, count := range []int64{2, 1, 2, 2, 1, 1} {
		m := items[i]
		if m.Count != count || m.Tokens != count*3 || math.Abs(m.Cost-float64(count)*0.1) > 1e-9 {
			t.Errorf("wrong totals: %+v", m)
		}
		details, err := s.messageRequests(ctx, 7, m.recordCursor, nil)
		if err != nil || int64(len(details)) != count || details[0].ID != m.ID {
			t.Fatalf("wrong members for %d: %+v %v", i, details, err)
		}
	}
	if items[0].Failed != 1 || items[0].Success != 1 || items[2].Interrupted != 1 || items[3].Success != 1 {
		t.Fatalf("mixed outcomes: %+v", items)
	}
	for _, anchor := range []recordCursor{{Started: now - 8*86400000, ID: expired}, {Started: now, ID: orphan}} {
		if details, err := s.messageRequests(ctx, 7, anchor, nil); err != nil || len(details) != 0 {
			t.Fatalf("invalid anchor %+v: %+v %v", anchor, details, err)
		}
	}
	filtered, err := s.messages(ctx, 7, &b, nil)
	if err != nil || len(filtered) != 1 || filtered[0].ID != other || filtered[0].Count != 1 {
		t.Fatalf("wrong thread: %+v %v", filtered, err)
	}
	if details, err := s.messageRequests(ctx, 8, items[0].recordCursor, nil); err != nil || len(details) != 0 {
		t.Fatalf("cross-user details: %+v %v", details, err)
	}
}

func TestRecordMessageAfterPurge(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := openRecords(ctx, dir+"/r.db", dir+"/r.sock", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	const insert = `INSERT INTO requests VALUES(NULL,?,NULL,7,'',0,'','','','user',?,'','',1,0,'success',200,1,NULL)`
	now := time.Now().UnixMilli()
	if _, err := s.db.ExecContext(ctx, insert, now-48*3600000, "old"); err != nil {
		t.Fatal(err)
	}
	items, err := s.messages(ctx, 7, nil, nil)
	if err != nil || len(items) != 1 {
		t.Fatalf("missing input: %+v %v", items, err)
	}
	m := items[0]
	if err := s.configure(ctx, false, 1); err != nil {
		t.Fatal(err)
	}
	if err := s.purge(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, insert, now, "new"); err != nil {
		t.Fatal(err)
	}
	if details, err := s.messageRequests(ctx, 7, m.recordCursor, nil); err != nil || len(details) != 0 {
		t.Fatalf("expired input returned another message: %+v %v", details, err)
	}
}

func TestRecordMessagePaging(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := openRecords(ctx, dir+"/r.db", dir+"/r.sock", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	thread := strings.Repeat("a", 32)
	_, err = s.db.ExecContext(ctx, `WITH RECURSIVE seq(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM seq WHERE i<450)
 INSERT INTO requests SELECT i,?,NULL,7,'',0,'',?,'t',
 CASE WHEN i BETWEEN 301 AND 340 OR i=450 THEN 'user' ELSE 'skipped' END,
 '', '', '',1,0,'success',200,1,NULL FROM seq`, time.Now().UnixMilli(), thread)
	if err != nil {
		t.Fatal(err)
	}
	items, err := s.messages(ctx, 7, &thread, nil)
	if err != nil || len(items) != 41 || items[0].ID != 301 || items[39].Count != 110 {
		t.Fatalf("wrong message page: %+v %v", items, err)
	}
	m := items[39]
	items, err = s.messages(ctx, 7, &thread, &m.recordCursor)
	if err != nil || len(items) != 1 || items[0].ID != 450 || items[0].Count != 1 {
		t.Fatalf("next input: %+v %v", items, err)
	}
	details, err := s.messageRequests(ctx, 7, m.recordCursor, nil)
	if err != nil || len(details) != 101 || details[0].ID != 340 {
		t.Fatalf("first detail page: %d %v", len(details), err)
	}
	details, err = s.messageRequests(ctx, 7, m.recordCursor, &recordCursor{Started: details[99].Started, ID: details[99].ID})
	if err != nil || len(details) != 10 || details[0].ID != 440 || details[9].ID != 449 {
		t.Fatalf("last detail page: %+v %v", details, err)
	}
	// A late owner lookup can insert a new message before an existing detail cursor.
	if _, err := s.db.ExecContext(ctx, "UPDATE requests SET kind='redacted' WHERE id=400"); err != nil {
		t.Fatal(err)
	}
	details, err = s.messageRequests(ctx, 7, m.recordCursor, &recordCursor{Started: m.Started, ID: 439})
	if err != nil || len(details) != 0 {
		t.Fatalf("cursor escaped the updated boundary: %+v %v", details, err)
	}
}

func TestRecordAdmin(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		role := "user"
		if r.Header.Get("Authorization") == "Bearer admin-test" {
			role = "admin"
		}
		fmt.Fprintf(w, `{"code":0,"data":{"role":%q,"id":5,"status":"active"}}`, role)
	}))
	defer up.Close()
	dir := t.TempDir()
	s, err := openRecords(context.Background(), dir+"/r.db", dir+"/r.sock", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	seedConversations(t, s)
	h := (&Server{records: s, gateway: &Gateway{base: up.URL, client: up.Client()}}).handler()
	request := func(method, path, who, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/account-eval/api/records"+path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+who)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	for _, tc := range []struct {
		method, path, who, body string
		want                    int
	}{
		{"GET", "", "user-test", "", 403},
		{"PUT", "", "user-test", `{"enabled":true,"days":5}`, 403},
		{"POST", "/search", "user-test", `{"View":"users"}`, 403},
		{"POST", "/search", "user-test", `{"View":"activity"}`, 403},
		{"PUT", "", "admin-test", `{"days":5}`, 400},
		{"PUT", "", "admin-test", `{"enabled":true,"days":0}`, 400},
		{"PUT", "", "admin-test", `{"enabled":true,"days":91}`, 400},
		{"PUT", "", "admin-test", `{"enabled":false,"days":12}`, 200},
		{"POST", "/search", "admin-test", `{"Thread":"bad","UID":1}`, 400},
		{"POST", "/search", "admin-test", `{"View":"conversations","UID":1}`, 200},
		{"POST", "/search", "admin-test", `{"UID":1}`, 200},
		{"POST", "/search", "user-test", `{"View":"messages","UID":1}`, 403},
		{"POST", "/search", "admin-test", `{"View":"messages","UID":0}`, 400},
		{"POST", "/search", "user-test", `{"View":"requests","UID":1,"Message":{"ID":1,"Started":1}}`, 403},
		{"POST", "/search", "admin-test", `{"UID":1,"Message":{"ID":1,"Started":1}}`, 400},
		{"POST", "/search", "admin-test", `{"View":"requests","UID":1,"Message":{"ID":1}}`, 400},
		{"POST", "/search", "admin-test", `{"View":"requests","UID":1}`, 400},
		{"POST", "/search", "admin-test", `{"View":"requests","UID":0,"Message":{"ID":1,"Started":1}}`, 400},
		{"POST", "/search", "admin-test", `{"UID":-1}`, 400},
		{"POST", "/search", "admin-test", `{"UID":1,"Since":20,"Until":10}`, 400},
		{"POST", "/search", "admin-test", `{"UID":1,"After":{"Started":1,"ID":0}}`, 400},
		{"POST", "/search", "admin-test", `{"View":"users","Keyword":"unused"}`, 400},
		{"POST", "/search", "admin-test", "{}", 400},
	} {
		w := request(tc.method, tc.path, tc.who, tc.body)
		if w.Code != tc.want || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s %d %s", tc.path, w.Code, w.Body)
		}
	}
	w := request("POST", "/search", "admin-test", `{"View":"messages","UID":1}`)
	var messages []recordCursor
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &messages) != nil || len(messages) != 4 {
		t.Fatalf("message list: %d %s", w.Code, w.Body)
	}
	m := messages[0]
	w = request("POST", "/search", "admin-test", fmt.Sprintf(`{"View":"requests","UID":1,"Message":{"Started":%d,"ID":%d}}`, m.Started, m.ID))
	var details []map[string]any
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &details) != nil || len(details) != 1 ||
		details[0]["ID"] != float64(m.ID) || details[0]["Started"] != float64(m.Started) ||
		details[0]["Outcome"] != "success" || details[0]["Tokens"] != float64(1250) {
		t.Fatalf("message details: %d %s", w.Code, w.Body)
	}
	for _, field := range []string{"Preview", "Thread", "Turn", "TurnRequests", "TurnFailures", "TurnKinds"} {
		if _, ok := details[0][field]; ok {
			t.Errorf("message detail repeats timeline field %s", field)
		}
	}
}

func testRecordDirectory(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("EVAL_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("requires isolated PostgreSQL")
	}
	pg, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pg.Close() })
	pg.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = pg.ExecContext(ctx, `CREATE TEMP TABLE users(id bigint,username text,email text,deleted_at timestamptz);
 INSERT INTO users VALUES(1,'林一','lin@example.test',NULL),(2,'陈思','chen@example.test',NULL),
 (3,'','visitor@example.test',NULL),(4,'已删除','deleted@example.test',now());
 SET default_transaction_read_only=on;`)
	if err != nil {
		t.Fatal(err)
	}
	return pg
}

func TestRecordUserDirectory(t *testing.T) {
	pg := testRecordDirectory(t)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"code":0,"data":{"role":"admin","id":5,"status":"active"}}`)
	}))
	defer up.Close()
	ctx := context.Background()
	dir := t.TempDir()
	s, err := openRecords(ctx, dir+"/r.db", dir+"/r.sock", pg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	h := (&Server{records: s, gateway: &Gateway{base: up.URL, client: up.Client()}}).handler()
	search := func(query string, want ...int64) {
		t.Helper()
		r := httptest.NewRequest("POST", "/account-eval/api/records/search", strings.NewReader(fmt.Sprintf(`{"View":"users","User":%q}`, query)))
		r.Header.Set("Authorization", "Bearer admin-test")
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		var users []recordUser
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &users) != nil || len(users) != len(want) {
			t.Fatalf("directory %q: %d %s", query, w.Code, w.Body)
		}
		for i, uid := range want {
			if users[i].UID != uid || uid == 3 && users[i].Username != "visitor@example.test" {
				t.Fatalf("directory %q: %+v", query, users)
			}
		}
	}
	// No records and sampling disabled must still expose the live user directory.
	search("", 1, 2, 3)
	for _, query := range []string{"林", "#1", "1", " LIN@ "} {
		search(query, 1)
	}
	search("missing")
	search("已删除")
	search("%' OR 1=1 --")
	seedConversations(t, s)
	if _, err := s.db.ExecContext(ctx, `INSERT INTO requests SELECT NULL,started,NULL,0,'',key_id,key_name,'','','unassigned','',model,account,tokens,cost,outcome,status,duration,NULL FROM requests LIMIT 1`); err != nil {
		t.Fatal(err)
	}
	search("", 0, 1, 2, 3)
	search("未识别", 0)
	search("#0", 0)
	r := httptest.NewRequest("POST", "/account-eval/api/records/search", strings.NewReader(`{"View":"activity"}`))
	r.Header.Set("Authorization", "Bearer admin-test")
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	var recent []struct {
		UID, Threads, UserInputs     int64
		First, Latest, Count, Tokens int64
		Cost                         float64
		Username, Preview            string
		Recent                       []string
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &recent) != nil || len(recent) != 3 ||
		recent[0].Username != "林一" || recent[0].Threads != 2 || recent[0].UserInputs != 3 ||
		recent[0].Preview != "帮我看一下登录为什么慢" || len(recent[0].Recent) != 3 || recent[0].Recent[0] != "再测一下冷启动" ||
		recent[1].UID != 1 || recent[2].UID != 2 || recent[2].Preview != "整理今天的测试报告" {
		t.Fatalf("recent conversations: %d %s", w.Code, w.Body)
	}
	// Activity is ranked by visible inputs, but billing includes every request.
	groups, err := s.conversations(ctx, 1, 0)
	if err != nil || len(groups) != 2 || recent[0].First != groups[0].First || recent[0].Latest != groups[0].LastInput ||
		recent[0].Count != 5 || recent[0].Tokens != 6250 || math.Abs(recent[0].Cost-0.115) > 1e-9 || recent[2].Count != 1 {
		t.Fatalf("activity mixed request totals or dates: %+v %v", recent, err)
	}
	now := time.Now().UnixMilli()
	for i, uid := range []int{1, 1, 1, 1, 4, 0, 3} {
		started := now
		if uid == 3 {
			started -= 8 * 24 * 3600000
		}
		if _, err := s.db.ExecContext(ctx, `INSERT INTO requests VALUES(NULL,?,NULL,?,'旧名',1,'',?,'','user',?,'','',0,0,'success',200,1,NULL)`,
			started, uid, fmt.Sprintf("%032x", i), fmt.Sprint(i)); err != nil {
			t.Fatal(err)
		}
	}
	items, err := s.activity(ctx)
	if err != nil || len(items) != 4 || items[0].Threads != 6 || items[2].UID != 1 || items[3].UID != 2 {
		t.Fatalf("activity limits or directory isolation: %+v %v", items, err)
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE requests SET started=? WHERE uid=0", time.Now().Add(-8*24*time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	search("", 1, 2, 3)
	search("#0")
}

func testOwnerDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("EVAL_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("requires isolated PostgreSQL")
	}
	pg, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pg.Close() })
	pg.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	_, err = pg.ExecContext(ctx, `CREATE TEMP TABLE users(id bigint,username text);
 CREATE TEMP TABLE api_keys(id bigint,user_id bigint,name text);
 CREATE TEMP TABLE accounts(id bigint,name text);
 CREATE TEMP TABLE usage_logs(request_id text,user_id bigint,api_key_id bigint,account_id bigint,model text,input_tokens bigint,output_tokens bigint,actual_cost numeric,created_at timestamptz);
 CREATE TEMP TABLE ops_error_logs(client_request_id text,user_id bigint,api_key_id bigint,account_id bigint,model text,created_at timestamptz);
 INSERT INTO users VALUES(1,'A'),(2,'B');
 INSERT INTO accounts VALUES(5,'alpha');
 INSERT INTO api_keys VALUES(3,1,'one'),(4,2,'two');
 INSERT INTO usage_logs VALUES('client:00000000-0000-0000-0000-000000000001',1,3,5,'gpt',20,3,0.1,now());
 INSERT INTO ops_error_logs VALUES('00000000-0000-0000-0000-000000000001',1,3,5,'retry',now()),('00000000-0000-0000-0000-000000000002',2,4,5,'failed',now());
 INSERT INTO ops_error_logs VALUES('00000000-0000-0000-0000-000000000004',1,3,5,'x',now()),('00000000-0000-0000-0000-000000000004',2,4,5,'y',now());
 SET default_transaction_read_only=on;`)
	if err != nil {
		t.Fatal(err)
	}
	return pg
}

// Stop the workers so these checks can advance the schedule without sleeping.
func openOwnerTestLog(t *testing.T, path string, pg *sql.DB) *requestLog {
	t.Helper()
	s, err := openRecords(context.Background(), path, path+".sock", pg)
	if err != nil {
		t.Fatal(err)
	}
	s.stop()
	s.workers.Wait()
	return s
}

func TestDelayedOwnerSchedule(t *testing.T) {
	ctx := context.Background()
	pg := testOwnerDB(t)
	s := openOwnerTestLog(t, t.TempDir()+"/r.db", pg)
	defer s.close()
	if err := s.configure(ctx, true, 7); err != nil {
		t.Fatal(err)
	}
	start := time.Now().UnixMilli()
	const id = "00000000-0000-0000-0000-000000000007"
	const conflict = "00000000-0000-0000-0000-000000000004"
	const thread = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	input := incomingRecord{ID: id, Started: start, Duration: 45000, Thread: thread, Turn: thread, Preview: "original", Kind: "user", Outcome: "interrupted", Status: 200, retried: true}
	end := start + input.Duration
	duplicate, ambiguous, missing := input, input, input
	duplicate.Preview = "duplicate"
	ambiguous.ID, missing.ID = conflict, ""
	if _, err := s.save(ctx, []incomingRecord{input, duplicate, ambiguous, missing}); err != nil {
		t.Fatal(err)
	}
	check := func(at int64, want int) {
		t.Helper()
		batch, err := s.dueOwners(ctx, end+at, s.settings.Load().cutoff())
		if err != nil || len(batch) != want {
			t.Fatalf("at %dms due=%d, want %d: %v", at, len(batch), want, err)
		}
	}
	for _, at := range []int64{10000, 30000, 120000} {
		check(at-1, 0)
		check(at, 2)
		items, err := s.timeline(ctx, 0, nil, nil)
		if err != nil || len(items) != 3 {
			t.Fatalf("unexpected unassigned rows: %d %v", len(items), err)
		}
		for _, item := range items {
			if item.Thread != "" || item.Turn != "" || item.Preview != "" {
				t.Fatal("unconfirmed input persisted")
			}
		}
		if at == 120000 {
			if _, err := pg.ExecContext(ctx, `INSERT INTO usage_logs VALUES('client:00000000-0000-0000-0000-000000000007',2,4,5,'late',40,2,0.2,now())`); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.resolveOwners(ctx, end+at); err != nil {
			t.Fatal(err)
		}
	}
	check(300000, 0)
	if len(s.pendingInputs) != 0 {
		t.Fatal("completed or exhausted preview retained")
	}
	items, err := s.timeline(ctx, 2, nil, nil)
	if err != nil || len(items) != 1 || items[0].Preview != "original" || items[0].Turn != thread || items[0].Started != start || items[0].Outcome != "interrupted" || items[0].Cost != 0.2 {
		t.Fatal("late match changed input, identity, outcome or cost")
	}
	items, err = s.timeline(ctx, 0, nil, nil)
	if err != nil || len(items) != 2 {
		t.Fatal("conflict or missing request ID was assigned")
	}
}

func TestOwnerCacheLimitAndDisable(t *testing.T) {
	ctx := context.Background()
	pg := testOwnerDB(t)
	s := openOwnerTestLog(t, t.TempDir()+"/r.db", pg)
	defer s.close()
	if err := s.configure(ctx, true, 7); err != nil {
		t.Fatal(err)
	}
	start := time.Now().UnixMilli()
	batch := make([]incomingRecord, maxPendingInputs+1)
	for i := range batch {
		batch[i] = incomingRecord{ID: fmt.Sprintf("10000000-0000-0000-0000-%012d", i), Started: start, Kind: "user", Preview: "volatile", Outcome: "interrupted", retried: true}
	}
	last := batch[len(batch)-1].ID
	if _, err := s.save(ctx, batch); err != nil {
		t.Fatal(err)
	}
	if len(s.pendingInputs) != maxPendingInputs {
		t.Fatal("input cache did not respect capacity")
	}
	if err := s.configure(ctx, false, 7); err != nil {
		t.Fatal(err)
	}
	if len(s.pendingInputs) != 0 {
		t.Fatal("disable retained private inputs")
	}
	if _, err := pg.ExecContext(ctx, `INSERT INTO usage_logs VALUES($1,1,3,5,'delayed',1,2,0.1,now())`, "client:"+last); err != nil {
		t.Fatal(err)
	}
	if err := s.resolveOwners(ctx, start+120000); err != nil {
		t.Fatal(err)
	}
	due, err := s.dueOwners(ctx, start+120000, s.settings.Load().cutoff())
	if err != nil || len(due) != ownerBatchSize || due[0].id != batch[0].ID {
		t.Fatal("disabled retry moved the queue or ignored batch limit")
	}
	if err := s.configure(ctx, true, 7); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < len(batch); i += ownerBatchSize {
		if err := s.resolveOwners(ctx, start+120000); err != nil {
			t.Fatal(err)
		}
	}
	items, err := s.timeline(ctx, 1, nil, nil)
	if err != nil || len(items) != 1 || items[0].Preview != "" || items[0].Kind != "skipped_unassigned" {
		t.Fatal("saturated cache blocked ownership recovery or restored discarded text")
	}
}

func TestOwnerRecoveryAcrossUpgrade(t *testing.T) {
	ctx := context.Background()
	pg := testOwnerDB(t)
	path := t.TempDir() + "/r.db"
	s := openOwnerTestLog(t, path, pg)
	if err := s.configure(ctx, true, 7); err != nil {
		t.Fatal(err)
	}
	// Recreate the previous schema and the old masked record format.
	now := time.Now().UnixMilli()
	_, err := s.db.ExecContext(ctx, `DROP INDEX requests_owner_due;
 ALTER TABLE requests DROP COLUMN owner_due;
 INSERT INTO requests VALUES
 (1,?,'00000000-0000-0000-0000-000000000001',0,'',0,'','','','unassigned','','','',0,0,'interrupted',200,500),
 (2,?,'00000000-0000-0000-0000-000000000002',0,'',0,'','','','unassigned','','','',0,0,'failed',502,200),
 (3,?,'00000000-0000-0000-0000-000000000003',0,'',0,'','','','unassigned','','','',0,0,'failed',502,200)`, now-180000, now-8*86400000, now-180000)
	s.close()
	if err != nil {
		t.Fatal(err)
	}
	s = openOwnerTestLog(t, path, pg)
	var expiredAt int64
	if err := s.db.QueryRowContext(ctx, "SELECT started FROM requests WHERE id=2").Scan(&expiredAt); err != nil || expiredAt != now-8*86400000 {
		t.Fatalf("legacy row age = %d ms, want eight days: %v", now-expiredAt, err)
	}
	if err := s.resolveOwners(ctx, now); err != nil {
		t.Fatal(err)
	}
	items, err := s.timeline(ctx, 1, nil, nil)
	if err != nil || len(items) != 1 || items[0].ID != 1 || items[0].Kind != "skipped_unassigned" || items[0].Preview != "" || items[0].Thread != "" || items[0].Tokens != 23 || items[0].Cost != 0.1 {
		t.Fatal("legacy recovery lost usage, invented input or duplicated request")
	}
	var n int
	if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM requests WHERE uid<>0").Scan(&n); err != nil || n != 1 {
		t.Fatal("expired row recovered")
	}
	input := incomingRecord{ID: "00000000-0000-0000-0000-000000000008", Started: now, Kind: "user", Preview: "volatile", Outcome: "success", retried: true}
	if _, err := s.save(ctx, []incomingRecord{input}); err != nil {
		t.Fatal(err)
	}
	s.close()
	s = openOwnerTestLog(t, path, pg)
	defer s.close()
	if _, err := pg.ExecContext(ctx, `INSERT INTO usage_logs VALUES('client:00000000-0000-0000-0000-000000000008',2,4,5,'after restart',1,2,0.1,now())`); err != nil {
		t.Fatal(err)
	}
	batch, err := s.dueOwners(ctx, now+10000, s.settings.Load().cutoff())
	if err != nil || len(batch) != 1 || batch[0].id != input.ID {
		t.Fatal("restart lost a pending request or reopened a completed retry")
	}
	if err := s.resolveOwners(ctx, now+10000); err != nil {
		t.Fatal(err)
	}
	items, err = s.timeline(ctx, 2, nil, nil)
	if err != nil || len(items) != 1 || items[0].Preview != "" || items[0].Kind != "skipped_unassigned" || items[0].Tokens != 3 {
		t.Fatal("restart did not preserve masked attribution")
	}
}

func TestRequestOwnerJoin(t *testing.T) {
	pg := testOwnerDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	dir := t.TempDir()
	addr := dir + "/r.sock"
	s, err := openRecords(ctx, dir+"/r.db", addr, pg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	conflict := "00000000-0000-0000-0000-000000000004"
	if owners, err := s.owners(ctx, []string{conflict}); err != nil || owners[conflict].user != 0 {
		t.Errorf("ambiguous request attributed: %+v %v", owners, err)
	}
	if err = s.configure(ctx, true, 7); err != nil {
		t.Fatal(err)
	}
	var sender *net.UnixConn
	for i := 0; i < 40; i++ {
		sender, err = net.DialUnix("unixgram", nil, &net.UnixAddr{Name: addr, Net: "unixgram"})
		if err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	defer sender.Close()
	for _, i := range []int{1, 1, 2, 3, 5, 6} {
		_, err = fmt.Fprintf(sender, `{"ID":"00000000-0000-0000-0000-%012d","Thread":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","Kind":"user","Preview":"synthetic","Started":%d,"Outcome":"success"}`, i, time.Now().UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
	}
	// Publish the fifth request only after the initial correlation pass.
	var total int
	for i := 0; i < 80; i++ {
		if err = s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM requests WHERE uid>0").Scan(&total); err != nil {
			t.Fatal(err)
		}
		if total == 2 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if total != 2 {
		t.Fatalf("initial owner lookup: %d", total)
	}
	if _, err = pg.ExecContext(ctx, `INSERT INTO usage_logs VALUES('client:00000000-0000-0000-0000-000000000005',1,3,5,'gpt',20,3,0.1,now())`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 60; i++ {
		if err = s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM requests").Scan(&total); err != nil {
			t.Fatal(err)
		}
		if total == 5 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if total != 5 {
		t.Fatalf("join: %d, lost=%d", total, s.lost.Load())
	}
	// This usage is published after both immediate checks. The original
	// record must become attributable without a second upload.
	if _, err = pg.ExecContext(ctx, `INSERT INTO usage_logs VALUES('client:00000000-0000-0000-0000-000000000006',1,3,5,'late',40,2,0.2,now())`); err != nil {
		t.Fatal(err)
	}
	var uid int64
	for i := 0; i < 110; i++ {
		if err = s.db.QueryRowContext(ctx, "SELECT uid FROM requests WHERE rid='00000000-0000-0000-0000-000000000006'").Scan(&uid); err != nil {
			t.Fatal(err)
		}
		if uid == 1 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if uid != 1 {
		t.Fatal("late usage did not resolve the masked request")
	}
	for uid, name := range []string{"", "A", "B"} {
		want := 1
		if uid == 1 {
			want = 3
		}
		var invalid int
		if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM requests WHERE uid=? AND username<>?", uid, name).Scan(&invalid); err != nil || invalid != 0 {
			t.Fatalf("unsafe grouping uid=%d: %d %v", uid, invalid, err)
		}
		items, err := s.timeline(ctx, int64(uid), nil, nil)
		if err != nil || len(items) != want || uid == 1 && (items[0].Tokens != 23 || items[0].Model != "gpt") || uid == 2 && items[0].KeyName != "two" {
			t.Fatalf("lookup: %+v %v", items, err)
		}
		if uid == 1 && (items[2].Preview != "synthetic" || items[2].Thread == "" || items[2].Tokens != 42 || items[2].Cost != 0.2) {
			t.Fatal("late owner did not recover the current preview and usage")
		}
		if uid == 0 && (items[0].Preview != "" || items[0].Thread != "" || items[0].Kind != "user") {
			t.Fatalf("unidentified user leaked input: %+v", items)
		}
	}
}
