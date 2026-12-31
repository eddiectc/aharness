package model

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func checkAnthropicContinuationRequest(t *testing.T, body []byte, wantCallID string) {
	t.Helper()
	request := decodeAnthropicTestRequest(t, body)
	if request.Thinking == nil || request.Thinking.Type != "adaptive" {
		t.Errorf("thinking = %+v, want adaptive", request.Thinking)
	}
	if request.OutputConfig == nil || request.OutputConfig.Effort != "high" {
		t.Errorf("output_config = %+v, want effort high", request.OutputConfig)
	}
	if len(request.Messages) != 3 {
		t.Fatalf("messages = %d, want user, assistant, tool result", len(request.Messages))
	}
	if got := decodeAnthropicTextContent(t, request.Messages[0]); request.Messages[0].Role != "user" || got != "read a.go" {
		t.Errorf("messages[0] = %+v, want user read a.go", request.Messages[0])
	}
	assistant := decodeAnthropicBlocks(t, request.Messages[1])
	if request.Messages[1].Role != "assistant" {
		t.Fatalf("messages[1].role = %q, want assistant", request.Messages[1].Role)
	}
	if len(assistant) != 4 {
		t.Fatalf("assistant blocks = %d, want thinking, redacted_thinking, text, tool_use: %+v", len(assistant), assistant)
	}
	if assistant[0].Type != "thinking" || assistant[0].Thinking != "think before reading" || assistant[0].Signature != "sig-thought" {
		t.Errorf("assistant[0] = %+v, want the signed thinking block unchanged", assistant[0])
	}
	if assistant[1].Type != "redacted_thinking" || assistant[1].Data != "opaque" {
		t.Errorf("assistant[1] = %+v, want the redacted thinking block unchanged", assistant[1])
	}
	if assistant[2].Type != "text" || assistant[2].Text != "reading" {
		t.Errorf("assistant[2] = %+v, want text reading", assistant[2])
	}
	if assistant[3].Type != "tool_use" || assistant[3].ID != wantCallID || assistant[3].Name != "read_file" || string(assistant[3].Input) != `{"path":"a.go"}` {
		t.Errorf("assistant[3] = %+v, want the matching tool_use after the thinking blocks", assistant[3])
	}
	toolResult := decodeAnthropicBlocks(t, request.Messages[2])
	if request.Messages[2].Role != "user" || len(toolResult) != 1 || toolResult[0].Type != "tool_result" || toolResult[0].ToolUseID != wantCallID {
		t.Fatalf("messages[2] = %+v, want one user tool_result for %s", request.Messages[2], wantCallID)
	}
	var resultText string
	if err := json.Unmarshal(toolResult[0].Content, &resultText); err != nil || resultText != "package main" {
		t.Errorf("tool result content = %s, want package main (err %v)", toolResult[0].Content, err)
	}
}

func checkAnthropicInitialRequest(t *testing.T, body []byte) {
	t.Helper()
	request := decodeAnthropicTestRequest(t, body)
	if request.Thinking == nil || request.Thinking.Type != "adaptive" {
		t.Errorf("first request thinking = %+v, want adaptive", request.Thinking)
	}
	if request.OutputConfig == nil || request.OutputConfig.Effort != "high" {
		t.Errorf("first request output_config = %+v, want effort high", request.OutputConfig)
	}
	if request.Metadata == nil || request.Metadata.UserID != testSessionID {
		t.Errorf("first request metadata = %+v, want user_id %q", request.Metadata, testSessionID)
	}
}

