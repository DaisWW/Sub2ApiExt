package main

import (
	"context"
	"database/sql"
	"fmt"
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
	} {
		_, err := s.db.ExecContext(context.Background(), `INSERT INTO requests VALUES(NULL,?,NULL,?,?,2,'工作',?,'',?,?,'gpt-6.3','通用渠道',1250,0.023,?,?,1204)`, time.Now().Add(time.Duration(i-7)*time.Minute).UnixMilli(), row.id, row.name, strings.Repeat(row.thread, 32), row.kind, row.prompt, row.outcome, row.status)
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
	groups, err := s.conversations(ctx, recordFilter{User: "林", Keyword: "缓存", Outcome: "failed"})
	if err != nil || len(groups) != 1 || groups[0].Count != 1 || groups[0].Failures != 1 {
		t.Fatalf("groups: %+v %v", groups, err)
	}
	if groups[0].Preview != "先只改缓存，别动数据库" {
		t.Errorf("search returned unrelated preview %q", groups[0].Preview)
	}
	items, err := s.timeline(ctx, groups[0].UID, groups[0].Thread, 0)
	if err != nil || len(items) != 4 || items[0].Preview != "再测一下冷启动" || items[2].Kind != "continuation" {
		t.Fatalf("thread isolation: %+v %v", items, err)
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
	if groups, err = s.conversations(ctx, recordFilter{}); err != nil || len(groups) != 2 {
		t.Fatalf("expired visible: %+v %v", groups, err)
	}
	if err = s.configure(ctx, false, 7); err != nil {
		t.Fatal(err)
	}
	if groups, err = s.conversations(ctx, recordFilter{}); err != nil || len(groups) != 2 {
		t.Errorf("extending retention recovered expired inputs: %+v %v", groups, err)
	}
	if err = s.purge(ctx); err != nil {
		t.Fatal(err)
	}
	var n int
	if err = s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM requests").Scan(&n); err != nil || n != 5 {
		t.Fatalf("purge: %d %v", n, err)
	}
	if err = s.configure(ctx, true, 7); err != nil {
		t.Fatal(err)
	}
	old := incomingRecord{Started: time.Now().Add(-time.Minute).UnixMilli(), Outcome: "success"}
	if _, err = s.save(ctx, []incomingRecord{old}); err != nil {
		t.Fatal(err)
	}
	if err = s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM requests").Scan(&n); err != nil || n != 5 {
		t.Fatalf("queued input survived toggle: %d %v", n, err)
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
	for _, tc := range []struct {
		method, path, who, body string
		want                    int
	}{
		{"GET", "", "user-test", "", 403},
		{"PUT", "", "user-test", `{"enabled":true,"days":5}`, 403},
		{"POST", "/search", "user-test", "{}", 403},
		{"PUT", "", "admin-test", `{"days":5}`, 400},
		{"PUT", "", "admin-test", `{"enabled":true,"days":0}`, 400},
		{"PUT", "", "admin-test", `{"enabled":true,"days":91}`, 400},
		{"PUT", "", "admin-test", `{"enabled":false,"days":12}`, 200},
		{"POST", "/search", "admin-test", `{"Thread":"bad","UID":1}`, 400},
		{"POST", "/search", "admin-test", `{"User":"#1","Keyword":"缓存"}`, 200},
		{"POST", "/search", "admin-test", "{}", 200},
	} {
		r := httptest.NewRequest(tc.method, "/account-eval/api/records"+tc.path, strings.NewReader(tc.body))
		r.Header.Set("Authorization", "Bearer "+tc.who)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.want || w.Header().Get("Cache-Control") != "no-store" || strings.Contains(w.Body.String(), "林一") != (tc.want == 200 && tc.method == "POST") {
			t.Fatalf("%s %d %s", tc.path, w.Code, w.Body)
		}
	}
}

func TestRequestOwnerJoin(t *testing.T) {
	dsn := os.Getenv("EVAL_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("requires isolated PostgreSQL")
	}
	pg, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pg.Close()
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
	for _, i := range []int{1, 1, 2, 3, 5} {
		_, err = fmt.Fprintf(sender, `{"ID":"00000000-0000-0000-0000-%012d","Thread":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","Kind":"user","Preview":"synthetic","Started":%d,"Outcome":"success"}`, i, time.Now().UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
	}
	// Publish the fifth request only after the initial correlation pass.
	var groups []conversation
	for i := 0; i < 80; i++ {
		groups, err = s.conversations(ctx, recordFilter{})
		if err != nil {
			t.Fatal(err)
		}
		if len(groups) >= 2 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if _, err = pg.ExecContext(ctx, `INSERT INTO usage_logs VALUES('client:00000000-0000-0000-0000-000000000005',1,3,5,'gpt',20,3,0.1,now())`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 60 && len(groups) < 3; i++ {
		time.Sleep(100 * time.Millisecond)
		if groups, err = s.conversations(ctx, recordFilter{}); err != nil {
			t.Fatal(err)
		}
	}
	if len(groups) != 3 {
		t.Fatalf("join: %+v, lost=%d", groups, s.lost.Load())
	}
	for _, g := range groups {
		want := int64(1)
		if g.UID == 1 {
			want = 2
		}
		if g.Count != want || (g.UID == 0 && (g.Preview != "" || g.Thread != "")) || (g.UID > 0 && g.Preview != "synthetic") {
			t.Fatalf("unsafe grouping: %+v", g)
		}
		items, err := s.timeline(ctx, g.UID, g.Thread, 0)
		if err != nil || int64(len(items)) != want || g.UID == 1 && (items[0].Tokens != 23 || items[0].Model != "gpt") || g.UID == 2 && items[0].KeyName != "two" {
			t.Fatalf("lookup: %+v %v", items, err)
		}
	}
}
