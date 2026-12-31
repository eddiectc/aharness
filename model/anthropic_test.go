package model

import (
	"encoding/base64"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
)

type anthropicRequestWire struct {
	Model        string                 `json:"model"`
	MaxTokens    int                    `json:"max_tokens"`
	System       string                 `json:"system"`
	Messages     []anthropicMessageWire `json:"messages"`
	Tools        []anthropicToolWire    `json:"tools"`
	ToolChoice   *anthropicToolChoice   `json:"tool_choice"`
	Thinking     *anthropicThinking     `json:"thinking"`
	OutputConfig *anthropicOutputConfig `json:"output_config"`
	Metadata     *anthropicMetadata     `json:"metadata"`
	Stream       bool                   `json:"stream"`
}

type anthropicMessageWire struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type anthropicToolWire struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
}

type anthropicBlockWire struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	Signature string          `json:"signature"`
	Data      string          `json:"data"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	Source    *struct {
		Type      string `json:"type"`
		MediaType string `json:"media_type"`
		Data      string `json:"data"`
	} `json:"source"`
}

func decodeAnthropicTestRequest(t *testing.T, body []byte) anthropicRequestWire {
	t.Helper()
	var request anthropicRequestWire
	if err := jsonv2.Unmarshal(body, &request); err != nil {
		t.Fatalf("decode anthropic request: %v", err)
	}
	return request
}

func decodeAnthropicTextContent(t *testing.T, msg anthropicMessageWire) string {
	t.Helper()
	var text string
	if err := jsonv2.Unmarshal(msg.Content, &text); err != nil {
		t.Fatalf("message content is not a string: %s", msg.Content)
	}
	return text
}

func decodeAnthropicBlocks(t *testing.T, msg anthropicMessageWire) []anthropicBlockWire {
	t.Helper()
	var blocks []anthropicBlockWire
	if err := jsonv2.Unmarshal(msg.Content, &blocks); err != nil {
		t.Fatalf("message content is not a block array: %s", msg.Content)
	}
	return blocks
}

func TestAnthropicInferenceRedirectsStayOnOrigin(t *testing.T) {
	const origin = "https://provider.test"
	denied := errors.New("caller denied redirect")
	for _, tc := range []struct {
		name, location string
		check          func(*http.Request, []*http.Request) error
		wantErr        error
	}{
		{name: "relative same origin", location: "/complete"},
		{name: "same host with different case", location: "https://PROVIDER.test/complete"},
		{name: "same port spelled out", location: "https://provider.test:443/complete"},
		{name: "different scheme", location: "http://provider.test/complete", wantErr: errInferenceRedirectOrigin},
		{name: "different host", location: "https://other.test/complete", wantErr: errInferenceRedirectOrigin},
		{name: "different port", location: "https://provider.test:9443/complete", wantErr: errInferenceRedirectOrigin},
		{name: "caller denies same origin", location: "/complete", wantErr: denied,
			check: func(*http.Request, []*http.Request) error { return denied }},
		{name: "caller changes redirect origin", location: "/complete", wantErr: errInferenceRedirectOrigin,
			check: func(r *http.Request, _ []*http.Request) error {
				r.URL.Host = "other.test:8443"
				return nil
			}},
		{name: "caller overrides redirect authority", location: "/complete", wantErr: errInferenceRedirectOrigin,
			check: func(r *http.Request, _ []*http.Request) error {
				r.Host = "other.test:8443"
				return nil
			}},
	} {
		for _, supplied := range []bool{false, true} {
			if !supplied && tc.check != nil {
				continue
			}
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/supplied=%t/stream=%t", tc.name, supplied, stream), func(t *testing.T) {
					calls, checks := 0, 0
					roundTrip := roundTripFunc(func(r *http.Request) (*http.Response, error) {
						if r.Body != nil {
							defer func() {
								if err := r.Body.Close(); err != nil {
									t.Errorf("close fake request body: %v", err)
								}
							}()
						}
						calls++
						if calls == 1 {
							return &http.Response{
								StatusCode: http.StatusTemporaryRedirect,
								Header:     http.Header{"Location": {tc.location}},
								Body:       http.NoBody,
							}, nil
						}
						if tc.wantErr == nil {
							if r.URL.Path != "/complete" {
								t.Errorf("redirect path = %q, want /complete", r.URL.Path)
							}
							if r.Header.Get("x-api-key") != testToken || r.Header.Get("Authorization") != "Bearer "+testToken {
								t.Error("same-origin redirect did not preserve inference authentication")
							}
						}
						return &http.Response{
							StatusCode: http.StatusOK,
							Body:       io.NopCloser(strings.NewReader(`{"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn"}`)),
						}, nil
					})
					var adapter *Anthropic
					if supplied {
						client := &http.Client{Transport: roundTrip, CheckRedirect: func(r *http.Request, via []*http.Request) error {
							checks++
							if tc.check != nil {
								return tc.check(r, via)
							}
							return nil
						}}
						adapter = NewAnthropicWithClient(origin, testToken, "", testVersion, 0, client)
					} else {
						adapter = NewAnthropic(origin, testToken, "", testVersion, 0)
						adapter.transport.client.Transport = roundTrip
						adapter.transport.streamClient.Transport = roundTrip
					}

					req := Request{Model: "demo"}
					var resp Response
					var err error
					if stream {
						resp, err = adapter.CompleteStream(t.Context(), req, StreamHandler{})
					} else {
						resp, err = adapter.Complete(t.Context(), req)
					}
					if !errors.Is(err, tc.wantErr) {
						t.Errorf("inference error = %v, want %v", err, tc.wantErr)
					}
					wantCalls := 1
					if tc.wantErr == nil {
						wantCalls = 2
						if resp.Text != "ok" {
							t.Errorf("inference text = %q, want ok", resp.Text)
						}
					}
					if calls != wantCalls {
						t.Errorf("requests dispatched = %d, want %d", calls, wantCalls)
					}
					if errors.Is(tc.wantErr, errInferenceRedirectOrigin) {
						_, protocol := errors.AsType[*ProtocolError](err)
						_, redirectURL := errors.AsType[*url.Error](err)
						if !protocol || redirectURL {
							t.Errorf("blocked redirect error type = %T, want a protocol error without redirect details", err)
						}
					}
					if supplied {
						wantChecks := 0
						if tc.wantErr == nil || tc.check != nil {
							wantChecks = 1
						}
						if checks != wantChecks {
							t.Errorf("caller redirect checks = %d, want %d", checks, wantChecks)
						}
					}
				})
			}
		}
	}
}

func TestAnthropicComplete(t *testing.T) {
	schema := json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`)
	captured := make(chan []byte, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got, want := r.Method, http.MethodPost; got != want {
			t.Errorf("method = %q, want %q", got, want)
		}
		if got, want := r.URL.Path, "/messages"; got != want {
			t.Errorf("path = %q, want %q", got, want)
		}
		checkRequiredHeaders(t, r.Header, true)
		if got := r.Header.Get("x-api-key"); got != testToken {
			t.Errorf("x-api-key = %q, want %q", got, testToken)
		}
		if got := r.Header.Get("anthropic-version"); got != anthropicVersion {
			t.Errorf("anthropic-version = %q, want %q", got, anthropicVersion)
		}
		body, ok := readRequestBody(t, r)
		if !ok {
			return
		}
		captured <- body
		serveJSON(t, w, http.StatusOK, `{
			"id": "msg_1",
			"type": "message",
			"role": "assistant",
			"model": "claude-haiku-5-5",
			"content": [
				{"type": "thinking", "thinking": "think ", "signature": "sig-1"},
				{"type": "thinking", "thinking": "more", "signature": "sig-2"},
				{"type": "redacted_thinking", "data": "opaque"},
				{"type": "text", "text": "answer "},
				{"type": "text", "text": "done"},
				{"type": "tool_use", "id": "call_1", "name": "read_file", "input": {"path":"a.go"}}
			],
			"stop_reason": "tool_use",
			"usage": {
				"input_tokens": 10,
				"output_tokens": 4,
				"cache_creation_input_tokens": 2,
				"cache_read_input_tokens": 3,
				"output_tokens_details": {"thinking_tokens": 2}
			}
		}`)
	}))
	t.Cleanup(srv.Close)

	adapter := NewAnthropic(srv.URL, testToken, testSessionID, testVersion, 0)
	got, err := adapter.Complete(t.Context(), Request{
		Model: "claude-haiku-5-5",
		Messages: []Message{
			{Role: RoleSystem, Content: "be brief"},
			{Role: RoleUser, Content: "hello"},
			{
				Role:    RoleAssistant,
				Content: "reading",
				ToolCalls: []ToolCall{{
					ID:        "call_1",
					Name:      "read_file",
					Arguments: json.RawMessage(`{"path":"main.go"}`),
				}},
			},
			{Role: RoleTool, ToolCallID: "call_1", Name: "read_file", Content: "package main"},
		},
		Tools:           []ToolSchema{{Name: "read_file", Description: "Read a file", Parameters: schema}},
		MaxOutputTokens: 1024,
		ThinkingEffort:  "high",
	})
	if err != nil {
		t.Fatalf("Complete() error = %v", err)
	}

	want := Response{
		Text:         "answer done",
		Reasoning:    "think more",
		ToolCalls:    []ToolCall{{ID: "call_1", Name: "read_file", Arguments: json.RawMessage(`{"path":"a.go"}`)}},
		FinishReason: FinishToolCalls,
		Usage: Usage{
			InputTokens:           15,
			OutputTokens:          4,
			CachedInputTokens:     3,
			CacheWriteInputTokens: 2,
			ReasoningOutputTokens: 2,
			Reported:              true,
		},
	}
	want.FirstTokenLatency = got.FirstTokenLatency
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Response = %#v, want %#v", got, want)
	}

	request := decodeAnthropicTestRequest(t, <-captured)
	if request.Model != "claude-haiku-5-5" {
		t.Errorf("model = %q, want claude-haiku-5-5", request.Model)
	}
	if request.MaxTokens != 1024 {
		t.Errorf("max_tokens = %d, want 1024", request.MaxTokens)
	}
	if request.System != "be brief" {
		t.Errorf("system = %q, want be brief", request.System)
	}
	if request.Thinking == nil || request.Thinking.Type != "adaptive" {
		t.Errorf("thinking = %+v, want adaptive", request.Thinking)
	}
	if request.OutputConfig == nil || request.OutputConfig.Effort != "high" {
		t.Errorf("output_config = %+v, want effort high", request.OutputConfig)
	}
	if request.Metadata == nil || request.Metadata.UserID != testSessionID {
		t.Errorf("metadata = %+v, want user_id %q", request.Metadata, testSessionID)
	}
	if request.Stream {
		t.Error("stream = true, want false for buffered Complete")
	}
	if len(request.Tools) != 1 {
		t.Fatalf("tools = %d, want 1", len(request.Tools))
	}
	tool := request.Tools[0]
	if tool.Name != "read_file" || tool.Description != "Read a file" {
		t.Errorf("tool = %+v", tool)
	}
	if string(tool.InputSchema) != string(schema) {
		t.Errorf("input_schema = %s, want %s", tool.InputSchema, schema)
	}
	if request.ToolChoice == nil || request.ToolChoice.Type != "auto" {
		t.Errorf("tool_choice = %+v, want auto", request.ToolChoice)
	}
	if len(request.Messages) != 3 {
		t.Fatalf("messages = %d, want user, assistant, tool result", len(request.Messages))
	}
	if request.Messages[0].Role != "user" || decodeAnthropicTextContent(t, request.Messages[0]) != "hello" {
		t.Errorf("messages[0] = %+v, want user hello", request.Messages[0])
	}
	assistant := decodeAnthropicBlocks(t, request.Messages[1])
	if request.Messages[1].Role != "assistant" || len(assistant) != 2 {
		t.Fatalf("messages[1] = %+v, want assistant text and tool_use", request.Messages[1])
	}
	if assistant[0].Type != "text" || assistant[0].Text != "reading" {
		t.Errorf("assistant[0] = %+v, want text reading", assistant[0])
	}
	if assistant[1].Type != "tool_use" || assistant[1].ID != "call_1" || assistant[1].Name != "read_file" || string(assistant[1].Input) != `{"path":"main.go"}` {
		t.Errorf("assistant[1] = %+v, want tool_use read_file", assistant[1])
	}
	toolResult := decodeAnthropicBlocks(t, request.Messages[2])
	if request.Messages[2].Role != "user" || len(toolResult) != 1 {
		t.Fatalf("messages[2] = %+v, want one user tool_result", request.Messages[2])
	}
	if toolResult[0].Type != "tool_result" || toolResult[0].ToolUseID != "call_1" {
		t.Errorf("tool_result = %+v, want tool_use_id call_1", toolResult[0])
	}
	var resultText string
	if err := jsonv2.Unmarshal(toolResult[0].Content, &resultText); err != nil || resultText != "package main" {
		t.Errorf("tool_result content = %s, want package main (err %v)", toolResult[0].Content, err)
	}
}

