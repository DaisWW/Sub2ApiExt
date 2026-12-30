// Adapted from Ikaleio/dubias shared/tokenizer-posterior.ts (faad7e4).
// See DUBIAS-LICENSE. Input counts are compared relative to the empty wrapper.
package main

import (
	_ "embed"
	"encoding/json"
	"math"
	"regexp"
	"slices"
	"strings"
	"sync"
)

//go:embed tokenizer_bank.json
var tokenizerJSON []byte

type tokenizerClass struct {
	ID, Series   string
	Aliases      []string
	Counts       []int
	Alternatives map[int][]int
}

type tokenizerBank struct {
	Version string `json:"generated_at"`
	Wrapper struct{ Prefix, Suffix string }
	Probes  []struct{ ID, Text string }
	Classes []tokenizerClass
	API     []struct{ Pattern, Class string } `json:"api_models"`
}

var tokenizerData = func() tokenizerBank {
	var bank tokenizerBank
	if err := json.Unmarshal(tokenizerJSON, &bank); err != nil {
		panic(err)
	}
	return bank
}()

func (c tokenizerClass) distance(j, delta int) int {
	if j < 0 {
		return absCount(delta)
	}
	d := absCount(delta - c.Counts[j])
	for _, n := range c.Alternatives[j] {
		d = min(d, absCount(delta-n))
	}
	return d
}

