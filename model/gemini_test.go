package model

import (
	"encoding/base64"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func decodeGeminiTestCompletion(t *testing.T, body string) (geminiCompletion, error) {
	t.Helper()
	return decodeGeminiCompletion([]byte(body), testToken)
}

func decodeGeminiTestRequest(t *testing.T, body []byte) geminiRequest {
	t.Helper()
	var request geminiRequest
	if err := jsonv2.Unmarshal(body, &request); err != nil {
		t.Fatalf("decode gemini request: %v", err)
	}
	return request
}

func TestGeminiComplete(t *testing.T) {
	schema := json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`)
	var captured []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got, want := r.Method, http.MethodPost; got != want {
			t.Errorf("method = %q, want %q", got, want)
		}
		if got, want := r.URL.Path, "/v1beta/models/gemini-4-argon:generateContent"; got != want {
			t.Errorf("path = %q, want %q", got, want)
		}
		checkRequiredHeaders(t, r.Header, true)
		body, ok := readRequestBody(t, r)
		if !ok {
			return
		}
		captured = body
		serveJSON(t, w, http.StatusOK, `{
			"candidates": [{
				"content": {"role": "model", "parts": [
					{"text": "think ", "thought": true, "thoughtSignature": "sig-thought"},
					{"text": "more", "thought": true},
					{"text": "answer "},
					{"text": "done"},
					{"functionCall": {"id": "call_1", "name": "read_file", "args": {"path":"a.go"}}, "thoughtSignature": "sig-call"}
				]},
				"finishReason": "STOP"
			}],
			"usageMetadata": {
				"promptTokenCount": 10,
				"candidatesTokenCount": 4,
				"thoughtsTokenCount": 2,
				"cachedContentTokenCount": 3,
				"toolUsePromptTokenCount": 1
			}
		}`)
	}))
	t.Cleanup(srv.Close)

	adapter := NewGemini(srv.URL+"/v1beta/models/gemini-4-argon", testToken, testSessionID, testVersion, 0)
	resp, err := adapter.Complete(t.Context(), Request{
		Model:           "gemini-4-argon",
		Messages:        []Message{{Role: RoleSystem, Content: "be brief"}, {Role: RoleUser, Content: "hello"}},
		Tools:           []ToolSchema{{Name: "read_file", Description: "read", Parameters: schema}},
		MaxOutputTokens: 123,
		ThinkingEffort:  "high",
	})
	if err != nil {
		t.Fatalf("Complete() error = %v", err)
	}
	if resp.Text != "answer done" {
		t.Errorf("Text = %q, want %q", resp.Text, "answer done")
	}
	if resp.Reasoning != "think more" {
		t.Errorf("Reasoning = %q, want %q", resp.Reasoning, "think more")
	}
	if len(resp.ToolCalls) != 1 {
		t.Fatalf("tool calls = %d, want 1", len(resp.ToolCalls))
	}
	call := resp.ToolCalls[0]
	if call.ID != "call_1" || call.Name != "read_file" || string(call.Arguments) != `{"path":"a.go"}` {
		t.Errorf("tool call = %+v", call)
	}
	if resp.FinishReason != FinishToolCalls {
		t.Errorf("FinishReason = %q, want %q", resp.FinishReason, FinishToolCalls)
	}
	wantUsage := Usage{InputTokens: 11, OutputTokens: 6, CachedInputTokens: 3, ReasoningOutputTokens: 2, Reported: true}
	if resp.Usage != wantUsage {
		t.Errorf("Usage = %+v, want %+v", resp.Usage, wantUsage)
	}
	if resp.Streamed {
		t.Error("Streamed = true, want false")
	}

	request := decodeGeminiTestRequest(t, captured)
	if request.SystemInstruction == nil || len(request.SystemInstruction.Parts) != 1 || request.SystemInstruction.Parts[0].Text != "be brief" {
		t.Errorf("systemInstruction = %+v, want be brief", request.SystemInstruction)
	}
	if len(request.Contents) != 1 || request.Contents[0].Role != "user" || len(request.Contents[0].Parts) != 1 || request.Contents[0].Parts[0].Text != "hello" {
		t.Errorf("contents = %+v, want one user text", request.Contents)
	}
	if len(request.Tools) != 1 || len(request.Tools[0].FunctionDeclarations) != 1 {
		t.Fatalf("tools = %+v, want one function declaration", request.Tools)
	}
	declaration := request.Tools[0].FunctionDeclarations[0]
	if declaration.Name != "read_file" || declaration.Description != "read" {
		t.Errorf("declaration = %+v", declaration)
	}
	var gotSchema, wantSchema any
	if err := jsonv2.Unmarshal(declaration.ParametersJSONSchema, &gotSchema); err != nil {
		t.Errorf("decode parametersJsonSchema: %v", err)
	}
	if err := jsonv2.Unmarshal(schema, &wantSchema); err != nil {
		t.Errorf("decode want schema: %v", err)
	}
	if !reflect.DeepEqual(gotSchema, wantSchema) {
		t.Errorf("parametersJsonSchema = %s, want %s", declaration.ParametersJSONSchema, schema)
	}
	config := request.GenerationConfig
	if config == nil || config.MaxOutputTokens != 123 || config.ThinkingConfig == nil {
		t.Fatalf("generationConfig = %+v", config)
	}
	if !config.ThinkingConfig.IncludeThoughts || config.ThinkingConfig.ThinkingLevel != "high" {
		t.Errorf("thinkingConfig = %+v, want includeThoughts and high", config.ThinkingConfig)
	}
}

func TestGeminiEmptyJSONObjectsAndParts(t *testing.T) {
	var captured []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := readRequestBody(t, r)
		if !ok {
			return
		}
		captured = body
		serveJSON(t, w, http.StatusOK, `{
			"candidates": [{"content": {"parts": [{"text": "ok"}]}, "finishReason": "STOP"}],
			"usageMetadata": {"promptTokenCount": 1, "candidatesTokenCount": 1}
		}`)
	}))
	t.Cleanup(srv.Close)

	adapter := NewGemini(srv.URL+"/v1beta/models/gemini-4-argon", testToken, testSessionID, testVersion, 0)
	if _, err := adapter.Complete(t.Context(), Request{
		Model: "gemini-4-argon",
		Messages: []Message{
			{Role: RoleUser},
			{Role: RoleAssistant, ToolCalls: []ToolCall{{ID: "call_1", Name: "ping", Arguments: json.RawMessage(`{}`)}}},
			{Role: RoleTool, Name: "ping", ToolCallID: "call_1", Content: "pong"},
			{Role: RoleAssistant},
		},
		Tools: []ToolSchema{{Name: "ping", Description: "ping", Parameters: json.RawMessage(`{}`)}},
	}); err != nil {
		t.Fatalf("Complete() error = %v", err)
	}
	raw := string(captured)
	if strings.Contains(raw, `"thought":false`) {
		t.Errorf("request contains thought:false: %s", raw)
	}
	if !strings.Contains(raw, `"parametersJsonSchema":{}`) {
		t.Errorf("request dropped empty parametersJsonSchema: %s", raw)
	}
	if !strings.Contains(raw, `"args":{}`) {
		t.Errorf("request dropped empty functionCall args: %s", raw)
	}
	request := decodeGeminiTestRequest(t, captured)
	if len(request.Contents) != 2 || request.Contents[0].Role != "model" || request.Contents[1].Role != "user" {
		t.Errorf("contents = %+v, want model call and user tool response only", request.Contents)
	}
}

func TestGeminiFinishReasons(t *testing.T) {
	const usage = `"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1}`
	tests := []struct {
		name    string
		body    string
		want    FinishReason
		wantErr bool
	}{
		{
			name: "stop",
			body: `{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}],` + usage + `}`,
			want: FinishStop,
		},
		{
			name: "max tokens",
			body: `{"candidates":[{"content":{"parts":[{"text":"cut"}]},"finishReason":"MAX_TOKENS"}],` + usage + `}`,
			want: FinishLength,
		},
		{
			name: "safety",
			body: `{"candidates":[{"content":{"parts":[]},"finishReason":"SAFETY"}],` + usage + `}`,
			want: FinishContentFilter,
		},
		{
			name: "recitation",
			body: `{"candidates":[{"content":{"parts":[]},"finishReason":"RECITATION"}],` + usage + `}`,
			want: FinishContentFilter,
		},
		{
			name: "malformed function call",
			body: `{"candidates":[{"content":{"parts":[]},"finishReason":"MALFORMED_FUNCTION_CALL"}],` + usage + `}`,
			want: FinishOther,
		},
		{
			name: "other",
			body: `{"candidates":[{"content":{"parts":[]},"finishReason":"OTHER"}],` + usage + `}`,
			want: FinishOther,
		},
		{
			name: "unknown",
			body: `{"candidates":[{"content":{"parts":[]},"finishReason":"SOMETHING_NEW"}],` + usage + `}`,
			want: FinishOther,
		},
		{
			name: "prompt blocked",
			body: `{"promptFeedback":{"blockReason":"SAFETY"},` + usage + `}`,
			want: FinishContentFilter,
		},
		{
			name:    "no candidates",
			body:    `{` + usage + `}`,
			wantErr: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			completion, err := decodeGeminiTestCompletion(t, tc.body)
			if tc.wantErr {
				requireProtocolError(t, err)
				return
			}
			if err != nil {
				t.Fatalf("decodeGeminiCompletion() error = %v", err)
			}
			if completion.Response.FinishReason != tc.want {
				t.Errorf("FinishReason = %q, want %q", completion.Response.FinishReason, tc.want)
			}
		})
	}
}