func TestAnthropicDefaultMaxTokensAndOmittedFields(t *testing.T) {
	captured := make(chan []byte, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := readRequestBody(t, r)
		if !ok {
			return
		}
		captured <- body
		serveJSON(t, w, http.StatusOK, `{"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
	}))
	t.Cleanup(srv.Close)

	adapter := NewAnthropic(srv.URL, testToken, "", testVersion, 0)
	if _, err := adapter.Complete(t.Context(), Request{Model: "claude-haiku-5-5", Messages: []Message{{Role: RoleUser, Content: "hello"}}}); err != nil {
		t.Fatalf("Complete() error = %v", err)
	}
	var raw map[string]json.RawMessage
	if err := jsonv2.Unmarshal(<-captured, &raw); err != nil {
		t.Fatalf("decode request: %v", err)
	}
	if got := string(raw["max_tokens"]); got != fmt.Sprint(defaultAnthropicMaxTokens) {
		t.Errorf("max_tokens = %s, want the adapter default %d", got, defaultAnthropicMaxTokens)
	}
	for _, field := range []string{"metadata", "thinking", "output_config", "tool_choice", "tools", "system"} {
		if value, present := raw[field]; present {
			t.Errorf("%s = %s, want omitted", field, value)
		}
	}
}

func TestAnthropicHeaders(t *testing.T) {
	for _, withToken := range []bool{true, false} {
		t.Run(fmt.Sprintf("token=%v", withToken), func(t *testing.T) {
			token := ""
			if withToken {
				token = testToken
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if got := r.Header.Get("anthropic-version"); got != anthropicVersion {
					t.Errorf("anthropic-version = %q, want %q", got, anthropicVersion)
				}
				if got, want := r.Header.Get("x-api-key"), token; got != want {
					t.Errorf("x-api-key = %q, want %q", got, want)
				}
				if withToken {
					if got, want := r.Header.Get("Authorization"), "Bearer "+testToken; got != want {
						t.Errorf("Authorization = %q, want %q", got, want)
					}
				} else if values := r.Header.Values("x-api-key"); len(values) != 0 {
					t.Errorf("x-api-key = %v, want absent without a token", values)
				}
				serveJSON(t, w, http.StatusOK, `{"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
			}))
			t.Cleanup(srv.Close)
			adapter := NewAnthropic(srv.URL, token, testSessionID, testVersion, 0)
			if _, err := adapter.Complete(t.Context(), Request{Model: "m"}); err != nil {
				t.Fatalf("Complete() error = %v", err)
			}
		})
	}
}

