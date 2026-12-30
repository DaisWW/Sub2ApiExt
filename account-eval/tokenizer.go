package main

import "context"

type tokenizerReport struct {
	Bank     string       `json:"bank"`
	Requests int          `json:"requests"`
	Counts   []tokenCount `json:"counts,omitempty"`
	Name     string       `json:"name,omitempty"`
	Status   string       `json:"status,omitempty"`
	Error    string       `json:"error,omitempty"`
}

// Probe only once per account. No generated text enters the probe report.
func (e *accountWorker) probeTokenizer(ctx context.Context, cell *Result, s Settings) {
	bank := &tokenizerData
	probe := &tokenizerReport{Bank: bank.Version}
	cell.Fingerprint.Tokenizer = probe
	s.MaxTokens = 0
	s.Timeout = min(90, s.Timeout)
	asked := make(map[int]bool)
	ask := func(index int) bool {
		if ctx.Err() != nil {
			return false
		}
		text := ""
		if index >= 0 {
			text = bank.Probes[index].Text
			asked[index] = true
		}
		q := Question{Prompt: bank.Wrapper.Prefix + text + bank.Wrapper.Suffix, Format: "text", tokenizer: true}
		r := e.ask(ctx, cell.AccountID, s, q)
		probe.Requests++
		cell.InputTokens += r.InputTokens + r.cacheTokens
		cell.OutTokens += r.OutTokens
		cell.OutputKnown = cell.OutputKnown && r.OutputKnown
		switch {
		case r.Status != "completed":
			probe.Error = "分词器请求失败"
		case r.Model != cell.Model:
			probe.Error = "探测期间请求型号发生变化"
		case r.InputTokens+r.cacheTokens <= 0:
			probe.Error = "上游没有返回输入用量"
		default:
			probe.Counts = append(probe.Counts, tokenCount{Index: index, Tokens: int(r.InputTokens + r.cacheTokens)})
			return true
		}
		return false
	}
	if !ask(-1) {
		return
	}
	var fit tokenizerFit
	size := 3
	for len(asked) < 20 {
		group := fit.next(asked, min(size, 20-len(asked)))
		if len(group) == 0 {
			break
		}
		for _, index := range group {
			if !ask(index) {
				return
			}
		}
		fit = fitTokenizer(probe.Counts)
		if len(asked) >= 4 && max(fit.scores[0].exact, fit.unknown) >= .99 {
			break
		}
		size = 4
	}
	if !ask(-1) {
		return
	}
	if probe.Counts[0].Tokens != probe.Counts[len(probe.Counts)-1].Tokens {
		probe.Error = "两次基准输入用量不同，结果不可靠"
		return
	}
	probe.Name, probe.Status = fitTokenizer(probe.Counts).check(cell.Model)
}
