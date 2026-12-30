package main

import (
	"context"
	"math"
	"slices"
	"testing"
)

// Reference plans and probabilities from Dubias tokenizer-posterior.ts at faad7e4.
func TestTokenizerReference(t *testing.T) {
	for _, tc := range []struct {
		class      int
		indexes    []int
		confidence float64
		status     string
	}{
		{0, []int{51, 39, 13, 53, 41, 49, 47, 16, 66, 14, 57}, 0.9925053211098693, "一致"},
		{6, []int{51, 39, 13, 42, 43, 0, 4, 12, 7, 33, 36}, 0.9925053211088768, "不一致"},
		{18, []int{51, 39, 13, 35, 20, 6, 59, 34, 49, 48, 47}, 0.9925053211097865, "不一致"},
	} {
		c := tokenizerData.Classes[tc.class]
		worker := accountWorker{Engine: &Engine{load: func(context.Context, int64) (CredentialAccount, error) { return CredentialAccount{}, nil }}}
		worker.evaluate = func(_ context.Context, _ CredentialAccount, s Settings, q Question) Result {
			if !q.tokenizer || s.Timeout != 90 || s.MaxTokens != 0 {
				t.Fatal("incorrect probe settings")
			}
			r := Result{Status: "completed", Model: "gpt-5", InputTokens: 15, OutputKnown: true, OutTokens: 2}
			for j, p := range tokenizerData.Probes {
				if q.Prompt == tokenizerData.Wrapper.Prefix+p.Text+tokenizerData.Wrapper.Suffix {
					r.InputTokens += int64(c.Counts[j])
				}
			}
			return r
		}
		cell := Result{Fingerprint: &FingerprintResult{}, Model: "gpt-5", OutputKnown: true}
		worker.probeTokenizer(context.Background(), &cell, Settings{Timeout: 120, MaxTokens: 500})
		probe := cell.Fingerprint.Tokenizer
		var plan []int
		for _, step := range probe.Counts {
			if step.Index >= 0 {
				plan = append(plan, step.Index)
			}
		}
		if !slices.Equal(plan, tc.indexes) || probe.Status != tc.status || probe.Name != c.Series || probe.Requests != 13 || cell.OutTokens != 26 || !cell.OutputKnown {
			t.Fatalf("%s: got %v, %s %s, %d requests", c.ID, plan, probe.Name, probe.Status, probe.Requests)
		}
		if math.Abs(fitTokenizer(probe.Counts).scores[0].exact-tc.confidence) > 1e-10 {
			t.Fatal("posterior differs")
		}
	}
}

func TestTokenizerMissingUsageStops(t *testing.T) {
	worker := accountWorker{Engine: &Engine{load: func(context.Context, int64) (CredentialAccount, error) { return CredentialAccount{}, nil },
		evaluate: func(context.Context, CredentialAccount, Settings, Question) Result {
			return Result{Status: "completed", Model: "a", Answer: "not stored"}
		}}}
	cell := Result{Status: "completed", Model: "a", Fingerprint: &FingerprintResult{Verdict: "match"}, OutputKnown: true}
	worker.probeTokenizer(context.Background(), &cell, Settings{Timeout: 10})
	probe := cell.Fingerprint.Tokenizer
	if probe.Requests != 1 || probe.Error == "" || probe.Status != "" || cell.Status != "completed" || cell.Fingerprint.Verdict != "match" || cell.OutputKnown {
		t.Fatal(probe)
	}
}

func TestTokenizerBaselineDriftAndCancellation(t *testing.T) {
	for _, cancelEarly := range []bool{false, true} {
		ctx, cancel := context.WithCancel(context.Background())
		worker := accountWorker{Engine: &Engine{load: func(context.Context, int64) (CredentialAccount, error) { return CredentialAccount{}, nil }}}
		seen := 0
		worker.evaluate = func(_ context.Context, _ CredentialAccount, _ Settings, q Question) Result {
			if cancelEarly {
				cancel()
			}
			n := int64(15)
			if q.Prompt == tokenizerData.Wrapper.Prefix+tokenizerData.Wrapper.Suffix {
				n += int64(seen)
				seen++
			}
			return Result{Status: "completed", Model: "model", InputTokens: n}
		}
		cell := Result{Model: "model", Fingerprint: &FingerprintResult{}}
		worker.probeTokenizer(ctx, &cell, Settings{Timeout: 30})
		cancel()
		report := cell.Fingerprint.Tokenizer
		if report.Status != "" || report.Requests > 22 || (cancelEarly && report.Requests != 1) || (!cancelEarly && (seen != 2 || report.Error == "")) {
			t.Fatal(report)
		}
	}
}
