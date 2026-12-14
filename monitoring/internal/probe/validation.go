package probe

import (
	"bytes"
	"encoding/json"
	"strings"
)

const maxProbeBody = 64 << 10

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

func validChatFinish(reason string, assistant, hasText bool) bool {
	return (reason == "length" && assistant) || (hasText && (reason == "length" || reason == "stop"))
}

type probeReply struct {
	Type    string `json:"type"`
	Status  string `json:"status"`
	Error   any    `json:"error"`
	Choices []struct {
		Finish  string       `json:"finish_reason"`
		Message *chatMessage `json:"message"`
		Delta   *chatMessage `json:"delta"`
	} `json:"choices"`
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	StopReason string `json:"stop_reason"`
	Candidates []struct {
		Finish  string `json:"finishReason"`
		Content struct {
			Parts []struct {
				Text string `json:"text"`
			} `json:"parts"`
		} `json:"content"`
	} `json:"candidates"`
	Response *struct {
		Status string `json:"status"`
		Error  any    `json:"error"`
	} `json:"response"`
}

// A one-token probe may legitimately finish with length or max_tokens.
func validProbeResponse(path string, body []byte) bool {
	body = bytes.TrimSpace(body)
	chat := strings.HasSuffix(path, "/chat/completions")
	messages := strings.HasSuffix(path, "/messages")
	responses := strings.HasSuffix(path, "/responses")
	if bytes.HasPrefix(body, []byte("{")) {
		var v probeReply
		if json.Unmarshal(body, &v) != nil || v.Error != nil || v.Type == "error" {
			return false
		}
		switch {
		case chat:
			if len(v.Choices) == 0 || v.Choices[0].Message == nil {
				return false
			}
			c := v.Choices[0]
			return validChatFinish(c.Finish, c.Message.Role == "assistant", c.Message.Content != "")
		case messages:
			for _, block := range v.Content {
				if block.Type != "" && v.StopReason == "max_tokens" {
					return true
				}
				if block.Type == "text" && block.Text != "" && (v.StopReason == "end_turn" || v.StopReason == "stop_sequence") {
					return true
				}
			}
			return false
		case responses:
			return v.Status == "completed"
		case strings.HasSuffix(path, ":generateContent"):
			if len(v.Candidates) == 0 {
				return false
			}
			c := v.Candidates[0]
			if c.Finish != "" && c.Finish != "STOP" && c.Finish != "MAX_TOKENS" {
				return false
			}
			for _, part := range c.Content.Parts {
				if part.Text != "" {
					return true
				}
			}
			return false
		}
		return false
	}
	var started, finished, assistant, hasText bool
	for _, line := range bytes.Split(body, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if bytes.HasPrefix(line, []byte("event:")) && string(bytes.TrimSpace(line[6:])) == "error" {
			return false
		}
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		data := bytes.TrimSpace(line[5:])
		if bytes.Equal(data, []byte("[DONE]")) {
			return finished
		}
		var v probeReply
		if json.Unmarshal(data, &v) != nil || v.Error != nil || v.Type == "error" || v.Type == "response.failed" || v.Type == "response.incomplete" {
			return false
		}
		switch {
		case messages && v.Type == "message_start":
			started = true
		case messages && v.Type == "message_stop":
			finished = started
		case responses && (v.Type == "response.completed" || v.Type == "response.done"):
			finished = v.Response != nil && v.Response.Status == "completed" && v.Response.Error == nil
		case chat && len(v.Choices) > 0:
			c := v.Choices[0]
			if c.Delta != nil {
				assistant = assistant || c.Delta.Role == "assistant"
				hasText = hasText || c.Delta.Content != ""
			}
			finished = validChatFinish(c.Finish, assistant, hasText)
		}
	}
	return !chat && finished
}
