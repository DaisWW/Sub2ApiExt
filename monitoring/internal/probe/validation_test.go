package probe

import "testing"

func TestProbeNeedsProtocolSuccess(t *testing.T) {
	for _, tc := range []struct {
		path, body string
		ok         bool
	}{
		{"/chat/completions", "", false},
		{"/chat/completions", `{"choices":[{"message":{},"finish_reason":"stop"}]}`, false},
		{"/chat/completions", `{"choices":[{"message":{"content":"pong"},"finish_reason":"stop"}]}`, true},
		{"/chat/completions", "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]", true},
		{"/chat/completions", "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]", false},
		{"/chat/completions", "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"},\"finish_reason\":\"length\"}]}\n\ndata: [DONE]", true},
		{"/chat/completions", "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]", true},
		{"/messages", `{"content":[{}],"stop_reason":"end_turn"}`, false},
		{"/messages", `{"content":[{"type":"text","text":""}],"stop_reason":"end_turn"}`, false},
		{"/messages", `{"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn"}`, true},
		{"/messages", "data: {\"type\":\"message_start\"}\n\nevent: error\ndata: {}\n\ndata: {\"type\":\"message_stop\"}", false},
		{"/models/x:generateContent", `{"candidates":[{"finishReason":"SAFETY","content":{"parts":[{"text":"partial"}]}}]}`, false},
		{"/models/x:generateContent", `{"candidates":[{"content":{"parts":[{}]}}]}`, false},
		{"/chat/completions", `{"error":{"message":"busy"}}`, false},
		{"/chat/completions", `{"choices":[{"message":{"role":"assistant"},"finish_reason":"length"}]}`, true},
		{"/messages", `{"content":[{"type":"text"}],"stop_reason":"max_tokens"}`, true},
		{"/messages", "data: {\"type\":\"message_start\"}\n\ndata: {\"type\":\"message_stop\"}", true},
		{"/responses", "data: [DONE]", false},
		{"/responses", `data: {"type":"response.created"}`, false},
		{"/responses", `data: {"type":"response.completed","response":{"status":"completed"}}`, true},
		{"/models/x:generateContent", `{"candidates":[{"content":{"parts":[{"text":"ok"}]}}]}`, true},
		{"/models/x:generateContent", `{"candidates":[]}`, false},
	} {
		if validProbeResponse(tc.path, []byte(tc.body)) != tc.ok {
			t.Errorf("unexpected verdict: %s %s", tc.path, tc.body)
		}
	}
}