func TestGeminiToolCallIDs(t *testing.T) {
	t.Run("missing ids are deterministic and unique", func(t *testing.T) {
		body := `{
			"candidates": [{"content": {"parts": [
				{"functionCall": {"name": "read_file", "args": {"path": "a.go"}}},
				{"functionCall": {"name": "read_file", "args": {"path": "b.go"}}}
			]}, "finishReason": "STOP"}],
			"usageMetadata": {"promptTokenCount": 1, "candidatesTokenCount": 1}
		}`
		first, err := decodeGeminiTestCompletion(t, body)
		if err != nil {
			t.Fatalf("first decode: %v", err)
		}
		second, err := decodeGeminiTestCompletion(t, body)
		if err != nil {
			t.Fatalf("second decode: %v", err)
		}
		if len(first.Response.ToolCalls) != 2 {
			t.Fatalf("tool calls = %d, want 2", len(first.Response.ToolCalls))
		}
		idA, idB := first.Response.ToolCalls[0].ID, first.Response.ToolCalls[1].ID
		if idA == "" || idB == "" || idA == idB {
			t.Fatalf("ids = %q, %q, want distinct non-empty IDs", idA, idB)
		}
		if second.Response.ToolCalls[0].ID != idA || second.Response.ToolCalls[1].ID != idB {
			t.Errorf("second decode ids = %q, %q, want %q, %q", second.Response.ToolCalls[0].ID, second.Response.ToolCalls[1].ID, idA, idB)
		}
		if first.Response.FinishReason != FinishToolCalls {
			t.Errorf("FinishReason = %q, want %q", first.Response.FinishReason, FinishToolCalls)
		}
	})

	t.Run("missing args become an empty object", func(t *testing.T) {
		completion, err := decodeGeminiTestCompletion(t, `{
			"candidates": [{"content": {"parts": [{"functionCall": {"name": "ping"}}]}}],
			"usageMetadata": {"promptTokenCount": 1, "candidatesTokenCount": 1}
		}`)
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		if got := string(completion.Response.ToolCalls[0].Arguments); got != "{}" {
			t.Errorf("arguments = %s, want {}", got)
		}
	})

	t.Run("provided id is kept and synthetic avoids collision", func(t *testing.T) {
		completion, err := decodeGeminiTestCompletion(t, `{
			"candidates": [{"content": {"parts": [
				{"functionCall": {"id": "call_1", "name": "read_file", "args": {}}},
				{"functionCall": {"name": "search", "args": {}}}
			]}}],
			"usageMetadata": {"promptTokenCount": 1, "candidatesTokenCount": 1}
		}`)
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		if completion.Response.ToolCalls[0].ID != "call_1" {
			t.Errorf("first id = %q, want call_1", completion.Response.ToolCalls[0].ID)
		}
		if id := completion.Response.ToolCalls[1].ID; id == "" || id == "call_1" {
			t.Errorf("second id = %q, want a distinct synthetic id", id)
		}
	})

	t.Run("protocol errors", func(t *testing.T) {
		tests := []struct {
			name string
			body string
		}{
			{
				name: "missing name",
				body: `{"candidates":[{"content":{"parts":[{"functionCall":{"args":{}}}]}}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1}}`,
			},
			{
				name: "duplicate id",
				body: `{"candidates":[{"content":{"parts":[{"functionCall":{"id":"dup","name":"a","args":{}}},{"functionCall":{"id":"dup","name":"b","args":{}}}]}}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1}}`,
			},
			{
				name: "cached tokens exceed input",
				body: `{"candidates":[{"content":{"parts":[]}}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"cachedContentTokenCount":2}}`,
			},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				_, err := decodeGeminiTestCompletion(t, tc.body)
				requireProtocolError(t, err)
			})
		}
	})
}

