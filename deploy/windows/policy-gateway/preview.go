package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/klauspost/compress/zstd"
)

type snippet struct{ text, kind string }

const (
	previewUser         = "user"
	previewContinuation = "continuation"
	previewTooLarge     = "skipped_too_large"
	previewCaptureBusy  = "skipped_busy"
	previewIncomplete   = "skipped_incomplete"
	previewEncoding     = "skipped_encoding"
	previewDecode       = "skipped_decode"
	previewInvalidJSON  = "skipped_invalid_json"
	previewUnrecognized = "skipped_unrecognized"
	previewNoText       = "skipped_no_text"
)

type previewParser struct{ z *zstd.Decoder }

func (p *previewParser) close() {
	if p.z != nil {
		p.z.Close()
	}
}

func (p *previewParser) parse(data []byte, encoding string) snippet {
	var reader io.Reader
	switch encoding {
	case "", "identity":
	case "gzip":
		gz, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return snippet{kind: previewDecode}
		}
		defer gz.Close()
		reader = gz
	case "zstd":
		if p.z == nil {
			z, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderLowmem(true), zstd.WithDecoderMaxWindow(8<<20))
			if err != nil {
				return snippet{kind: previewDecode}
			}
			p.z = z
		}
		if p.z.Reset(bytes.NewReader(data)) != nil {
			return snippet{kind: previewDecode}
		}
		defer p.z.Reset(nil)
		reader = p.z
	default:
		return snippet{kind: previewEncoding}
	}
	if reader != nil {
		raw, err := io.ReadAll(io.LimitReader(reader, maxCapture+1))
		if len(raw) > maxCapture {
			return snippet{kind: previewTooLarge}
		}
		if err != nil {
			return snippet{kind: previewDecode}
		}
		data = raw
	}
	data = bytes.TrimSpace(data)
	if len(data) == 0 {
		return snippet{kind: previewInvalidJSON}
	}
	if data[0] != '{' {
		if !json.Valid(data) {
			return snippet{kind: previewInvalidJSON}
		}
		return snippet{kind: previewUnrecognized}
	}
	var payload struct{ Input, Messages json.RawMessage }
	if json.Unmarshal(data, &payload) != nil {
		return snippet{kind: previewInvalidJSON}
	}
	foundInput := false
	kind := previewNoText
	for _, raw := range [...]json.RawMessage{payload.Input, payload.Messages} {
		if len(raw) == 0 {
			continue
		}
		foundInput = true
		var input snippet
		if json.Unmarshal(raw, &input) != nil {
			return snippet{kind: previewUnrecognized}
		}
		if input.kind == previewUser || input.kind == previewContinuation {
			return input
		}
		if input.kind == previewUnrecognized {
			kind = previewUnrecognized
		}
	}
	if foundInput {
		return snippet{kind: kind}
	}
	return snippet{kind: previewUnrecognized}
}

// Only the final item belongs to this request. Looking back for a user
// would replay a previous question on tool results and continuations.
func (v *snippet) UnmarshalJSON(data []byte) error {
	*v = lastInput(lastItem(data))
	return nil
}

func lastItem(data []byte) []byte {
	if data[0] != '[' {
		return data
	}
	// The parent decoder has already validated the array. Scan only the final
	// item, ignoring separators in nested objects and escaped string content.
	data = data[1 : len(data)-1]
	depth, quoted := 0, false
	for i := len(data) - 1; i >= 0; i-- {
		if data[i] == '"' {
			end := i
			for i > 0 && data[i-1] == '\\' {
				i--
			}
			if (end-i)%2 == 0 {
				quoted = !quoted
			}
			continue
		}
		if quoted {
			continue
		}
		switch data[i] {
		case ']', '}':
			depth++
		case '[', '{':
			depth--
		case ',':
			if depth == 0 {
				return bytes.TrimSpace(data[i+1:])
			}
		}
	}
	return bytes.TrimSpace(data)
}

func lastInput(data []byte) snippet {
	data = bytes.TrimSpace(data)
	if len(data) == 0 {
		return snippet{kind: previewNoText}
	}
	if bytes.Equal(data, []byte("null")) {
		return snippet{kind: previewNoText}
	}
	if data[0] == '"' {
		return userContent(data)
	}
	var item struct {
		Role, Type string
		Content    json.RawMessage
	}
	if json.Unmarshal(data, &item) != nil {
		return snippet{kind: previewUnrecognized}
	}
	if item.Role == "user" && (item.Type == "" || item.Type == "message") {
		return userContent(item.Content)
	}
	if item.Role == "assistant" || item.Role == "tool" || strings.HasSuffix(item.Type, "_output") {
		return snippet{kind: previewContinuation}
	}
	if item.Role != "" && item.Role != "user" && item.Type == "" {
		return snippet{kind: previewNoText}
	}
	return snippet{kind: previewUnrecognized}
}

