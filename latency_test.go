package aharness_test

import (
	jsonv2 "encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/eddiectc/aharness"
	"github.com/eddiectc/aharness/session"
)

func TestModelResponseJSONExcludesFirstTokenLatency(t *testing.T) {
	data, err := jsonv2.Marshal(aharness.Response{Text: "answer", FirstTokenLatency: 17 * time.Millisecond})
	if err != nil {
		t.Fatalf("marshal model response: %v", err)
	}
	var fields map[string]any
	if err := jsonv2.Unmarshal(data, &fields); err != nil {
		t.Fatalf("decode model response: %v", err)
	}
	if _, exists := fields["FirstTokenLatency"]; exists || fields["Text"] != "answer" {
		t.Errorf("response JSON = %s, want Text without FirstTokenLatency", data)
	}
}

func TestRunReportsAndReplaysResponseLatencies(t *testing.T) {
	workspace, stateDir := t.TempDir(), t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		responses := []struct {
			text, reason        string
			firstToken, latency time.Duration
		}{
			{"partial", "length", 11 * time.Millisecond, 37 * time.Millisecond},
			{"done", "stop", 23*time.Millisecond + 600*time.Microsecond, 71*time.Millisecond + 800*time.Microsecond},
		}
		var requests atomic.Int32
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			i := int(requests.Add(1)) - 1
			if i >= len(responses) {
				t.Errorf("unexpected model call %d", i+1)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			resp := responses[i]
			w.Header().Set("Content-Type", "text/event-stream")
			synctest.Sleep(resp.firstToken)
			if _, err := fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n", resp.text); err != nil {
				t.Errorf("write text delta: %v", err)
				return
			}
			if err := http.NewResponseController(w).Flush(); err != nil {
				t.Errorf("flush text delta: %v", err)
				return
			}
			synctest.Sleep(resp.latency - resp.firstToken)
			if _, err := fmt.Fprintf(w, "data: {\"choices\":[{\"finish_reason\":%q}],\"usage\":{}}\n\ndata: [DONE]\n\n", resp.reason); err != nil {
				t.Errorf("write completion: %v", err)
			}
		}))
		model, err := aharness.OpenAIModel(aharness.OpenAIModelOptions{
			Spec:      aharness.ModelSpec{ID: "m", Dialect: aharness.DialectChat, BaseURL: "http://provider.test", ContextWindow: 10_000},
			UserAgent: "aharness-test", HTTPClient: srv.Client(),
		})
		if err != nil {
			t.Fatalf("OpenAIModel: %v", err)
		}
		ag, err := aharness.New(t.Context(), aharness.Config{
			Workspace: workspace, StateDir: stateDir, UserAgent: "aharness-test", Model: model,
		})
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
		var completed []aharness.ResponseCompleted
		var result aharness.Result
		for ev, err := range run.Events() {
			if err != nil {
				t.Fatalf("Events: %v", err)
			}
			switch ev := ev.(type) {
			case aharness.ResponseCompleted:
				completed = append(completed, ev)
			case aharness.RunFinished:
				result = ev.Result
			}
		}
		if len(completed) != len(responses) {
			t.Fatalf("completion events = %d, want %d", len(completed), len(responses))
		}
		last := responses[len(responses)-1]
		if wantFirstToken := last.firstToken.Truncate(time.Millisecond); result.Status != aharness.StopCompleted || result.Latency != last.latency || result.FirstTokenLatency != wantFirstToken {
			t.Errorf("RunFinished.Result = %s, latency %s, first token %s; want completed, %s, %s", result.Status, result.Latency, result.FirstTokenLatency, last.latency, wantFirstToken)
		}
		if got, ok := run.Result(); !ok || got.Latency != result.Latency || got.FirstTokenLatency != result.FirstTokenLatency {
			t.Errorf("Run.Result() timing = %s/%s, ok %v; want RunFinished timing %s/%s", got.Latency, got.FirstTokenLatency, ok, result.Latency, result.FirstTokenLatency)
		}

		events, err := session.ReadSnapshot(ag.SessionPath())
		if err != nil {
			t.Fatalf("ReadSnapshot: %v", err)
		}
		items, err := ag.Transcript()
		if err != nil {
			t.Fatalf("Transcript: %v", err)
		}
		var payloads [][]byte
		var assistants []aharness.TranscriptItem
		for _, ev := range events {
			if ev.Type == session.TypeModelResponse {
				payloads = append(payloads, ev.Data)
			}
		}
		for _, item := range items {
			if item.Kind == aharness.TranscriptAssistant {
				assistants = append(assistants, item)
			}
		}
		if len(payloads) != len(responses) || len(assistants) != len(responses) {
			t.Fatalf("model_response events = %d, assistant items = %d; want %d each", len(payloads), len(assistants), len(responses))
		}
		for i, want := range responses {
			ev, item := completed[i], assistants[i]
			firstToken := want.firstToken.Truncate(time.Millisecond)
			latency := want.latency.Truncate(time.Millisecond)
			if ev.Latency != want.latency || ev.FirstTokenLatency != firstToken {
				t.Errorf("completion %d timing = %s/%s, want %s/%s", i, ev.Latency, ev.FirstTokenLatency, want.latency, firstToken)
			}
			if item.Text != want.text || item.Latency != latency || item.FirstTokenLatency != firstToken {
				t.Errorf("assistant %d = %q, timing %s/%s; want %q, %s/%s", i, item.Text, item.Latency, item.FirstTokenLatency, want.text, latency, firstToken)
			}
			view, err := jsonv2.Marshal(aharness.ViewEvent(ev))
			if err != nil {
				t.Fatalf("marshal response view %d: %v", i, err)
			}
			for _, source := range []struct {
				name string
				data []byte
			}{{"event view", view}, {"response payload", payloads[i]}} {
				var data struct {
					LatencyMS    int64 `json:"latency_ms"`
					FirstTokenMS int64 `json:"first_token_ms"`
				}
				if err := jsonv2.Unmarshal(source.data, &data); err != nil {
					t.Fatalf("decode %s %d: %v", source.name, i, err)
				}
				if data.LatencyMS != latency.Milliseconds() || data.FirstTokenMS != firstToken.Milliseconds() {
					t.Errorf("%s %d timing = %d/%dms, want %s/%s", source.name, i, data.LatencyMS, data.FirstTokenMS, latency, firstToken)
				}
			}
		}

		result, err = ag.Run(t.Context(), "stop without a model call", aharness.RunOptions{MaxTurns: len(responses)})
		if err != nil || result.Status != aharness.StopMaxTurns || result.Latency != 0 || result.FirstTokenLatency != 0 {
			t.Errorf("run without a response = %s, %v, timing %s/%s; want max_turns and zero timing", result.Status, err, result.Latency, result.FirstTokenLatency)
		}
	})
}
