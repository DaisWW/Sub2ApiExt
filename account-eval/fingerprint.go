package main

import (
	"context"
	"fmt"
	"math"
	"os"
	"runtime/debug"
	"slices"
	"sync"
	"time"

	lmfpd "github.com/Ikaleio/dubias/sdk/go"
)

type FingerprintChallenge = lmfpd.Challenge

type FingerprintOptions struct {
	Count       int    `json:"count"`
	Rounds      int    `json:"rounds"`
	Parallel    int    `json:"parallel"`
	Strict      bool   `json:"strict"`
	Recheck     bool   `json:"recheck,omitempty"` // Legacy clients and saved runs only.
	Tokenizer   bool   `json:"tokenizer,omitempty"`
	NoStream    bool   `json:"no_stream"`
	ServiceTier string `json:"service_tier,omitempty"`
}

func (f FingerprintOptions) validate() error {
	if f.Count < 1 || f.Count > 3 || f.Parallel < 1 || f.Parallel > f.Count || f.Rounds < 1 || f.Rounds > 20 {
		return fmt.Errorf("每轮需 1–3 个样本、1–20 轮，轮内并发不能超过样本数")
	}
	if f.Strict && f.Count != 3 {
		return fmt.Errorf("严格模式需要每轮 3 个样本")
	}
	switch f.ServiceTier {
	case "", "default", "flex", "fast", "ultrafast":
		return nil
	default:
		return fmt.Errorf("无效的服务等级")
	}
}

func (f FingerprintOptions) plan() (Suite, [][]FingerprintChallenge, error) {
	suite := Suite{Name: "指纹识别"}
	rounds := make([][]FingerprintChallenge, f.Rounds)
	for i := range rounds {
		challenges, err := lmfpd.GenerateChallenges(f.Count)
		if err != nil {
			return Suite{}, nil, err
		}
		rounds[i] = challenges
		suite.Questions = append(suite.Questions, Question{Name: fmt.Sprintf("指纹识别 · 第 %d 轮", i+1), Format: "json"})
	}
	return suite, rounds, nil
}

var fingerprintSDK = func() string {
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, dep := range info.Deps {
			if dep.Path == "github.com/Ikaleio/dubias/sdk/go" {
				return dep.Version
			}
		}
	}
	return ""
}()

type fingerprintEnvironment struct {
	SDK   string `json:"sdk,omitempty"`
	State string `json:"state"`
	Build string `json:"build,omitempty"`
}

// The queue prepares the reference bank once per batch before any account is charged.
type fingerprintLibrary struct {
	mu      sync.Mutex
	loading chan struct{}
	cache   string
	sources []string
	env     fingerprintEnvironment
}

func (f *fingerprintLibrary) status() fingerprintEnvironment {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.loading != nil {
		return fingerprintEnvironment{State: "preparing"}
	}
	if f.env.State != "" {
		return f.env
	}
	if info, err := os.Stat(f.cache); err == nil && info.Size() > 0 {
		return fingerprintEnvironment{State: "cached"}
	}
	return fingerprintEnvironment{State: "missing"}
}

func (f *fingerprintLibrary) prepare(ctx context.Context) (*lmfpd.Detector, error) {
	f.mu.Lock()
	// Serialize loads of the shared cache while keeping status and cancellation responsive.
	for f.loading != nil {
		done := f.loading
		f.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-done:
		}
		f.mu.Lock()
	}
	if err := ctx.Err(); err != nil {
		f.mu.Unlock()
		return nil, err
	}
	f.loading = make(chan struct{})
	f.mu.Unlock()
	loadCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	detector, err := lmfpd.Load(loadCtx, lmfpd.LoadOptions{Cache: f.cache, Sources: f.sources})
	f.mu.Lock()
	defer f.mu.Unlock()
	close(f.loading)
	f.loading = nil
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		f.env = fingerprintEnvironment{State: "failed"}
		return nil, fmt.Errorf("指纹参考库准备失败，请检查账户测评服务的网络、代理和数据卷，然后重试")
	}
	f.env = fingerprintEnvironment{State: "ready", Build: detector.BuiltAt()}
	return detector, nil
}

