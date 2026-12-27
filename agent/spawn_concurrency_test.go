package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/eddiectc/aharness/model"
	"github.com/eddiectc/aharness/session"
	"github.com/eddiectc/aharness/tools"
)

func TestIsReadOnlyGrant(t *testing.T) {
	tests := []struct {
		name  string
		grant []string
		want  bool
	}{
		{"nil means the full toolset", nil, false},
		{"empty is not a grant", []string{}, false},
		{"read_file and search", []string{"read_file", "search"}, true},
		{"read_image", []string{"read_image"}, true},
		{"web tools", []string{"web_search", "web_fetch"}, true},
		{"mixed read-only", []string{"read_file", "search", "web_search", "web_fetch"}, true},
		{"edit_file", []string{"read_file", "edit_file"}, false},
		{"run_command", []string{"run_command"}, false},
		{"generate_image", []string{"generate_image"}, false},
		{"generate_model", []string{"generate_model"}, false},
		{"todo", []string{"todo"}, false},
		{"delegate", []string{"delegate"}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isReadOnlyGrant(tc.grant); got != tc.want {
				t.Fatalf("isReadOnlyGrant(%v) = %v, want %v", tc.grant, got, tc.want)
			}
		})
	}
}

func TestSpawnerRunsReadOnlyTasksConcurrently(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSpawnFixture(t, testConfig())
		rec := &concurrencyRecorder{}
		barrier := make(chan struct{})
		f.spawner.opts.NewCompleter = func(model.Dialect, string, string) model.Completer {
			return &recorderCompleter{rec: rec, barrier: barrier, text: "report"}
		}
		// The display contract stays single-threaded: the spawner's mutex must
		// keep concurrent children from entering the callback together. The
		// -race run also exercises the callback from several child goroutines.
		var displayMu sync.Mutex
		displayActive, displayMax := 0, 0
		f.spawner.opts.Display = func(DisplayEvent) error {
			displayMu.Lock()
			displayActive++
			if displayActive > displayMax {
				displayMax = displayActive
			}
			displayMu.Unlock()
			displayMu.Lock()
			displayActive--
			displayMu.Unlock()
			return nil
		}

		done := make(chan tools.SpawnResult, 1)
		go func() {
			done <- f.spawner.Spawn(t.Context(), tools.Call{ID: "call-1"}, []tools.SubagentSpec{
				{Agent: "explore", Task: "one"},
				{Agent: "explore", Task: "two"},
				{Agent: "explore", Task: "three"},
			})
		}()
		synctest.Wait()
		started := rec.startedCount()
		if started != 3 {
			close(barrier)
			t.Fatalf("children in flight = %d, want 3 before any completes", started)
		}
		select {
		case <-done:
			t.Fatal("Spawn returned before its children finished")
		default:
		}
		close(barrier)
		synctest.Wait()
		outcome := <-done

		if outcome.Execution != tools.ExecutionConcurrent {
			t.Fatalf("execution = %q, want concurrent", outcome.Execution)
		}
		if len(outcome.Reports) != 3 {
			t.Fatalf("reports = %d, want 3", len(outcome.Reports))
		}
		seen := make(map[string]bool, 3)
		for _, report := range outcome.Reports {
			if report.Status != tools.SubagentCompleted || report.Text != "report" {
				t.Fatalf("report = %+v", report)
			}
			seen[report.Session] = true
		}
		if len(seen) != 3 {
			t.Fatalf("sessions = %v, want three distinct children", seen)
		}
		if maxActive := rec.maxConcurrent(); maxActive != 3 {
			t.Fatalf("overlapping completions = %d, want 3", maxActive)
		}
		displayMu.Lock()
		gotDisplayMax := displayMax
		displayMu.Unlock()
		if gotDisplayMax != 1 {
			t.Fatalf("display callbacks in flight = %d, want serialized", gotDisplayMax)
		}
	})
}

func TestSpawnerRunsEightReadOnlyTasksConcurrently(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSpawnFixture(t, testConfig())
		rec := &concurrencyRecorder{}
		barrier := make(chan struct{})
		f.spawner.opts.NewCompleter = func(model.Dialect, string, string) model.Completer {
			return &recorderCompleter{rec: rec, barrier: barrier, text: "report"}
		}
		specs := make([]tools.SubagentSpec, 8)
		for i := range specs {
			specs[i] = tools.SubagentSpec{Agent: "explore", Task: fmt.Sprintf("job %d", i+1)}
		}
		done := make(chan tools.SpawnResult, 1)
		go func() {
			done <- f.spawner.Spawn(t.Context(), tools.Call{ID: "call-1"}, specs)
		}()
		synctest.Wait()
		if started := rec.startedCount(); started != 8 {
			close(barrier)
			t.Fatalf("children in flight = %d, want 8 before any completes", started)
		}
		select {
		case <-done:
			close(barrier)
			t.Fatal("Spawn returned before its children finished")
		default:
		}
		close(barrier)
		synctest.Wait()
		outcome := <-done
		if outcome.Execution != tools.ExecutionConcurrent {
			t.Fatalf("execution = %q, reason %q, want concurrent", outcome.Execution, outcome.ExecutionReason)
		}
		if len(outcome.Reports) != 8 {
			t.Fatalf("reports = %d, want 8", len(outcome.Reports))
		}
		for i, report := range outcome.Reports {
			wantIntent := fmt.Sprintf("job %d", i+1)
			if report.Status != tools.SubagentCompleted || report.Text != "report" || report.Intent != wantIntent {
				t.Fatalf("report %d = %+v, want a completed report for %q", i, report, wantIntent)
			}
		}
		if maxActive := rec.maxConcurrent(); maxActive != 8 {
			t.Fatalf("overlapping completions = %d, want 8", maxActive)
		}
	})
}