func TestGeminiCompleteStream(t *testing.T) {
	events := strings.Join([]string{
		`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"step ","thought":true}]}}]}`,
		``,
		`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"two","thought":true,"thoughtSignature":"sig-t"}]}}]}`,
		``,
		`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"hel"}]}}]}`,
		``,
		`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"lo"}]}}]}`,
		``,
		`data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call_1","name":"read_file","args":{"path":"a.go"}},"thoughtSignature":"sig-c"}]},"finishReason":"STOP"}]}`,
		``,
		`data: {"usageMetadata":{"promptTokenCount":11,"candidatesTokenCount":5,"thoughtsTokenCount":2}}`,
		``,
	}, "\n")
	var captured []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got, want := r.URL.Path, "/v1beta/models/gemini-4-argon:streamGenerateContent"; got != want {
			t.Errorf("path = %q, want %q", got, want)
		}
		if got := r.URL.Query().Get("alt"); got != "sse" {
			t.Errorf("alt = %q, want sse", got)
		}
		checkRequiredHeaders(t, r.Header, true)
		body, ok := readRequestBody(t, r)
		if !ok {
			return
		}
		captured = body
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, events)
	}))
	t.Cleanup(srv.Close)

	adapter := NewGemini(srv.URL+"/v1beta/models/gemini-4-argon", testToken, testSessionID, testVersion, 0)
	var text, reasoning strings.Builder
	resp, err := adapter.CompleteStream(t.Context(), Request{
		Model:          "gemini-4-argon",
		Messages:       []Message{{Role: RoleUser, Content: "hello"}},
		ThinkingEffort: "medium",
	}, StreamHandler{
		Text:      func(delta string) error { text.WriteString(delta); return nil },
		Reasoning: func(delta string) error { reasoning.WriteString(delta); return nil },
	})
	if err != nil {
		t.Fatalf("CompleteStream() error = %v", err)
	}
	if text.String() != "hello" || reasoning.String() != "step two" {
		t.Errorf("deltas: text = %q, reasoning = %q", text.String(), reasoning.String())
	}
	if !resp.Streamed || resp.Text != "hello" || resp.Reasoning != "step two" {
		t.Errorf("response = %+v, want streamed hello with reasoning", resp)
	}
	if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].ID != "call_1" || string(resp.ToolCalls[0].Arguments) != `{"path":"a.go"}` {
		t.Errorf("tool calls = %+v", resp.ToolCalls)
	}
	if resp.FinishReason != FinishToolCalls {
		t.Errorf("FinishReason = %q, want %q", resp.FinishReason, FinishToolCalls)
	}
	wantUsage := Usage{InputTokens: 11, OutputTokens: 7, ReasoningOutputTokens: 2, Reported: true}
	if resp.Usage != wantUsage {
		t.Errorf("Usage = %+v, want %+v", resp.Usage, wantUsage)
	}
	request := decodeGeminiTestRequest(t, captured)
	if request.GenerationConfig == nil || request.GenerationConfig.ThinkingConfig == nil {
		t.Fatalf("generationConfig = %+v", request.GenerationConfig)
	}
	if !request.GenerationConfig.ThinkingConfig.IncludeThoughts || request.GenerationConfig.ThinkingConfig.ThinkingLevel != "medium" {
		t.Errorf("thinkingConfig = %+v", request.GenerationConfig.ThinkingConfig)
	}
}