func absCount(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

type tokenCount struct {
	Index  int `json:"index"` // -1 is the empty wrapper
	Tokens int `json:"tokens"`
}

type tokenizerScore struct {
	class          int
	exact, related float64
}

type tokenizerFit struct {
	scores         []tokenizerScore
	alien, unknown float64
}

func geometric(d int, p float64) float64 {
	return (1 - p) / (1 + p) * math.Pow(p, float64(absCount(d)))
}

func residual(d int, rate float64) float64 {
	return (1-rate)*geometric(d, .02) + rate*geometric(d, .85) + 1e-6
}

var alienScale = func() []float64 {
	values := make([]int, len(tokenizerData.Classes))
	scale := make([]float64, len(tokenizerData.Probes))
	for j := range scale {
		for i, c := range tokenizerData.Classes {
			values[i] = c.Counts[j]
		}
		slices.Sort(values)
		scale[j] = math.Exp(-1 / max(1.5, .15*float64(values[len(values)/2])))
	}
	return scale
}()

// At most 22 observations with a 1e-6 floor keep the products representable.
func fitTokenizer(rows []tokenCount) tokenizerFit {
	classes := tokenizerData.Classes
	n := float64(len(classes))
	fit := tokenizerFit{scores: make([]tokenizerScore, len(classes))}
	for offset := rows[0].Tokens - 3; offset <= rows[0].Tokens+3; offset++ {
		alien := .1
		for _, row := range rows {
			if row.Index < 0 {
				alien *= residual(row.Tokens-offset, .02)
				continue
			}
			var sum float64
			for _, c := range classes {
				sum += geometric(c.distance(row.Index, row.Tokens-offset), alienScale[row.Index])
			}
			alien *= sum/n + 1e-6
		}
		fit.alien += alien
		for i, c := range classes {
			s := &fit.scores[i]
			s.class = i
			for _, pair := range [][2]float64{{.02, .4}, {.06, .4}, {.15, .2}, {.2, .3}, {.4, .4}, {.7, .3}} {
				value := pair[1] / n
				for _, row := range rows {
					rate := pair[0]
					if row.Index < 0 {
						rate = .02
					}
					value *= residual(c.distance(row.Index, row.Tokens-offset), rate)
				}
				if pair[0] < .2 {
					s.exact += .8 * value
				} else {
					s.related += .1 * value
				}
			}
		}
	}
	total := fit.alien
	for _, s := range fit.scores {
		total += s.exact + s.related
	}
	fit.alien /= total
	fit.unknown = fit.alien
	for i := range fit.scores {
		s := &fit.scores[i]
		s.exact /= total
		s.related /= total
		fit.unknown += s.related
	}
	slices.SortStableFunc(fit.scores, func(a, b tokenizerScore) int {
		if a.exact+a.related > b.exact+b.related {
			return -1
		}
		if a.exact+a.related < b.exact+b.related {
			return 1
		}
		return 0
	})
	return fit
}

func (c tokenizerClass) expected(j int) int {
	if a := c.Alternatives[j]; len(a) > 0 {
		return a[0]
	}
	return c.Counts[j]
}

// Cache normalized square roots. Their dot product measures the overlap
// between two predicted count distributions for one probe.
func probeRoots(j int) [][]float64 {
	classes := tokenizerData.Classes
	low, high := classes[0].expected(j), classes[0].expected(j)
	for _, c := range classes {
		low, high = min(low, c.expected(j)), max(high, c.expected(j))
	}
	roots := make([][]float64, 2*len(classes)+1)
	for i := range roots {
		v := make([]float64, high-low+49)
		var sum float64
		for k := range v {
			x := low - 24 + k
			if i == len(roots)-1 {
				for _, c := range classes {
					v[k] += geometric(x-c.expected(j), alienScale[j])
				}
			} else {
				rate := .06
				if i >= len(classes) {
					rate = .4
				}
				v[k] = residual(x-classes[i%len(classes)].expected(j), rate)
			}
			sum += v[k]
		}
		for k := range v {
			v[k] = math.Sqrt(v[k] / sum)
		}
		roots[i] = v
	}
	return roots
}

type probePair struct {
	a, b   int
	weight float64
}

// Greedily select texts that separate the remaining hypotheses, in batches of four.
func (fit tokenizerFit) next(asked map[int]bool, count int) []int {
	n := len(tokenizerData.Classes)
	weights := make([]float64, 2*n+1)
	if len(fit.scores) == 0 {
		for i := 0; i < n; i++ {
			weights[i] = 1
		}
	} else {
		for _, s := range fit.scores[:min(24, len(fit.scores))] {
			weights[s.class], weights[s.class+n] = s.exact, s.related
		}
		weights[2*n] = fit.alien
	}
	var pairs []probePair
	var sum float64
	for i, w := range weights {
		sum += w
		if i >= n || w == 0 {
			continue
		}
		for j := i + 1; j < len(weights); j++ {
			if weights[j] > 0 {
				pairs = append(pairs, probePair{i, j, math.Sqrt(w * weights[j])})
			}
		}
	}
	overlap := make([][]float64, len(tokenizerData.Probes))
	for j := range overlap {
		if asked[j] {
			continue
		}
		roots := tokenRoots()[j]
		v := make([]float64, len(pairs))
		for i, p := range pairs {
			for k, x := range roots[p.a] {
				v[i] += x * roots[p.b][k]
			}
		}
		overlap[j] = v
	}
	var chosen []int
	for len(chosen) < count {
		best, gain := -1, 0.0
		for j, v := range overlap {
			var g float64
			for i, o := range v {
				g += pairs[i].weight * (1 - o)
			}
			if g > gain {
				gain, best = g, j
			}
		}
		if best < 0 || gain < 1e-4*sum {
			break
		}
		for i, o := range overlap[best] {
			pairs[i].weight *= o
		}
		overlap[best] = nil
		chosen = append(chosen, best)
	}
	return chosen
}

var tokenRoots = sync.OnceValue(func() [][][]float64 {
	roots := make([][][]float64, len(tokenizerData.Probes))
	for j := range roots {
		roots[j] = probeRoots(j)
	}
	return roots
})

func (fit tokenizerFit) check(model string) (string, string) {
	top, relative := fit.scores[0], fit.scores[0]
	for _, s := range fit.scores {
		if s.exact > top.exact {
			top = s
		}
		if s.related > relative.related {
			relative = s
		}
	}
	name := tokenizerData.Classes[top.class].Series
	if fit.unknown > top.exact {
		name = "未收录的分词器"
		if relative.related >= fit.alien {
			name += "，接近 " + tokenizerData.Classes[relative.class].Series
		}
	}
	id := strings.ToLower(strings.TrimSpace(model))
	id, _, _ = strings.Cut(id[strings.LastIndex(id, "/")+1:], ":")
	status := func(p float64) string {
		if p >= .9 {
			return "一致"
		}
		if p <= .1 {
			return "不一致"
		}
		return "不确定"
	}
	for _, api := range tokenizerData.API {
		if ok, _ := regexp.MatchString(api.Pattern, id); !ok {
			continue
		}
		if api.Class == "" {
			return name, status(fit.unknown)
		}
		for _, s := range fit.scores {
			if tokenizerData.Classes[s.class].ID == api.Class {
				return name, status(s.exact)
			}
		}
	}
	var p float64
	found := false
	for _, s := range fit.scores {
		for _, pattern := range tokenizerData.Classes[s.class].Aliases {
			// The bank's four trailing negative lookaheads exclude related model names.
			base, exclude, _ := strings.Cut(pattern, "(?!")
			if ok, _ := regexp.MatchString(base, id); !ok {
				continue
			}
			if exclude != "" {
				if skip, _ := regexp.MatchString(base+"("+exclude, id); skip {
					continue
				}
			}
			found = true
			p += s.exact + s.related
			break
		}
	}
	if !found {
		return name, "无型号对照"
	}
	return name, status(p)
}
