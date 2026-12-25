package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net"
	"os"
	"regexp"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/lib/pq"
)

type requestLog struct {
	db, pg            *sql.DB
	mu                sync.Mutex // serialize configuration changes with SQLite writes
	settings          atomic.Pointer[recordSettings]
	seen              atomic.Int64
	lost, gatewayLost atomic.Uint64
	stop              context.CancelFunc
	workers           sync.WaitGroup
	pendingInputs     map[string]incomingRecord // guarded by mu, never persisted without an owner
}

// Published as one immutable snapshot so readers cannot mix settings from two saves.
type recordSettings struct {
	enabled    bool
	days       int64
	acceptFrom int64 // reject uploads started before re-enabling
}

type incomingRecord struct {
	ID, Thread, Turn, Preview, Kind, Outcome string
	Started, Duration                        int64
	Status                                   int
	Dropped                                  uint64
	retried                                  bool
}

type requestOwner struct {
	user, key                     int64
	name, keyName, model, account string
	tokens                        int64
	cost                          float64
}

func openRecords(ctx context.Context, path, socket string, pg *sql.DB) (*requestLog, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	_, err = db.ExecContext(ctx, `PRAGMA secure_delete=ON; PRAGMA cache_size=-2048; PRAGMA busy_timeout=1000;
 CREATE TABLE IF NOT EXISTS settings(id INTEGER PRIMARY KEY,enabled INTEGER NOT NULL,days INTEGER NOT NULL);
 INSERT OR IGNORE INTO settings VALUES(1,0,7);
 CREATE TABLE IF NOT EXISTS requests(
 id INTEGER PRIMARY KEY, started INTEGER NOT NULL, rid TEXT UNIQUE,
 uid INTEGER NOT NULL, username TEXT NOT NULL, key_id INTEGER NOT NULL,key_name TEXT NOT NULL,
 thread TEXT NOT NULL,turn TEXT NOT NULL,kind TEXT NOT NULL,preview TEXT NOT NULL,
 model TEXT NOT NULL,account TEXT NOT NULL,tokens INTEGER NOT NULL,cost REAL NOT NULL,
 outcome TEXT NOT NULL,status INTEGER NOT NULL,duration INTEGER NOT NULL);
 CREATE INDEX IF NOT EXISTS requests_date ON requests(started);
 CREATE INDEX IF NOT EXISTS requests_thread ON requests(uid,thread,started);
 CREATE INDEX IF NOT EXISTS requests_user_time ON requests(uid,started,id);`)
	if err != nil {
		db.Close()
		return nil, err
	}
	if err = initOwnerRetries(ctx, db); err != nil {
		db.Close()
		return nil, err
	}
	var cfg recordSettings
	if err = db.QueryRowContext(ctx, "SELECT enabled,days FROM settings WHERE id=1").Scan(&cfg.enabled, &cfg.days); err != nil {
		db.Close()
		return nil, err
	}
	loop, cancel := context.WithCancel(ctx)
	s := &requestLog{db: db, pg: pg, stop: cancel, pendingInputs: make(map[string]incomingRecord)}
	s.settings.Store(&cfg)
	queue := make(chan incomingRecord, 256)
	s.workers.Add(3)
	go func() { defer s.workers.Done(); s.receive(loop, socket, queue) }()
	go func() { defer s.workers.Done(); s.consume(loop, queue) }()
	go func() { defer s.workers.Done(); s.retryOwners(loop) }()
	return s, nil
}

func (s *requestLog) close() {
	s.stop()
	s.workers.Wait()
	clear(s.pendingInputs)
	s.db.Close()
}

func (cfg recordSettings) cutoff() int64 {
	return time.Now().Add(-time.Duration(cfg.days) * 24 * time.Hour).UnixMilli()
}

var errRecordSettings = errors.New("请选择记录开关和 1 至 90 天的保留期")