func TestAnthropicWithSessionIDUpdatesHeaderAndMetadata(t *testing.T) {
	const newSession = "01932f4a-7c00-7000-8000-aaaaaaaaaaaa"
	captured := make(chan []byte, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("x-opencode-session"); got != newSession {
			t.Errorf("x-opencode-session = %q, want %q", got, newSession)
		}
		body, ok := readRequestBody(t, r)
		if !ok {
			return
		}
		captured <- body
		serveJSON(t, w, http.StatusOK, `{"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
	}))
	t.Cleanup(srv.Close)

	base := NewAnthropic(srv.URL, testToken, testSessionID, testVersion, 0)
	adapter := base.WithSessionID(newSession)
	if _, err := adapter.Complete(t.Context(), Request{Model: "m"}); err != nil {
		t.Fatalf("Complete() error = %v", err)
	}
	request := decodeAnthropicTestRequest(t, <-captured)
	if request.Metadata == nil || request.Metadata.UserID != newSession {
		t.Errorf("metadata = %+v, want user_id %q", request.Metadata, newSession)
	}
	if base.transport.sessionID != testSessionID {
		t.Errorf("original session ID = %q, want unchanged %q", base.transport.sessionID, testSessionID)
	}
}

func TestAnthropicToolImageWire(t *testing.T) {
	captured := make(chan []byte, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := readRequestBody(t, r)
		if !ok {
			return
		}
		captured <- body
		serveJSON(t, w, http.StatusOK, `{"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
	}))
	t.Cleanup(srv.Close)

	adapter := NewAnthropic(srv.URL, testToken, testSessionID, testVersion, 0)
	if _, err := adapter.Complete(t.Context(), Request{
		Model: "claude-haiku-5-5",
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
	request := decodeAnthropicTestRequest(t, <-captured)
	if len(request.Messages) != 1 || request.Messages[0].Role != "user" {
		t.Fatalf("messages = %+v, want one user tool result", request.Messages)
	}
	blocks := decodeAnthropicBlocks(t, request.Messages[0])
	if len(blocks) != 1 || blocks[0].Type != "tool_result" {
		t.Fatalf("blocks = %+v, want one tool_result", blocks)
	}
	var content []anthropicBlockWire
	if err := jsonv2.Unmarshal(blocks[0].Content, &content); err != nil {
		t.Fatalf("tool_result content is not an array: %s", blocks[0].Content)
	}
	if len(content) != 3 {
		t.Fatalf("tool_result content = %+v, want text, caption, image", content)
	}
	if content[0].Type != "text" || content[0].Text != "a.png: image/png 1x1" {
		t.Errorf("content[0] = %+v, want the tool output text", content[0])
	}
	if content[1].Type != "text" || !strings.Contains(content[1].Text, "untrusted data") {
		t.Errorf("content[1] = %+v, want the untrusted-data caption", content[1])
	}
	if content[2].Type != "image" || content[2].Source == nil {
		t.Fatalf("content[2] = %+v, want an image block", content[2])
	}
	source := content[2].Source
	if source.Type != "base64" || source.MediaType != MediaTypePNG {
		t.Errorf("image source = %+v, want base64 png", source)
	}
	if want := base64.StdEncoding.EncodeToString(tinyPNG()); source.Data != want {
		t.Errorf("image data does not round-trip the bytes")
	}
}

func TestAnthropicRejectsUnsupportedImageType(t *testing.T) {
	adapter := NewAnthropic("http://127.0.0.1:1", testToken, testSessionID, testVersion, 0)
	_, err := adapter.Complete(t.Context(), Request{
		Model: "m",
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

func TestAnthropicCompleteStream(t *testing.T) {
	captured := make(chan []byte, 1)
	events := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"stop_reason":null,"usage":{"input_tokens":25,"cache_creation_input_tokens":2,"cache_read_input_tokens":3,"output_tokens":1}}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"think "}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"more"}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig-1"}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":0}`,
		``,
		`event: ping`,
		`data: {"type":"ping"}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"hel"}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"lo"}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":1}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"call_1","name":"read_file","input":{}}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"path\":"}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"\"a.go\"}"}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":2}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":7}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
	}, "\n")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := readRequestBody(t, r)
		if !ok {
			return
		}
		captured <- body
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, events)
	}))
	t.Cleanup(srv.Close)

	adapter := NewAnthropic(srv.URL, testToken, testSessionID, testVersion, 0)
	var text, reasoning strings.Builder
	resp, err := adapter.CompleteStream(t.Context(), Request{
		Model:          "claude-haiku-5-5",
		Messages:       []Message{{Role: RoleUser, Content: "hello"}},
		ThinkingEffort: "low",
	}, StreamHandler{
		Text:      func(delta string) error { text.WriteString(delta); return nil },
		Reasoning: func(delta string) error { reasoning.WriteString(delta); return nil },
	})
	if err != nil {
		t.Fatalf("CompleteStream() error = %v", err)
	}
	if text.String() != "hello" || reasoning.String() != "think more" {
		t.Errorf("deltas: text = %q, reasoning = %q", text.String(), reasoning.String())
	}
	want := Response{
		Text:         "hello",
		Reasoning:    "think more",
		ToolCalls:    []ToolCall{{ID: "call_1", Name: "read_file", Arguments: json.RawMessage(`{"path":"a.go"}`)}},
		FinishReason: FinishToolCalls,
		Usage: Usage{
			InputTokens:           30,
			OutputTokens:          7,
			CachedInputTokens:     3,
			CacheWriteInputTokens: 2,
			Reported:              true,
		},
		Streamed: true,
	}
	want.FirstTokenLatency = resp.FirstTokenLatency
	if !reflect.DeepEqual(resp, want) {
		t.Errorf("Response = %#v, want %#v", resp, want)
	}
	request := decodeAnthropicTestRequest(t, <-captured)
	if !request.Stream {
		t.Error("stream = false, want true")
	}
	if request.Thinking == nil || request.Thinking.Type != "adaptive" {
		t.Errorf("thinking = %+v, want adaptive", request.Thinking)
	}
	if request.OutputConfig == nil || request.OutputConfig.Effort != "low" {
		t.Errorf("output_config = %+v, want effort low", request.OutputConfig)
	}
	if request.Metadata == nil || request.Metadata.UserID != testSessionID {
		t.Errorf("metadata = %+v, want user_id %q", request.Metadata, testSessionID)
	}
}

