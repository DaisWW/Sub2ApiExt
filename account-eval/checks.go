package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"time"
)

// These are the only fields shared with the unauthenticated monitoring panel.
// Never serialize Run, Result, account metadata or the saved plan here.
type checkGroup struct {
	ID       int64        `json:"group_id"`
	Name     string       `json:"name"`
	Enabled  bool         `json:"enabled"`
	Start    string       `json:"start"`
	End      string       `json:"end"`
	Interval int          `json:"interval_minutes"`
	Next     *time.Time   `json:"next_at,omitempty"`
	Rounds   []checkRound `json:"rounds"`
}
type checkRound struct {
	At       time.Time      `json:"at"`
	Manual   bool           `json:"manual"`
	Accounts []checkAccount `json:"accounts"`
}
type checkAccount struct {
	ID           int64         `json:"account_id"`
	Name         string        `json:"name"`
	Model        string        `json:"model"`
	Skipped      string        `json:"skipped,omitempty"`
	Fingerprints []checkResult `json:"fingerprints,omitempty"`
	Pelican      *checkResult  `json:"pelican,omitempty"`
}
type checkResult struct {
	Status      string           `json:"status"`
	Mark        string           `json:"mark,omitempty"`
	Duration    int64            `json:"duration_ms"`
	Preview     int64            `json:"preview_id,omitempty"`
	Verdict     string           `json:"verdict,omitempty"`
	Leader      string           `json:"leader,omitempty"`
	Probability *float64         `json:"probability,omitempty"`
	Used        int              `json:"used_outputs"`
	Samples     int              `json:"samples,omitempty"`
	Ranking     []checkCandidate `json:"ranking,omitempty"`
}
type checkCandidate struct {
	Name        string   `json:"name"`
	Probability *float64 `json:"probability,omitempty"`
	Score       float64  `json:"score"`
}

