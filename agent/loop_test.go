package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/eddiectc/aharness/model"
	"github.com/eddiectc/aharness/session"
	"github.com/eddiectc/aharness/tools"
)

func loopStep(bytes int) scriptStep {
	text := strings.Repeat("repeated ", 20)
	return scriptStep{err: &model.PartialError{
		Err:   &model.ProtocolError{Err: fmt.Errorf("%w after %d bytes of repeated assistant text", model.ErrStreamLoop, bytes)},
		Text:  text,
		Bytes: bytes,
	}}
}

func stopStep(text string) scriptStep {
	return scriptStep{resp: model.Response{
		Text:         text,
		FinishReason: model.FinishStop,
		Usage:        model.Usage{InputTokens: 3, OutputTokens: 2, Reported: true},
	}}
}

func loopErrors(t *testing.T, store *fakeStore) []errorData {
	t.Helper()
	var out []errorData
	for _, ev := range eventsByType(store, session.TypeError) {
		data := decodePayload[errorData](t, ev)
		if data.Class == errorClassLoop {
			out = append(out, data)
		}
	}
	return out
}

func TestStreamLoopHintThenSuccess(t *testing.T) {
	fake := &fakeCompleter{steps: []scriptStep{loopStep(40000), stopStep("done")}}
	store, res, err := runTask(t, testConfig(), fake, &fakeToolset{})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Status != StopCompleted {
		t.Fatalf("status = %q, want completed (err %v)", res.Status, res.Err)
	}
	if fake.calls != 2 {
		t.Fatalf("model calls = %d, want 2", fake.calls)
	}
	loops := loopErrors(t, store)
	if len(loops) != 1 || loops[0].PartialBytes != 40000 {
		t.Fatalf("loop errors = %+v, want one with 40000 partial bytes", loops)
	}
	// The hint must reach the next request as a user message.
	found := false
	for _, msg := range fake.requests[1].Messages {
		if strings.Contains(msg.Content, "degenerated into repeated text") {
			found = true
		}
	}
	if !found {
		t.Fatal("second request does not carry the loop hint")
	}
	if countEvents(store, session.TypeModelResponse) != 1 {
		t.Fatalf("model_response events = %d, want 1", countEvents(store, session.TypeModelResponse))
	}
}

func TestStreamLoopTwiceEndsProtocolError(t *testing.T) {
	fake := &fakeCompleter{steps: []scriptStep{loopStep(40000), loopStep(41000), stopStep("done")}}
	store, res, _ := runTask(t, testConfig(), fake, &fakeToolset{})
	if res.Status != StopProtocolError {
		t.Fatalf("status = %q, want protocol_error (err %v)", res.Status, res.Err)
	}
	if !errors.Is(res.Err, model.ErrStreamLoop) {
		t.Fatalf("run err = %v, want ErrStreamLoop", res.Err)
	}
	if fake.calls != 2 {
		t.Fatalf("model calls = %d, want 2 (one hinted retry, then terminal)", fake.calls)
	}
	if loops := loopErrors(t, store); len(loops) != 2 {
		t.Fatalf("loop errors = %+v, want 2", loops)
	}
}

func TestStreamLoopStreakResetsAfterSuccess(t *testing.T) {
	toolStep := scriptStep{resp: model.Response{
		ToolCalls:    []model.ToolCall{toolCall("c1", "read_file", `{"path":"a.go"}`)},
		FinishReason: model.FinishToolCalls,
		Usage:        model.Usage{InputTokens: 3, OutputTokens: 2, Reported: true},
	}}
	fake := &fakeCompleter{steps: []scriptStep{loopStep(40000), toolStep, loopStep(42000), stopStep("done")}}
	store, res, err := runTask(t, testConfig(), fake, &fakeToolset{})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Status != StopCompleted {
		t.Fatalf("status = %q, want completed after streak reset (err %v)", res.Status, res.Err)
	}
	if fake.calls != 4 {
		t.Fatalf("model calls = %d, want 4", fake.calls)
	}
	if loops := loopErrors(t, store); len(loops) != 2 {
		t.Fatalf("loop errors = %+v, want 2 (one per streak)", loops)
	}
}

