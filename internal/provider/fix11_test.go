package provider

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// captureBody runs one Chat call against a fake server and returns the parsed
// request body, so tests can assert on exactly what cubcoder sends.
func captureBody(t *testing.T, setup func(*OpenAI), messages []Message) map[string]any {
	t.Helper()
	var raw []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n")
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	o := NewOpenAI(srv.URL, "", "test-model")
	o.HTTP = srv.Client()
	setup(o)
	if _, err := o.Chat(context.Background(), messages, nil, func(string, bool) {}); err != nil {
		t.Fatalf("Chat: %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("unmarshal request body: %v\n%s", err, raw)
	}
	return body
}

// Sampling params are always sent, defaulting to the model-card values for the
// active thinking mode, with config overrides applied (CC-26).
func TestSamplingParamsSent(t *testing.T) {
	// Thinking on: coding defaults.
	body := captureBody(t, func(o *OpenAI) {}, []Message{{Role: "user", Content: "hi"}})
	if body["temperature"] != 0.6 || body["top_p"] != 0.95 || body["top_k"] != float64(20) {
		t.Fatalf("thinking-mode defaults wrong: temp=%v top_p=%v top_k=%v", body["temperature"], body["top_p"], body["top_k"])
	}
	if _, ok := body["presence_penalty"]; !ok {
		t.Fatal("presence_penalty (0) must still be sent")
	}
	// A light repetition_penalty stands in for the 0 presence_penalty to break
	// Qwen's endless-reasoning loops in thinking mode (CC-27).
	if body["repetition_penalty"] != 1.05 {
		t.Fatalf("thinking-mode repetition_penalty wrong: %v", body["repetition_penalty"])
	}

	// No-thinking: the other card row.
	body = captureBody(t, func(o *OpenAI) { o.DisableThinking = true }, []Message{{Role: "user", Content: "hi"}})
	if body["temperature"] != 0.7 || body["top_p"] != 0.80 || body["presence_penalty"] != 1.5 {
		t.Fatalf("no-thinking defaults wrong: temp=%v top_p=%v presence=%v", body["temperature"], body["top_p"], body["presence_penalty"])
	}
	if body["repetition_penalty"] != 1.0 {
		t.Fatalf("no-thinking repetition_penalty wrong: %v", body["repetition_penalty"])
	}

	// Override wins.
	temp := 0.1
	rep := 1.2
	body = captureBody(t, func(o *OpenAI) { o.Sampling.Temperature = &temp; o.Sampling.RepetitionPenalty = &rep }, []Message{{Role: "user", Content: "hi"}})
	if body["temperature"] != 0.1 {
		t.Fatalf("override not applied: temp=%v", body["temperature"])
	}
	if body["repetition_penalty"] != 1.2 {
		t.Fatalf("repetition_penalty override not applied: %v", body["repetition_penalty"])
	}
}

// With PreserveThinking, the current request's assistant reasoning is sent back
// as reasoning_content and preserve_thinking is set; without it, neither is
// (CC-25).
func TestReasoningPreserved(t *testing.T) {
	history := []Message{
		{Role: "user", Content: "do it"},
		{Role: "assistant", Content: "", Reasoning: "I should list the dir", ToolCalls: []ToolCall{{ID: "c1", Name: "list_dir", Args: "{}"}}},
		{Role: "tool", Content: "a\nb", ToolCallID: "c1", Name: "list_dir"},
	}

	on := captureBody(t, func(o *OpenAI) { o.PreserveThinking = true }, history)
	if tmpl, _ := on["chat_template_kwargs"].(map[string]any); tmpl["preserve_thinking"] != true {
		t.Fatalf("preserve_thinking not set: %v", on["chat_template_kwargs"])
	}
	msgs, _ := json.Marshal(on["messages"])
	if !strings.Contains(string(msgs), "I should list the dir") || !strings.Contains(string(msgs), "reasoning_content") {
		t.Fatalf("reasoning_content not sent back: %s", msgs)
	}

	off := captureBody(t, func(o *OpenAI) {}, history)
	msgs, _ = json.Marshal(off["messages"])
	if strings.Contains(string(msgs), "reasoning_content") {
		t.Fatalf("reasoning_content leaked without PreserveThinking: %s", msgs)
	}
	if _, ok := off["chat_template_kwargs"]; ok {
		t.Fatalf("no chat_template_kwargs expected with thinking on, preserve off: %v", off["chat_template_kwargs"])
	}
}

// Reasoning from a PRIOR request (before the last user message) is not resent,
// so old thinking does not pile up in context (CC-25).
func TestReasoningScopedToCurrentRequest(t *testing.T) {
	history := []Message{
		{Role: "user", Content: "first task"},
		{Role: "assistant", Content: "done one", Reasoning: "old thinking from turn one"},
		{Role: "user", Content: "second task"},
		{Role: "assistant", Content: "", Reasoning: "fresh thinking", ToolCalls: []ToolCall{{ID: "c2", Name: "list_dir", Args: "{}"}}},
		{Role: "tool", Content: "x", ToolCallID: "c2", Name: "list_dir"},
	}
	body := captureBody(t, func(o *OpenAI) { o.PreserveThinking = true }, history)
	msgs, _ := json.Marshal(body["messages"])
	if strings.Contains(string(msgs), "old thinking from turn one") {
		t.Fatalf("prior-request reasoning should not be resent: %s", msgs)
	}
	if !strings.Contains(string(msgs), "fresh thinking") {
		t.Fatalf("current-request reasoning should be sent: %s", msgs)
	}
}
