package main

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"time"

	lmfpd "github.com/Ikaleio/dubias/sdk/go"
)

const maxParallelBatches = 2

type Engine struct {
	fingerprints fingerprintLibrary
	store        *Store
	load         func(context.Context, int64) (CredentialAccount, error)
	evaluate     func(context.Context, CredentialAccount, Settings, Question) Result
	allowPrivate bool
	mu           sync.Mutex
	active       map[string]context.CancelFunc
	failure      error
	accountSlots chan struct{}
	wake         chan struct{}
}

func (e *Engine) notify() {
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

// Stop all upstream work as soon as persistence fails, before draining workers.
func (e *Engine) fail(err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.failure == nil {
		e.failure = err
		for _, cancel := range e.active {
			cancel()
		}
		e.notify()
	}
}

func (e *Engine) loop(ctx context.Context) error {
	var wg sync.WaitGroup
	for ctx.Err() == nil {
		id, batchCtx, err := e.claimBatch(ctx)
		if err != nil {
			if ctx.Err() == nil {
				e.fail(err)
			}
			break
		}
		if id == "" {
			if err := e.waitForWork(ctx); err != nil && ctx.Err() == nil {
				e.fail(err)
				break
			}
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := e.runBatch(batchCtx, id); err != nil {
				e.fail(err)
			}
			e.notify()
		}()
	}
	wg.Wait()
	return e.failure
}

const readyResult = "(status='queued' OR status='waiting_retry' AND json_extract(data,'$.retry_at_ms') <= unixepoch('subsec')*1000)"

func (e *Engine) claimBatch(ctx context.Context) (string, context.Context, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.failure != nil || len(e.active) >= maxParallelBatches {
		return "", nil, e.failure
	}
	var id string
	err := e.store.db.QueryRowContext(ctx, `UPDATE runs SET status='running'
		WHERE seq=(SELECT seq FROM runs WHERE status='queued'
		AND EXISTS(SELECT 1 FROM results WHERE run_id=runs.id AND `+readyResult+`)
		ORDER BY json_extract(data,'$.scheduled') IS TRUE,seq LIMIT 1) RETURNING id`).Scan(&id)
	if err == sql.ErrNoRows {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	if e.active == nil {
		e.active = make(map[string]context.CancelFunc)
	}
	batchCtx, cancel := context.WithCancel(ctx)
	e.active[id] = cancel
	return id, batchCtx, nil
}

func (e *Engine) cancelRun(ctx context.Context, id string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	status := "cancelled"
	cancel := e.active[id]
	if cancel != nil {
		status = "cancelling"
	}
	res, err := tx.ExecContext(ctx, `UPDATE runs SET status=? WHERE id=? AND status IN ('queued','running','cancelling')`, status, id)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return fmt.Errorf("任务已结束")
	}
	if _, err = tx.ExecContext(ctx, `UPDATE results SET status='cancelled' WHERE run_id=? AND status IN ('queued','waiting_retry')`, id); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if cancel != nil {
		cancel()
	}
	return nil
}

type accountWorker struct {
	*Engine
	scheduledRun string
	retry        int
	upstream     Evaluator
}

func (e *accountWorker) ask(ctx context.Context, accountID int64, s Settings, q Question) Result {
	requestCtx, cancel := context.WithTimeout(ctx, time.Duration(s.Timeout)*time.Second)
	defer cancel()
	a, err := e.load(requestCtx, accountID)
	if err != nil {
		return Result{Status: "failed", FailureStage: "读取账户", Error: "无法读取账户凭据"}
	}
	if e.scheduledRun != "" {
		if !e.store.permitCheck(requestCtx, e.scheduledRun, a.Account, time.Now, e.retry) {
			return Result{Status: "interrupted", FailureStage: "定时检测", Error: "检测时段已结束、分组已变更或无法确认计划"}
		}
		now := time.Now()
		if reason, reset := accountBlock(a.Account, now); reason != "" {
			if e.retry > 0 && reset != nil {
				return Result{Status: "waiting_retry", issue: checkFailure{reason: reason, retryable: true, notBefore: *reset}}
			}
			return Result{Status: "interrupted", FailureStage: "定时检测", Error: reason}
		}
	}
	if e.evaluate != nil {
		return e.evaluate(requestCtx, a, s, q)
	}
	return e.upstream.evaluate(requestCtx, a, s, q)
}

func (e *Engine) runBatch(ctx context.Context, id string) error {
	err := e.workBatch(ctx, id)
	// Do not let the engine reclaim a delayed batch until its old context is released.
	e.mu.Lock()
	defer e.mu.Unlock()
	if cancel := e.active[id]; cancel != nil {
		defer cancel()
		delete(e.active, id)
	}
	if err != nil {
		return err
	}
	return e.finishBatch(ctx, id)
}

func (e *Engine) workBatch(ctx context.Context, id string) error {
	initCtx, initCancel := context.WithTimeout(context.Background(), 5*time.Second)
	r, err := e.store.run(initCtx, id)
	if err != nil {
		initCancel()
		return err
	}
	cells, err := e.store.readResults(initCtx, id, "json_remove(data,'$.answer','$.html','$.fingerprint.analysis')", " AND "+readyResult)
	initCancel()
	if err != nil {
		return err
	}
	byAccount := map[int64][]Result{}
	var detector *lmfpd.Detector
	var prepareErr error
	for _, cell := range cells {
		if r.isFingerprint(cell.Question) {
			detector, prepareErr = e.fingerprints.prepare(ctx)
			break
		}
	}
	for _, c := range cells {
		byAccount[c.AccountID] = append(byAccount[c.AccountID], c)
	}
	work := make(chan []Result, len(r.Accounts))
	for _, a := range r.Accounts {
		if c := byAccount[a.ID]; len(c) > 0 {
			work <- c
		}
	}
	close(work)
	e.mu.Lock()
	if e.accountSlots == nil {
		e.accountSlots = make(chan struct{}, maxAccountConcurrency)
	}
	e.mu.Unlock()
	workerCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	failures := make(chan error, 1)
	failed := func(err error) {
		e.fail(err)
		select {
		case failures <- err:
		default:
		}
		cancel()
	}
	var wg sync.WaitGroup
	for range min(r.Settings.Concurrency, len(byAccount)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			runAccount := func(list []Result) {
				worker := accountWorker{Engine: e, upstream: Evaluator{allowPrivate: e.allowPrivate, direct: newDirectClient(e.allowPrivate)}}
				if r.Scheduled {
					worker.scheduledRun = id
				}
				defer worker.upstream.direct.CloseIdleConnections()
				for _, cell := range list {
					if workerCtx.Err() != nil {
						return
					}
					res, err := e.store.db.ExecContext(workerCtx, `UPDATE results SET status='running' WHERE id=? AND status=?`, cell.ID, cell.Status)
					if err != nil {
						if workerCtx.Err() == nil {
							failed(err)
						}
						return
					}
					n, err := res.RowsAffected()
					if err != nil {
						failed(err)
						return
					}
					if n != 1 {
						continue
					}
					worker.retry = len(cell.Attempts)
					var out Result
					if cell.Question < 0 || cell.Question >= len(r.Suite.Questions) {
						failed(fmt.Errorf("测评题目索引无效: %d", cell.Question))
						return
					}
					q := r.Suite.Questions[cell.Question]
					switch {
					case !r.isFingerprint(cell.Question):
						cfg := r.Settings
						cfg.Fingerprint = nil
						if q.Trial == "low" {
							cfg.Reasoning = cfg.SwapLow
						}
						out = worker.ask(workerCtx, cell.AccountID, cfg, q)
					case cell.Question >= len(r.Challenges) || len(r.Challenges[cell.Question]) != r.Settings.Fingerprint.Count:
						out = Result{Status: "failed", FailureStage: "指纹识别", Error: "原批次缺少完整挑战"}
					case prepareErr != nil:
						out = Result{Status: "failed", FailureStage: "准备参考库", Error: prepareErr.Error(), Fingerprint: cell.Fingerprint}
					default:
						out, err = worker.fingerprintRound(workerCtx, detector, cell, r.Settings, r.Challenges[cell.Question])
						if err != nil {
							failed(err)
							return
						}
					}
					out.ID = cell.ID
					out.RunID = id
					out.AccountID = cell.AccountID
					out.Question = cell.Question
					if workerCtx.Err() != nil {
						out.Status = "interrupted"
						out.Error = "服务停止或任务被取消"
					}
					if out.Status == "completed" {
						out.Correct = q.grade(out.Answer)
					}
					if r.Scheduled {
						out.recordAttempt(cell, q.Format, time.Now())
					}
					persistCtx, persistCancel := context.WithTimeout(context.Background(), 5*time.Second)
					err = e.store.finish(persistCtx, out)
					persistCancel()
					if err != nil {
						failed(err)
						return
					}
				}
			}
			for list := range work {
				select {
				case <-workerCtx.Done():
					return
				case e.accountSlots <- struct{}{}:
				}
				runAccount(list)
				<-e.accountSlots
			}
		}()
	}
	wg.Wait()
	select {
	case err := <-failures:
		return err
	default:
		return nil
	}
}

