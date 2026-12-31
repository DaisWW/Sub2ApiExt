package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strconv"
	"time"
)

var beijing = time.FixedZone("Asia/Shanghai", 8*3600)

type Schedule struct {
	GroupID     int64    `json:"group_id"`
	Enabled     bool     `json:"enabled"`
	Weekdays    []int    `json:"weekdays"`
	Start       string   `json:"start"`
	End         string   `json:"end"`
	Interval    int      `json:"interval_minutes"`
	Settings    Settings `json:"settings"`
	QuestionIDs []string `json:"question_ids,omitempty"`
	RetryCount  *int     `json:"retry_count,omitempty"`
	RetryDelay  *int     `json:"retry_delay_seconds,omitempty"`
}

var errMethods = errors.New("检测方法与所选题目或对照账户不兼容，请重新选择后保存")
var errMissingQuestion = errors.New("计划中的题目已删除，请重新选择后保存")

func (p Schedule) validate() error {
	for _, value := range []string{p.Start, p.End} {
		if _, err := time.Parse("15:04", value); err != nil || len(value) != 5 {
			return errors.New("时间格式须为 HH:MM")
		}
	}
	if p.Start >= p.End || p.Interval < 1 || p.Interval > 1440 {
		return errors.New("开始时间须早于结束时间，间隔须为 1–1440 分钟")
	}
	if p.RetryCount != nil && (*p.RetryCount < 0 || *p.RetryCount > 3) {
		return errors.New("自动重试次数须为 0–3 次")
	}
	if p.RetryDelay != nil && (*p.RetryDelay < 1 || *p.RetryDelay > 3600) {
		return errors.New("首次重试间隔须为 1–3600 秒")
	}
	var days [8]bool
	for _, d := range p.Weekdays {
		if d < 1 || d > 7 || days[d] {
			return errors.New("执行日期无效或重复")
		}
		days[d] = true
	}
	if len(p.Weekdays) == 0 {
		return errors.New("请至少选择一天")
	}
	if f := p.Settings.Fingerprint; f != nil {
		if f.Tokenizer || f.Recheck {
			return errors.New("定时检测不支持额外探测")
		}
	} else if len(p.QuestionIDs) == 0 {
		return errors.New("请至少选择一项检测")
	}
	if err := validateSelection(p.QuestionIDs); err != nil {
		return err
	}
	if (p.Settings.METReference != 0 || p.Settings.SwapLow != "") && len(p.QuestionIDs) == 0 {
		return errors.New("请为对照方法选择题目")
	}
	return p.Settings.validate(nil)
}

// Anchor each day to its configured start, independent of the previous run's duration.
func (p Schedule) next(from time.Time) (time.Time, time.Time) {
	if !p.Enabled {
		return time.Time{}, time.Time{}
	}
	from = from.In(beijing)
	start, _ := time.Parse("15:04", p.Start)
	end, _ := time.Parse("15:04", p.End)
	step := time.Duration(p.Interval) * time.Minute
	for i := 0; i <= 7; i++ {
		day := from.AddDate(0, 0, i)
		if !slices.Contains(p.Weekdays, (int(day.Weekday())+6)%7+1) {
			continue
		}
		at := time.Date(day.Year(), day.Month(), day.Day(), start.Hour(), start.Minute(), 0, 0, beijing)
		deadline := time.Date(day.Year(), day.Month(), day.Day(), end.Hour(), end.Minute(), 0, 0, beijing)
		if at.Before(from) {
			at = at.Add((1 + (from.Sub(at)-1)/step) * step)
		}
		if at.Before(deadline) {
			return at, deadline
		}
	}
	return time.Time{}, time.Time{}
}

func (s *Server) listSchedules(w http.ResponseWriter, r *http.Request) {
	items, err := s.store.schedules(r.Context())
	if err != nil {
		bad(w, 500, "无法读取检测设置")
		return
	}
	jsonReply(w, 200, map[string]any{"items": items})
}

func (s *Server) saveSchedules(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Groups []int64  `json:"group_ids"`
		Plan   Schedule `json:"schedule"`
	}
	if !decode(w, r, &req) {
		return
	}
	if len(req.Groups) == 0 {
		bad(w, 400, "请选择分组")
		return
	}
	p := req.Plan
	if err := p.validate(); err != nil {
		bad(w, 400, err.Error())
		return
	}
	ctx := r.Context()
	accounts, groups, err := s.source.catalog(ctx)
	if err != nil {
		bad(w, 503, "无法读取主服务分组")
		return
	}
	targets, err := p.targets(req.Groups, groups, accounts)
	if err != nil {
		bad(w, 400, err.Error())
		return
	}
	if err := s.store.saveSchedules(ctx, p, targets); err != nil {
		if errors.Is(err, errScheduleGroup) || errors.Is(err, errMissingQuestion) || errors.Is(err, errMethods) {
			bad(w, 400, err.Error())
		} else {
			bad(w, 500, "无法保存检测设置")
		}
		return
	}
	jsonReply(w, 200, map[string]bool{"ok": true})
}