func TestAnthropicCompleteStreamNonSSEFallback(t *testing.T) {
	srv := newStaticServer(t, staticResponse{
		status: http.StatusOK,
		body:   []byte(`{"content":[{"type":"text","text":"plain"}],"stop_reason":"end_turn","usage":{"input_tokens":2,"output_tokens":3}}`),
	})
	adapter := NewAnthropic(srv.URL, testToken, testSessionID, testVersion, 0)
	var emitted strings.Builder
	resp, err := adapter.CompleteStream(t.Context(), Request{Model: "claude-haiku-5-5"}, StreamHandler{Text: func(delta string) error {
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

func TestAnthropicFinishReasonNormalization(t *testing.T) {
	tests := []struct {
		name       string
		stopReason string
		content    string
		want       FinishReason
	}{
		{"end turn", "end_turn", `[{"type":"text","text":"ok"}]`, FinishStop},
		{"null reason", "", `[{"type":"text","text":"ok"}]`, FinishStop},
		{"stop sequence", "stop_sequence", `[{"type":"text","text":"ok"}]`, FinishStop},
		{"max tokens", "max_tokens", `[{"type":"text","text":"ok"}]`, FinishLength},
		{"context window exceeded", "model_context_window_exceeded", `[{"type":"text","text":"ok"}]`, FinishLength},
		{"server timeout", "server_timeout", `[{"type":"text","text":"ok"}]`, FinishLength},
		{"tool use", "tool_use", `[{"type":"tool_use","id":"call_1","name":"read_file","input":{}}]`, FinishToolCalls},
		{"refusal", "refusal", `[{"type":"text","text":"no"}]`, FinishContentFilter},
		{"pause turn", "pause_turn", `[]`, FinishOther},
		{"schema failed", "schema_enforcement_failed", `[]`, FinishOther},
		{"unknown", "something_else", `[]`, FinishOther},
		{"end turn with tool call normalizes", "end_turn", `[{"type":"tool_use","id":"call_1","name":"read_file","input":{}}]`, FinishToolCalls},
		{"absent reason with tool call normalizes", "", `[{"type":"tool_use","id":"call_1","name":"read_file","input":{}}]`, FinishToolCalls},
		{"length with tool call stays length", "max_tokens", `[{"type":"tool_use","id":"call_1","name":"read_file","input":{}}]`, FinishLength},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			stopReason := "null"
			if tc.stopReason != "" {
				stopReason = `"` + tc.stopReason + `"`
			}
			body := `{"content":` + tc.content + `,"stop_reason":` + stopReason + `,"usage":{"input_tokens":1,"output_tokens":1}}`
			completion, err := decodeAnthropicCompletion([]byte(body), testToken)
			if err != nil {
				t.Fatalf("decodeAnthropicCompletion() error = %v", err)
			}
			if completion.Response.FinishReason != tc.want {
				t.Errorf("FinishReason = %q, want %q", completion.Response.FinishReason, tc.want)
			}
		})
	}
}

func TestAnthropicUsageMapping(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want Usage
	}{
		{name: "absent", raw: `{}`, want: Usage{}},
		{name: "present empty", raw: `{"usage":{}}`, want: Usage{Reported: true}},
		{
			name: "cache and thinking fields",
			raw: `{"usage":{"input_tokens":100,"output_tokens":20,` +
				`"cache_read_input_tokens":40,"cache_creation_input_tokens":10,` +
				`"cache_creation":{"ephemeral_5m_input_tokens":10},` +
				`"output_tokens_details":{"thinking_tokens":5}}}`,
			want: Usage{
				InputTokens:           150,
				OutputTokens:          20,
				CachedInputTokens:     40,
				CacheWriteInputTokens: 10,
				ReasoningOutputTokens: 5,
				Reported:              true,
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"content":[{"type":"text","text":"ok"}]`
			if tc.raw != `{}` {
				body += `,` + tc.raw[1:]
			} else {
				body += `}`
			}
			completion, err := decodeAnthropicCompletion([]byte(body), testToken)
			if err != nil {
				t.Fatalf("decodeAnthropicCompletion() error = %v", err)
			}
			if completion.Response.Usage != tc.want {
				t.Errorf("usage = %+v, want %+v", completion.Response.Usage, tc.want)
			}
		})
	}
}

func TestAnthropicBufferedToolCallValidation(t *testing.T) {
	tests := []struct {
		name    string
		content string
	}{
		{name: "missing id", content: `[{"type":"tool_use","name":"read_file","input":{}}]`},
		{name: "empty id", content: `[{"type":"tool_use","id":"","name":"read_file","input":{}}]`},
		{name: "duplicate ids", content: `[{"type":"tool_use","id":"call_1","name":"read_file","input":{}},{"type":"tool_use","id":"call_1","name":"search","input":{}}]`},
		{name: "empty name", content: `[{"type":"tool_use","id":"call_1","name":"","input":{}}]`},
		{name: "non-object input", content: `[{"type":"tool_use","id":"call_1","name":"read_file","input":[]}]`},
		{name: "string input", content: `[{"type":"tool_use","id":"call_1","name":"read_file","input":"{}"}]`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"content":` + tc.content + `,"stop_reason":"tool_use","usage":{"input_tokens":1,"output_tokens":1}}`
			_, err := decodeAnthropicCompletion([]byte(body), testToken)
			if err == nil {
				t.Fatal("decodeAnthropicCompletion() error = nil, want protocol error")
			}
			requireProtocolError(t, err)
		})
	}
}

