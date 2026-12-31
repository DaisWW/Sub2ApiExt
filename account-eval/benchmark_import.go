package main

import (
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
)

// Read only the columns used by the evaluator. Imported files are never saved;
// the administrator reviews the draft before the ordinary suite save.
func previewBenchmark(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Kind    string `json:"kind"`
		Content string `json:"content"`
		Start   int    `json:"start"`
		Count   int    `json:"count"`
	}
	if !decode(w, r, &input) {
		return
	}
	v, err := importBenchmark(input.Kind, strings.TrimPrefix(input.Content, "\ufeff"), input.Start, input.Count)
	if err != nil {
		bad(w, 400, err.Error())
		return
	}
	jsonReply(w, 200, v)
}

func importBenchmark(kind, body string, start, count int) (Suite, error) {
	titles := map[string]string{"gpqa": "GPQA Diamond", "medqa": "MedQA", "scalr": "LegalBench SCALR", "llmmap": "LLMmap"}
	title := titles[kind]
	out := Suite{Name: title}
	invalid := errors.New("请检查题库类型、文件格式、起始题号和标准答案")
	if title == "" || start < 1 || start > 100000 || count < 1 || count > 100 {
		return out, invalid
	}
	questions := []Question{}
	switch kind {
	case "llmmap":
		var prompts []string
		if json.Unmarshal([]byte(body), &prompts) != nil || len(prompts) != 8 {
			return out, errors.New("请选择 LLMmap 0.2 的 8 道原始 queries JSON")
		}
		for _, prompt := range prompts {
			questions = append(questions, Question{Prompt: prompt})
		}
		start = 1
	case "medqa":
		lines := strings.Split(strings.TrimSpace(body), "\n")
		for i := start - 1; i < len(lines) && len(questions) < count; i++ {
			var row struct {
				Question string
				Options  map[string]string
				Key      string `json:"answer_idx"`
			}
			if json.Unmarshal([]byte(lines[i]), &row) != nil || len(row.Options) < 4 || len(row.Options) > 5 || row.Options[row.Key] == "" {
				return out, invalid
			}
			var choices []string
			for j := range len(row.Options) {
				choices = append(choices, row.Options[string(rune('A'+j))])
			}
			questions = append(questions, choiceQuestion(row.Question, choices, row.Key, false))
		}
	default:
		in := csv.NewReader(strings.NewReader(body))
		if kind == "scalr" {
			in.Comma = '\t'
		}
		header, err := in.Read()
		if err != nil {
			return out, invalid
		}
		for i := 1; len(questions) < count; i++ {
			values, err := in.Read()
			if err == io.EOF {
				break
			}
			if err != nil {
				return out, invalid
			}
			if i < start {
				continue
			}
			row := map[string]string{}
			for j, h := range header {
				row[strings.TrimSpace(h)] = strings.TrimSpace(values[j])
			}
			if kind == "gpqa" {
				choices := []string{row["Correct Answer"], row["Incorrect Answer 1"], row["Incorrect Answer 2"], row["Incorrect Answer 3"]}
				// Deterministic per row, so re-importing the same file keeps the key.
				order := rand.New(rand.NewPCG(42, uint64(i))).Perm(4)
				var opts []string
				var key string
				for j, k := range order {
					opts = append(opts, choices[k])
					if k == 0 {
						key = string(rune('A' + j))
					}
				}
				questions = append(questions, choiceQuestion(row["Question"], opts, key, false))
			} else {
				var choices []string
				for j := range 5 {
					choices = append(choices, row["choice_"+strconv.Itoa(j)])
				}
				questions = append(questions, choiceQuestion(row["question"], choices, row["answer"], true))
			}
		}
	}
	for i, q := range questions {
		q.Benchmark, q.Name, q.Format = kind, fmt.Sprintf("%s · %d", title, start+i), "text"
		out.Questions = append(out.Questions, q)
	}
	if err := out.validate(); err != nil {
		return out, err
	}
	out.Name = fmt.Sprintf("%s · %d–%d", title, start, start+len(questions)-1)
	return out, nil
}

func choiceQuestion(prompt string, choices []string, key string, numeric bool) Question {
	labels := "ABCDE"
	if numeric {
		labels = "01234"
	}
	if strings.TrimSpace(prompt) == "" {
		return Question{}
	}
	for j, choice := range choices {
		if strings.TrimSpace(choice) == "" {
			return Question{}
		}
		prompt += "\n" + labels[j:j+1] + ". " + choice
	}
	return Question{Prompt: prompt + "\nExplain your reasoning. On the final line output only the chosen option label (" + labels[:len(choices)] + ").", Expected: key}
}
