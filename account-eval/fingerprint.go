package main

import (
	"context"
	"fmt"
	"os"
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

type fingerprintEnvironment struct {
	State string `json:"state"`
	Build string `json:"build,omitempty"`
}

// The queue prepares the reference bank once per batch before any account is charged.
type fingerprintLibrary struct {
	mu      sync.Mutex
	cache   string
	sources []string
	env     fingerprintEnvironment
}

func (f *fingerprintLibrary) status() fingerprintEnvironment {
	f.mu.Lock()
	defer f.mu.Unlock()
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
	f.env = fingerprintEnvironment{State: "preparing"}
	f.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	detector, err := lmfpd.Load(ctx, lmfpd.LoadOptions{Cache: f.cache, Sources: f.sources})
	f.mu.Lock()
	defer f.mu.Unlock()
	if err != nil {
		f.env = fingerprintEnvironment{State: "failed"}
		return nil, fmt.Errorf("指纹参考库准备失败，请检查账户测评服务的网络、代理和数据卷，然后重试")
	}
	f.env = fingerprintEnvironment{State: "ready", Build: detector.BuiltAt()}
	return detector, nil
}

type FingerprintSample struct {
	Reused       bool   `json:"reused,omitempty"`
	FailureStage string `json:"failure_stage,omitempty"`
	OutputKnown  bool   `json:"output_known,omitempty"`
	Model        string `json:"model,omitempty"`
	Status       string `json:"status"`
	Error        string `json:"error,omitempty"`
	Text         string `json:"text,omitempty"`
	Count        int    `json:"count"`
	DurationMS   int64  `json:"duration_ms"`
	InputTokens  int64  `json:"input_tokens"`
	OutputTokens int64  `json:"output_tokens"`
}

type FingerprintResult struct {
	Build     string              `json:"build"`
	Collected int                 `json:"collected"`
	Samples   []FingerprintSample `json:"samples,omitempty"`
	Analysis  *lmfpd.Analysis     `json:"analysis,omitempty"`
}

func (cell *Result) recordFingerprintSample(index int, r Result) {
	report := cell.Fingerprint
	report.Samples[index] = FingerprintSample{
		Status: r.Status, FailureStage: r.FailureStage, OutputKnown: r.OutputKnown,
		Model: r.Model, Error: r.Error, Text: r.Answer, Count: len(lmfpd.ParseNumbers(r.Answer)),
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

func (e *accountWorker) fingerprintRound(ctx context.Context, d *lmfpd.Detector, cell Result, s Settings, challenges []FingerprintChallenge) (Result, error) {
	f := s.Fingerprint
	start := time.Now()
	report := &FingerprintResult{Build: d.BuiltAt(), Samples: make([]FingerprintSample, len(challenges))}
	previous := cell.Fingerprint
	cell.Fingerprint = report
	cell.Status = "running"
	// Reused samples incur no new usage. Every new sample must report its own.
	cell.OutputKnown = true
	for i := range report.Samples {
		report.Samples[i].Status = "queued"
		if previous != nil && i < len(previous.Samples) && previous.Samples[i].Reused {
			report.Samples[i] = previous.Samples[i]
			report.Collected++
			cell.Model = report.Samples[i].Model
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
				q := Question{Prompt: challenges[index].Prompt, Format: "text"}
				outcomes <- collected{index, e.ask(workCtx, cell.AccountID, s, q)}
			}
		}()
	}
	go func() { wg.Wait(); close(outcomes) }()
	outputs := make([]lmfpd.Output, len(challenges))
	for i, ch := range challenges {
		outputs[i].ExpectedCount = ch.ExpectedCount
		if report.Samples[i].Reused {
			outputs[i].Text = report.Samples[i].Text
		}
	}
	var saveErr error
	requestFailed := false
	for sample := range outcomes {
		i, r := sample.index, sample.result
		if saveErr != nil {
			continue
		}
		cell.recordFingerprintSample(i, r)
		if r.Status == "completed" {
			outputs[i].Text = r.Answer
		} else {
			requestFailed = true
		}
		cell.DurationMS = time.Since(start).Milliseconds()
		persistCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		saveErr = e.store.finish(persistCtx, cell)
		stop()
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
	analysis, err := d.Analyze(outputs, f.Strict)
	cell.Status = "completed"
	report.Analysis = analysis
	switch {
	case err != nil:
		cell.FailureStage = "指纹评分"
		cell.Status, cell.Error = "failed", "指纹评分失败，请检查参考库后重试"
	case requestFailed:
		cell.FailureStage = "采集样本"
		cell.Status, cell.Error = "incomplete", "部分采样请求未完成，可展开样本查看原因"
	case analysis.Decision == "unscorable" || analysis.UsedOutputs < len(challenges):
		cell.FailureStage = "指纹评分"
		cell.Status, cell.Error = "incomplete", "有效数字样本不足，可查看原始回答"
	}
	cell.DurationMS = time.Since(start).Milliseconds()
	return cell, nil
}

// A retry owns its sample snapshot even if the parent is subsequently deleted.
func reusableSamples(old *FingerprintResult, challenges []FingerprintChallenge) *FingerprintResult {
	if old == nil || len(old.Samples) != len(challenges) {
		return nil
	}
	report := &FingerprintResult{Samples: make([]FingerprintSample, len(challenges))}
	for i, sample := range old.Samples {
		report.Samples[i].Status = "queued"
		if sample.Status != "completed" || sample.Text == "" || len(lmfpd.ParseNumbers(sample.Text)) != challenges[i].ExpectedCount {
			continue
		}
		sample.Reused = true
		report.Samples[i] = sample
		report.Collected++
	}
	return report
}