func TestGeminiCompleteStreamNonSSEFallback(t *testing.T) {
	srv := newStaticServer(t, staticResponse{
		status: http.StatusOK,
		body: []byte(`{"candidates":[{"content":{"parts":[{"text":"plain"}]},"finishReason":"STOP"}],` +
			`"usageMetadata":{"promptTokenCount":2,"candidatesTokenCount":3}}`),
	})
	adapter := NewGemini(srv.URL, testToken, testSessionID, testVersion, 0)
	var emitted strings.Builder
	resp, err := adapter.CompleteStream(t.Context(), Request{Model: "gemini-4-argon"}, StreamHandler{Text: func(delta string) error {
		emitted.WriteString(delta)
		return nil
	}})
	if err != nil {
		t.Fatalf("CompleteStream() error = %v", err)
	}
	if emitted.Len() != 0 {
		t.Errorf("emitted = %q, want none for a JSON fallback", emitted.String())
	}
	if resp.Streamed {
		t.Error("Streamed = true, want false for a JSON fallback")
	}
	if resp.Text != "plain" || resp.FinishReason != FinishStop {
		t.Errorf("response = %+v", resp)
	}
}

func TestGeminiStreamProtocolErrors(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{
			name: "missing usage",
			body: "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"hi\"}]}}]}\n\n",
		},
		{
			name: "malformed event",
			body: "data: {\"candidates\":[\n\n",
		},
		{
			name: "duplicate tool call ids",
			body: "data: {\"candidates\":[{\"content\":{\"parts\":[{\"functionCall\":{\"id\":\"dup\",\"name\":\"a\",\"args\":{}}},{\"functionCall\":{\"id\":\"dup\",\"name\":\"b\",\"args\":{}}}]}}]}\n\n" +
				"data: {\"usageMetadata\":{\"promptTokenCount\":1,\"candidatesTokenCount\":1}}\n\n",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := consumeGeminiStream(strings.NewReader(tc.body), StreamHandler{}, testToken, true, nil)
			requireProtocolError(t, err)
		})
	}
}