func TestAnthropicBufferedMissingAndNullToolInput(t *testing.T) {
	for _, input := range []string{``, `,"input":null`, `,"input":{}`} {
		t.Run("input "+input, func(t *testing.T) {
			body := `{"content":[{"type":"tool_use","id":"call_1","name":"read_file"` + input + `}],"stop_reason":"tool_use","usage":{"input_tokens":1,"output_tokens":1}}`
			completion, err := decodeAnthropicCompletion([]byte(body), testToken)
			if err != nil {
				t.Fatalf("decodeAnthropicCompletion() error = %v", err)
			}
			if len(completion.Response.ToolCalls) != 1 || string(completion.Response.ToolCalls[0].Arguments) != `{}` {
				t.Errorf("tool calls = %+v, want arguments {}", completion.Response.ToolCalls)
			}
		})
	}
}

func TestAnthropicBufferedErrorObject(t *testing.T) {
	tests := []struct {
		name  string
		body  string
		check func(*testing.T, error)
	}{
		{
			name: "overloaded",
			body: `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`,
			check: func(t *testing.T, err error) {
				t.Helper()
				httpErr := requireHTTPError(t, err, 529)
				if !httpErr.Retryable() {
					t.Error("Retryable() = false for 529")
				}
			},
		},
		{
			name:  "context overflow",
			body:  `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 213459 tokens > 200000 maximum"}}`,
			check: requireContextOverflow,
		},
		{
			name: "redacts token",
			body: `{"type":"error","error":{"type":"authentication_error","message":"bad ` + testToken + `"}}`,
			check: func(t *testing.T, err error) {
				t.Helper()
				httpErr := requireHTTPError(t, err, http.StatusUnauthorized)
				if !errors.Is(err, ErrAuth) {
					t.Error("errors.Is(err, ErrAuth) = false for 401")
				}
				if strings.Contains(httpErr.Error(), testToken) {
					t.Errorf("error = %q leaked token", httpErr.Error())
				}
			},
		},
		{
			name:  "unknown error type",
			body:  `{"type":"error","error":{"type":"mystery_error","message":"odd"}}`,
			check: requireProtocolError,
		},
		{
			name:  "error type without object",
			body:  `{"type":"error"}`,
			check: requireProtocolError,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := decodeAnthropicCompletion([]byte(tc.body), testToken)
			if err == nil {
				t.Fatal("decodeAnthropicCompletion() error = nil, want error")
			}
			tc.check(t, err)
		})
	}
}