func userContent(data []byte) snippet {
	if len(data) == 0 {
		return snippet{kind: previewNoText}
	}
	data = bytes.TrimSpace(data)
	if bytes.Equal(data, []byte("null")) {
		return snippet{kind: previewNoText}
	}
	var text string
	if data[0] == '[' {
		parts := json.NewDecoder(bytes.NewReader(data))
		if _, err := parts.Token(); err != nil {
			return snippet{kind: previewUnrecognized}
		}
		for parts.More() {
			var part struct{ Type, Text string }
			if parts.Decode(&part) != nil {
				return snippet{kind: previewUnrecognized}
			}
			switch part.Type {
			case "tool_result":
				return snippet{kind: previewContinuation}
			case "input_text", "text":
				if s := inputText(part.Text); s != "" {
					text = s
				}
			}
		}
	} else if data[0] == '{' {
		var part struct{ Type, Text string }
		if json.Unmarshal(data, &part) != nil {
			return snippet{kind: previewUnrecognized}
		}
		if part.Type != "input_text" && part.Type != "text" {
			return snippet{kind: previewNoText}
		}
		text = inputText(part.Text)
	} else {
		if json.Unmarshal(data, &text) != nil {
			return snippet{kind: previewUnrecognized}
		}
		text = inputText(text)
	}
	return previewText(text)
}

func inputText(s string) string {
	s = strings.TrimSpace(s)
	for _, prefix := range []string{"<environment_context>", "<permissions instructions>", "<turn_aborted>", "<system-reminder>", "<subagent_notification>", "<INSTRUCTIONS>", "# AGENTS.md instructions", "<app-context>", "<local-command-", "<command-name>", "<user_action>"} {
		if strings.HasPrefix(s, prefix) {
			return ""
		}
	}
	return s
}

func previewText(text string) snippet {
	for _, marker := range []string{"## My request for Codex:", "## My request:"} {
		if i := strings.LastIndex(text, marker); i >= 0 {
			text = inputText(text[i+len(marker):])
			break
		}
	}
	if text == "" {
		return snippet{kind: previewNoText}
	}
	return snippet{kind: previewUser, text: maskPreview(text)}
}

const (
	credentialName  = `(?:\b(?:[\w-]*(?:password(?:_hash)?|passwd|pwd|token|secret|private[_-]?key|api[ \t_-]*key|cookie|session[_-]?id)|(?:proxy-)?authorization|dsn|cred(?:ential)?s?)\b|密码|口令|密钥|令牌)`
	privateKeyBlock = `-+BEGIN [a-z0-9 ]*PRIVATE KEY-+(?s:.*?)(?:-+END [a-z0-9 ]*PRIVATE KEY-+|\z)`
	credentialValue = `(?:` + privateKeyBlock + `|"(?:\\.|[^"\\])*(?:"|\z)|'(?:\\.|[^'\\])*(?:'|\z)|\x60+[^\x60]*(?:\x60+|\z)|[^\s,;&\x60，。；、！？]+)`
)

// Capture only the value to replace. Standalone keys have no label, so mask the whole match.
var previewCredential = regexp.MustCompile(`(?i)` +
	privateKeyBlock + `|data:[^\s,]*;base64,[a-z0-9+/=_-]+|` +
	`\b(?:set-)?cookie[ \t]*:[ \t]*([^\r\n]+)|` +
	`[a-z][a-z0-9+.-]*://([^\s/?#]+)@|([^\s/:@]+:[^\s/@]+)@|` +
	`(?:\b(?:proxy-)?authorization(?:\s*[:=]\s*|\s+)(?:bearer|basic|token)\s+|\bbearer\s+|` + credentialName + `["']?\s*[:=：]\s*(?:bearer\s+)?)(` + credentialValue + `)|` +
	`\bsk-[a-z0-9_-]{5,}|(?:gh[pousr]_|github_pat_|AKIA|AIza|xox[baprs]-|eyJ)[a-z0-9_.-]{6,}|[a-z0-9_+/=-]{32,}|` +
	credentialName + `(?:\s*[是为]\s*|[ \t]+(?:is[ \t]+)?)(?:bearer\s+)?(?P<spoken>` + credentialValue + `)`)

// Allow common questions and usage terms in prose, never in explicit assignments.
var spokenValue = previewCredential.SubexpIndex("spoken")
var ordinaryWord = regexp.MustCompile(`(?i)^(?:(?:什么|多少|如何|怎么|在哪|哪|否|用量|消耗|配置|设置|用了|统计|数量|费用|计费|过期|限制)\p{Han}*|in|on|for|of|is|and|or|with|count|usage|limit|cost|settings?|reset)$`)

func previewPrefix(text string) string {
	end := 0
	for i := 0; i < 200 && end < len(text); i++ {
		_, n := utf8.DecodeRuneInString(text[end:])
		end += n
	}
	return text[:end]
}

func maskPreview(text string) string {
	visible := previewPrefix(text)
	// Inspect enough beyond the cutoff to recognize keys that begin near the last visible rune.
	window := text[:min(len(text), len(visible)+128)]
	var out strings.Builder
	last := 0
	for _, match := range previewCredential.FindAllStringSubmatchIndex(window, -1) {
		start, end := match[0], match[1]
		for i := 2; i < len(match); i += 2 {
			if match[i] >= 0 {
				start, end = match[i], match[i+1]
				break
			}
		}
		if start >= len(visible) {
			break
		}
		if match[2*spokenValue] >= 0 && ordinaryWord.MatchString(text[start:end]) {
			continue
		}
		if end-start > 1 && text[end-1] == '.' {
			end--
		}
		out.WriteString(text[last:start])
		out.WriteString("***")
		last = end
	}
	if last == 0 {
		return strings.Clone(visible)
	}
	if last < len(visible) {
		out.WriteString(visible[last:])
	}
	return previewPrefix(out.String())
}
