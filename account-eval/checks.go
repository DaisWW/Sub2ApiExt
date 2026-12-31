package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strconv"
	"time"
)

// These are the only fields shared with the unauthenticated monitoring panel.
// Never serialize Run, Result, account metadata or the saved plan here.
type checkGroup struct {
	ID                int64                                `json:"group_id"`
	Name              string                               `json:"name"`
	Enabled           bool                                 `json:"enabled"`
	Start             string                               `json:"start"`
	End               string                               `json:"end"`
	Interval          int                                  `json:"interval_minutes"`
	Next              *time.Time                           `json:"next_at,omitempty"`
	QuestionError     string                               `json:"question_error,omitempty"`
	Rounds            []checkRound                         `json:"rounds"`
	ConfidenceByModel map[string]map[int64]checkConfidence `json:"target_confidence_by_model,omitempty"`
}
type checkRound struct {
	At       time.Time      `json:"at"`
	Manual   bool           `json:"manual"`
	Accounts []checkAccount `json:"accounts"`
}
type checkAccount struct {
	ID       int64          `json:"account_id"`
	Name     string         `json:"name"`
	Previous *previousCheck `json:"previous,omitempty"`
	checkResults
}
type checkConfidence struct {
	Rounds int `json:"rounds"`
	Passed int `json:"passed"`
	Total  int `json:"total"`
}
type previousCheck struct {
	At time.Time `json:"at"`
	checkResults
}
type checkResults struct {
	Model        string           `json:"model"`
	Skipped      string           `json:"skipped,omitempty"`
	Fingerprints []checkResult    `json:"fingerprints,omitempty"`
	Questions    []questionResult `json:"questions,omitempty"`
}
type checkProgress struct {
	Status    string         `json:"status"`
	Mark      string         `json:"mark,omitempty"`
	Duration  int64          `json:"duration_ms"`
	Attempts  []checkAttempt `json:"attempts,omitempty"`
	NextRetry *time.Time     `json:"next_retry_at,omitempty"`
}
type questionResult struct {
	checkProgress
	Name       string `json:"name"`
	Format     string `json:"format"`
	Preview    int64  `json:"preview_id,omitempty"`
	Characters int    `json:"characters,omitempty"`
	Correct    *bool  `json:"correct,omitempty"`
	Trial      string `json:"trial,omitempty"`
	JSONValid  *bool  `json:"json_valid,omitempty"`
}
type checkResult struct {
	checkProgress
	Verdict           string           `json:"verdict,omitempty"`
	Leader            string           `json:"leader,omitempty"`
	Probability       *float64         `json:"probability,omitempty"`
	TargetModel       string           `json:"target_model,omitempty"`
	TargetProbability *float64         `json:"target_probability,omitempty"`
	Used              int              `json:"used_outputs"`
	Samples           int              `json:"samples,omitempty"`
	Ranking           []checkCandidate `json:"ranking,omitempty"`
}
type checkCandidate struct {
	Name        string   `json:"name"`
	Probability *float64 `json:"probability,omitempty"`
	Score       float64  `json:"score"`
}

type checkFilter struct {
	groupID, accountID int64
	date               time.Time
}