func TestAnthropicStreamProtocolErrors(t *testing.T) {
	const start = "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n"
	const stop = "data: {\"type\":\"message_stop\"}\n\n"
	tests := []struct {
		name string
		body string
	}{
		{
			name: "missing message_stop",
			body: start,
		},
		{
			name: "missing usage",
			body: "data: {\"type\":\"message_start\",\"message\":{}}\n\n" + stop,
		},
		{
			name: "message_start missing message",
			body: "data: {\"type\":\"message_start\"}\n\n" + stop,
		},
		{
			name: "malformed event",
			body: "data: {\"type\":\n\n",
		},
		{
			name: "invalid utf8 event",
			body: "data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"\xff\"}}\n\n",
		},
		{
			name: "duplicate content block index",
			body: start +
				"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
				"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" + stop,
		},
		{
			name: "content block start missing block",
			body: start + "data: {\"type\":\"content_block_start\",\"index\":0}\n\n" + stop,
		},
		{
			name: "delta for unknown index",
			body: start + "data: {\"type\":\"content_block_delta\",\"index\":4,\"delta\":{\"type\":\"text_delta\",\"text\":\"x\"}}\n\n" + stop,
		},
		{
			name: "stop for unknown index",
			body: start + "data: {\"type\":\"content_block_stop\",\"index\":4}\n\n" + stop,
		},
		{
			name: "duplicate content block stop",
			body: start +
				"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
				"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
				"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n" + stop,
		},
		{
			name: "tool use missing id",
			body: start +
				"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"name\":\"read_file\",\"input\":{}}}\n\n" +
				"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
				"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"}}\n\n" + stop,
		},
		{
			name: "tool use missing name",
			body: start +
				"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"call_1\",\"input\":{}}}\n\n" +
				"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
				"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"}}\n\n" + stop,
		},
		{
			name: "tool use invalid json arguments",
			body: start +
				"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"call_1\",\"name\":\"read_file\",\"input\":{}}}\n\n" +
				"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"path\\\":\"}}\n\n" +
				"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
				"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"}}\n\n" + stop,
		},
		{
			name: "tool use non-object arguments",
			body: start +
				"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"call_1\",\"name\":\"read_file\",\"input\":{}}}\n\n" +
				"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"[]\"}}\n\n" +
				"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
				"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"}}\n\n" + stop,
		},
		{
			name: "duplicate tool call ids",
			body: start +
				"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"dup\",\"name\":\"a\",\"input\":{}}}\n\n" +
				"data: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"dup\",\"name\":\"b\",\"input\":{}}}\n\n" +
				"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"}}\n\n" + stop,
		},
		{
			name: "thinking tokens exceed output tokens",
			body: "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"output_tokens_details\":{\"thinking_tokens\":5}}}}\n\n" + stop,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := consumeAnthropicStream(strings.NewReader(tc.body), StreamHandler{}, testToken, true, nil)
			if err == nil {
				t.Fatal("consumeAnthropicStream() error = nil, want protocol error")
			}
			requireProtocolError(t, err)
		})
	}
}