type FingerprintSample struct {
	Replacement  *FingerprintChallenge `json:"replacement,omitempty"`
	Abnormal     bool                  `json:"abnormal,omitempty"`
	Capped       bool                  `json:"capped,omitempty"`
	Reused       bool                  `json:"reused,omitempty"`
	FailureStage string                `json:"failure_stage,omitempty"`
	OutputKnown  bool                  `json:"output_known,omitempty"`
	Model        string                `json:"model,omitempty"`
	Status       string                `json:"status"`
	Error        string                `json:"error,omitempty"`
	Text         string                `json:"text,omitempty"`
	Count        int                   `json:"count"`
	DurationMS   int64                 `json:"duration_ms"`
	InputTokens  int64                 `json:"input_tokens"`
	OutputTokens int64                 `json:"output_tokens"`
}

type FingerprintResult struct {
	SDK            string              `json:"sdk,omitempty"`
	Verdict        string              `json:"verdict,omitempty"`
	Leader         string              `json:"leader,omitempty"`
	ReferenceModel string              `json:"reference_model,omitempty"`
	Tokenizer      *tokenizerReport    `json:"tokenizer,omitempty"`
	Build          string              `json:"build"`
	Collected      int                 `json:"collected"`
	Samples        []FingerprintSample `json:"samples,omitempty"`
	Analysis       *lmfpd.Analysis     `json:"analysis,omitempty"`
}

func (cell *Result) recordFingerprintSample(index int, r Result) {
	report := cell.Fingerprint
	report.Samples[index] = FingerprintSample{
		Replacement: report.Samples[index].Replacement,
		Status:      r.Status, FailureStage: r.FailureStage, OutputKnown: r.OutputKnown,
		Model: r.Model, Error: r.Error, Text: r.Answer, Count: len(lmfpd.ParseNumbers(r.Answer)),
		Capped:     r.capped,
		DurationMS: r.DurationMS, InputTokens: r.InputTokens, OutputTokens: r.OutTokens,
	}
	report.Collected++
	cell.InputTokens += r.InputTokens
	cell.OutTokens += r.OutTokens
	cell.OutputKnown = cell.OutputKnown && r.OutputKnown
	if r.Model != "" {
		cell.Model = r.Model
	}
}

func (e *accountWorker) saveFingerprintProgress(cell Result) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := e.store.finish(ctx, cell)
	if err != nil {
		// The round may still be draining other samples before it returns.
		e.fail(err)
	}
	return err
}

type fingerprintScorer interface {
	BuiltAt() string
	Analyze([]lmfpd.Output, bool) (*lmfpd.Analysis, error)
}

