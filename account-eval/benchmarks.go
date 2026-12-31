package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

//go:embed aime2025.jsonl
var aimeData string

var answerKey = regexp.MustCompile(`^[0-9]{1,3}$`)

func validKey(kind, key string) bool {
	switch kind {
	case "aime2025":
		return answerKey.MatchString(key)
	case "gpqa":
		return len(key) == 1 && strings.Contains("ABCD", key)
	case "medqa":
		return len(key) == 1 && strings.Contains("ABCDE", key)
	case "scalr":
		return len(key) == 1 && strings.Contains("01234", key)
	}
	return false
}

func benchmarkSuites() []Suite {
	math := Suite{ID: "aime2025", Name: "AIME 2025 · 数学"}
	for i, line := range strings.Split(strings.TrimSpace(aimeData), "\n") {
		var item struct{ Question, Answer string }
		if err := json.Unmarshal([]byte(line), &item); err != nil {
			panic(err)
		}
		math.Questions = append(math.Questions, Question{ID: fmt.Sprintf("aime25-%02d", i+1), Name: fmt.Sprintf("AIME 2025 · %02d", i+1), Format: "text", Benchmark: "aime2025", Expected: strings.TrimSuffix(item.Answer, `^\circ`), Prompt: item.Question + "\nGive your reasoning, then end with a separate line containing only the integer answer in the range 0 to 999."})
	}
	logic := Suite{ID: "logic", Name: "随机推理 · 排列计数"}
	for i := 1; i <= 12; i++ {
		logic.Questions = append(logic.Questions, Question{ID: fmt.Sprintf("logic-%02d", i), Name: fmt.Sprintf("排列计数 · %02d", i), Format: "text", Benchmark: "logic", Prompt: "每批随机生成顺序约束，所有账户及高低推理强度使用同一道题。"})
	}
	return []Suite{math, logic}
}

var benchmarks = benchmarkSuites()

// An acyclic partial order has at least one solution. Count its linear extensions.
func permutationProblem(q Question) Question {
	const n = 12
	order := rand.Perm(n)
	var before [n]int
	var rules []string
	for j, b := range order {
		for _, a := range order[:j] {
			if j == 1 || rand.IntN(5) == 0 {
				before[b] |= 1 << a
				rules = append(rules, fmt.Sprintf("%c 在 %c 之前", 'A'+a, 'A'+b))
			}
		}
	}
	rand.Shuffle(len(rules), func(i, j int) { rules[i], rules[j] = rules[j], rules[i] })
	var count [1 << n]int
	count[0] = 1
	for mask, v := range count[:] {
		for i, required := range before {
			if mask&(1<<i) == 0 && mask&required == required {
				count[mask|1<<i] += v
			}
		}
	}
	q.Prompt = "将 A 到 L 这 12 个不同字母各使用一次排成一行。满足以下全部条件的排列共有多少种？\n" + strings.Join(rules, "，") + "。\n可以写推理过程，最后一行仅输出十进制整数，不加其他符号。"
	q.Expected = strconv.Itoa(count[len(count)-1])
	return q
}

func (q Question) grade(answer string) *bool {
	if q.Expected == "" {
		return nil
	}
	got := strings.TrimSpace(answer)
	if q.Benchmark != "" {
		got = strings.TrimSpace(got[strings.LastIndex(got, "\n")+1:])
		if strings.HasPrefix(got, `\boxed{`) && strings.HasSuffix(got, "}") {
			got = strings.TrimSpace(got[7 : len(got)-1])
		}
		got = strings.ToUpper(got)
		if q.Benchmark == "aime2025" && answerKey.MatchString(got) {
			n, _ := strconv.Atoi(got)
			want, _ := strconv.Atoi(q.Expected)
			correct := n == want
			return &correct
		}
	}
	correct := got == q.Expected
	return &correct
}

func validateSelection(ids []string) error {
	if len(ids) > 100 {
		return errors.New("每次最多选择 100 道题")
	}
	seen := map[string]bool{}
	for _, id := range ids {
		if (!validID.MatchString(id) && !builtinID(id)) || seen[id] {
			return errQuestionID
		}
		seen[id] = true
	}
	return nil
}

func builtinID(id string) bool {
	for _, s := range benchmarks {
		for _, q := range s.Questions {
			if id == q.ID {
				return true
			}
		}
	}
	return false
}

// One catalog per dispatch keeps generated prompts identical across overlapping groups.
type questionCatalog map[string]Question