var errScheduleGroup = errors.New("分组已停用或不存在")

func (p Schedule) targets(ids []int64, groups []Group, accounts []Account) (map[int64]*string, error) {
	targets := make(map[int64]*string, len(ids))
	for _, id := range ids {
		targets[id] = nil
	}
	for i := range groups {
		g := &groups[i]
		if _, selected := targets[g.ID]; selected && (!p.Enabled || !g.Disabled) {
			targets[g.ID] = &g.Name
		}
	}
	if p.Settings.METReference != 0 && p.Enabled {
		for group := range targets {
			var members []Account
			for _, a := range accounts {
				if a.Unsupported == "" && slices.Contains(a.GroupIDs, group) {
					members = append(members, a)
				}
			}
			if err := p.Settings.validateReference(members); err != nil {
				return nil, err
			}
		}
	}
	if !p.Enabled {
		return targets, nil
	}
	for _, name := range targets {
		if name == nil {
			return nil, errScheduleGroup
		}
	}
	now := time.Now()
	selected := func(id int64) bool { return targets[id] != nil }
	for _, a := range accounts {
		if !slices.ContainsFunc(a.GroupIDs, selected) || skipAccount(a, now) != "" {
			continue
		}
		if err := p.Settings.validateAccount(a); err != nil {
			return nil, err
		}
	}
	return targets, nil
}

func (s *Server) runSchedule(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		bad(w, 400, "无效的分组")
		return
	}
	if !decode(w, r, &struct{}{}) {
		return
	}
	op, ok := s.runOperation(w, r, []string{"schedule", r.PathValue("id")})
	if !ok {
		return
	}
	if op.Implicit {
		op = runOperation{}
	}
	queued, err := s.dispatchChecks(r.Context(), time.Now(), id, op)
	if op.Key != "" && (err == nil || errors.Is(err, errOperationExists)) && s.replayRun(w, r, op) {
		return
	}
	if errors.Is(err, errMethods) || errors.Is(err, errMissingQuestion) {
		bad(w, 409, err.Error())
		return
	}
	if err != nil {
		bad(w, 503, "定时检测创建失败")
		return
	}
	if !queued {
		bad(w, 409, "计划不存在、分组已停用、上一轮未结束或没有可检测账户")
		return
	}
	jsonReply(w, 200, map[string]bool{"ok": true})
}