func (e *accountWorker) fingerprintRound(ctx context.Context, d fingerprintScorer, cell Result, s Settings, challenges []FingerprintChallenge) (Result, error) {
	f := s.Fingerprint
	start := time.Now()
	report := &FingerprintResult{SDK: fingerprintSDK, Build: d.BuiltAt(), Samples: make([]FingerprintSample, len(challenges))}
	previous := cell.Fingerprint
	if len(cell.Attempts) > 0 {
		cell = Result{ID: cell.ID, RunID: cell.RunID, AccountID: cell.AccountID, Question: cell.Question, Attempts: cell.Attempts}
		var err error
		previous, err = reusableSamples(previous, challenges)
		if err != nil || previous == nil {
			cell.Status, cell.Error = "failed", "无法准备指纹补测"
			return cell, nil
		}
	}
	cell.Fingerprint = report
	cell.Status = "running"
	// Reused samples incur no new usage. Every new sample must report its own.
	cell.OutputKnown = true
	for i := range report.Samples {
		report.Samples[i].Status = "queued"
		if previous != nil && i < len(previous.Samples) {
			sample := previous.Samples[i]
			report.Samples[i].Replacement = sample.Replacement
			if sample.Reused {
				report.Samples[i] = sample
				report.Collected++
				cell.Model = sample.Model
			}
		}
	}
	type collected struct {
		index  int
		result Result
	}
	jobs := make(chan int, len(challenges))
	for i := range challenges {
		if !report.Samples[i].Reused {
			jobs <- i
		}
	}
	close(jobs)
	outcomes := make(chan collected, len(challenges))
	workCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	for i := 0; i < f.Parallel; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for index := range jobs {
				if workCtx.Err() != nil {
					return
				}
				ch := report.Samples[index].challenge(challenges[index])
				q := Question{Prompt: ch.Prompt, Format: "text"}
				if !f.Strict {
					q.numberLimit = ch.ExpectedCount
				}
				outcomes <- collected{index, e.ask(workCtx, cell.AccountID, s, q)}
			}
		}()
	}
	go func() { wg.Wait(); close(outcomes) }()
	outputs := make([]lmfpd.Output, len(challenges))
	for i, ch := range challenges {
		outputs[i].ExpectedCount = report.Samples[i].challenge(ch).ExpectedCount
		if report.Samples[i].Reused {
			outputs[i].Text = report.Samples[i].Text
		}
	}
	var saveErr error
	requestFailed := false
	deferred := 0
	needed := len(challenges) - report.Collected
	for sample := range outcomes {
		i, r := sample.index, sample.result
		if saveErr != nil {
			continue
		}
		if r.Status == "completed" {
			outputs[i].Text = r.Answer
		} else {
			// One permanent failure rules out automatically repairing this round.
			if !requestFailed || cell.issue.retryable && (!r.issue.retryable || r.issue.notBefore.After(cell.issue.notBefore)) {
				cell.issue = r.issue
			}
			requestFailed = true
			if r.Status == "waiting_retry" {
				deferred++
				continue
			}
		}
		cell.recordFingerprintSample(i, r)
		cell.DurationMS = time.Since(start).Milliseconds()
		saveErr = e.saveFingerprintProgress(cell)
		if saveErr != nil {
			cancel()
		}
	}
	if saveErr != nil {
		return cell, saveErr
	}
	for i := range report.Samples {
		if report.Samples[i].Status == "queued" {
			report.Samples[i].Status = "cancelled"
		}
	}
	if ctx.Err() != nil {
		return cell, nil
	}
	if deferred == needed && deferred > 0 {
		cell.Status = "waiting_retry"
		return cell, nil
	}
	for _, sample := range report.Samples {
		if sample.Model != "" && sample.Model != cell.Model {
			cell.issue = checkFailure{reason: "请求型号发生变化"}
			cell.Status, cell.FailureStage, cell.Error = "incomplete", "指纹评分", "本轮请求型号发生变化，请整轮重测"
			cell.DurationMS = time.Since(start).Milliseconds()
			return cell, nil
		}
	}
	analysis, err := d.Analyze(outputs, f.Strict)
	cell.Status = "completed"
	report.Analysis = analysis
	switch {
	case err != nil:
		cell.FailureStage = "指纹评分"
		cell.Status, cell.Error = "failed", "指纹评分失败，请检查参考库后重试"
	case report.detectAbnormal():
		cell.FailureStage = "指纹评分"
		cell.Status, cell.Error = "incomplete", "样本分布异常，结果不可靠。重试时会为异常样本换题。"
	case requestFailed:
		cell.FailureStage = "采集样本"
		cell.Status, cell.Error = "incomplete", "部分采样请求未完成，可展开样本查看原因"
	case analysis.Decision == "unscorable" || analysis.UsedOutputs < len(challenges):
		cell.FailureStage = "指纹评分"
		cell.Status, cell.Error = "incomplete", "有效数字样本不足，可查看原始回答"
	}
	if !requestFailed && cell.Status == "incomplete" {
		cell.issue = checkFailure{reason: "指纹样本无效", retryable: true}
	}
	if cell.Status == "completed" {
		report.classify(cell.Model)
		if f.Tokenizer && cell.Question == 0 {
			// Publish the ranking before the optional usage probes finish.
			cell.Status = "running"
			cell.DurationMS = time.Since(start).Milliseconds()
			if err := e.saveFingerprintProgress(cell); err != nil {
				return cell, err
			}
			e.probeTokenizer(ctx, &cell, s)
			cell.Status = "completed"
		}
	}
	cell.DurationMS = time.Since(start).Milliseconds()
	return cell, nil
}