func (s *Server) checks(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var filter checkFilter
	var err error
	if day := q.Get("date"); day != "" {
		filter.date, err = time.ParseInLocation(time.DateOnly, day, beijing)
		if err != nil {
			bad(w, 400, "日期无效")
			return
		}
	}
	if value := q.Get("group_id"); value != "" {
		filter.groupID, err = strconv.ParseInt(value, 10, 64)
		if err != nil || filter.groupID <= 0 {
			bad(w, 400, "分组无效")
			return
		}
	}
	if value := q.Get("account_id"); value != "" {
		filter.accountID, err = strconv.ParseInt(value, 10, 64)
		if err != nil || filter.accountID <= 0 || filter.groupID == 0 || !filter.date.IsZero() {
			bad(w, 400, "账户历史需指定分组及账户")
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	groups, err := s.store.checkGroups(ctx, filter)
	if err != nil {
		bad(w, 503, "检测结果暂时不可用")
		return
	}
	jsonReply(w, 200, map[string]any{"groups": groups})
}

// Select visits before filtering out skipped or unfinished fingerprints. Both
// the account history and its summary use this window, even on dated cards.
const recentCheckVisits = `SELECT h.id FROM check_rounds h JOIN check_members a ON a.round_id=h.id
    WHERE h.group_id=p.group_id AND a.account_id=p.account_id ORDER BY h.at DESC,h.id DESC LIMIT 20`

// Only the latest view shows a previous result for an unfinished account.
const previousCheckID = `CASE WHEN EXISTS(SELECT 1 FROM check_items t JOIN results y
    ON y.run_id=t.run_id AND y.account_id=t.account_id
    WHERE t.round_id=c.id AND t.account_id=m.account_id AND y.status IN ('queued','running','waiting_retry'))
    THEN (SELECT h.id FROM check_rounds h JOIN check_members a ON a.round_id=h.id
        WHERE h.group_id=p.group_id AND h.id<>c.id AND a.account_id=m.account_id
        AND a.skipped='' ORDER BY h.at DESC,h.id DESC LIMIT 1) END`

// Group by the scheduled model. Only a match guarantees that the leader's
// probability belongs to the target. Otherwise look it up as in readFingerprint.
const checkConfidenceSQL = `pairs AS (SELECT DISTINCT group_id,account_id FROM visible),
        scores AS MATERIALIZED (
          SELECT p.group_id,p.account_id,m.model,m.round_id,t.run_id,
            CASE WHEN json_extract(y.data,'$.fingerprint.verdict')='match'
              THEN json_extract(y.data,'$.fingerprint.analysis.probability')
              WHEN json_extract(y.data,'$.fingerprint.verdict') IN ('low','mismatch')
                AND json_extract(y.data,'$.fingerprint.analysis.probability') IS NOT NULL
              THEN (SELECT json_extract(c.value,'$.probability')
                    FROM (SELECT COALESCE(NULLIF(json_extract(y.data,'$.fingerprint.reference_model'),''),
                              NULLIF(json_extract(y.data,'$.model'),''),m.model) AS target)
                    CROSS JOIN json_each(y.data,'$.fingerprint.analysis.results') c
                    WHERE json_extract(c.value,'$.model')=target
                    LIMIT 1)
            END AS score
          -- Keep pairs outermost so SQLite looks up only the 20 selected visits per account.
          FROM pairs p CROSS JOIN check_members m ON m.account_id=p.account_id AND m.round_id IN (` + recentCheckVisits + `)
          LEFT JOIN check_items t ON t.round_id=m.round_id AND t.account_id=m.account_id AND t.position=0 AND m.skipped=''
          LEFT JOIN results y ON y.run_id=t.run_id AND y.account_id=t.account_id AND y.status='completed'),
        confidence AS (
          SELECT group_id,account_id,model,COUNT(DISTINCT round_id) AS rounds,
            COUNT(*) FILTER (WHERE score>0.75 AND score<=1) AS passed,
            COUNT(*) FILTER (WHERE score BETWEEN 0 AND 1) AS total
          FROM scores GROUP BY group_id,account_id,model HAVING COUNT(run_id)>0)`

func (s *Store) checkGroups(ctx context.Context, f checkFilter) ([]checkGroup, error) {
	args := []any{f.groupID, f.accountID}
	var filter string
	previous := "NULL"
	switch {
	case f.accountID != 0:
		// The visit IDs are already scoped to the group. Repeating the group
		// predicate here makes SQLite scan members before applying the limit.
		filter = "c.id IN (" + recentCheckVisits + ")"
	case !f.date.IsZero():
		filter = "c.group_id=p.group_id AND c.at>=?3 AND c.at<?4"
		args = append(args, f.date.Unix(), f.date.AddDate(0, 0, 1).Unix())
	default:
		filter = `c.id=(SELECT h.id FROM check_rounds h WHERE h.group_id=p.group_id
            AND EXISTS(SELECT 1 FROM check_members a WHERE a.round_id=h.id)
            ORDER BY h.at DESC,h.id DESC LIMIT 1)`
		previous = previousCheckID
	}
	rows, err := s.db.QueryContext(ctx, `WITH plans AS MATERIALIZED (
        SELECT group_id,?2 AS account_id,name,json_remove(data,'$.settings','$.question_ids') AS schedule,
          EXISTS(SELECT 1 FROM json_each(p.data,'$.question_ids') q WHERE length(q.value)=32 AND q.value NOT IN
            (SELECT json_extract(j.value,'$.id') FROM suites s,json_each(s.data,'$.questions') j)) AS missing
        FROM schedules p WHERE ?1=0 OR p.group_id=?1),
        visible AS MATERIALIZED (
          SELECT c.id,c.group_id,c.at,c.manual,m.account_id,`+previous+` AS previous_id
          FROM plans p JOIN check_rounds c ON `+filter+`
          JOIN check_members m ON m.round_id=c.id AND (?2=0 OR m.account_id=?2)),
        `+checkConfidenceSQL+`
        SELECT p.group_id,p.name,p.schedule,p.missing,
        COALESCE(k.rounds,0),COALESCE(k.passed,0),COALESCE(k.total,0),
        COALESCE(c.id,0),COALESCE(c.at,0),COALESCE(c.manual,0),COALESCE(m.account_id,0),
        COALESCE(m.name,''),COALESCE(m.model,''),COALESCE(m.skipped,''),COALESCE(ref.at,0) AS previous_at,
        json_extract(x.data,'$.attempts'),CASE WHEN x.status='waiting_retry' THEN json_extract(x.data,'$.retry_at_ms') ELSE 0 END,
        COALESCE(x.status,''),COALESCE(x.mark,''),COALESCE(json_extract(x.data,'$.duration_ms'),0),
        CASE WHEN i.format='bundle' THEN json_extract(b.data,'$.suite.questions['||x.question||'].name') ELSE COALESCE(i.name,'') END,
        CASE WHEN i.format='bundle' THEN json_extract(b.data,'$.suite.questions['||x.question||'].format') ELSE COALESCE(i.format,'') END,
        json_extract(x.data,'$.correct'),
        CASE WHEN i.format='bundle' THEN COALESCE(json_extract(b.data,'$.suite.questions['||x.question||'].trial'),'') ELSE '' END,
        CASE WHEN i.format='html' AND x.status='completed' AND length(json_extract(x.data,'$.html'))>0 THEN x.id ELSE 0 END,
        CASE WHEN i.format IN ('text','json','bundle') THEN COALESCE(length(json_extract(x.data,'$.answer')),0) ELSE 0 END,
        CASE WHEN (i.format='json' OR i.format='bundle' AND json_extract(b.data,'$.suite.questions['||x.question||'].format')='json') AND x.status='completed' THEN COALESCE(json_valid(json_extract(x.data,'$.answer')),0) END,
        CASE WHEN i.position=0 THEN COALESCE(NULLIF(json_extract(x.data,'$.model'),''),m.model) ELSE '' END,
        CASE WHEN i.position=0 THEN COALESCE(json_array_length(x.data,'$.fingerprint.samples'),0) ELSE 0 END,
        CASE WHEN i.position=0 THEN COALESCE(json_remove(json_extract(x.data,'$.fingerprint'),'$.samples'),'{}') END
        FROM plans p LEFT JOIN visible c ON c.group_id=p.group_id
        LEFT JOIN check_members m ON m.account_id=c.account_id AND m.round_id IN (c.id,c.previous_id)
        LEFT JOIN check_rounds ref ON ref.id=m.round_id AND ref.id=c.previous_id
        LEFT JOIN confidence k ON k.group_id=p.group_id AND k.account_id=m.account_id AND k.model=m.model
        LEFT JOIN check_items i ON i.round_id=m.round_id AND i.account_id=m.account_id
        LEFT JOIN runs b ON i.format='bundle' AND b.id=i.run_id
        LEFT JOIN results x ON x.account_id=i.account_id AND x.run_id=i.run_id
        ORDER BY p.group_id,c.at DESC,c.id DESC,m.account_id,previous_at,i.position,x.question`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return readCheckGroups(rows)
}

func readCheckGroups(rows *sql.Rows) ([]checkGroup, error) {
	groups := []checkGroup{}
	var g *checkGroup
	var round *checkRound
	var account *checkAccount
	var lastRound int64
	var confidence checkConfidence
	now := time.Now()
	for rows.Next() {
		var plan, fp, attempts []byte
		var previousAt, retryAt int64
		var groupID, id, at int64
		var name, requested string
		var manual, missing bool
		var question questionResult
		var member checkAccount
		var result checkResult
		if err := rows.Scan(&groupID, &name, &plan, &missing, &confidence.Rounds, &confidence.Passed, &confidence.Total,
			&id, &at, &manual, &member.ID, &member.Name, &member.Model, &member.Skipped, &previousAt, &attempts, &retryAt,
			&result.Status, &result.Mark, &result.Duration, &question.Name, &question.Format, &question.Correct, &question.Trial, &question.Preview, &question.Characters, &question.JSONValid, &requested, &result.Samples, &fp); err != nil {
			return nil, err
		}
		if g == nil || g.ID != groupID {
			var p Schedule
			if err := json.Unmarshal(plan, &p); err != nil {
				return nil, err
			}
			groups = append(groups, checkGroup{ID: groupID, Name: name, Enabled: p.Enabled, Start: p.Start, End: p.End, Interval: p.Interval,
				Rounds: []checkRound{}, ConfidenceByModel: make(map[string]map[int64]checkConfidence)})
			g = &groups[len(groups)-1]
			if missing {
				g.QuestionError = errMissingQuestion.Error()
			} else if next, _ := p.next(now); !next.IsZero() {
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
		if account == nil || account.ID != member.ID {
			if confidence.Rounds > 0 {
				if g.ConfidenceByModel[member.Model] == nil {
					g.ConfidenceByModel[member.Model] = make(map[int64]checkConfidence)
				}
				g.ConfidenceByModel[member.Model][member.ID] = confidence
			}
			round.Accounts = append(round.Accounts, member)
			account = &round.Accounts[len(round.Accounts)-1]
		}
		target := &account.checkResults
		if previousAt != 0 {
			if account.Previous == nil {
				account.Previous = &previousCheck{At: time.Unix(previousAt, 0).In(beijing), checkResults: member.checkResults}
			}
			target = &account.Previous.checkResults
		}
		if attempts != nil {
			if err := json.Unmarshal(attempts, &result.Attempts); err != nil {
				return nil, err
			}
		}
		if retryAt > 0 {
			at := time.UnixMilli(retryAt).In(beijing)
			result.NextRetry = &at
		}
		if fp != nil {
			if err := result.readFingerprint(fp, requested); err != nil {
				return nil, err
			}
			target.Fingerprints = append(target.Fingerprints, result)
		} else if result.Status != "" {
			question.checkProgress = result.checkProgress
			target.Questions = append(target.Questions, question)
		}
	}
	return groups, rows.Err()
}

func (r *checkResult) readFingerprint(data []byte, requested string) error {
	var report FingerprintResult
	if err := json.Unmarshal(data, &report); err != nil {
		return err
	}
	r.Verdict, r.Leader = report.Verdict, report.Leader
	a := report.Analysis
	if a == nil || r.Verdict == "abnormal" {
		return nil
	}
	r.Used, r.Probability = a.UsedOutputs, a.Probability
	for _, c := range a.Results[:min(len(a.Results), 5)] {
		r.Ranking = append(r.Ranking, checkCandidate{Name: c.Model, Probability: c.Probability, Score: c.Score})
	}
	if r.Status != "completed" || a.Probability == nil || r.Verdict == "unknown" {
		return nil
	}
	// The mapped request may have a library alias and rank below the public top five.
	if report.ReferenceModel != "" {
		requested = report.ReferenceModel
	}
	for i := range a.Results {
		if c := &a.Results[i]; c.Model == requested {
			r.TargetModel, r.TargetProbability = c.Model, c.Probability
			break
		}
	}
	return nil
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
        WHERE x.id=? AND x.status='completed' AND EXISTS(SELECT 1 FROM check_items i
        WHERE i.run_id=x.run_id AND i.account_id=x.account_id AND i.format='html')`, id).Scan(&html)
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