func TestAnthropicStreamProviderErrorsAndPartial(t *testing.T) {
	start := "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n"
	t.Run("overloaded error event", func(t *testing.T) {
		body := "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n"
		_, err := consumeAnthropicStream(strings.NewReader(body), StreamHandler{}, testToken, true, nil)
		httpErr := requireHTTPError(t, err, 529)
		if !httpErr.Retryable() {
			t.Error("Retryable() = false for overloaded")
		}
	})
	t.Run("authentication error redacts token", func(t *testing.T) {
		body := "data: {\"type\":\"error\",\"error\":{\"type\":\"authentication_error\",\"message\":\"bad " + testToken + "\"}}\n\n"
		_, err := consumeAnthropicStream(strings.NewReader(body), StreamHandler{}, testToken, true, nil)
		httpErr := requireHTTPError(t, err, http.StatusUnauthorized)
		if !errors.Is(err, ErrAuth) {
			t.Error("errors.Is(err, ErrAuth) = false")
		}
		if strings.Contains(httpErr.Error(), testToken) || strings.Contains(err.Error(), testToken) {
			t.Errorf("error = %q leaked token", err.Error())
		}
	})
	t.Run("context overflow error event", func(t *testing.T) {
		body := "data: {\"type\":\"error\",\"error\":{\"type\":\"invalid_request_error\",\"message\":\"prompt is too long: 213459 tokens > 200000 maximum\"}}\n\n"
		_, err := consumeAnthropicStream(strings.NewReader(body), StreamHandler{}, testToken, true, nil)
		requireContextOverflow(t, err)
	})
	t.Run("error after text is a partial error", func(t *testing.T) {
		body := start +
			"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
			"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"partial\"}}\n\n" +
			"data: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"boom\"}}\n\n"
		_, err := consumeAnthropicStream(strings.NewReader(body), StreamHandler{}, testToken, true, nil)
		var partial *PartialError
		if !errors.As(err, &partial) {
			t.Fatalf("error = %T %v, want *PartialError", err, err)
		}
		if partial.Text != "partial" || partial.Bytes != len("partial") {
			t.Errorf("partial = %+v, want the emitted delta", partial)
		}
		httpErr := requireHTTPError(t, partial.Err, http.StatusInternalServerError)
		if httpErr.Body != "boom" {
			t.Errorf("body = %q, want boom", httpErr.Body)
		}
	})
}