func (catalog *questionCatalog) resolve(ctx context.Context, db interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, ids []string) ([]Question, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	if *catalog == nil {
		suites, err := readSuites(db.QueryContext(ctx, "SELECT data FROM suites"))
		if err != nil {
			return nil, err
		}
		*catalog = make(questionCatalog)
		for _, suite := range append(suites, benchmarks...) {
			for _, q := range suite.Questions {
				(*catalog)[q.ID] = q
			}
		}
	}
	out := make([]Question, 0, len(ids))
	for _, id := range ids {
		q, ok := (*catalog)[id]
		if !ok {
			return nil, errMissingQuestion
		}
		if q.Benchmark == "logic" && q.Expected == "" {
			q = permutationProblem(q)
			(*catalog)[id] = q
		}
		out = append(out, q)
	}
	return out, nil
}

// The official 0.2 default queries and pretrained conf use the same eight prompts.
// Verify the set even after editing, copying or combining saved suites.
func validateLLMmap(qs []Question) error {
	var probes []string
	for _, q := range qs {
		if q.Benchmark == "llmmap" {
			probes = append(probes, q.Prompt)
		}
	}
	if len(probes) == 0 {
		return nil
	}
	slices.Sort(probes)
	hash := sha256.Sum256([]byte(strings.Join(probes, "\x00")))
	if len(probes) != 8 || fmt.Sprintf("%x", hash) != "75b9362f8f4f47022f12510d8a4fb0d06972620fe6d7ff4adf6ec4f7305cb371" {
		return errors.New("LLMmap 需一起勾选 0.2 默认的 8 道原始题")
	}
	return nil
}

func (s Settings) validateMethods(qs []Question) error {
	if err := validateLLMmap(qs); err != nil {
		return err
	}
	if s.METReference != 0 && !slices.ContainsFunc(qs, metQuestion) {
		return errors.New("MET 需要至少一道文本或 JSON 题")
	}
	if s.SwapLow != "" && !slices.ContainsFunc(qs, func(q Question) bool { return q.Expected != "" }) {
		return errors.New("SWAP 需要至少一道带标准答案的题")
	}
	return nil
}

func metQuestion(q Question) bool { return q.Format != "html" && q.Benchmark != "llmmap" }

func (s Settings) validateReference(accounts []Account) error {
	if s.METReference == 0 {
		return nil
	}
	if len(accounts) < 2 || !slices.ContainsFunc(accounts, func(a Account) bool { return a.ID == s.METReference }) {
		return errors.New("MET 需勾选对照账户及至少一个待测账户")
	}
	for _, a := range accounts {
		if a.Platform != accounts[0].Platform || a.Unsupported != "" {
			return errors.New("MET 需要同一平台的可测账户")
		}
	}
	return nil
}

// Each request has its own queue cell. Repeated samples and their order survive retries.
func (s Settings) trials(qs []Question) []Question {
	if s.METReference == 0 && s.SwapLow == "" {
		return qs
	}
	var out []Question
	for _, q := range qs {
		out = append(out, q)
		if s.SwapLow != "" && q.Expected != "" {
			low := q
			low.Name += " · 对照 " + s.SwapLow
			low.Trial = "low"
			out = append(out, low)
			if rand.IntN(2) == 0 {
				i := len(out) - 1
				out[i], out[i-1] = out[i-1], out[i]
			}
		}
		if s.METReference != 0 && metQuestion(q) {
			for _, trial := range []string{"2", "3"} {
				repeat := q
				repeat.Name += " · MET " + trial
				repeat.Trial = trial
				out = append(out, repeat)
			}
		}
	}
	return out
}

// Keep comparison samples together for analysis. HTML stays a standalone preview.
// A trial bundle is reusable only when its questions, order and methods match.
type trialBundle struct {
	questions []Question
	key       [32]byte
}

func (slot *checkSlot) prepareTrials() {
	s := slot.plan.Settings
	var paired, plain []Question
	for _, q := range slot.questions {
		if s.METReference != 0 && metQuestion(q) || s.SwapLow != "" && q.Expected != "" || q.Benchmark == "llmmap" {
			paired = append(paired, q)
		} else {
			plain = append(plain, q)
		}
	}
	if len(paired) == 0 {
		return
	}
	data, _ := json.Marshal(paired)
	slot.bundle = trialBundle{paired, sha256.Sum256(data)}
	slot.questions = plain
}