func TestGeminiStreamProviderErrorAndPartial(t *testing.T) {
	t.Run("provider error event", func(t *testing.T) {
		body := "data: {\"error\":{\"code\":429,\"message\":\"slow down\",\"status\":\"RESOURCE_EXHAUSTED\"}}\n\n"
		_, err := consumeGeminiStream(strings.NewReader(body), StreamHandler{}, testToken, true, nil)
		httpErr := requireHTTPError(t, err, http.StatusTooManyRequests)
		if !httpErr.Retryable() {
			t.Error("Retryable() = false for 429")
		}
	})
	t.Run("error after partial text is terminal", func(t *testing.T) {
		body := "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"partial\"}]}}]}\n\n" +
			"data: {\"error\":{\"code\":500,\"message\":\"boom\"}}\n\n"
		_, err := consumeGeminiStream(strings.NewReader(body), StreamHandler{}, testToken, true, nil)
		var partial *PartialError
		if !errors.As(err, &partial) {
			t.Fatalf("error = %T %v, want *PartialError", err, err)
		}
		if partial.Text != "partial" || partial.Bytes != len("partial") {
			t.Errorf("partial = %+v, want the emitted delta", partial)
		}
		if httpErr := requireHTTPError(t, partial.Err, http.StatusInternalServerError); httpErr.Body != "boom" {
			t.Errorf("body = %q, want boom", httpErr.Body)
		}
	})
	t.Run("redacts token from error message", func(t *testing.T) {
		body := "data: {\"error\":{\"code\":401,\"message\":\"bad " + testToken + "\"}}\n\n"
		_, err := consumeGeminiStream(strings.NewReader(body), StreamHandler{}, testToken, true, nil)
		httpErr := requireHTTPError(t, err, http.StatusUnauthorized)
		if strings.Contains(httpErr.Error(), testToken) {
			t.Errorf("error = %q leaked token", httpErr.Error())
		}
	})
}

func TestGeminiStreamLoopAbortsEarly(t *testing.T) {
	delta := "Pin check the file and read it again now. "
	var body strings.Builder
	for range 6000 {
		fmt.Fprintf(&body, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":%q}]}}]}\n\n", delta)
	}
	_, err := consumeGeminiStream(strings.NewReader(body.String()), StreamHandler{}, testToken, true, nil)
	if !errors.Is(err, ErrStreamLoop) {
		t.Fatalf("error = %T %v, want ErrStreamLoop", err, err)
	}
	var partial *PartialError
	if !errors.As(err, &partial) || partial.Bytes == 0 || partial.Bytes >= 64<<10 {
		t.Fatalf("partial = %+v, want aborted early with partial diagnostics", partial)
	}
}

