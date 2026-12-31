package model

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"
)

type latencyAdapter interface {
	Completer
	StreamCompleter
}

func TestAdapterFirstTokenLatency(t *testing.T) {
	const base = "http://provider.test"
	cases := []struct {
		name     string
		new      func(*http.Client) latencyAdapter
		buffered string
		prelude  string
		args     string
		text     string
		thinking string
		end      string
	}{
		{
			name: "chat",
			new: func(c *http.Client) latencyAdapter {
				return NewOpenAIChatWithClient(base, "", "", testVersion, 0, c)
			},
			buffered: `{"choices":[{"message":{"content":"answer"},"finish_reason":"stop"}]}`,
			prelude:  sseData(`{"choices":[{"delta":{"role":"assistant","content":""}}]}`),
			args:     sseData(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"lookup","arguments":"{}"}}]}}]}`),
			text:     sseData(`{"choices":[{"delta":{"content":"answer"}}]}`),
			thinking: sseData(`{"choices":[{"delta":{"reasoning_content":"think"}}]}`),
			end:      sseData(`{"choices":[],"usage":{}}`, `[DONE]`),
		},
		{
			name: "responses",
			new: func(c *http.Client) latencyAdapter {
				return NewOpenAIResponsesWithClient(base, "", "", testVersion, 0, c)
			},
			buffered: `{"status":"completed","output":[{"type":"reasoning","summary":[{"type":"summary_text","text":"think"}]}]}`,
			prelude:  sseData(`{"type":"response.output_item.added"}`, `{"type":"response.function_call_arguments.delta","delta":""}`),
			args:     sseData(`{"type":"response.function_call_arguments.delta","delta":"{}"}`),
			text:     sseData(`{"type":"response.output_text.delta","delta":"answer"}`),
			thinking: sseData(`{"type":"response.reasoning_summary_text.delta","delta":"think"}`),
			end:      sseData(`{"type":"response.completed","response":{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"answer"}]},{"type":"function_call","call_id":"call_1","name":"lookup","arguments":"{}"}],"usage":{}}}`),
		},
		{
			name: "gemini",
			new: func(c *http.Client) latencyAdapter {
				return NewGeminiWithClient(base+"/models/m", "", "", testVersion, 0, c)
			},
			buffered: `{"candidates":[{"content":{"parts":[{"functionCall":{"name":"lookup","args":{}}}]},"finishReason":"STOP"}]}`,
			prelude:  sseData(`{"candidates":[{"content":{"parts":[{"thoughtSignature":"sig"}]}}]}`),
			args:     sseData(`{"candidates":[{"content":{"parts":[{"functionCall":{"id":"call_1","name":"lookup","args":{}}}]}}]}`),
			text:     sseData(`{"candidates":[{"content":{"parts":[{"text":"answer"}]}}]}`),
			thinking: sseData(`{"candidates":[{"content":{"parts":[{"text":"think","thought":true}]}}]}`),
			end:      sseData(`{"usageMetadata":{}}`),
		},
		{
			name: "anthropic",
			new: func(c *http.Client) latencyAdapter {
				return NewAnthropicWithClient(base, "", "", testVersion, 0, c)
			},
			buffered: `{"content":[{"type":"text","text":"answer"}],"stop_reason":"end_turn"}`,
			prelude: sseData(
				`{"type":"message_start","message":{"usage":{"input_tokens":1}}}`,
				`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"call_1","name":"lookup","input":{ }}}`,
				`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
				`{"type":"content_block_start","index":2,"content_block":{"type":"thinking","thinking":""}}`,
			),
			args:     sseData(`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{}"}}`),
			text:     sseData(`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"answer"}}`),
			thinking: sseData(`{"type":"content_block_delta","index":2,"delta":{"type":"thinking_delta","thinking":"think"}}`),
			end:      sseData(`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":1}}`, `{"type":"message_stop"}`),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, mode := range []struct {
				name    string
				stream  bool
				prelude string
				first   string
				rest    string
			}{
				{name: "buffered", first: tc.buffered},
				{name: "buffered fallback", stream: true, first: tc.buffered},
				{name: "arguments first", stream: true, prelude: tc.prelude, first: tc.args, rest: tc.text + tc.thinking + tc.end},
				{name: "text first", stream: true, prelude: tc.prelude, first: tc.text, rest: tc.thinking + tc.args + tc.end},
				{name: "reasoning first", stream: true, prelude: tc.prelude, first: tc.thinking, rest: tc.text + tc.args + tc.end},
			} {
				t.Run(mode.name, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						const headerDelay = 5 * time.Millisecond
						const contentDelay = 12 * time.Millisecond
						streamed := mode.prelude != ""
						srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
							contentType := "application/json"
							if streamed {
								contentType = "text/event-stream"
							}
							w.Header().Set("Content-Type", contentType)
							synctest.Sleep(headerDelay)
							writeLatencyChunk(t, w, mode.prelude)
							synctest.Sleep(contentDelay)
							writeLatencyChunk(t, w, mode.first)
							if streamed {
								synctest.Sleep(31 * time.Millisecond)
								writeLatencyChunk(t, w, mode.rest)
							}
						}))
						adapter := tc.new(srv.Client())
						req := Request{Model: "m"}
						var resp Response
						var err error
						if mode.stream {
							resp, err = adapter.CompleteStream(t.Context(), req, StreamHandler{})
						} else {
							resp, err = adapter.Complete(t.Context(), req)
						}
						if err != nil {
							t.Fatalf("complete: %v", err)
						}
						if want := headerDelay + contentDelay; resp.FirstTokenLatency != want {
							t.Errorf("FirstTokenLatency = %s, want %s", resp.FirstTokenLatency, want)
						}
						if resp.Streamed != streamed {
							t.Errorf("Streamed = %v, want %v", resp.Streamed, streamed)
						}
					})
				})
			}
		})
	}
}

