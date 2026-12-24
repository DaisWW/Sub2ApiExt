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

type parser struct{ z *zstd.Decoder }

func newParser() *parser { return &parser{} }
func (p *parser) close() {
	if p.z != nil {
		p.z.Close()
	}
}

func (p *parser) parse(data []byte, encoding string) snippet {
	skip := snippet{kind: "skipped"}
	var reader io.Reader
	switch encoding {
	case "", "identity":
	case "gzip":
		gz, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return skip
		}
		defer gz.Close()
		reader = gz
	case "zstd":
		if p.z == nil {
			z, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderLowmem(true), zstd.WithDecoderMaxWindow(8<<20))
			if err != nil {
				return skip
			}
			p.z = z
		}
		if p.z.Reset(bytes.NewReader(data)) != nil {
			return skip
		}
		defer p.z.Reset(nil)
		reader = p.z
	default:
		return skip
	}
	if reader != nil {
		raw, err := io.ReadAll(io.LimitReader(reader, maxCapture+1))
		if err != nil || len(raw) > maxCapture {
			return skip
		}
		data = raw
	}
	var payload struct{ Input, Messages lastInput }
	if json.Unmarshal(data, &payload) != nil {
		return skip
	}
	if payload.Input.kind != "" {
		return payload.Input.snippet
	}
	if payload.Messages.kind != "" {
		return payload.Messages.snippet
	}
	return skip
}

type lastInput struct{ snippet }

// Only inspect the final item. Searching backwards for any user role would
// replay an old question on every tool result and assistant continuation.
func (v *lastInput) UnmarshalJSON(data []byte) error {
	v.snippet = snippet{kind: "skipped"}
	if data[0] == '[' {
		// The parent decoder has already validated JSON. Skip nested separators
		// without allocating a slice proportional to the conversation length.
		data = data[1 : len(data)-1]
		start, depth := 0, 0
		quoted := false
		for i := 0; i < len(data); i++ {
			b := data[i]
			if quoted {
				if b == '\\' {
					i++
				} else if b == '"' {
					quoted = false
				}
				continue
			}
			switch b {
			case '"':
				quoted = true
			case '[', '{':
				depth++
			case ']', '}':
				depth--
			case ',':
				if depth == 0 {
					start = i + 1
				}
			}
		}
		data = bytes.TrimSpace(data[start:])
	}
	if len(data) == 0 {
		return nil
	}
	var text string
	if data[0] == '"' {
		if json.Unmarshal(data, &text) != nil {
			return nil
		}
	} else {
		var item struct {
			Role, Type string
			Content    json.RawMessage
		}
		if json.Unmarshal(data, &item) != nil {
			return nil
		}
		if item.Role != "user" || (item.Type != "" && item.Type != "message") {
			if item.Role == "assistant" || item.Role == "tool" || strings.HasSuffix(item.Type, "_output") {
				v.kind = "continuation"
			}
			return nil
		}
		if len(item.Content) == 0 {
			return nil
		}
		if item.Content[0] == '[' {
			parts := json.NewDecoder(bytes.NewReader(item.Content))
			if _, err := parts.Token(); err != nil {
				return nil
			}
			for parts.More() {
				var part struct{ Type, Text string }
				if parts.Decode(&part) != nil {
					return nil
				}
				if part.Type == "tool_result" {
					v.kind = "continuation"
					return nil
				}
				if part.Type == "input_text" || part.Type == "text" {
					s := strings.TrimSpace(part.Text)
					if s != "" && !contextBlock(s) {
						text = s
					}
				}
			}
		} else if json.Unmarshal(item.Content, &text) != nil {
			return nil
		}
	}
	text = strings.TrimSpace(text)
	if text == "" || contextBlock(text) {
		return nil
	}
	for _, marker := range []string{"## My request for Codex:", "## My request:"} {
		if i := strings.LastIndex(text, marker); i >= 0 {
			text = strings.TrimSpace(text[i+len(marker):])
			break
		}
	}
	if text == "" || contextBlock(text) {
		return nil
	}
	if sensitive.MatchString(text) || credentialHint.MatchString(text) {
		v.kind = "redacted"
		return nil
	}
	end := 0
	for i := 0; i < 200 && end < len(text); i++ {
		_, n := utf8.DecodeRuneInString(text[end:])
		end += n
	}
	v.snippet = snippet{kind: "user", text: strings.Clone(text[:end])}
	return nil
}

func contextBlock(s string) bool {
	for _, prefix := range []string{"<environment_context>", "<permissions instructions>", "<turn_aborted>", "<system-reminder>", "<subagent_notification>", "<INSTRUCTIONS>", "# AGENTS.md instructions", "<app-context>", "<local-command-", "<command-name>", "<user_action>"} {
		if strings.HasPrefix(s, prefix) {
			return true
		}
	}
	return false
}

var credentialHint = regexp.MustCompile(`(?i)\b(?:password|passwd|password_hash|authorization|proxy-authorization|dsn|cred(?:ential)?s?|secret|token|cookie|sessionid|access[_-]?token|refresh[_-]?token)\b|(?:^|[\s"'])\w*(?:secret|private[_-]?key|password|passwd|token|cookie|pwd)\s*(?:["']?\s*[:=]|为|是|：|\s+)\s*\S+`)

// Discard the entire snippet, including partial credentials at the cutoff.
var sensitive = regexp.MustCompile(`(?i)(authorization|bearer\s+|api[\s_-]*key|[a-z_]*(token|password|passwd|secret|cookie|pwd)\s*["']?\s*[:=]|密码|口令|密钥|令牌|sk-[a-z0-9_-]{5,}|(gh[pousr]_|github_pat_|AKIA|AIza|xox[baprs]-|eyJ)[a-z0-9_.-]{6,}|[a-z0-9_+/=-]{32,}|[a-z0-9+.-]+://\S+@|[^\s/:@]+:[^\s/@]+@|BEGIN .*PRIVATE KEY|data:[^\s,]+;base64)`)