func (s *Server) checks(w http.ResponseWriter, r *http.Request) {
	var date time.Time
	var group, account int64
	var err error
	if day := r.URL.Query().Get("date"); day != "" {
		date, err = time.ParseInLocation(time.DateOnly, day, beijing)
		if err != nil {
			bad(w, 400, "日期无效")
			return
		}
	}
	if value := r.URL.Query().Get("group_id"); value != "" {
		group, err = strconv.ParseInt(value, 10, 64)
		if err != nil || group <= 0 {
			bad(w, 400, "分组无效")
			return
		}
	}
	if value := r.URL.Query().Get("account_id"); value != "" {
		account, err = strconv.ParseInt(value, 10, 64)
		if err != nil || account <= 0 || group == 0 || !date.IsZero() {
			bad(w, 400, "账户历史需指定分组及账户")
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	groups, err := s.store.checkGroups(ctx, group, account, date)
	if err != nil {
		bad(w, 503, "检测结果暂时不可用")
		return
	}
	jsonReply(w, 200, map[string]any{"groups": groups})
}

func (s *Store) checkGroups(ctx context.Context, group, accountID int64, date time.Time) ([]checkGroup, error) {
	filter := `c.id=(SELECT h.id FROM check_rounds h WHERE h.group_id=p.group_id
            AND EXISTS(SELECT 1 FROM check_members a WHERE a.round_id=h.id)
            ORDER BY h.at DESC,h.id DESC LIMIT 1)`
	var args []any
	if !date.IsZero() {
		filter = "c.at>=? AND c.at<? AND EXISTS(SELECT 1 FROM check_members a WHERE a.round_id=c.id)"
		args = append(args, date.Unix(), date.AddDate(0, 0, 1).Unix())
	}
	if accountID != 0 {
		filter = `c.id IN (SELECT h.id FROM check_rounds h JOIN check_members a ON a.round_id=h.id
			WHERE h.group_id=p.group_id AND a.account_id=? ORDER BY h.at DESC,h.id DESC LIMIT 20)`
		args = append(args, accountID)
	}
	args = append(args, accountID, accountID, group, group)
	rows, err := s.db.QueryContext(ctx, `SELECT p.group_id,p.name,json_remove(p.data,'$.pelican','$.settings'),
        COALESCE(c.id,0),COALESCE(c.at,0),COALESCE(c.manual,0),COALESCE(m.account_id,0),
        COALESCE(m.name,''),COALESCE(m.model,''),COALESCE(m.skipped,''),
        COALESCE(x.id,0),COALESCE(x.run_id=m.fp,0),COALESCE(x.status,''),COALESCE(x.mark,''),
        COALESCE(json_extract(x.data,'$.duration_ms'),0), CASE WHEN x.run_id=m.pelican THEN COALESCE(length(json_extract(x.data,'$.html'))>0,0) ELSE 0 END,
        CASE WHEN x.run_id=m.fp THEN COALESCE(json_array_length(x.data,'$.fingerprint.samples'),0) ELSE 0 END,
        CASE WHEN x.run_id=m.fp THEN COALESCE(json_remove(json_extract(x.data,'$.fingerprint'),'$.samples'),'{}') END
        FROM schedules p LEFT JOIN check_rounds c ON c.group_id=p.group_id AND `+filter+`
        LEFT JOIN check_members m ON m.round_id=c.id AND (?=0 OR m.account_id=?)
        LEFT JOIN results x ON x.account_id=m.account_id AND x.run_id IN (m.fp,m.pelican)
        WHERE (?=0 OR p.group_id=?)
        ORDER BY p.group_id,c.at DESC,c.id DESC,m.account_id,x.question`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	groups := []checkGroup{}
	var g *checkGroup
	var round *checkRound
	var account *checkAccount
	var lastRound int64
	now := time.Now()
	for rows.Next() {
		var plan, fp []byte
		var groupID, id, at, cellID int64
		var name string
		var manual, isFP, hasHTML bool
		var member checkAccount
		var result checkResult
		if err := rows.Scan(&groupID, &name, &plan, &id, &at, &manual, &member.ID, &member.Name, &member.Model, &member.Skipped,
			&cellID, &isFP, &result.Status, &result.Mark, &result.Duration, &hasHTML, &result.Samples, &fp); err != nil {
			return nil, err
		}
		if g == nil || g.ID != groupID {
			var p Schedule
			if err := json.Unmarshal(plan, &p); err != nil {
				return nil, err
			}
			groups = append(groups, checkGroup{ID: groupID, Name: name, Enabled: p.Enabled, Start: p.Start, End: p.End, Interval: p.Interval, Rounds: []checkRound{}})
			g = &groups[len(groups)-1]
			if next, _ := p.next(now); !next.IsZero() {
				g.Next = &next
			}
		}
		if id == 0 {
			continue
		}
		if id != lastRound {
			g.Rounds = append(g.Rounds, checkRound{At: time.Unix(at, 0).In(beijing), Manual: manual, Accounts: []checkAccount{}})
			round = &g.Rounds[len(g.Rounds)-1]
			lastRound = id
			account = nil
		}
		if member.ID == 0 {
			continue
		}
		if account == nil || account.ID != member.ID {
			round.Accounts = append(round.Accounts, member)
			account = &round.Accounts[len(round.Accounts)-1]
		}
		if cellID == 0 {
			continue
		}
		if !isFP {
			if hasHTML && result.Status == "completed" {
				result.Preview = cellID
			}
			account.Pelican = &result
			continue
		}
		var report FingerprintResult
		if err := json.Unmarshal(fp, &report); err != nil {
			return nil, err
		}
		result.Verdict, result.Leader = report.Verdict, report.Leader
		if a := report.Analysis; a != nil && report.Verdict != "abnormal" {
			result.Used, result.Probability = a.UsedOutputs, a.Probability
			for _, c := range a.Results[:min(len(a.Results), 5)] {
				result.Ranking = append(result.Ranking, checkCandidate{Name: c.Model, Probability: c.Probability, Score: c.Score})
			}
		}
		account.Fingerprints = append(account.Fingerprints, result)
	}
	return groups, rows.Err()
}

func (s *Server) checkPreview(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		bad(w, 400, "预览编号无效")
		return
	}
	var html string
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	err = s.store.db.QueryRowContext(ctx, `SELECT json_extract(x.data,'$.html') FROM results x
        WHERE x.id=? AND x.status='completed' AND EXISTS(SELECT 1 FROM check_members m
        WHERE m.pelican=x.run_id AND m.account_id=x.account_id)`, id).Scan(&html)
	if err != nil || html == "" {
		bad(w, 404, "预览不存在")
		return
	}
	js, _ := assets.ReadFile("web/preview.js")
	w.Header().Set("Content-Security-Policy", "sandbox allow-scripts; default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; img-src data: blob:; base-uri 'none'; form-action 'none'")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte("<style>html {opacity:0!important}</style><script>"))
	_, _ = w.Write(js)
	_, _ = w.Write([]byte("\npreparePreview(document.currentScript.previousElementSibling);</script>"))
	_, _ = w.Write([]byte(html))
}