func (s *requestLog) configure(ctx context.Context, enabled bool, days int64) error {
	if days < 1 || days > 90 {
		return errRecordSettings
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	current := s.settings.Load()
	if current.days == days && current.enabled == enabled {
		return nil
	}
	// An extension must not make rows awaiting the next purge visible again.
	if days > current.days {
		if err := s.purge(ctx); err != nil {
			return err
		}
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE settings SET enabled=?,days=? WHERE id=1", enabled, days); err != nil {
		return err
	}
	next := recordSettings{enabled: enabled, days: days, acceptFrom: current.acceptFrom}
	if enabled && !current.enabled {
		next.acceptFrom = time.Now().UnixMilli()
	}
	if !enabled {
		clear(s.pendingInputs)
	}
	s.settings.Store(&next)
	return nil
}

func (s *requestLog) purge(ctx context.Context) error {
	cutoff := s.settings.Load().cutoff()
	for ctx.Err() == nil {
		res, err := s.db.ExecContext(ctx, "DELETE FROM requests WHERE id IN (SELECT id FROM requests WHERE started<? LIMIT 1000)", cutoff)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil || n < 1000 {
			return err
		}
	}
	return ctx.Err()
}

// Only the two service containers mount this socket directory. No ingestion
// endpoint is exposed through HTTP. Removing the socket also stops sampling.
func (s *requestLog) receive(ctx context.Context, recordSocket string, queue chan<- incomingRecord) {
	var conn *net.UnixConn
	stop := func() {
		if conn != nil {
			conn.Close()
			conn = nil
		}
		_ = os.Remove(recordSocket)
		s.seen.Store(0)
	}
	stop()
	defer stop()
	var lastWarn time.Time
	var buf [4096]byte
	for ctx.Err() == nil {
		enabled := s.settings.Load().enabled
		if enabled && conn == nil {
			var err error
			conn, err = net.ListenUnixgram("unixgram", &net.UnixAddr{Name: recordSocket, Net: "unixgram"})
			if err != nil && time.Since(lastWarn) > time.Minute {
				log.Print("请求记录未连接，请检查共享卷")
				lastWarn = time.Now()
			}
		}
		if !enabled || conn == nil {
			if conn != nil {
				stop()
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Second):
				continue
			}
		}
		conn.SetReadDeadline(time.Now().Add(time.Second))
		n, _, err := conn.ReadFromUnix(buf[:])
		if err != nil {
			if !os.IsTimeout(err) {
				stop()
			}
			continue
		}
		if !s.settings.Load().enabled {
			continue
		}
		var row incomingRecord
		if json.Unmarshal(buf[:n], &row) != nil {
			continue
		}
		s.seen.Store(time.Now().Unix())
		s.gatewayLost.Store(row.Dropped)
		if row.Outcome == "" {
			continue
		}
		row.sanitize()
		select {
		case queue <- row:
		default:
			s.lost.Add(1)
		}
	}
}

func (s *requestLog) consume(ctx context.Context, queue <-chan incomingRecord) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	nextPurge := time.Time{}
	var lastDays int64
	// At most one new batch and one retry batch are retained in memory.
	pending := make([]incomingRecord, 0, 2*cap(queue))
	var previous uint64
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		cfg := s.settings.Load()
		if time.Now().After(nextPurge) || lastDays != cfg.days {
			lastDays = cfg.days
			nextPurge = time.Now().Add(10 * time.Minute)
			if s.purge(ctx) != nil && ctx.Err() == nil {
				log.Print("请求记录清理失败")
			}
		}
		if n := s.lost.Load(); n != previous {
			log.Printf("请求记录未写入 %d 条", n)
			previous = n
		}
		// Delay correlation until Sub2API's asynchronous usage writer has run.
		if len(pending) > 0 {
			retry, err := s.save(ctx, pending)
			if err != nil {
				s.lost.Add(uint64(len(pending)))
			}
			clear(pending[len(retry):])
			pending = pending[:len(retry)]
		}
		for n := len(queue); n > 0; n-- {
			pending = append(pending, <-queue)
		}
	}
}

var recordID = regexp.MustCompile(`^[a-fA-F0-9]{8}-[a-fA-F0-9]{4}-[a-fA-F0-9]{4}-[a-fA-F0-9]{4}-[a-fA-F0-9]{12}$`)

func (r *incomingRecord) sanitize() {
	if !recordID.MatchString(r.ID) {
		r.ID = ""
	}
	if !validID.MatchString(r.Thread) {
		r.Thread, r.Turn = "", ""
	} else if !validID.MatchString(r.Turn) {
		r.Turn = ""
	}
	if r.Kind != "user" || utf8.RuneCountInString(r.Preview) > 200 {
		r.Preview = ""
	}
}