func TestAnthropicContinuationReplaysThinkingBuffered(t *testing.T) {
	first := `{
		"content": [
			{"type": "thinking", "thinking": "think before reading", "signature": "sig-thought"},
			{"type": "redacted_thinking", "data": "opaque"},
			{"type": "text", "text": "reading"},
			{"type": "tool_use", "id": "call_1", "name": "read_file", "input": {"path":"a.go"}}
		],
		"stop_reason": "tool_use",
		"usage": {"input_tokens": 3, "output_tokens": 4}
	}`
	final := `{"content":[{"type":"text","text":"done"}],"stop_reason":"end_turn","usage":{"input_tokens":5,"output_tokens":2}}`
	var (
		mu         sync.Mutex
		requests   int
		firstBody  = make(chan []byte, 1)
		secondBody = make(chan []byte, 1)
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := readRequestBody(t, r)
		if !ok {
			return
		}
		mu.Lock()
		firstRequest := requests == 0
		requests++
		mu.Unlock()
		if firstRequest {
			firstBody <- body
			serveJSON(t, w, http.StatusOK, first)
			return
		}
		secondBody <- body
		serveJSON(t, w, http.StatusOK, final)
	}))
	t.Cleanup(srv.Close)

	adapter := NewAnthropic(srv.URL, testToken, testSessionID, testVersion, 0)
	tools := []ToolSchema{{Name: "read_file", Parameters: json.RawMessage(`{"type":"object"}`)}}
	firstResp, err := adapter.Complete(t.Context(), Request{
		Model:          "claude-haiku-5-5",
		Messages:       []Message{{Role: RoleUser, Content: "read a.go"}},
		Tools:          tools,
		ThinkingEffort: "high",
	})
	if err != nil {
		t.Fatalf("first Complete() error = %v", err)
	}
	if firstResp.Reasoning != "think before reading" {
		t.Fatalf("Reasoning = %q, want display thinking", firstResp.Reasoning)
	}
	if firstResp.Text != "reading" {
		t.Fatalf("Text = %q, want reading", firstResp.Text)
	}
	checkAnthropicInitialRequest(t, <-firstBody)

	second, err := adapter.Complete(t.Context(), Request{
		Model: "claude-haiku-5-5",
		Messages: []Message{
			{Role: RoleUser, Content: "read a.go"},
			{Role: RoleAssistant, Content: firstResp.Text, ToolCalls: firstResp.ToolCalls},
			{Role: RoleTool, Name: "read_file", ToolCallID: "call_1", Content: "package main"},
		},
		Tools:          tools,
		ThinkingEffort: "high",
	})
	if err != nil {
		t.Fatalf("second Complete() error = %v", err)
	}
	if second.Text != "done" {
		t.Errorf("second Text = %q, want done", second.Text)
	}
	checkAnthropicContinuationRequest(t, <-secondBody, "call_1")
}

func TestAnthropicContinuationReplaysThinkingStreamed(t *testing.T) {
	first := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"usage":{"input_tokens":3,"output_tokens":1}}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"think before reading"}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig-thought"}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":0}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":1,"content_block":{"type":"redacted_thinking","data":"opaque"}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":1}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":2,"content_block":{"type":"text","text":""}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":2,"delta":{"type":"text_delta","text":"reading"}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":2}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":3,"content_block":{"type":"tool_use","id":"call_1","name":"read_file","input":{}}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":3,"delta":{"type":"input_json_delta","partial_json":"{\"path\":\"a.go\"}"}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":3}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":4}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
	}, "\n")
	final := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"usage":{"input_tokens":5,"output_tokens":1}}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"done"}}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
	}, "\n")
	var (
		mu         sync.Mutex
		requests   int
		firstBody  = make(chan []byte, 1)
		secondBody = make(chan []byte, 1)
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := readRequestBody(t, r)
		if !ok {
			return
		}
		mu.Lock()
		firstRequest := requests == 0
		requests++
		mu.Unlock()
		if firstRequest {
			firstBody <- body
		} else {
			secondBody <- body
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if firstRequest {
			_, _ = io.WriteString(w, first)
		} else {
			_, _ = io.WriteString(w, final)
		}
	}))
	t.Cleanup(srv.Close)

	adapter := NewAnthropic(srv.URL, testToken, testSessionID, testVersion, 0)
	tools := []ToolSchema{{Name: "read_file", Parameters: json.RawMessage(`{"type":"object"}`)}}
	firstResp, err := adapter.CompleteStream(t.Context(), Request{
		Model:          "claude-haiku-5-5",
		Messages:       []Message{{Role: RoleUser, Content: "read a.go"}},
		Tools:          tools,
		ThinkingEffort: "high",
	}, StreamHandler{})
	if err != nil {
		t.Fatalf("first CompleteStream() error = %v", err)
	}
	if firstResp.Reasoning != "think before reading" {
		t.Fatalf("Reasoning = %q, want display thinking", firstResp.Reasoning)
	}
	if firstResp.Text != "reading" {
		t.Fatalf("Text = %q, want reading", firstResp.Text)
	}
	checkAnthropicInitialRequest(t, <-firstBody)

	second, err := adapter.CompleteStream(t.Context(), Request{
		Model: "claude-haiku-5-5",
		Messages: []Message{
			{Role: RoleUser, Content: "read a.go"},
			{Role: RoleAssistant, Content: firstResp.Text, ToolCalls: firstResp.ToolCalls},
			{Role: RoleTool, Name: "read_file", ToolCallID: "call_1", Content: "package main"},
		},
		Tools:          tools,
		ThinkingEffort: "high",
	}, StreamHandler{})
	if err != nil {
		t.Fatalf("second CompleteStream() error = %v", err)
	}
	if second.Text != "done" {
		t.Errorf("second Text = %q, want done", second.Text)
	}
	checkAnthropicContinuationRequest(t, <-secondBody, "call_1")
}