func (s *Server) scheduleLoop(ctx context.Context) {
	for ctx.Err() == nil {
		now := time.Now()
		tick, cancel := context.WithTimeout(ctx, 30*time.Second)
		_, err := s.dispatchChecks(tick, now, 0, runOperation{})
		cancel()
		if err != nil && ctx.Err() == nil {
			log.Print("定时检测调度失败，本次未补跑")
		}
		cleanup, cancel := context.WithTimeout(ctx, 5*time.Second)
		err = s.store.purgeExpiredChecks(cleanup, now)
		cancel()
		if err != nil && ctx.Err() == nil {
			log.Print("定时检测历史清理未完成，下分钟重试")
		}
		timer := time.NewTimer(time.Until(now.Truncate(time.Minute).Add(time.Minute)))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func skipAccount(a Account, now time.Time) string {
	reason, _ := accountBlock(a, now)
	return reason
}

func accountBlock(a Account, now time.Time) (string, *time.Time) {
	switch {
	case a.Unsupported != "":
		return "协议不支持", nil
	case a.Status != "active" || !a.Schedulable:
		return "未启用或已停调", nil
	case a.TempUnschedulableUntil != nil && a.TempUnschedulableUntil.After(now):
		return "临时停调", nil
	case a.RateLimitResetAt != nil && a.RateLimitResetAt.After(now):
		return "限流中", a.RateLimitResetAt
	}
	return "", nil
}

type checkMember struct {
	round, account       int64
	name, model, skipped string
	items                []checkItem
}

type checkItem struct {
	runID, name, format string
	position            int // zero is the independent fingerprint run
}

type checkBatch struct {
	run  Run
	seen map[int64]bool
}

// Group, display label and account concurrency do not affect the request.
// Use comparable values so matching a member never serializes the entire prompt.
type checkKey struct {
	platform, model, protocol, reasoning, prompt, format string
	timeout, maxTokens                                   int
	fingerprint                                          FingerprintOptions
	benchmark, expected, swap                            string
	reference                                            int64
	bundle                                               [32]byte
}

type checkBatches struct {
	byKey map[checkKey]*checkBatch
	order []*Run
}

func (all *checkBatches) add(a Account, cfg Settings, q *Question, bundle *trialBundle) string {
	k := checkKey{platform: a.Platform, model: cfg.Models[a.Platform], protocol: cfg.Protocols[a.Platform],
		reasoning: cfg.Reasoning, timeout: cfg.Timeout, maxTokens: cfg.MaxTokens}
	if k.protocol == "" {
		k.protocol = "auto"
	}
	if bundle != nil {
		k.bundle, k.reference, k.swap = bundle.key, cfg.METReference, cfg.SwapLow
		cfg.Fingerprint = nil
	} else {
		cfg.METReference, cfg.SwapLow = 0, ""
		if q != nil {
			k.prompt, k.format, k.benchmark, k.expected = q.Prompt, q.Format, q.Benchmark, q.Expected
			cfg.Fingerprint = nil
		} else {
			k.fingerprint = *cfg.Fingerprint
		}
	}
	b := all.byKey[k]
	if b == nil {
		cfg.Models = map[string]string{a.Platform: k.model}
		cfg.Protocols = map[string]string{a.Platform: k.protocol}
		b = &checkBatch{run: Run{ID: newID(), Settings: cfg, Scheduled: true}, seen: map[int64]bool{}}
		if bundle != nil {
			b.run.Suite = Suite{Name: fmt.Sprintf("方法对照 · %d 题", len(bundle.questions)), Questions: cfg.trials(bundle.questions)}
		} else if q != nil {
			b.run.Suite = Suite{Name: q.Name, Questions: []Question{*q}}
		}
		all.byKey[k] = b
		all.order = append(all.order, &b.run)
	}
	b.run.Settings.Concurrency = min(b.run.Settings.Concurrency, cfg.Concurrency)
	if !b.seen[a.ID] {
		b.run.Accounts = append(b.run.Accounts, a)
		b.seen[a.ID] = true
	}
	return b.run.ID
}

func (all *checkBatches) addMember(round int64, slot *checkSlot, a Account, now time.Time) checkMember {
	p := slot.plan
	m := checkMember{round: round, account: a.ID, name: a.Name, model: p.Settings.Models[a.Platform], skipped: skipAccount(a, now)}
	if m.skipped != "" {
		return m
	}
	if p.Settings.validateAccount(a) != nil {
		m.skipped = "检测参数不兼容"
		return m
	}
	m.items = make([]checkItem, 0, len(slot.questions)+1)
	if p.Settings.Fingerprint != nil {
		m.items = append(m.items, checkItem{runID: all.add(a, p.Settings, nil, nil)})
	}
	for i := range slot.questions {
		q := &slot.questions[i]
		m.items = append(m.items, checkItem{position: i + 1, runID: all.add(a, p.Settings, q, nil), name: q.Name, format: q.Format})
	}
	if len(slot.bundle.questions) > 0 {
		m.items = append(m.items, checkItem{position: len(slot.questions) + 1, runID: all.add(a, p.Settings, nil, &slot.bundle), format: "bundle"})
	}
	return m
}

// Manual checks have no deadline. The send path still checks current membership.
type checkSlot struct {
	plan         Schedule
	at, deadline time.Time
	name         string
	accounts     []*Account
	questions    []Question
	bundle       trialBundle
}

func dueChecks(plans []Schedule, now time.Time, manualGroup int64) map[int64]*checkSlot {
	due := make(map[int64]*checkSlot)
	slot := now.Truncate(time.Minute)
	for _, p := range plans {
		if manualGroup != 0 {
			if manualGroup == p.GroupID {
				due[p.GroupID] = &checkSlot{plan: p, at: now.Truncate(time.Second)}
				break
			}
		} else if at, deadline := p.next(slot); at.Equal(slot) {
			due[p.GroupID] = &checkSlot{plan: p, at: at, deadline: deadline}
		}
	}
	return due
}

func (s *Server) dispatchChecks(ctx context.Context, now time.Time, manualGroup int64, op runOperation) (bool, error) {
	plans, err := s.store.schedules(ctx)
	if err != nil {
		return false, err
	}
	due := dueChecks(plans, now, manualGroup)
	if len(due) == 0 {
		return false, nil
	}
	accounts, groups, err := s.source.catalog(ctx)
	if err != nil {
		return false, err
	}
	var slots []*checkSlot
	for _, g := range groups {
		if slot := due[g.ID]; slot != nil && !g.Disabled {
			slot.name = g.Name
			slots = append(slots, slot)
		}
	}
	if len(slots) == 0 {
		return false, nil
	}
	for i := range accounts {
		a := &accounts[i]
		for _, id := range a.GroupIDs {
			if slot := due[id]; slot != nil {
				slot.accounts = append(slot.accounts, a)
			}
		}
	}
	// Repeated links to a group append the same account pointer consecutively.
	for _, slot := range slots {
		slot.accounts = slices.Compact(slot.accounts)
	}
	queued, err := s.store.enqueueChecks(ctx, slots, now, op)
	if queued {
		s.engine.notify()
	}
	return queued, err
}

func (slot *checkSlot) referenceReady(now time.Time) bool {
	cfg := slot.plan.Settings
	if cfg.METReference == 0 {
		return true
	}
	var active []Account
	for _, a := range slot.accounts {
		if skipAccount(*a, now) == "" && cfg.validateAccount(*a) == nil {
			active = append(active, *a)
		}
	}
	return cfg.validateReference(active) == nil
}