func TestGeminiToolImageWire(t *testing.T) {
	var captured []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := readRequestBody(t, r)
		if !ok {
			return
		}
		captured = body
		serveJSON(t, w, http.StatusOK, `{
			"candidates": [{"content": {"parts": [{"text": "ok"}]}, "finishReason": "STOP"}],
			"usageMetadata": {"promptTokenCount": 1, "candidatesTokenCount": 1}
		}`)
	}))
	t.Cleanup(srv.Close)

	adapter := NewGemini(srv.URL+"/v1beta/models/gemini-4-argon", testToken, testSessionID, testVersion, 0)
	if _, err := adapter.Complete(t.Context(), Request{
		Model: "gemini-4-argon",
		Messages: []Message{{
			Role:       RoleTool,
			ToolCallID: "call_1",
			Name:       "read_image",
			Content:    "a.png: image/png 1x1",
			Images:     []ImagePart{{MediaType: MediaTypePNG, Data: tinyPNG(), Width: 1, Height: 1}},
		}},
	}); err != nil {
		t.Fatalf("Complete() error = %v", err)
	}
	request := decodeGeminiTestRequest(t, captured)
	if len(request.Contents) != 1 || request.Contents[0].Role != "user" {
		t.Fatalf("contents = %+v, want one user content", request.Contents)
	}
	parts := request.Contents[0].Parts
	if len(parts) != 3 {
		t.Fatalf("parts = %+v, want functionResponse, caption, inlineData", parts)
	}
	response := parts[0].FunctionResponse
	if response == nil || response.ID != "call_1" || response.Name != "read_image" {
		t.Fatalf("functionResponse = %+v", response)
	}
	if response.Response.Content != "a.png: image/png 1x1" {
		t.Errorf("functionResponse content = %q", response.Response.Content)
	}
	if !strings.Contains(parts[1].Text, "untrusted data") {
		t.Errorf("caption = %q, want the untrusted-data marker", parts[1].Text)
	}
	inline := parts[2].InlineData
	if inline == nil || inline.MimeType != MediaTypePNG {
		t.Fatalf("inlineData = %+v", inline)
	}
	if want := base64.StdEncoding.EncodeToString(tinyPNG()); inline.Data != want {
		t.Errorf("inlineData data does not round-trip the bytes")
	}
}

func TestGeminiRejectsUnsupportedImageType(t *testing.T) {
	adapter := NewGemini("http://127.0.0.1:1/v1beta/models/gemini-4-argon", testToken, testSessionID, testVersion, 0)
	_, err := adapter.Complete(t.Context(), Request{
		Model: "gemini-4-argon",
		Messages: []Message{{
			Role:    RoleTool,
			Content: "x",
			Images:  []ImagePart{{MediaType: "image/webp", Data: []byte("x"), Width: 1, Height: 1}},
		}},
	})
	if err == nil {
		t.Fatal("Complete() accepted an unsupported image media type")
	}
	requireProtocolError(t, err)
}

func TestNewGeminiTargets(t *testing.T) {
	gemini := NewGemini("http://provider.test/v1beta/models/gemini-4-argon/", testToken, testSessionID, testVersion, 0)
	if got, want := gemini.transport.url, "http://provider.test/v1beta/models/gemini-4-argon:generateContent"; got != want {
		t.Errorf("buffered URL = %q, want %q", got, want)
	}
	if got, want := gemini.streamURL, "http://provider.test/v1beta/models/gemini-4-argon:streamGenerateContent?alt=sse"; got != want {
		t.Errorf("stream URL = %q, want %q", got, want)
	}
	if got := gemini.transport.client.Timeout; got != DefaultHTTPTimeout {
		t.Errorf("client timeout = %v, want %v", got, DefaultHTTPTimeout)
	}

	empty := NewGemini("", testToken, testSessionID, testVersion, 0)
	if got, want := empty.transport.url, DefaultBaseURL+":generateContent"; got != want {
		t.Errorf("default buffered URL = %q, want %q", got, want)
	}
	if got, want := empty.streamURL, DefaultBaseURL+":streamGenerateContent?alt=sse"; got != want {
		t.Errorf("default stream URL = %q, want %q", got, want)
	}

	loopback := NewGemini("http://provider.test:8080", testToken, testSessionID, testVersion, 0)
	if got, want := loopback.transport.url, "http://provider.test:8080/:generateContent"; got != want {
		t.Errorf("loopback URL = %q, want %q", got, want)
	}
}