func TestAnthropicFirstTokenLatencyForWholeToolInput(t *testing.T) {
	for _, tc := range []struct {
		name, input, after string
	}{
		{name: "populated", input: `{"key":"value"}`},
		{name: "empty", input: `{ }`},
		{name: "empty before text", input: `{ }`, after: sseData(
			`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":"answer"}}`,
			`{"type":"content_block_stop","index":1}`,
		)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const firstToken = 13 * time.Millisecond
				srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					writeLatencyChunk(t, w, sseData(`{"type":"message_start","message":{"usage":{}}}`))
					synctest.Sleep(firstToken)
					writeLatencyChunk(t, w, sseData(`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"call_1","name":"lookup","input":`+tc.input+`}}`))
					synctest.Sleep(18 * time.Millisecond)
					writeLatencyChunk(t, w, sseData(`{"type":"content_block_stop","index":0}`)+tc.after+sseData(
						`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":1}}`,
						`{"type":"message_stop"}`,
					))
				}))
				adapter := NewAnthropicWithClient("http://provider.test", "", "", testVersion, 0, srv.Client())
				resp, err := adapter.CompleteStream(t.Context(), Request{Model: "m"}, StreamHandler{})
				if err != nil {
					t.Fatalf("complete: %v", err)
				}
				if len(resp.ToolCalls) != 1 || resp.FirstTokenLatency != firstToken {
					t.Errorf("tool calls = %d, FirstTokenLatency = %s; want one call at %s", len(resp.ToolCalls), resp.FirstTokenLatency, firstToken)
				}
			})
		})
	}
}

func sseData(events ...string) string {
	var result string
	for _, event := range events {
		result += "data: " + event + "\n\n"
	}
	return result
}

func writeLatencyChunk(t *testing.T, w http.ResponseWriter, chunk string) {
	t.Helper()
	if _, err := io.WriteString(w, chunk); err != nil {
		t.Errorf("write fixture: %v", err)
	}
	if err := http.NewResponseController(w).Flush(); err != nil {
		t.Errorf("flush fixture: %v", err)
	}
}
