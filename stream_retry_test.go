package aharness_test

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/eddiectc/aharness"
	"github.com/eddiectc/aharness/model"
)

func TestStreamRetryAfterPartialOutput(t *testing.T) {
	const maxRetries = 2
	for _, tc := range []struct {
		name        string
		child       bool
		reasoning   bool
		optIn       bool
		failures    int
		protocol    bool
		cancel      bool
		wantRetries int
		wantStatus  aharness.StopReason
	}{
		{name: "root text default", failures: 1, wantStatus: aharness.StopProviderError},
		{name: "root reasoning default", reasoning: true, failures: 1, wantStatus: aharness.StopProviderError},
		{name: "root text retry", optIn: true, failures: 1, wantRetries: 1, wantStatus: aharness.StopCompleted},
		{name: "root reasoning retry", optIn: true, reasoning: true, failures: 1, wantRetries: 1, wantStatus: aharness.StopCompleted},
		{name: "child text retry", child: true, optIn: true, failures: 1, wantRetries: 1, wantStatus: aharness.StopCompleted},
		{name: "child reasoning retry", child: true, optIn: true, reasoning: true, failures: 1, wantRetries: 1, wantStatus: aharness.StopCompleted},
		{name: "exhausted", optIn: true, failures: maxRetries + 1, wantRetries: maxRetries, wantStatus: aharness.StopProviderError},
		{name: "non-retryable", optIn: true, failures: 1, protocol: true, wantStatus: aharness.StopProtocolError},
		{name: "canceled before replacement", optIn: true, failures: 1, cancel: true, wantStatus: aharness.StopInterrupted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var calls atomic.Int32
				type request struct {
					body string
					at   time.Time
				}
				requests := make(chan request, maxRetries+1)
				srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					attempt := int(calls.Add(1))
					if attempt > cap(requests) {
						t.Errorf("unexpected request %d", attempt)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
					if err != nil {
						t.Errorf("read request: %v", err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					requests <- request{body: string(body), at: time.Now()}
					w.Header().Set("Content-Type", "text/event-stream")
					if attempt <= tc.failures {
						if !tc.protocol {
							w.Header().Set("Content-Length", "4096")
						}
						field := "content"
						if tc.reasoning {
							field = "reasoning_content"
						}
						_, err = fmt.Fprintf(w, `data: {"choices":[{"delta":{%q:"unfinished","tool_calls":[{"index":0,"id":"discarded","function":{"name":"read_file","arguments":"{\"path\":\"README.md\"}"}}]}}]}`+"\n\n", field)
					} else {
						_, err = io.WriteString(w, `data: {"choices":[{"delta":{"content":"answer","reasoning_content":"thought"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2,"completion_tokens":3}}`+"\n\ndata: [DONE]\n\n")
					}
					if err != nil {
						t.Errorf("write stream: %v", err)
					}
				}))
				provider, err := aharness.OpenAIModel(aharness.OpenAIModelOptions{
					Spec:      aharness.ModelSpec{ID: "m", Dialect: aharness.DialectChat, BaseURL: "http://provider.test", ContextWindow: 10_000},
					UserAgent: "aharness-test", HTTPClient: srv.Client(),
				})
				if err != nil {
					t.Fatalf("OpenAIModel: %v", err)
				}
				cfg := aharness.Config{
					Workspace: t.TempDir(), StateDir: t.TempDir(), UserAgent: "aharness-test", Model: provider,
					ModelRetry: aharness.ModelRetryPolicy{MaxRetries: maxRetries, BaseDelay: time.Second, RetryAfterPartialOutput: tc.optIn},
				}
				recorder := newObservingRecorder()
				if tc.child {
					cfg.Model = testModel(&scriptedModel{responses: []aharness.Response{
						{FinishReason: aharness.FinishToolCalls, ToolCalls: []aharness.ToolCall{{ID: "d1", Name: "delegate",
							Arguments: delegateArgs(map[string]string{"agent": "reader", "task": "read"})}}},
						{FinishReason: aharness.FinishStop, Text: "parent done"},
					}})
					cfg.Model.NewCompleter = func(string) aharness.Model { return provider.Completer }
					cfg.Tools = &aharness.ToolsConfig{Delegation: &aharness.DelegationConfig{
						Agents:       []aharness.AgentDefinition{{Name: "reader", Description: "Read files.", Prompt: "Read the task.", Tools: []aharness.ToolName{aharness.ToolReadFile}}},
						ObserveChild: recorder.observe,
					}}
				}
				ag, err := aharness.New(t.Context(), cfg)
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				t.Cleanup(func() {
					if err := ag.Close(); err != nil {
						t.Errorf("Close: %v", err)
					}
				})
				run, err := ag.Start(t.Context(), "work", aharness.RunOptions{})
				if err != nil {
					t.Fatalf("Start: %v", err)
				}
				var events []aharness.Event
				for ev, err := range run.Events() {
					if err != nil {
						t.Fatalf("Events: %v", err)
					}
					events = append(events, ev)
					if notice, ok := ev.(aharness.Notice); tc.cancel && ok && notice.Kind == aharness.NoticeRetry {
						run.Cancel()
					}
				}
				id := ag.ID()
				if tc.child {
					for _, ev := range events {
						if _, ok := ev.(aharness.ModelAttemptAbandoned); ok {
							t.Error("child abandonment leaked to parent events")
						}
					}
					children := recorder.registrations()
					if len(children) != 1 {
						t.Fatalf("observed children = %d, want 1", len(children))
					}
					id = children[0].Session
					events = recorder.childEvents(id)
				}

				var sequence []string
				abandoned := 0
				var finished aharness.Result
				for _, ev := range events {
					view := aharness.ViewEvent(ev)
					if view.Session != id {
						t.Errorf("%T session = %q, want %q", ev, view.Session, id)
					}
					switch ev := ev.(type) {
					case aharness.TextDelta, aharness.ReasoningDelta:
						sequence = append(sequence, view.Kind+":"+view.Text)
					case aharness.ModelAttemptAbandoned:
						abandoned++
						if ev.Attempt != abandoned || view.Kind != "model_attempt_abandoned" || view.Attempt != abandoned || view.Turn != ev.Turn {
							t.Errorf("abandonment view = %+v, event attempt = %d, want attempt %d", view, ev.Attempt, abandoned)
						}
						sequence = append(sequence, "abandoned")
					case aharness.ResponseCompleted:
						sequence = append(sequence, "completed:"+ev.Text)
					case aharness.ToolStarted:
						t.Errorf("failed attempt started tool %q", ev.Call.ID)
					case aharness.RunFinished:
						finished = ev.Result
					}
				}
				partial := "text_delta:unfinished"
				if tc.reasoning {
					partial = "reasoning_delta:unfinished"
				}
				var want []string
				for range tc.wantRetries {
					want = append(want, partial, "abandoned")
				}
				if tc.wantStatus == aharness.StopCompleted {
					want = append(want, "reasoning_delta:thought", "text_delta:answer", "completed:answer")
				} else {
					want = append(want, partial)
				}
				if !slices.Equal(sequence, want) {
					t.Errorf("display sequence = %v, want %v", sequence, want)
				}
				if finished.Status != tc.wantStatus {
					t.Errorf("status = %s (%v), want %s", finished.Status, finished.Err, tc.wantStatus)
				}
				if tc.wantStatus == aharness.StopProviderError && !errors.Is(finished.Err, io.ErrUnexpectedEOF) {
					t.Errorf("error = %v, want unexpected EOF", finished.Err)
				}
				if got := int(calls.Load()); got != tc.wantRetries+1 {
					t.Fatalf("provider requests = %d, want %d", got, tc.wantRetries+1)
				}
				first := <-requests
				startTimes := []time.Time{first.at}
				var delays []time.Duration
				for i := range tc.wantRetries {
					next := <-requests
					if next.body != first.body {
						t.Errorf("retried request differs from initial request")
					}
					startTimes = append(startTimes, next.at)
					delays = append(delays, time.Second<<i)
				}
				assertRetrySchedule(t, "stream", startTimes, delays)
				items, err := aharness.Transcript(t.Context(), cfg.StateDir, id)
				if err != nil {
					t.Fatalf("Transcript: %v", err)
				}
				if tc.wantStatus == aharness.StopCompleted {
					if got := transcriptTexts(items, aharness.TranscriptAssistant); !slices.Equal(got, []string{"answer"}) {
						t.Errorf("assistant history = %q, want only the replacement", got)
					}
					for _, item := range items {
						if strings.Contains(item.Text, "unfinished") || item.Kind == aharness.TranscriptTool {
							t.Errorf("abandoned attempt in history: %+v", item)
						}
					}
					if finished.RunTurns != 1 || finished.RunUsage.Total() != 5 {
						t.Errorf("result counted abandoned attempts: %+v", finished)
					}
				}
				if tc.protocol {
					if _, ok := errors.AsType[*model.ProtocolError](finished.Err); !ok {
						t.Errorf("error = %v, want protocol error", finished.Err)
					}
				}
			})
		})
	}
}