func TestAnthropicStreamCaps(t *testing.T) {
	t.Run("assembled response", func(t *testing.T) {
		huge := strings.Repeat("x", MaxCanonicalResponse+1)
		body := "data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
			"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"" + huge + "\"}}\n\n"
		_, err := consumeAnthropicStream(strings.NewReader(body), StreamHandler{}, testToken, true, nil)
		if err == nil {
			t.Fatal("consumeAnthropicStream() error = nil, want protocol error")
		}
		requireProtocolError(t, err)
	})
	t.Run("sse event", func(t *testing.T) {
		huge := strings.Repeat("x", maxSSEEvent+1)
		body := "data: " + huge + "\n\n"
		_, err := consumeAnthropicStream(strings.NewReader(body), StreamHandler{}, testToken, true, nil)
		if err == nil {
			t.Fatal("consumeAnthropicStream() error = nil, want protocol error")
		}
		requireProtocolError(t, err)
	})
}

func TestAnthropicStreamLoopAbortsEarly(t *testing.T) {
	delta := "Pin check the file and read it again now. "
	var body strings.Builder
	body.WriteString("data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
	for range 6000 {
		fmt.Fprintf(&body, "data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":%q}}\n\n", delta)
	}
	_, err := consumeAnthropicStream(strings.NewReader(body.String()), StreamHandler{}, testToken, true, nil)
	if !errors.Is(err, ErrStreamLoop) {
		t.Fatalf("error = %T %v, want ErrStreamLoop", err, err)
	}
	var partial *PartialError
	if !errors.As(err, &partial) || partial.Bytes == 0 || partial.Bytes >= 64<<10 {
		t.Fatalf("partial = %+v, want aborted early with partial diagnostics", partial)
	}
}

func TestAnthropicThinkingDisplayIsCapped(t *testing.T) {
	huge := strings.Repeat("r", MaxReasoningText+1024)
	body := "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n" +
		"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"" + huge + "\",\"signature\":\"sig\"}}\n\n" +
		"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
		"data: {\"type\":\"message_stop\"}\n\n"
	var emitted strings.Builder
	resp, err := consumeAnthropicStream(strings.NewReader(body), StreamHandler{
		Reasoning: func(delta string) error { emitted.WriteString(delta); return nil },
	}, testToken, true, nil)
	if err != nil {
		t.Fatalf("consumeAnthropicStream() error = %v", err)
	}
	if len(resp.Response.Reasoning) != MaxReasoningText || emitted.Len() != MaxReasoningText {
		t.Fatalf("reasoning = %d bytes, emitted = %d, want the %d-byte cap",
			len(resp.Response.Reasoning), emitted.Len(), MaxReasoningText)
	}
}
