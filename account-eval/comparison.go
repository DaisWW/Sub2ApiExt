package main

import (
	"math"
	"math/bits"
	"math/rand/v2"
	"slices"
	"strings"
)

// Use only complete, same-prompt samples. The low arm and extra MET draws
// never inflate the first-attempt accuracy denominator.
type comparison struct {
	AccountID int64           `json:"account_id"`
	Correct   int             `json:"correct"`
	Graded    int             `json:"graded"`
	Planned   int             `json:"planned"`
	MET       *equalityReport `json:"met,omitempty"`
	Swap      *effortReport   `json:"swap,omitempty"`
}

type equalityReport struct {
	Prompts          int     `json:"prompts"`
	Planned          int     `json:"planned"`
	MMD              float64 `json:"mmd2"`
	P                float64 `json:"p"`
	TargetCorrect    int     `json:"target_correct"`
	ReferenceCorrect int     `json:"reference_correct"`
	Graded           int     `json:"graded"`
}

type effortReport struct {
	Wins   int     `json:"wins"`
	Losses int     `json:"losses"`
	Ties   int     `json:"ties"`
	E      float64 `json:"e"`
	Peak   float64 `json:"peak"`
}

func (r Run) reportReady() bool {
	return r.ParentID == "" && (r.Status == "completed" || r.Status == "completed_with_errors")
}

func (r Run) compare(rows []Result) []comparison {
	if !r.reportReady() || r.Settings.METReference == 0 && !slices.ContainsFunc(r.Suite.Questions, func(q Question) bool { return q.Expected != "" }) {
		return nil
	}
	type sample struct {
		high, low *Result
		texts     []string
	}
	type key struct {
		aid int64
		id  string
	}
	byID := map[key]*sample{}
	for i := range rows {
		cell := &rows[i]
		if cell.Question < 0 || cell.Question >= len(r.Suite.Questions) || r.isFingerprint(cell.Question) || cell.Status != "completed" {
			continue
		}
		q := r.Suite.Questions[cell.Question]
		k := key{cell.AccountID, q.ID}
		s := byID[k]
		if s == nil {
			s = &sample{}
			byID[k] = s
		}
		if q.Trial == "low" {
			s.low = cell
			continue
		}
		if q.Trial == "" {
			s.high = cell
		}
		if s.high != nil && s.high.Model != "" && cell.Model == s.high.Model && strings.TrimSpace(cell.Answer) != "" {
			s.texts = append(s.texts, cell.Answer)
		}
	}
	var reports []comparison
	for _, a := range r.Accounts {
		c := comparison{AccountID: a.ID}
		ref := r.Settings.METReference
		if ref != 0 && ref != a.ID {
			c.MET = &equalityReport{}
		}
		if r.Settings.SwapLow != "" {
			c.Swap = &effortReport{E: 1, Peak: 1}
		}
		var kernels [][20]float64
		for i, q := range r.Suite.Questions {
			if r.isFingerprint(i) || q.Trial != "" {
				continue
			}
			s := byID[key{a.ID, q.ID}]
			if q.Expected != "" {
				c.Planned++
				if s != nil && s.high != nil && s.high.Correct != nil {
					c.Graded++
					if *s.high.Correct {
						c.Correct++
					}
					if sw := c.Swap; sw != nil && s.low != nil && s.low.Correct != nil && s.high.Model != "" && s.low.Model == s.high.Model {
						// Under exchangeability a discordant pair is a fair coin.
						// Fixed stake 1/2, ties leave the e-process unchanged.
						switch {
						case *s.low.Correct == *s.high.Correct:
							sw.Ties++
						case *s.high.Correct:
							sw.Wins++
							sw.E *= 1.5
						default:
							sw.Losses++
							sw.E *= 0.5
						}
						sw.Peak = math.Max(sw.Peak, sw.E)
					}
				}
			}
			if m := c.MET; m != nil && metQuestion(q) {
				m.Planned++
				b := byID[key{ref, q.ID}]
				if s == nil || b == nil || len(s.texts) != 3 || len(b.texts) != 3 || s.high.Model != b.high.Model {
					continue
				}
				kernels = append(kernels, permutations(s.texts, b.texts))
				m.Prompts++
				if s.high.Correct != nil && b.high.Correct != nil {
					m.Graded++
					if *s.high.Correct {
						m.TargetCorrect++
					}
					if *b.high.Correct {
						m.ReferenceCorrect++
					}
				}
			}
		}
		if len(kernels) > 0 {
			c.MET.MMD, c.MET.P = permutationTest(kernels)
		}
		if c.Planned > 0 || ref != 0 {
			reports = append(reports, c)
		}
	}
	return reports
}

// MET uses the positional Hamming kernel on the first 200 Unicode code points.
// Stratify permutations by prompt to preserve exactly three samples per arm.
// Cache all C(6,3) splits once instead of recomputing kernels for each draw.
func permutations(a, b []string) [20]float64 {
	var text [6][200]rune
	for i, s := range slices.Concat(a, b) {
		for j := range text[i] {
			text[i][j] = -1
		}
		copy(text[i][:], []rune(s))
	}
	var matches [6][6]int
	for i := range text {
		for j := range i {
			for p, r := range text[i] {
				if r == text[j][p] {
					matches[i][j]++
				}
			}
		}
	}
	var out [20]float64
	n := 0
	for mask := 0; mask < 64; mask++ {
		if bits.OnesCount(uint(mask)) != 3 {
			continue
		}
		var within, across int
		for i := range text {
			for j := range i {
				if (mask>>i)&1 == (mask>>j)&1 {
					within += matches[i][j]
				} else {
					across += matches[i][j]
				}
			}
		}
		out[n] = float64(3*within-2*across) / (9 * 200)
		n++
	}
	return out
}

func permutationTest(scores [][20]float64) (float64, float64) {
	rng := rand.New(rand.NewPCG(0, 0))
	var observed float64
	for _, v := range scores {
		observed += v[0]
	}
	const draws = 1000
	ge := 0
	for range draws {
		var d float64
		for _, v := range scores {
			d += v[rng.IntN(len(v))]
		}
		if d >= observed-1e-12 {
			ge++
		}
	}
	return observed / float64(len(scores)), float64(ge+1) / (draws + 1)
}