func (e *Engine) finishBatch(ctx context.Context, id string) error {
	persistCtx, persistCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer persistCancel()
	// The single SQLite connection serializes this transaction with cancelRun's guarded update.
	tx, err := e.store.db.BeginTx(persistCtx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var status string
	if err = tx.QueryRowContext(persistCtx, `SELECT status FROM runs WHERE id=?`, id).Scan(&status); err != nil {
		return err
	}
	if status == "cancelling" {
		status = "cancelled"
		_, err = tx.ExecContext(persistCtx, `UPDATE results SET status='cancelled' WHERE run_id=? AND status IN ('queued','interrupted','waiting_retry')`, id)
	} else {
		if ctx.Err() != nil {
			if _, err = tx.ExecContext(persistCtx, `UPDATE results SET status='interrupted' WHERE run_id=? AND status='queued'`, id); err != nil {
				return err
			}
		}
		var failed, waiting int
		err = tx.QueryRowContext(persistCtx, `SELECT COUNT(*) FILTER(WHERE status<>'completed'),COUNT(*) FILTER(WHERE status='waiting_retry') FROM results WHERE run_id=?`, id).Scan(&failed, &waiting)
		switch {
		case waiting > 0:
			status = "queued"
		case ctx.Err() != nil:
			status = "interrupted"
		case failed > 0:
			status = "completed_with_errors"
		default:
			status = "completed"
		}
	}
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(persistCtx, `UPDATE runs SET status=? WHERE id=?`, status, id); err != nil {
		return err
	}
	return tx.Commit()
}
