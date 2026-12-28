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

func checkGeminiModelContent(t *testing.T, content geminiContent, wantThought, wantThoughtSignature, wantCallSignature, wantCallID string) {
	t.Helper()
	if content.Role != "model" {
		t.Fatalf("model content role = %q, want model", content.Role)
	}
	thoughtIndex, callIndex := -1, -1
	for i, part := range content.Parts {
		switch {
		case part.Thought:
			if thoughtIndex < 0 {
				thoughtIndex = i
				if part.Text != wantThought || part.ThoughtSignature != wantThoughtSignature {
					t.Errorf("thought part = %+v, want text %q signature %q", part, wantThought, wantThoughtSignature)
				}
			}
		case part.FunctionCall != nil:
			if callIndex < 0 {
				callIndex = i
				call := part.FunctionCall
				if call.ID != wantCallID || call.Name != "read_file" || string(call.Args) != `{"path":"a.go"}` {
					t.Errorf("functionCall = %+v, want replayed read_file call %q", call, wantCallID)
				}
				if part.ThoughtSignature != wantCallSignature {
					t.Errorf("functionCall thoughtSignature = %q, want %q", part.ThoughtSignature, wantCallSignature)
				}
			}
		}
	}
	if thoughtIndex < 0 {
		t.Fatalf("replayed model content has no thought part: %+v", content.Parts)
	}
	if callIndex < 0 || thoughtIndex >= callIndex {
		t.Fatalf("thought index %d must precede function call index %d: %+v", thoughtIndex, callIndex, content.Parts)
	}
}

func checkGeminiToolResponse(t *testing.T, content geminiContent, wantID, wantContent string) {
	t.Helper()
	if content.Role != "user" || len(content.Parts) != 1 || content.Parts[0].FunctionResponse == nil {
		t.Fatalf("tool content = %+v, want one user functionResponse", content)
	}
	response := content.Parts[0].FunctionResponse
	if response.ID != wantID || response.Name != "read_file" {
		t.Errorf("functionResponse = %+v, want call %q read_file", response, wantID)
	}
	if response.Response.Content != wantContent {
		t.Errorf("functionResponse content = %q, want %q", response.Response.Content, wantContent)
	}
}

func checkGeminiContinuationRequest(t *testing.T, body []byte, wantCallID, wantCallSignature string) {
	t.Helper()
	request := decodeGeminiTestRequest(t, body)
	if request.GenerationConfig == nil || request.GenerationConfig.ThinkingConfig == nil || !request.GenerationConfig.ThinkingConfig.IncludeThoughts {
		t.Errorf("thinkingConfig = %+v, want includeThoughts true", request.GenerationConfig)
	}
	if len(request.Contents) != 3 {
		t.Fatalf("contents = %d, want user, model, tool result", len(request.Contents))
	}
	if request.Contents[0].Role != "user" || len(request.Contents[0].Parts) == 0 || request.Contents[0].Parts[0].Text != "read a.go" {
		t.Errorf("contents[0] = %+v, want the user request", request.Contents[0])
	}
	checkGeminiModelContent(t, request.Contents[1], "think before reading", "sig-thought", wantCallSignature, wantCallID)
	checkGeminiToolResponse(t, request.Contents[2], wantCallID, "package main")
}