func (s FingerprintSample) challenge(original FingerprintChallenge) FingerprintChallenge {
	if s.Replacement != nil {
		return *s.Replacement
	}
	return original
}

func (f *FingerprintResult) detectAbnormal() bool {
	for i, d := range f.Analysis.Diagnostics {
		if d.Accepted {
			numbers := lmfpd.ParseNumbers(f.Samples[i].Text)
			if len(numbers) > 0 && slices.Min(numbers) >= 200 {
				f.Samples[i].Abnormal = true
				f.Verdict = "abnormal"
			}
		}
	}
	return f.Verdict == "abnormal"
}

func (f *FingerprintResult) classify(requested string) {
	a := f.Analysis
	f.Leader = a.Prediction
	// Use the same reference names as Dubias holdout/evaluate.ts.
	known := func(model string) bool {
		return slices.ContainsFunc(a.Results, func(c lmfpd.AnalysisResult) bool { return c.Model == model })
	}
	if !known(requested) {
		alias := map[string]string{
			"gpt-6.1-sol":               "gpt-6-astra",
			"claude-haiku-4-5-20251001": "claude-haiku-4.5",
			"claude-sonnet-4-6":         "claude-sonnet-4.6",
			"claude-opus-4-6":           "claude-opus-4.6",
			"claude-opus-4-7":           "claude-opus-4.7",
			"claude-opus-4-8":           "claude-opus-4.8",
			"claude-opus-5-5":           "claude-opus-5.5",
		}[requested]
		if alias != "" && known(alias) {
			requested, f.ReferenceModel = alias, alias
		}
	}
	if a.Decision != "scored" || a.Probability == nil {
		return
	}
	switch {
	case !known(requested):
		f.Verdict = "unknown"
	case *a.Probability < 0.75:
		f.Verdict = "low"
	case a.Prediction == requested:
		f.Verdict = "match"
	default:
		f.Verdict = "mismatch"
	}
}

// A retry owns its sample snapshot even if the parent is subsequently deleted.
func reusableSamples(old *FingerprintResult, challenges []FingerprintChallenge) (*FingerprintResult, error) {
	if old == nil || len(old.Samples) != len(challenges) {
		return nil, nil
	}
	report := &FingerprintResult{Samples: make([]FingerprintSample, len(challenges))}
	used := map[int]bool{}
	model := ""
	for i, sample := range old.Samples {
		if sample.Model != "" {
			if model != "" && model != sample.Model {
				return nil, nil
			}
			model = sample.Model
		}
		if !sample.Abnormal {
			used[sample.challenge(challenges[i]).ExpectedCount] = true
		}
	}
	for i, sample := range old.Samples {
		ch := sample.challenge(challenges[i])
		next := &report.Samples[i]
		next.Status, next.Replacement = "queued", sample.Replacement
		if sample.Abnormal {
			// Three distinct lengths guarantee at least one free choice.
			fresh, err := lmfpd.GenerateChallenges(3)
			if err != nil {
				return nil, err
			}
			for _, candidate := range fresh {
				if !used[candidate.ExpectedCount] {
					next.Replacement = &candidate
					used[candidate.ExpectedCount] = true
					break
				}
			}
			continue
		}
		if sample.Status != "completed" || len(lmfpd.ParseNumbers(sample.Text)) < max(80, int(math.Ceil(float64(ch.ExpectedCount)*0.55))) {
			continue
		}
		sample.Reused = true
		*next = sample
		report.Collected++
	}
	return report, nil
}