func TestSpawnerMaxConcurrentChildrenCapsFanOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSpawnFixture(t, testConfig())
		f.spawner.opts.MaxConcurrentChildren = 4
		rec := &concurrencyRecorder{}
		gate := make(chan struct{})
		f.spawner.opts.NewCompleter = func(model.Dialect, string, string) model.Completer {
			return &recorderCompleter{rec: rec, barrier: gate, text: "report"}
		}
		specs := make([]tools.SubagentSpec, 6)
		for i := range specs {
			specs[i] = tools.SubagentSpec{Agent: "explore", Task: fmt.Sprintf("job %d", i+1)}
		}
		done := make(chan tools.SpawnResult, 1)
		go func() {
			done <- f.spawner.Spawn(t.Context(), tools.Call{ID: "call-1"}, specs)
		}()
		synctest.Wait()
		if started := rec.startedCount(); started != 4 {
			close(gate)
			t.Fatalf("children in flight = %d, want the configured cap of 4", started)
		}
		close(gate)
		synctest.Wait()
		outcome := <-done
		if outcome.Execution != tools.ExecutionConcurrent {
			t.Fatalf("execution = %q, reason %q, want concurrent", outcome.Execution, outcome.ExecutionReason)
		}
		if len(outcome.Reports) != 6 {
			t.Fatalf("reports = %d, want 6", len(outcome.Reports))
		}
		for i, report := range outcome.Reports {
			wantIntent := fmt.Sprintf("job %d", i+1)
			if report.Status != tools.SubagentCompleted || report.Intent != wantIntent {
				t.Fatalf("report %d = %+v, want a completed report for %q", i, report, wantIntent)
			}
		}
		if maxActive := rec.maxConcurrent(); maxActive != 4 {
			t.Fatalf("overlapping completions = %d, want the configured 4", maxActive)
		}
	})
}

// todo writes no workspace file and its state is per-child registry state,
// so a read-only grant extended with todo still fans out concurrently.
func TestSpawnerTodoGrantStaysConcurrent(t *testing.T) {
	f := newSpawnFixture(t, testConfig())
	grantExploreTodo(t, f)
	if !f.spawner.grantConcurrencySafe([]string{"read_file", "todo"}) {
		t.Fatal("grantConcurrencySafe(read_file, todo) = false, want true")
	}
	rec := &concurrencyRecorder{}
	f.spawner.opts.NewCompleter = func(model.Dialect, string, string) model.Completer {
		return &recorderCompleter{rec: rec, text: "report"}
	}
	outcome := f.spawnOutcome(t, tools.Call{ID: "call-1"},
		tools.SubagentSpec{Agent: "explore", Task: "one"},
		tools.SubagentSpec{Agent: "explore", Task: "two"})
	if outcome.Execution != tools.ExecutionConcurrent {
		t.Fatalf("execution = %q, reason %q, want concurrent with todo granted", outcome.Execution, outcome.ExecutionReason)
	}
	for i, report := range outcome.Reports {
		if report.Status != tools.SubagentCompleted {
			t.Fatalf("report %d = %+v", i, report)
		}
	}
}

func TestSpawnerWriteCapableTaskForcesSequential(t *testing.T) {
	f := newSpawnFixture(t, testConfig())
	rec := &concurrencyRecorder{}
	f.spawner.opts.NewCompleter = func(model.Dialect, string, string) model.Completer {
		return &recorderCompleter{rec: rec, text: "report"}
	}
	outcome := f.spawnOutcome(t, tools.Call{ID: "call-1"},
		tools.SubagentSpec{Agent: "explore", Task: "read"},
		tools.SubagentSpec{Agent: "implementer", Task: "write"})
	if outcome.Execution != tools.ExecutionSequential {
		t.Fatalf("execution = %q, want sequential", outcome.Execution)
	}
	if !strings.Contains(outcome.ExecutionReason, "implementer") || !strings.Contains(outcome.ExecutionReason, "not read-only") {
		t.Fatalf("execution reason = %q", outcome.ExecutionReason)
	}
	if len(outcome.Reports) != 2 || outcome.Reports[0].Status != tools.SubagentCompleted || outcome.Reports[1].Status != tools.SubagentCompleted {
		t.Fatalf("reports = %+v", outcome.Reports)
	}
	if maxActive := rec.maxConcurrent(); maxActive != 1 {
		t.Fatalf("overlapping completions = %d, want a sequential call", maxActive)
	}
}

