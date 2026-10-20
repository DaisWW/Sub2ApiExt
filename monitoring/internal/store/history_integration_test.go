package store

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/DaisWW/Sub2ApiExt/monitoring/internal/model"
	_ "github.com/lib/pq"
)

func TestHistoryRequestDistributionPostgres(t *testing.T) {
	dsn := os.Getenv("MONITORING_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set MONITORING_TEST_DATABASE_URL to run the isolated PostgreSQL fixture")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	exec := func(query string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	// Temporary tables shadow gateway tables; no live state is changed.
	exec(`
CREATE TEMP TABLE accounts (id bigint, name text);
CREATE TEMP TABLE monitoring_targets (
 target_key text, kind text, entity_id bigint, active boolean, source_updated_at timestamptz,
 last_channel_error_at timestamptz, last_channel_error_class text,
 last_channel_error_status_code integer, last_channel_error_resolved_at timestamptz
);
CREATE TEMP TABLE monitoring_checks (
 target_key text, kind text, entity_id bigint, group_id bigint, status text, health_reason text,
 latency_ms integer, first_byte_ms integer, status_code integer, error_class text,
 message text, checked_at timestamptz, source text
);
CREATE TEMP TABLE usage_logs (
 account_id bigint, group_id bigint, first_token_ms integer, duration_ms integer,
 actual_cost numeric, created_at timestamptz
);
INSERT INTO accounts VALUES (1, 'same-name'), (2, 'same-name');
INSERT INTO monitoring_targets (target_key, kind, entity_id, active) VALUES
 ('account:1', 'account', 1, TRUE), ('group:10', 'group', 10, FALSE);
INSERT INTO usage_logs
SELECT 1, 10, 1000, 3000, 1, '2026-10-18T12:00:00Z' FROM generate_series(1, 300);
INSERT INTO usage_logs VALUES
 (2, 10, 25000, 30000, 1, '2026-10-18T13:00:00Z'),
 (99, 10, NULL, 2000, 1, '2026-10-18T14:00:00Z'),
 (NULL, 10, 1000, 2000, 1, '2026-10-18T15:00:00Z'),
 (1, 20, 1000, 2000, 1, '2026-10-18T16:00:00Z'),
 (1, NULL, 1000, 2000, 1, '2026-10-18T17:00:00Z'),
 (2, 10, 1000, 2000, 0, '2026-10-18T18:00:00Z'),
 (2, 10, 1000, 2000, 1, '2026-10-18T00:00:00Z'),
 (2, 10, 1000, 2000, 1, '2026-10-19T00:00:00Z'),
 (2, 10, 1000, 2000, 1, '2026-10-17T23:59:59Z');
INSERT INTO monitoring_checks VALUES
 ('account:1', 'account', 1, NULL, 'failed', 'upstream_error', NULL, NULL, 502, 'upstream',
  'upstream response body: private', '2026-10-18T19:00:00Z', 'probe'),
 ('account:1', 'account', 1, NULL, 'operational', '', 3000, 1000, NULL, '',
  'consumed watermark', '2026-10-18T12:00:00Z', 'history'),
 ('group:10', 'group', 10, 10, 'operational', '', 3000, 1000, NULL, '',
  'aggregate', '2026-10-18T20:00:00Z', 'aggregate');
`)
	start := time.Date(2026, 10, 18, 0, 0, 0, 0, time.UTC)
	end := start.Add(24 * time.Hour)
	load := func(key string, limit int) model.History {
		t.Helper()
		history, err := New(db).History(ctx, key, limit, start, end)
		if err != nil {
			t.Fatal(err)
		}
		return history
	}
	history := load("group:10", 1)
	if len(history.Items) != 1 || history.Requests != 304 || len(history.Accounts) != 4 {
		t.Fatalf("full group totals must survive the row limit and inactive target: %+v", history)
	}
	if history.Items[0].AccountID != nil || history.Items[0].AccountName != "未知账户" {
		t.Fatalf("latest request must retain its unknown account: %+v", history.Items[0])
	}
	want := []struct {
		id       int64
		name     string
		requests int64
	}{{1, "same-name", 300}, {2, "same-name", 2}, {99, "账户 #99", 1}, {0, "未知账户", 1}}
	for index, account := range history.Accounts {
		id := int64(0)
		if account.AccountID != nil {
			id = *account.AccountID
		}
		if id != want[index].id || account.AccountName != want[index].name || account.Requests != want[index].requests {
			t.Fatalf("account %d = %+v, want %+v", index, account, want[index])
		}
	}
	for _, key := range []string{"group:20", "group:unassigned"} {
		history := load(key, 240)
		if history.Requests != 1 || len(history.Items) != 1 || len(history.Accounts) != 1 {
			t.Fatalf("historical and unassigned groups must use actual request attribution: %+v", history)
		}
	}
	history = load("group:999", 240)
	if history.Requests != 0 || len(history.Items) != 0 || len(history.Accounts) != 0 {
		t.Fatalf("empty group returned requests: %+v", history)
	}
	history = load("account:1", 1000)
	if len(history.Items) != 303 || len(history.Accounts) != 0 || history.Items[0].Source != "probe" {
		t.Fatalf("account history must retain probes without duplicate watermarks: %+v", history)
	}
	if strings.Contains(history.Items[0].Message, "private") {
		t.Fatalf("history exposed an upstream response body: %q", history.Items[0].Message)
	}
	exec(`UPDATE monitoring_targets SET active = FALSE WHERE target_key = 'account:1'`)
	if history := load("account:1", 240); len(history.Items) != 0 {
		t.Fatalf("inactive account history must retain its visibility boundary: %+v", history)
	}
}
