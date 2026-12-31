package model

import (
	"encoding/json/jsontext"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestContinuationCacheBounds(t *testing.T) {
	t.Run("oversized entry is dropped", func(t *testing.T) {
		cache := newContinuationCache(func(string) int { return maxContinuationBytes + 1 })
		key := continuationKey("too big", nil)
		cache.remember(key, "value")
		if _, ok := cache.lookup(key); ok {
			t.Fatal("oversized continuation entry was retained")
		}
	})
	t.Run("total bound evicts the oldest entry", func(t *testing.T) {
		const entryBytes = maxContinuationTotal / 4
		cache := newContinuationCache(func(string) int { return entryBytes })
		keys := make([][32]byte, 5)
		for i := range keys {
			keys[i] = continuationKey(string(rune('a'+i)), nil)
			cache.remember(keys[i], "value")
		}
		if _, ok := cache.lookup(keys[0]); ok {
			t.Error("oldest continuation entry survived the total bound")
		}
		for _, key := range keys[1:] {
			if _, ok := cache.lookup(key); !ok {
				t.Error("newer continuation entry was evicted before the oldest")
			}
		}
	})
}

func TestAnthropicWithSessionIDClearsContinuation(t *testing.T) {
	base := NewAnthropic("http://provider.test", testToken, testSessionID, testVersion, 0)
	block := jsontext.Value(`{"type":"thinking","thinking":"x","signature":"sig"}`)
	base.rememberContinuation(Response{Text: "first"}, []jsontext.Value{block})
	key := continuationKey("first", nil)
	if _, ok := base.continuation.lookup(key); !ok {
		t.Fatal("setup: base adapter did not retain the continuation block")
	}

	copied := base.WithSessionID("01932f4a-7c00-7000-8000-bbbbbbbbbbbb")
	if _, ok := copied.continuation.lookup(key); ok {
		t.Error("WithSessionID shared the continuation cache")
	}
	if _, ok := base.continuation.lookup(key); !ok {
		t.Error("original adapter lost its continuation cache")
	}
}

func TestAnthropicDropsUnsignedThinkingFromReplay(t *testing.T) {
	first := `{"content":[` +
		`{"type":"thinking","thinking":"unsigned","signature":""},` +
		`{"type":"text","text":"reading"},` +
		`{"type":"tool_use","id":"call_1","name":"read_file","input":{}}],` +
		`"stop_reason":"tool_use","usage":{"input_tokens":1,"output_tokens":1}}`
	final := `{"content":[{"type":"text","text":"done"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`
	secondBody := make(chan []byte, 1)
	srv := newAnthropicSequenceServer(t, []string{first, final}, func(body []byte) {
		secondBody <- body
	})
	adapter := NewAnthropic(srv.URL, testToken, testSessionID, testVersion, 0)
	firstResp, err := adapter.Complete(t.Context(), Request{
		Model:    "claude-haiku-5-5",
		Messages: []Message{{Role: RoleUser, Content: "read a.go"}},
	})
	if err != nil {
		t.Fatalf("first Complete() error = %v", err)
	}
	if firstResp.Reasoning != "unsigned" {
		t.Fatalf("Reasoning = %q, want unsigned display thinking", firstResp.Reasoning)
	}
	if _, err := adapter.Complete(t.Context(), Request{
		Model: "claude-haiku-5-5",
		Messages: []Message{
			{Role: RoleUser, Content: "read a.go"},
			{Role: RoleAssistant, Content: firstResp.Text, ToolCalls: firstResp.ToolCalls},
			{Role: RoleTool, Name: "read_file", ToolCallID: "call_1", Content: "package main"},
		},
	}); err != nil {
		t.Fatalf("second Complete() error = %v", err)
	}
	request := decodeAnthropicTestRequest(t, <-secondBody)
	assistant := decodeAnthropicBlocks(t, request.Messages[1])
	if len(assistant) != 2 || assistant[0].Type != "text" || assistant[1].Type != "tool_use" {
		t.Fatalf("assistant blocks = %+v, want only text and tool_use without unsigned thinking", assistant)
	}
}

// newAnthropicSequenceServer serves the given buffered response bodies in
// order and passes later request bodies to onLater when non-nil.
func newAnthropicSequenceServer(t *testing.T, bodies []string, onLater func([]byte)) *httptest.Server {
	t.Helper()
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := readRequestBody(t, r)
		if !ok {
			return
		}
		index := int(requests.Add(1)) - 1
		if index >= len(bodies) {
			http.Error(w, "unexpected request", http.StatusInternalServerError)
			return
		}
		if onLater != nil && index > 0 {
			onLater(body)
		}
		serveJSON(t, w, http.StatusOK, bodies[index])
	}))
	t.Cleanup(srv.Close)
	return srv
}