func TestSpawnerContinuationJoinsReadOnlyFanOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSpawnFixture(t, testConfig())
		f.completer.steps = []scriptStep{completedStep("first run", model.Usage{InputTokens: 1, OutputTokens: 1})}
		first := onlyReport(t, f.spawn(t, tools.Call{ID: "call-1"}, tools.SubagentSpec{Agent: "explore", Task: "one"}))

		rec := &concurrencyRecorder{}
		barrier := make(chan struct{})
		f.spawner.opts.NewCompleter = func(model.Dialect, string, string) model.Completer {
			return &recorderCompleter{rec: rec, barrier: barrier, text: "second"}
		}
		done := make(chan tools.SpawnResult, 1)
		go func() {
			done <- f.spawner.Spawn(t.Context(), tools.Call{ID: "call-2"}, []tools.SubagentSpec{
				{Agent: "explore", Task: "fresh"},
				{Task: "continue", Session: first.Session},
			})
		}()
		synctest.Wait()
		if started := rec.startedCount(); started != 2 {
			close(barrier)
			t.Fatalf("children in flight = %d, want 2", started)
		}
		close(barrier)
		synctest.Wait()
		outcome := <-done
		if outcome.Execution != tools.ExecutionConcurrent {
			t.Fatalf("execution = %q, reason %q, want concurrent", outcome.Execution, outcome.ExecutionReason)
		}
		if outcome.Reports[1].Session != first.Session || outcome.Reports[1].Status != tools.SubagentCompleted {
			t.Fatalf("continuation report = %+v", outcome.Reports[1])
		}
	})
}

func TestSpawnerConcurrentCancellationStopsEveryChild(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSpawnFixture(t, testConfig())
		rec := &concurrencyRecorder{}
		f.spawner.opts.NewCompleter = func(model.Dialect, string, string) model.Completer {
			return &recorderCompleter{rec: rec, blockOnContext: true}
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan tools.SpawnResult, 1)
		go func() {
			done <- f.spawner.Spawn(ctx, tools.Call{ID: "call-1"}, []tools.SubagentSpec{
				{Agent: "explore", Task: "one"},
				{Agent: "explore", Task: "two"},
				{Agent: "explore", Task: "three"},
			})
		}()
		synctest.Wait()
		if started := rec.startedCount(); started != 3 {
			t.Fatalf("children in flight = %d, want 3", started)
		}
		cancel()
		outcome := <-done
		if outcome.Execution != tools.ExecutionConcurrent {
			t.Fatalf("execution = %q, want concurrent", outcome.Execution)
		}
		for i, report := range outcome.Reports {
			if report.Status != tools.SubagentInterrupted || report.Code != tools.CodeCanceled {
				t.Fatalf("report %d = %+v, want interrupted/canceled", i, report)
			}
			events := f.readLog(t, report.Session)
			if events[len(events)-1].Type != session.TypeRunEnd {
				t.Fatalf("child %d last event = %s, want run_end", i, events[len(events)-1].Type)
			}
			final := 0
			for _, ev := range events {
				if ev.Type == session.TypeFinal {
					final++
				}
			}
			if final != 1 {
				t.Fatalf("child %d final events = %d, want 1", i, final)
			}
		}
	})
}

func TestDelegateCancellationMidCallPairsCanceled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSpawnFixture(t, testConfig())
		rec := &concurrencyRecorder{}
		f.spawner.opts.NewCompleter = func(model.Dialect, string, string) model.Completer {
			return &recorderCompleter{rec: rec, blockOnContext: true}
		}
		registry := tools.NewRegistry(f.workspace, tools.Options{Spawning: f.spawner})
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan tools.Result, 1)
		go func() {
			done <- registry.ExecuteCall(ctx, tools.Call{ID: "call-1"}, "delegate",
				json.RawMessage(`{"intent":"fan out","tasks":[`+
					`{"agent":"explore","task":"one"},`+
					`{"agent":"explore","task":"two"},`+
					`{"agent":"explore","task":"three"}]}`))
		}()
		synctest.Wait()
		if started := rec.startedCount(); started != 3 {
			t.Fatalf("children in flight = %d, want 3", started)
		}
		cancel()
		res := <-done
		if res.Code != tools.CodeCanceled {
			t.Fatalf("delegate code = %s (%s), want canceled", res.Code, res.Error)
		}
		details, ok := tools.ParseDelegateDetails(res.Details)
		if !ok || details.Execution != tools.ExecutionConcurrent || len(details.Tasks) != 3 {
			t.Fatalf("delegate details = %+v", details)
		}
		for i, task := range details.Tasks {
			if task.Status != tools.SubagentInterrupted {
				t.Fatalf("task %d status = %q, want interrupted", i+1, task.Status)
			}
		}
	})
}