func TestGeminiContinuationReplaysThoughtPartsBuffered(t *testing.T) {
	first := `{
		"candidates": [{
			"content": {"role": "model", "parts": [
				{"text": "think before reading", "thought": true, "thoughtSignature": "sig-thought"},
				{"functionCall": {"id": "call_1", "name": "read_file", "args": {"path": "a.go"}}, "thoughtSignature": "sig-call"}
			]},
			"finishReason": "STOP"
		}],
		"usageMetadata": {"promptTokenCount": 3, "candidatesTokenCount": 4, "thoughtsTokenCount": 2}
	}`
	final := `{
		"candidates": [{"content": {"parts": [{"text": "done"}]}, "finishReason": "STOP"}],
		"usageMetadata": {"promptTokenCount": 5, "candidatesTokenCount": 2}
	}`
	var (
		mu         sync.Mutex
		requests   int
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
			serveJSON(t, w, http.StatusOK, first)
			return
		}
		secondBody <- body
		serveJSON(t, w, http.StatusOK, final)
	}))
	t.Cleanup(srv.Close)

	adapter := NewGemini(srv.URL+"/v1beta/models/gemini-4-argon", testToken, testSessionID, testVersion, 0)
	tools := []ToolSchema{{Name: "read_file", Parameters: json.RawMessage(`{"type":"object"}`)}}
	firstResp, err := adapter.Complete(t.Context(), Request{
		Model:          "gemini-4-argon",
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
	second, err := adapter.Complete(t.Context(), Request{
		Model: "gemini-4-argon",
		Messages: []Message{
			{Role: RoleUser, Content: "read a.go"},
			{Role: RoleAssistant, Content: firstResp.Text, ToolCalls: firstResp.ToolCalls},
			{Role: RoleTool, Name: "read_file", ToolCallID: "call_1", Content: "package main"},
		},
		Tools: tools,
	})
	if err != nil {
		t.Fatalf("second Complete() error = %v", err)
	}
	if second.Text != "done" {
		t.Errorf("second Text = %q, want done", second.Text)
	}
	checkGeminiContinuationRequest(t, <-secondBody, "call_1", "sig-call")
}

func TestGeminiContinuationReplaysThoughtPartsStreamed(t *testing.T) {
	first := strings.Join([]string{
		`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"think before reading","thought":true,"thoughtSignature":"sig-thought"}]}}]}`,
		``,
		`data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call_1","name":"read_file","args":{"path":"a.go"}},"thoughtSignature":"sig-call"}]},"finishReason":"STOP"}]}`,
		``,
		`data: {"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":4,"thoughtsTokenCount":2}}`,
		``,
	}, "\n")
	final := strings.Join([]string{
		`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"done"}]},"finishReason":"STOP"}]}`,
		``,
		`data: {"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":2}}`,
		``,
	}, "\n")
	var (
		mu         sync.Mutex
		requests   int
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
		if !firstRequest {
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

	adapter := NewGemini(srv.URL+"/v1beta/models/gemini-4-argon", testToken, testSessionID, testVersion, 0)
	tools := []ToolSchema{{Name: "read_file", Parameters: json.RawMessage(`{"type":"object"}`)}}
	firstResp, err := adapter.CompleteStream(t.Context(), Request{
		Model:          "gemini-4-argon",
		Messages:       []Message{{Role: RoleUser, Content: "read a.go"}},
		Tools:          tools,
		ThinkingEffort: "high",
	}, StreamHandler{})
	if err != nil {
		t.Fatalf("first CompleteStream() error = %v", err)
	}
	second, err := adapter.CompleteStream(t.Context(), Request{
		Model: "gemini-4-argon",
		Messages: []Message{
			{Role: RoleUser, Content: "read a.go"},
			{Role: RoleAssistant, Content: firstResp.Text, ToolCalls: firstResp.ToolCalls},
			{Role: RoleTool, Name: "read_file", ToolCallID: "call_1", Content: "package main"},
		},
		Tools: tools,
	}, StreamHandler{})
	if err != nil {
		t.Fatalf("second CompleteStream() error = %v", err)
	}
	if second.Text != "done" {
		t.Errorf("second Text = %q, want done", second.Text)
	}
	checkGeminiContinuationRequest(t, <-secondBody, "call_1", "sig-call")
}

func TestGeminiContinuationSynthesizedCallID(t *testing.T) {
	first := `{
		"candidates": [{
			"content": {"role": "model", "parts": [
				{"text": "think before reading", "thought": true, "thoughtSignature": "sig-thought"},
				{"functionCall": {"name": "read_file", "args": {"path": "a.go"}}}
			]},
			"finishReason": "STOP"
		}],
		"usageMetadata": {"promptTokenCount": 3, "candidatesTokenCount": 4}
	}`
	final := `{
		"candidates": [{"content": {"parts": [{"text": "done"}]}, "finishReason": "STOP"}],
		"usageMetadata": {"promptTokenCount": 5, "candidatesTokenCount": 2}
	}`
	var (
		mu         sync.Mutex
		requests   int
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
			serveJSON(t, w, http.StatusOK, first)
			return
		}
		secondBody <- body
		serveJSON(t, w, http.StatusOK, final)
	}))
	t.Cleanup(srv.Close)

	adapter := NewGemini(srv.URL+"/v1beta/models/gemini-4-argon", testToken, testSessionID, testVersion, 0)
	firstResp, err := adapter.Complete(t.Context(), Request{
		Model:    "gemini-4-argon",
		Messages: []Message{{Role: RoleUser, Content: "read a.go"}},
	})
	if err != nil {
		t.Fatalf("first Complete() error = %v", err)
	}
	if len(firstResp.ToolCalls) != 1 || firstResp.ToolCalls[0].ID == "" {
		t.Fatalf("tool calls = %+v, want one synthesized ID", firstResp.ToolCalls)
	}
	if _, err := adapter.Complete(t.Context(), Request{
		Model: "gemini-4-argon",
		Messages: []Message{
			{Role: RoleUser, Content: "read a.go"},
			{Role: RoleAssistant, Content: firstResp.Text, ToolCalls: firstResp.ToolCalls},
			{Role: RoleTool, Name: "read_file", ToolCallID: firstResp.ToolCalls[0].ID, Content: "package main"},
		},
	}); err != nil {
		t.Fatalf("second Complete() error = %v", err)
	}
	checkGeminiContinuationRequest(t, <-secondBody, firstResp.ToolCalls[0].ID, "")
}