func TestHistoryPartialBytesReportsTrueCount(t *testing.T) {
	big := strings.Repeat("p", maxPartialTextBytes)
	events := []session.Event{
		histEvent(t, 1, session.TypeRunStart, 0, runStartData{Model: "m"}),
		histEvent(t, 2, session.TypeInterrupt, 0, interruptData{
			Operation: operationModel, Reason: "interrupted", PartialText: big, PartialBytes: 897183,
		}),
		histEvent(t, 3, session.TypeError, 0, errorData{
			Class: errorClassTransport, Message: "boom", PartialText: big, PartialBytes: 123456,
		}),
		histEvent(t, 4, session.TypeError, 0, errorData{
			Class: errorClassTransport, Message: "boom", PartialText: "abc", PartialBytes: 3,
		}),
		histEvent(t, 5, session.TypeError, 0, errorData{
			// A recorded partial longer than the history cap: capText adds
			// its marker, and the shown count must exclude the marker bytes.
			Class: errorClassTransport, Message: "boom",
			PartialText: strings.Repeat("q", 100000), PartialBytes: 100000,
		}),
	}
	items, err := History(events)
	if err != nil {
		t.Fatalf("History: %v", err)
	}
	joined := ""
	for _, item := range items {
		joined += item.Text + "\n"
	}
	for _, want := range []string{
		"partial assistant text (interrupted, 897183 bytes, showing first 65536 bytes)",
		"partial assistant text (failed, 123456 bytes, showing first 65536 bytes)",
		"partial assistant text (failed, 3 bytes)",
		"partial assistant text (failed, 100000 bytes, showing first 65536 bytes)",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("history missing %q", want)
		}
	}
	if strings.Contains(joined, "(interrupted, 65536 bytes") || strings.Contains(joined, "(failed, 65536 bytes") {
		t.Fatal("history reports the truncated 64KiB length instead of the true total")
	}
}

func TestStreamLoopOnOverflowRetryEndsProtocolError(t *testing.T) {
	cfg := testConfig()
	cfg.Limits.MaxInputTokens = 11000
	cfg.Limits.CompactionTarget = 11000
	cfg.Limits.MaxContextTokens = 20000

	var steps []scriptStep
	for i := 1; i <= 5; i++ {
		steps = append(steps, scriptStep{resp: model.Response{
			ToolCalls:    []model.ToolCall{toolCall(fmt.Sprintf("call-%d", i), "read_file", `{"path":"file"}`)},
			FinishReason: model.FinishToolCalls,
			Usage:        model.Usage{InputTokens: 1, OutputTokens: 1},
		}})
	}
	steps = append(steps,
		scriptStep{err: &model.ContextOverflowError{Err: errors.New("too many tokens")}},
		loopStep(40000),
		stopStep("done"),
	)
	comp := &fakeCompleter{steps: steps}
	ts := &fakeToolset{exec: func(ctx context.Context, name string, args json.RawMessage) tools.Result {
		return tools.Success(exactOutput(8000))
	}}
	store, res, _ := runTask(t, cfg, comp, ts)
	if res.Status != StopProtocolError {
		t.Fatalf("status = %q, want protocol_error (err %v)", res.Status, res.Err)
	}
	if !errors.Is(res.Err, model.ErrStreamLoop) {
		t.Fatalf("run err = %v, want ErrStreamLoop", res.Err)
	}
	if comp.calls != 7 {
		t.Fatalf("model calls = %d, want 7 (5 tool rounds, overflow, looped retry)", comp.calls)
	}
	if loops := loopErrors(t, store); len(loops) != 1 {
		t.Fatalf("loop errors = %+v, want 1 terminal loop error on the overflow path", loops)
	}
	if limits := eventsByType(store, session.TypeLimit); len(limits) != 0 {
		t.Fatalf("limit events = %+v, want none on the loop path", limits)
	}
}

func TestHandleModelInterruptRecordsPartialBytes(t *testing.T) {
	store := &fakeStore{}
	runner := newRunner(testConfig(), &fakeCompleter{}, &fakeToolset{}, store)
	startTestSession(t, runner)
	st := &runState{}
	res := &Result{}
	err := &model.PartialError{Err: context.Canceled, Text: strings.Repeat("x", 70000), Bytes: 123456}
	done, herr := runner.handleModelInterrupt(res, st, err)
	if herr != nil || done {
		t.Fatalf("handleModelInterrupt = (%v, %v), want continue", done, herr)
	}
	interrupts := eventsByType(store, session.TypeInterrupt)
	if len(interrupts) != 1 {
		t.Fatalf("interrupt events = %d, want 1", len(interrupts))
	}
	data := decodePayload[interruptData](t, interrupts[0])
	if data.PartialBytes != 123456 {
		t.Errorf("partial_bytes = %d, want true total 123456", data.PartialBytes)
	}
	if data.PartialText == "" {
		t.Error("partial text empty, want capped diagnostics")
	}
}
