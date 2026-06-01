package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// OpenAI is an OpenAI-compatible chat client. Points at the LiteLLM gateway
// (which speaks the OpenAI wire format) for the local model.
type OpenAI struct {
	BaseURL      string // e.g. http://10.10.20.20:8080/v1
	APIKey       string
	Model        string
	MaxTokens    int // output cap ceiling; 0 lets the server decide
	ContextLimit int // total context window; caps output to fit. 0 = unknown
	HTTP         *http.Client
}

func NewOpenAI(baseURL, apiKey, model string) *OpenAI {
	return &OpenAI{
		BaseURL:      strings.TrimRight(baseURL, "/"),
		APIKey:       apiKey,
		Model:        model,
		MaxTokens:    8192,  // output ceiling; leaves room for input/history and CapOutputTokens shrinks it further as the convo fills
		ContextLimit: 131072, // total window the LiteLLM gateway serves (vLLM --max-model-len); override with -context-limit if the gateway is reconfigured
		HTTP:         &http.Client{Timeout: 300 * time.Second},
	}
}

func (o *OpenAI) Name() string { return "litellm:" + o.Model }

func (o *OpenAI) ContextWindow() int { return o.ContextLimit }

// ---- wire types (OpenAI chat completions) ----

type oaiToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type oaiMessage struct {
	Role       string        `json:"role"`
	Content    string        `json:"content"`
	ToolCalls  []oaiToolCall `json:"tool_calls,omitempty"`
	ToolCallID string        `json:"tool_call_id,omitempty"`
	Name       string        `json:"name,omitempty"`
}

type oaiTool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string         `json:"name"`
		Description string         `json:"description"`
		Parameters  map[string]any `json:"parameters"`
	} `json:"function"`
}

type oaiRequest struct {
	Model      string       `json:"model"`
	Messages   []oaiMessage `json:"messages"`
	Tools      []oaiTool    `json:"tools,omitempty"`
	ToolChoice string       `json:"tool_choice,omitempty"`
	MaxTokens  int          `json:"max_tokens,omitempty"`
	Stream     bool         `json:"stream"`
}

// streaming delta chunk
type oaiStreamChunk struct {
	Choices []struct {
		Delta struct {
			Content   string `json:"content"`
			ToolCalls []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func (o *OpenAI) Chat(ctx context.Context, messages []Message, tools []ToolSchema, onText StreamFunc) (*Response, error) {
	req := oaiRequest{Model: o.Model, Stream: true}
	for _, m := range messages {
		om := oaiMessage{Role: m.Role, Content: m.Content, ToolCallID: m.ToolCallID, Name: m.Name}
		for _, tc := range m.ToolCalls {
			var c oaiToolCall
			c.ID = tc.ID
			c.Type = "function"
			c.Function.Name = tc.Name
			c.Function.Arguments = tc.Args
			om.ToolCalls = append(om.ToolCalls, c)
		}
		req.Messages = append(req.Messages, om)
	}
	for _, t := range tools {
		var ot oaiTool
		ot.Type = "function"
		ot.Function.Name = t.Name
		ot.Function.Description = t.Description
		ot.Function.Parameters = t.Parameters
		req.Tools = append(req.Tools, ot)
	}
	if len(tools) > 0 {
		req.ToolChoice = "auto"
	}

	inputEst := EstimateInputTokens(messages, tools)
	maxTok, ok := CapOutputTokens(o.MaxTokens, o.ContextLimit, inputEst)
	if !ok {
		return nil, fmt.Errorf("context window nearly full (~%d of %d input tokens used); clear the conversation with /reset or narrow the task", inputEst, o.ContextLimit)
	}
	req.MaxTokens = maxTok

	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, o.BaseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if o.APIKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+o.APIKey)
	}

	httpReq.Header.Set("Accept", "text/event-stream")

	resp, err := o.HTTP.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("model returned %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	var content strings.Builder
	type acc struct {
		id, name string
		args     strings.Builder
	}
	var calls []*acc
	var finishReason string

	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "[DONE]" {
			break
		}
		var chunk oaiStreamChunk
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			continue // tolerate keep-alives / partial lines
		}
		if chunk.Error != nil {
			return nil, fmt.Errorf("model error: %s", chunk.Error.Message)
		}
		if len(chunk.Choices) == 0 {
			continue
		}
		if fr := chunk.Choices[0].FinishReason; fr != "" {
			finishReason = fr
		}
		d := chunk.Choices[0].Delta
		if d.Content != "" {
			content.WriteString(d.Content)
			if onText != nil {
				onText(d.Content)
			}
		}
		for _, tc := range d.ToolCalls {
			for len(calls) <= tc.Index {
				calls = append(calls, &acc{})
			}
			a := calls[tc.Index]
			if tc.ID != "" {
				a.id = tc.ID
			}
			if tc.Function.Name != "" {
				a.name = tc.Function.Name
			}
			a.args.WriteString(tc.Function.Arguments)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("stream read: %w", err)
	}

	r := &Response{Content: content.String(), Truncated: finishReason == "length"}
	for _, a := range calls {
		if a.name == "" {
			continue
		}
		r.ToolCalls = append(r.ToolCalls, ToolCall{ID: a.id, Name: a.name, Args: a.args.String()})
	}
	return r, nil
}