func (s *requestLog) owners(ctx context.Context, ids []string) (map[string]requestOwner, error) {
	out := map[string]requestOwner{}
	if len(ids) == 0 {
		return out, nil
	}
	lookup, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	prefixed := make([]string, len(ids))
	for i, id := range ids {
		prefixed[i] = "client:" + id
	}
	rows, err := s.pg.QueryContext(lookup, `WITH matched AS (
 SELECT substr(request_id,8) rid,user_id,api_key_id,account_id,model,input_tokens+output_tokens tokens,actual_cost cost,0 priority,created_at
 FROM usage_logs WHERE request_id=ANY($1)
 UNION ALL
 SELECT client_request_id,user_id,api_key_id,account_id,model,0,0,1,created_at
 FROM ops_error_logs WHERE client_request_id=ANY($2)
 ), unambiguous AS (
 SELECT rid FROM matched WHERE user_id>0 AND api_key_id>0
 GROUP BY rid HAVING count(DISTINCT (user_id,api_key_id))=1
 ) SELECT DISTINCT ON(m.rid) m.rid,m.user_id,m.api_key_id,coalesce(u.username,''),coalesce(k.name,''),coalesce(m.model,''),coalesce(a.name,''),coalesce(m.tokens,0),coalesce(m.cost,0)
 FROM matched m JOIN unambiguous USING(rid)
 LEFT JOIN users u ON u.id=m.user_id LEFT JOIN api_keys k ON k.id=m.api_key_id AND k.user_id=m.user_id
 LEFT JOIN accounts a ON a.id=m.account_id WHERE m.user_id>0 AND m.api_key_id>0
 ORDER BY m.rid,m.priority,m.created_at DESC`, pq.Array(prefixed), pq.Array(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var v requestOwner
		if err := rows.Scan(&id, &v.user, &v.key, &v.name, &v.keyName, &v.model, &v.account, &v.tokens, &v.cost); err != nil {
			return nil, err
		}
		out[id] = v
	}
	return out, rows.Err()
}

// save compacts the next immediate lookup into the front of batch.
func (s *requestLog) save(ctx context.Context, batch []incomingRecord) ([]incomingRecord, error) {
	if !s.settings.Load().enabled {
		return nil, nil
	}
	ids := make([]string, 0, len(batch))
	for i := range batch {
		if id := batch[i].ID; id != "" {
			ids = append(ids, id)
		}
	}
	users, err := s.owners(ctx, ids)
	if err != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	// On a temporary lookup failure use the same masked retry path as a miss.
	if err != nil {
		users = nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// The administrator can disable sampling while the owner lookup is in flight.
	cfg := s.settings.Load()
	if !cfg.enabled {
		return nil, nil
	}
	cutoff, latest := max(cfg.acceptFrom, cfg.cutoff()), time.Now().Add(time.Minute).UnixMilli()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO requests(started,rid,uid,username,key_id,key_name,thread,turn,kind,preview,model,account,tokens,cost,outcome,status,duration,owner_due) VALUES(?,nullif(?,''),?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(rid) DO NOTHING`)
	if err != nil {
		return nil, err
	}
	defer stmt.Close()
	var waiting []incomingRecord
	retry := batch[:0]
	for _, r := range batch {
		if r.Started < cutoff || r.Started > latest {
			continue
		}
		u := users[r.ID]
		var due any
		input := r
		if u.user == 0 {
			if r.ID != "" && !r.retried {
				r.retried = true
				retry = append(retry, r)
				continue
			}
			if r.ID != "" {
				due = r.Started + r.Duration + ownerFirstDelay.Milliseconds()
			}
			r.Preview, r.Thread, r.Turn = "", "", ""
		}
		res, err := stmt.ExecContext(ctx, r.Started, r.ID, u.user, u.name, u.key, u.keyName, r.Thread, r.Turn, r.Kind, r.Preview, u.model, u.account, u.tokens, u.cost, r.Outcome, r.Status, r.Duration, due)
		if err != nil {
			return nil, err
		}
		if due != nil && (input.Preview != "" || input.Thread != "") && len(s.pendingInputs)+len(waiting) < maxPendingInputs {
			n, err := res.RowsAffected()
			if err != nil {
				return nil, err
			}
			if n == 1 {
				waiting = append(waiting, input)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	for _, input := range waiting {
		s.pendingInputs[input.ID] = input
	}
	return retry, nil
}
