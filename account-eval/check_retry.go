package main

import (
	"context"
	"database/sql"
	"net/http"
	"strconv"
	"time"
)

// Only locally generated reasons belong in the public attempt history.
type checkAttempt struct {
	At       time.Time `json:"at"`
	Status   string    `json:"status"`
	Reason   string    `json:"reason,omitempty"`
	Duration int64     `json:"duration_ms"`
}

type checkFailure struct {
	reason    string
	retryable bool
	notBefore time.Time
}

func retryAfter(value string, now time.Time) time.Time {
	if seconds, err := strconv.ParseUint(value, 10, 63); err == nil {
		// No check can outlive the current day's window.
		return now.Add(time.Duration(min(seconds, 86400)) * time.Second)
	}
	at, _ := http.ParseTime(value)
	return at
}

func (r *Result) recordAttempt(previous Result, format string, now time.Time) {
	if format == "html" && r.Status == "completed" && r.HTML == "" {
		r.issue = checkFailure{reason: "未生成可预览的 HTML", retryable: true}
	}
	if r.Status == "waiting_retry" {
		// No request went out: keep this attempt available until the account resets.
		issue := r.issue
		*r = previous
		r.RetryAtMS = 0
		r.Status, r.issue = "interrupted", issue
		return
	}
	if r.Status == "interrupted" {
		r.issue = checkFailure{reason: "检测已中断"}
	} else if r.Status != "completed" && r.issue.reason == "" {
		r.issue.reason = "检测未完成"
	}
	r.Attempts = append(previous.Attempts, checkAttempt{At: now, Status: r.Status, Reason: r.issue.reason, Duration: r.DurationMS})
	if len(previous.Attempts) > 0 {
		r.DurationMS += previous.DurationMS
		r.InputTokens += previous.InputTokens
		r.OutTokens += previous.OutTokens
		r.OutputKnown = r.OutputKnown && previous.OutputKnown
	}
}

// Keep a shared request single. Respect the longest delay among the plans
// that still authorize this attempt within their own window.
func (r *Result) scheduleRetry(ctx context.Context, tx *sql.Tx) error {
	n := len(r.Attempts)
	last := &r.Attempts[n-1]
	rows, err := tx.QueryContext(ctx, `SELECT c.deadline,COALESCE(json_extract(p.data,'$.retry_delay_seconds'),60)
		FROM check_items i JOIN check_rounds c ON c.id=i.round_id JOIN schedules p ON p.group_id=c.group_id
		WHERE i.run_id=? AND i.account_id=? AND c.manual=0 AND c.deadline>0
		AND COALESCE(json_extract(p.data,'$.retry_count'),1)>=?`, r.RunID, r.AccountID, n)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var deadline, delay int64
		if err := rows.Scan(&deadline, &delay); err != nil {
			return err
		}
		due := max(last.At.UnixMilli()+1000*(delay<<(n-1)), r.issue.notBefore.UnixMilli())
		if due < deadline*1000 {
			r.RetryAtMS = max(r.RetryAtMS, due)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if last.Status == "completed" && (r.RetryAtMS > 0 || n > 1) {
		last.Status = "incomplete"
		r.Status = "incomplete"
		r.Error = r.issue.reason
	}
	if r.RetryAtMS > 0 {
		r.Status = "waiting_retry"
	}
	return nil
}

// A delayed batch stays queued, without occupying a worker or an account slot.
func (e *Engine) waitForWork(ctx context.Context) error {
	e.mu.Lock()
	free := len(e.active) < maxParallelBatches
	e.mu.Unlock()
	var due <-chan time.Time
	if free {
		var at sql.NullInt64
		err := e.store.db.QueryRowContext(ctx, `SELECT MIN(json_extract(x.data,'$.retry_at_ms')) FROM results x
			JOIN runs r ON r.id=x.run_id WHERE x.status='waiting_retry' AND r.status='queued'`).Scan(&at)
		if err != nil {
			return err
		}
		if at.Valid {
			timer := time.NewTimer(time.Until(time.UnixMilli(at.Int64)))
			defer timer.Stop()
			due = timer.C
		}
	}
	select {
	case <-ctx.Done():
	case <-e.wake:
	case <-due:
	}
	return nil
}