func TestGeminiSyntheticIDsSeparateIdenticalTurns(t *testing.T) {
	firstA := `{
		"candidates": [{
			"content": {"role": "model", "parts": [
				{"text": "THOUGHT-A", "thought": true, "thoughtSignature": "sig-A"},
				{"functionCall": {"name": "read_file", "args": {"path": "a.go"}}}
			]},
			"finishReason": "STOP"
		}],
		"usageMetadata": {"promptTokenCount": 3, "candidatesTokenCount": 4}
	}`
	firstB := `{
		"candidates": [{
			"content": {"role": "model", "parts": [
				{"text": "THOUGHT-B", "thought": true, "thoughtSignature": "sig-B"},
				{"functionCall": {"name": "read_file", "args": {"path": "a.go"}}}
			]},
			"finishReason": "STOP"
		}],
		"usageMetadata": {"promptTokenCount": 3, "candidatesTokenCount": 4}
	}`
	final := `{
		"candidates": [{"content": {"parts": [{"text": "done"}]}, "finishReason": "STOP"}],
		"usageMetadata": {"promptTokenCount": 5, "candidatesTokenCount": 2}
	}`
	var (
		mu        sync.Mutex
		requests  int
		thirdBody = make(chan []byte, 1)
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := readRequestBody(t, r)
		if !ok {
			return
		}
		mu.Lock()
		request := requests
		requests++
		mu.Unlock()
		switch request {
		case 0:
			serveJSON(t, w, http.StatusOK, firstA)
		case 1:
			serveJSON(t, w, http.StatusOK, firstB)
		default:
			thirdBody <- body
			serveJSON(t, w, http.StatusOK, final)
		}
	}))
	t.Cleanup(srv.Close)

	adapter := NewGemini(srv.URL+"/v1beta/models/gemini-4-argon", testToken, testSessionID, testVersion, 0)
	firstResp, err := adapter.Complete(t.Context(), Request{
		Model:    "gemini-4-argon",
		Messages: []Message{{Role: RoleUser, Content: "read a.go"}},
	})
	if err != nil {
		t.Fatalf("first Complete() error = %v", err)
	}
	idA := firstResp.ToolCalls[0].ID
	secondResp, err := adapter.Complete(t.Context(), Request{
		Model: "gemini-4-argon",
		Messages: []Message{
			{Role: RoleUser, Content: "read a.go"},
			{Role: RoleAssistant, Content: firstResp.Text, ToolCalls: firstResp.ToolCalls},
			{Role: RoleTool, Name: "read_file", ToolCallID: idA, Content: "first result"},
		},
	})
	if err != nil {
		t.Fatalf("second Complete() error = %v", err)
	}
	idB := secondResp.ToolCalls[0].ID
	if idA == "" || idB == "" || idA == idB {
		t.Fatalf("synthetic ids = %q and %q, want distinct non-empty IDs", idA, idB)
	}
	if _, err := adapter.Complete(t.Context(), Request{
		Model: "gemini-4-argon",
		Messages: []Message{
			{Role: RoleUser, Content: "read a.go"},
			{Role: RoleAssistant, Content: firstResp.Text, ToolCalls: firstResp.ToolCalls},
			{Role: RoleTool, Name: "read_file", ToolCallID: idA, Content: "first result"},
			{Role: RoleAssistant, Content: secondResp.Text, ToolCalls: secondResp.ToolCalls},
			{Role: RoleTool, Name: "read_file", ToolCallID: idB, Content: "second result"},
		},
	}); err != nil {
		t.Fatalf("third Complete() error = %v", err)
	}
	request := decodeGeminiTestRequest(t, <-thirdBody)
	if len(request.Contents) != 5 {
		t.Fatalf("contents = %d, want user, model A, tool A, model B, tool B", len(request.Contents))
	}
	checkGeminiModelContent(t, request.Contents[1], "THOUGHT-A", "sig-A", "", idA)
	checkGeminiToolResponse(t, request.Contents[2], idA, "first result")
	checkGeminiModelContent(t, request.Contents[3], "THOUGHT-B", "sig-B", "", idB)
	checkGeminiToolResponse(t, request.Contents[4], idB, "second result")
}
