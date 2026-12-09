package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/eddiectc/aharness/model"
	"github.com/eddiectc/aharness/session"
	"github.com/eddiectc/aharness/tools"
)

type spawnFixture struct {
	stateDir  string
	workspace *tools.Workspace
	catalog   *AgentCatalog
	completer *fakeCompleter
	// childCompleter, when non-nil, is the factory result for every child. It
	// must be safe for concurrent use when a test fans out.
	childCompleter model.Completer
	display        []DisplayEvent
	spawner        *Spawner
	resolved       []struct{ model, effort string }

	resolvedMu sync.Mutex
}

func newSpawnFixture(t *testing.T, cfg Config) *spawnFixture {
	t.Helper()
	stateDir := t.TempDir()
	ws, err := tools.OpenWorkspace(t.TempDir())
	if err != nil {
		t.Fatalf("OpenWorkspace: %v", err)
	}
	t.Cleanup(func() { _ = ws.Close() })
	f := &spawnFixture{stateDir: stateDir, workspace: ws, catalog: LoadAgents(testAgentDefinitions(), t.TempDir())}
	cfg.StateDir = stateDir
	cfg.Workspace = ws.Dir()
	cfg.Provider = "opencode-go"
	cfg.Dialect = string(model.DialectChat)
	cfg.Model = "test-model"
	if cfg.Limits.MaxInputTokens == 0 {
		cfg.Limits = testConfig().Limits
	}
	f.completer = &fakeCompleter{}
	f.spawner = NewSpawner(SpawnerOptions{
		Config:      cfg,
		Workspace:   ws,
		Definitions: f.catalog,
		Resolve: func(modelID, effort string) (ModelResolution, error) {
			f.resolvedMu.Lock()
			f.resolved = append(f.resolved, struct{ model, effort string }{modelID, effort})
			f.resolvedMu.Unlock()
			if modelID == "bad-model" {
				return ModelResolution{}, fmt.Errorf("model %q is not usable", modelID)
			}
			return ModelResolution{
				Dialect: string(model.DialectChat),
				BaseURL: "http://127.0.0.1:1",
				Limits:  testConfig().Limits,
				Pricing: model.Pricing{},
			}, nil
		},
		NewCompleter: func(model.Dialect, string, string) model.Completer {
			if f.childCompleter != nil {
				return f.childCompleter
			}
			return f.completer
		},
		NewToolOptions: func(string, string, string) tools.Options {
			return tools.Options{}
		},
		Display:       func(ev DisplayEvent) error { f.display = append(f.display, ev); return nil },
		ParentSession: "parent-session",
		ParentSeq:     func() uint64 { return 7 },
		MaxSubagents:  8,
	})
	return f
}

func (f *spawnFixture) spawn(t *testing.T, call tools.Call, specs ...tools.SubagentSpec) []tools.SubagentReport {
	t.Helper()
	return f.spawnOutcome(t, call, specs...).Reports
}

func (f *spawnFixture) spawnOutcome(t *testing.T, call tools.Call, specs ...tools.SubagentSpec) tools.SpawnResult {
	t.Helper()
	return f.spawner.Spawn(t.Context(), call, specs)
}

func (f *spawnFixture) readLog(t *testing.T, sessionID string) []session.Event {
	t.Helper()
	events, err := session.ReadHead(session.SessionPath(f.stateDir, sessionID), 1000)
	if err != nil {
		t.Fatalf("read child log: %v", err)
	}
	return events
}

func onlyReport(t *testing.T, reports []tools.SubagentReport) tools.SubagentReport {
	t.Helper()
	if len(reports) != 1 {
		t.Fatalf("reports = %d, want 1", len(reports))
	}
	return reports[0]
}

func completedStep(text string, usage model.Usage) scriptStep {
	return scriptStep{resp: model.Response{Text: text, FinishReason: model.FinishStop, Usage: usage}}
}

func TestSpawnerRecordsAChildSession(t *testing.T) {
	f := newSpawnFixture(t, testConfig())
	f.completer.steps = []scriptStep{completedStep("the child report", model.Usage{InputTokens: 20, OutputTokens: 5, Reported: true})}
	report := onlyReport(t, f.spawn(t, tools.Call{ID: "call-1", Turn: 3},
		tools.SubagentSpec{Agent: "explore", Task: "Find the projection code.\nThen report."}))
	if report.Status != tools.SubagentCompleted || report.Text != "the child report" {
		t.Fatalf("report = %+v", report)
	}
	if report.Intent != "Find the projection code." {
		t.Fatalf("intent = %q", report.Intent)
	}
	if canonical, err := session.CanonicalID(report.Session); err != nil || canonical != report.Session {
		t.Fatalf("session = %q, want a canonical UUID", report.Session)
	}
	if report.Turns != 1 || report.Usage.Total() != 25 {
		t.Fatalf("turns/usage = %d/%+v", report.Turns, report.Usage)
	}

	events := f.readLog(t, report.Session)
	if len(events) == 0 || events[0].Type != session.TypeSessionStart {
		t.Fatalf("child log does not start with session_start")
	}
	start := decodePayload[sessionStartData](t, events[0])
	if start.ParentSession != "parent-session" || start.ParentSeq != 7 || start.ParentCallID != "call-1" {
		t.Fatalf("start parent ref = %+v", start)
	}
	if start.Agent != "explore" || start.ToolsetVersion != tools.Version || start.PromptVersion != PromptVersion {
		t.Fatalf("start contract = %+v", start)
	}
	if strings.Join(start.Tools, ",") != "read_file,search,todo" {
		t.Fatalf("child grant = %v", start.Tools)
	}
	if !strings.Contains(start.SystemPrompt, "explore") || !strings.Contains(start.SystemPrompt, f.workspace.Dir()) {
		t.Fatalf("child prompt = %q", start.SystemPrompt)
	}
	final := 0
	for _, ev := range events {
		if ev.Type == session.TypeFinal {
			final++
			if got := decodePayload[finalData](t, ev).Status; got != StopCompleted {
				t.Fatalf("final status = %s", got)
			}
		}
	}
	if final != 1 {
		t.Fatalf("final events = %d, want 1", final)
	}
	// The child's plan never offers delegate: depth is one.
	if len(f.completer.requests) == 0 {
		t.Fatal("the child made no model call")
	}
	for _, schema := range f.completer.requests[0].Tools {
		if schema.Name == "delegate" {
			t.Fatal("the child model request offered delegate")
		}
	}
}

func TestSpawnerKeepsEveryChildUsageField(t *testing.T) {
	f := newSpawnFixture(t, testConfig())
	usage := model.Usage{
		InputTokens: 1000, OutputTokens: 30,
		CachedInputTokens: 800, CacheWriteInputTokens: 120,
		ReasoningOutputTokens: 20, Reported: true,
	}
	f.completer.steps = []scriptStep{completedStep("the child report", usage)}
	report := onlyReport(t, f.spawn(t, tools.Call{ID: "call-1", Turn: 3},
		tools.SubagentSpec{Agent: "explore", Task: "read"}))
	if report.Usage != usage {
		t.Fatalf("report usage = %+v, want %+v", report.Usage, usage)
	}
	var progress []SubagentProgress
	var finished []SubagentFinished
	for _, ev := range f.display {
		switch ev := ev.(type) {
		case SubagentProgress:
			progress = append(progress, ev)
		case SubagentFinished:
			finished = append(finished, ev)
		}
	}
	if len(progress) == 0 {
		t.Fatal("no SubagentProgress events")
	}
	if got := progress[len(progress)-1].Usage; got != usage {
		t.Fatalf("progress usage = %+v, want %+v", got, usage)
	}
	if len(finished) != 1 || finished[0].Usage != usage {
		t.Fatalf("finished usage = %+v, want %+v", finished, usage)
	}
}

func TestSpawnerChildPromptFollowsParentVersion(t *testing.T) {
	frozenTestRule := "Run the relevant tests after changing code"
	v3TestRule := "Run the relevant tests before reporting the change done"
	tests := []struct {
		name    string
		version string
		want    string
		notWant string
	}{
		{name: "v0", version: PromptVersionV0, want: frozenTestRule, notWant: "Every tool call receives exactly one result"},
		{name: "v1", version: PromptVersionV1, want: frozenTestRule, notWant: "Every tool call receives exactly one result"},
		{name: "v2", version: PromptVersionV2, want: frozenTestRule, notWant: v3TestRule},
		{name: "v3", version: PromptVersion, want: v3TestRule, notWant: frozenTestRule},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig()
			cfg.PromptVersion = tc.version
			f := newSpawnFixture(t, cfg)
			f.completer.steps = []scriptStep{completedStep("done", model.Usage{InputTokens: 1, OutputTokens: 1, Reported: true})}
			report := onlyReport(t, f.spawn(t, tools.Call{ID: "call-1"}, tools.SubagentSpec{Agent: "explore", Task: "read"}))
			start := decodePayload[sessionStartData](t, f.readLog(t, report.Session)[0])
			if start.PromptVersion != tc.version {
				t.Fatalf("child prompt version = %q, want %q", start.PromptVersion, tc.version)
			}
			if !strings.Contains(start.SystemPrompt, tc.want) {
				t.Fatalf("%s child prompt lacks %q: %q", tc.name, tc.want, start.SystemPrompt)
			}
			if strings.Contains(start.SystemPrompt, tc.notWant) {
				t.Fatalf("%s child prompt carries %q: %q", tc.name, tc.notWant, start.SystemPrompt)
			}
		})
	}
}

func TestSpawnerChildTodoGuidanceFollowsParentVersion(t *testing.T) {
	tests := []struct {
		version string
		want    bool
	}{
		{PromptVersionV0, false},
		{PromptVersionV1, false},
		{PromptVersionV2, true},
		{PromptVersion, true},
	}
	for _, tc := range tests {
		t.Run(tc.version, func(t *testing.T) {
			cfg := testConfig()
			cfg.PromptVersion = tc.version
			f := newSpawnFixture(t, cfg)
			grantExploreTodo(t, f)
			f.completer.steps = []scriptStep{completedStep("done", model.Usage{InputTokens: 1, OutputTokens: 1, Reported: true})}
			report := onlyReport(t, f.spawn(t, tools.Call{ID: "call-1"}, tools.SubagentSpec{Agent: "explore", Task: "read"}))
			start := decodePayload[sessionStartData](t, f.readLog(t, report.Session)[0])
			if got := strings.Contains(start.SystemPrompt, "`todo` tracks multi-step work"); got != tc.want {
				t.Fatalf("%s child todo guidance = %t, want %t: %q", tc.version, got, tc.want, start.SystemPrompt)
			}
		})
	}
}

// grantExploreTodo rebuilds the fixture catalog with todo added to the
// explore grant, the shape a host definition uses when its children track
// multi-step work.
func grantExploreTodo(t *testing.T, f *spawnFixture) {
	t.Helper()
	catalog := testAgentDefinitions()
	for i := range catalog {
		if catalog[i].Name == "explore" {
			catalog[i].Tools = append(catalog[i].Tools, "todo")
		}
	}
	f.catalog = LoadAgents(catalog, t.TempDir())
	f.spawner.opts.Definitions = f.catalog
}

// childTodoHints returns the recorded todo-hint user messages in a child log.
func childTodoHints(t *testing.T, events []session.Event) []userMessageData {
	t.Helper()
	var hints []userMessageData
	for _, ev := range events {
		if ev.Type != session.TypeUserMessage {
			continue
		}
		if data := decodePayload[userMessageData](t, ev); data.Source == sourceTodoHint {
			hints = append(hints, data)
		}
	}
	return hints
}

// A delegated child is an ordinary run for the unfinished-checklist nudge: a
// tool-call-free stop that leaves its recorded checklist open appends a
// todo-hint to the child log and continues instead of reporting completed to
// the parent. The child then marks every item completed through todo and
// finishes.
func TestSpawnerChildTodoHintContinuesOnce(t *testing.T) {
	f := newSpawnFixture(t, testConfig())
	grantExploreTodo(t, f)
	usage := model.Usage{InputTokens: 1, OutputTokens: 1, Reported: true}
	f.completer.steps = []scriptStep{
		{resp: model.Response{
			ToolCalls:    []model.ToolCall{toolCall("todo-1", "todo", `{"intent":"plan","items":[{"content":"step one","status":"completed"},{"content":"step two","status":"in_progress"},{"content":"step three","status":"pending"}]}`)},
			FinishReason: model.FinishToolCalls, Usage: usage,
		}},
		completedStep("progress note, no tool call", usage),
		{resp: model.Response{
			ToolCalls:    []model.ToolCall{toolCall("todo-2", "todo", `{"intent":"finish","items":[{"content":"step one","status":"completed"},{"content":"step two","status":"completed"},{"content":"step three","status":"completed"}]}`)},
			FinishReason: model.FinishToolCalls, Usage: usage,
		}},
		completedStep("done", usage),
	}
	report := onlyReport(t, f.spawn(t, tools.Call{ID: "call-1"}, tools.SubagentSpec{Agent: "explore", Task: "do the thing"}))
	if report.Status != tools.SubagentCompleted || report.Text != "done" || report.Turns != 4 {
		t.Fatalf("report = %+v, want completed done in 4 turns", report)
	}
	if len(f.completer.requests) != 4 {
		t.Fatalf("child model calls = %d, want 4", len(f.completer.requests))
	}
	hints := childTodoHints(t, f.readLog(t, report.Session))
	if len(hints) != 1 {
		t.Fatalf("child todo hints = %d, want 1", len(hints))
	}
	for _, want := range []string{"2 open items", "step two"} {
		if !strings.Contains(hints[0].Text, want) {
			t.Fatalf("hint %q does not name %q", hints[0].Text, want)
		}
	}
}

// A child that exhausts the tool-free streak with open items reports stuck to
// its parent, never completed.
func TestSpawnerChildTodoStreakStuck(t *testing.T) {
	f := newSpawnFixture(t, testConfig())
	grantExploreTodo(t, f)
	usage := model.Usage{InputTokens: 1, OutputTokens: 1, Reported: true}
	f.completer.steps = []scriptStep{
		{resp: model.Response{
			ToolCalls:    []model.ToolCall{toolCall("todo-1", "todo", `{"intent":"plan","items":[{"content":"step one","status":"in_progress"}]}`)},
			FinishReason: model.FinishToolCalls, Usage: usage,
		}},
		completedStep("preamble one", usage),
		completedStep("preamble two", usage),
		completedStep("preamble three", usage),
		completedStep("preamble four", usage),
	}
	report := onlyReport(t, f.spawn(t, tools.Call{ID: "call-1"}, tools.SubagentSpec{Agent: "explore", Task: "do the thing"}))
	if report.Status != tools.SubagentStuck || report.Text != "preamble four" {
		t.Fatalf("report = %+v, want stuck with the last preamble", report)
	}
	events := f.readLog(t, report.Session)
	if hints := childTodoHints(t, events); len(hints) != 3 {
		t.Fatalf("child todo hints = %d, want 3", len(hints))
	}
	finals := 0
	for _, ev := range events {
		if ev.Type == session.TypeFinal {
			finals++
			if got := decodePayload[finalData](t, ev); got.Status != StopStuck {
				t.Fatalf("child final status = %q, want %q", got.Status, StopStuck)
			}
		}
	}
	if finals != 1 {
		t.Fatalf("child final events = %d, want 1", finals)
	}
}

// A resumed child seeds its checklist from its own log, as a resumed parent
// does, so the nudge still fires after a continuation: the first run exhausts
// its bounded streak stuck with the list unfinished, and the second run reads
// the seeded list, is nudged again on its text-only stop, marks every item
// completed through todo, and finishes. An unseeded read would return an
// empty list and record empty details, erasing the checklist the hint reads.
func TestSpawnerResumedChildTodoHintContinues(t *testing.T) {
	f := newSpawnFixture(t, testConfig())
	grantExploreTodo(t, f)
	usage := model.Usage{InputTokens: 1, OutputTokens: 1, Reported: true}
	f.completer.steps = []scriptStep{
		{resp: model.Response{
			ToolCalls:    []model.ToolCall{toolCall("todo-1", "todo", `{"intent":"plan","items":[{"content":"step one","status":"completed"},{"content":"step two","status":"in_progress"}]}`)},
			FinishReason: model.FinishToolCalls, Usage: usage,
		}},
		completedStep("progress note", usage),
		completedStep("still progressing", usage),
		completedStep("still going", usage),
		completedStep("paused", usage),
		{resp: model.Response{
			ToolCalls:    []model.ToolCall{toolCall("todo-2", "todo", `{"intent":"check"}`)},
			FinishReason: model.FinishToolCalls, Usage: usage,
		}},
		completedStep("checking", usage),
		{resp: model.Response{
			ToolCalls:    []model.ToolCall{toolCall("todo-3", "todo", `{"intent":"finish","items":[{"content":"step one","status":"completed"},{"content":"step two","status":"completed"}]}`)},
			FinishReason: model.FinishToolCalls, Usage: usage,
		}},
		completedStep("resumed done", usage),
	}
	first := onlyReport(t, f.spawn(t, tools.Call{ID: "call-1"}, tools.SubagentSpec{Agent: "explore", Task: "do the thing"}))
	if first.Status != tools.SubagentStuck || first.Text != "paused" {
		t.Fatalf("first report = %+v, want stuck paused", first)
	}
	second := onlyReport(t, f.spawn(t, tools.Call{ID: "call-2"},
		tools.SubagentSpec{Task: "continue it", Session: first.Session}))
	if second.Status != tools.SubagentCompleted || second.Text != "resumed done" || second.Turns != 4 {
		t.Fatalf("resumed report = %+v, want completed resumed done in 4 turns", second)
	}
	if len(f.completer.requests) != 9 {
		t.Fatalf("child model calls = %d, want 9", len(f.completer.requests))
	}
	events := f.readLog(t, second.Session)
	if hints := childTodoHints(t, events); len(hints) != 4 {
		t.Fatalf("child todo hints = %d, want 3 from the exhausted first run and 1 from the resumed run", len(hints))
	}
	var todoOutputs []string
	for _, ev := range events {
		if ev.Type != session.TypeToolResult {
			continue
		}
		if data := decodePayload[toolResultData](t, ev); data.Name == "todo" {
			todoOutputs = append(todoOutputs, data.Output)
		}
	}
	if len(todoOutputs) != 3 || !strings.Contains(todoOutputs[1], "[~] step two") {
		t.Fatalf("todo outputs = %q, want the resumed read to return the seeded list", todoOutputs)
	}
}

// A definition that does not request todo still gains it within the parent's
// authority, so its run records the checklist the todo-hint consults and
// gets the prompt guidance. This is the researcher shape from session
// 01a25c56: a read-only grant, a mid-task progress note, then a stop with no
// tool call - which must continue, not report completed.
func TestSpawnerChildGainsTodoWithinParentAuthority(t *testing.T) {
	f := newSpawnFixture(t, testConfig())
	usage := model.Usage{InputTokens: 1, OutputTokens: 1, Reported: true}
	f.completer.steps = []scriptStep{
		{resp: model.Response{
			ToolCalls:    []model.ToolCall{toolCall("todo-1", "todo", `{"intent":"plan","items":[{"content":"check sources","status":"completed"},{"content":"fetch canonical pages","status":"in_progress"}]}`)},
			FinishReason: model.FinishToolCalls, Usage: usage,
		}},
		completedStep("Search results were noisy; fetching the canonical pages directly.", usage),
		{resp: model.Response{
			ToolCalls:    []model.ToolCall{toolCall("todo-2", "todo", `{"intent":"finish","items":[{"content":"check sources","status":"completed"},{"content":"fetch canonical pages","status":"completed"}]}`)},
			FinishReason: model.FinishToolCalls, Usage: usage,
		}},
		completedStep("done", usage),
	}
	report := onlyReport(t, f.spawn(t, tools.Call{ID: "call-1"}, tools.SubagentSpec{Agent: "explore", Task: "research the topic"}))
	if report.Status != tools.SubagentCompleted || report.Text != "done" || report.Turns != 4 {
		t.Fatalf("report = %+v, want completed done in 4 turns", report)
	}
	start := decodePayload[sessionStartData](t, f.readLog(t, report.Session)[0])
	if strings.Join(start.Tools, ",") != "read_file,search,todo" {
		t.Fatalf("child grant = %v, want todo added within parent authority", start.Tools)
	}
	if !strings.Contains(start.SystemPrompt, "`todo` tracks multi-step work") {
		t.Fatalf("child prompt lacks the todo guidance: %q", start.SystemPrompt)
	}
	if hints := childTodoHints(t, f.readLog(t, report.Session)); len(hints) != 1 {
		t.Fatalf("child todo hints = %d, want 1", len(hints))
	}
}

// The parent's session authority bounds the addition: a parent granted no
// todo delegates children with no todo, exactly as recorded.
func TestSpawnerChildTodoFollowsParentAuthority(t *testing.T) {
	cfg := testConfig()
	cfg.Tools = []string{"read_file", "search"}
	f := newSpawnFixture(t, cfg)
	f.completer.steps = []scriptStep{completedStep("done", model.Usage{InputTokens: 1, OutputTokens: 1, Reported: true})}
	report := onlyReport(t, f.spawn(t, tools.Call{ID: "call-1"}, tools.SubagentSpec{Agent: "explore", Task: "read"}))
	start := decodePayload[sessionStartData](t, f.readLog(t, report.Session)[0])
	if strings.Join(start.Tools, ",") != "read_file,search" {
		t.Fatalf("child grant = %v, want no todo beyond parent authority", start.Tools)
	}
	if strings.Contains(start.SystemPrompt, "`todo` tracks") {
		t.Fatalf("child prompt gained todo guidance without the tool: %q", start.SystemPrompt)
	}
}

// A resumed child's recorded grant stays frozen (narrowed only): the
// projection filters schemas by it, so widening it would report tools the
// model is never offered. Only fresh children gain todo.
func TestNarrowChildGrantKeepsRecordedGrant(t *testing.T) {
	f := newSpawnFixture(t, testConfig())
	if got := f.spawner.narrowChildGrant([]string{"read_file"}, tools.Version); strings.Join(got, ",") != "read_file" {
		t.Fatalf("narrowed grant = %v, want the recorded grant unchanged", got)
	}
	if got := f.spawner.narrowChildGrant([]string{}, tools.Version); len(got) != 0 {
		t.Fatalf("empty recorded grant = %v, want it to stay empty", got)
	}
	if got := f.spawner.narrowChildGrant([]string{"read_file", "todo", "delegate"}, tools.Version); strings.Join(got, ",") != "read_file,todo" {
		t.Fatalf("delegate must be dropped, recorded todo kept: %v", got)
	}
}

func TestSpawnerEnforcesTheChildGrant(t *testing.T) {
	f := newSpawnFixture(t, testConfig())
	dir := f.workspace.Dir()
	path := filepath.Join(dir, "protected.txt")
	if err := os.WriteFile(path, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.completer.steps = []scriptStep{
		{resp: model.Response{
			ToolCalls: []model.ToolCall{
				toolCall("call-a", "edit_file", `{"intent":"edit","path":"protected.txt","old_string":"original","new_string":"changed"}`),
				toolCall("call-b", "delegate", `{"intent":"delegate","tasks":[{"agent":"explore","task":"x"}]}`),
			},
			FinishReason: model.FinishToolCalls,
			Usage:        model.Usage{InputTokens: 5, OutputTokens: 2, Reported: true},
		}},
		completedStep("done", model.Usage{InputTokens: 5, OutputTokens: 2, Reported: true}),
	}
	report := onlyReport(t, f.spawn(t, tools.Call{ID: "call-1"}, tools.SubagentSpec{Agent: "explore", Task: "try to write"}))
	if report.Status != tools.SubagentCompleted {
		t.Fatalf("report = %+v", report)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "original" {
		t.Fatalf("workspace file = %q (%v), want it untouched", got, err)
	}
	events := f.readLog(t, report.Session)
	codes := make(map[string]tools.Code)
	for _, ev := range events {
		if ev.Type != session.TypeToolResult {
			continue
		}
		data := decodePayload[toolResultData](t, ev)
		codes[data.Name] = data.Code
	}
	if codes["edit_file"] != tools.CodeUnknownTool {
		t.Fatalf("edit_file code = %s, want unknown_tool", codes["edit_file"])
	}
	if codes["delegate"] != tools.CodeUnknownTool {
		t.Fatalf("delegate code = %s, want unknown_tool", codes["delegate"])
	}
}

func TestSpawnerChildTurnBudget(t *testing.T) {
	stateDir := t.TempDir()
	writeAgentFile(t, stateDir, "short.md", `name: short
description: A one-turn agent.
tools: read_file
max_turns: 1
---
Do one turn only.
`)
	f := newSpawnFixture(t, testConfig())
	f.catalog = LoadAgents(testAgentDefinitions(), stateDir)
	f.spawner.opts.Definitions = f.catalog
	f.completer.steps = []scriptStep{
		{resp: model.Response{
			Text:         "partial",
			ToolCalls:    []model.ToolCall{toolCall("c1", "read_file", `{"intent":"read","path":"missing.txt"}`)},
			FinishReason: model.FinishToolCalls,
			Usage:        model.Usage{InputTokens: 5, OutputTokens: 2, Reported: true},
		}},
		{resp: model.Response{
			Text:         "never reached",
			ToolCalls:    []model.ToolCall{toolCall("c2", "read_file", `{"intent":"read","path":"missing2.txt"}`)},
			FinishReason: model.FinishToolCalls,
			Usage:        model.Usage{InputTokens: 5, OutputTokens: 2, Reported: true},
		}},
	}
	report := onlyReport(t, f.spawn(t, tools.Call{ID: "call-1"}, tools.SubagentSpec{Agent: "short", Task: "read"}))
	if report.Status != tools.SubagentMaxTurns {
		t.Fatalf("status = %q, want max_turns", report.Status)
	}
	if report.Text != "partial" {
		t.Fatalf("partial text = %q", report.Text)
	}
	if report.Code != tools.CodeSubagentLimit {
		t.Fatalf("code = %s, want subagent_limit", report.Code)
	}
	if len(f.completer.requests) != 1 {
		t.Fatalf("model calls = %d, want 1 (the declared cap)", len(f.completer.requests))
	}
}

func TestSpawnerChildInheritsParentTurnBudget(t *testing.T) {
	cfg := testConfig()
	cfg.MaxTurns = 1
	f := newSpawnFixture(t, cfg)
	f.completer.steps = []scriptStep{
		{resp: model.Response{
			ToolCalls:    []model.ToolCall{toolCall("c1", "search", `{"intent":"s","pattern":"x"}`)},
			FinishReason: model.FinishToolCalls,
			Usage:        model.Usage{InputTokens: 5, OutputTokens: 2, Reported: true},
		}},
	}
	report := onlyReport(t, f.spawn(t, tools.Call{ID: "call-1"}, tools.SubagentSpec{Agent: "explore", Task: "search"}))
	if report.Status != tools.SubagentMaxTurns {
		t.Fatalf("status = %q, want the inherited max_turns cap", report.Status)
	}
}

func TestSpawnerChildTokenBudget(t *testing.T) {
	cfg := testConfig()
	cfg.MaxTotalTokens = 100
	f := newSpawnFixture(t, cfg)
	f.completer.steps = []scriptStep{
		{resp: model.Response{
			ToolCalls:    []model.ToolCall{toolCall("c1", "read_file", `{"intent":"r","path":"x"}`)},
			FinishReason: model.FinishToolCalls,
			Usage:        model.Usage{InputTokens: 80, OutputTokens: 30, Reported: true},
		}},
	}
	report := onlyReport(t, f.spawn(t, tools.Call{ID: "call-1", ParentUsage: model.Usage{InputTokens: 10, OutputTokens: 10}},
		tools.SubagentSpec{Agent: "explore", Task: "read"}))
	if report.Status != tools.SubagentTokenLimit {
		t.Fatalf("status = %q, want token_limit", report.Status)
	}
	if report.Code != tools.CodeSubagentLimit {
		t.Fatalf("code = %s, want subagent_limit", report.Code)
	}
}

func TestSpawnerMaxSubagents(t *testing.T) {
	f := newSpawnFixture(t, testConfig())
	f.spawner.opts.MaxSubagents = 1
	f.completer.steps = []scriptStep{completedStep("first", model.Usage{InputTokens: 1, OutputTokens: 1})}
	outcome := f.spawnOutcome(t, tools.Call{ID: "call-1"},
		tools.SubagentSpec{Agent: "explore", Task: "one"},
		tools.SubagentSpec{Agent: "explore", Task: "two"})
	reports := outcome.Reports
	if reports[0].Status != tools.SubagentCompleted {
		t.Fatalf("first report = %+v", reports[0])
	}
	if reports[1].Status != tools.SubagentFailed || reports[1].Code != tools.CodeInvalidArgs {
		t.Fatalf("second report = %+v", reports[1])
	}
	if !strings.Contains(reports[1].Text, "-max-subagents 1") {
		t.Fatalf("limit message = %q", reports[1].Text)
	}
	// A call that cannot reserve every fresh child keeps array order instead of
	// racing for the last slot.
	if outcome.Execution != tools.ExecutionSequential || !strings.Contains(outcome.ExecutionReason, "max-subagents") {
		t.Fatalf("execution = %q (%q), want sequential for the limit", outcome.Execution, outcome.ExecutionReason)
	}
}

func TestSpawnerContinuation(t *testing.T) {
	f := newSpawnFixture(t, testConfig())
	f.completer.steps = []scriptStep{
		completedStep("first run", model.Usage{InputTokens: 10, OutputTokens: 5}),
		completedStep("second run", model.Usage{InputTokens: 10, OutputTokens: 5}),
	}
	first := onlyReport(t, f.spawn(t, tools.Call{ID: "call-1"}, tools.SubagentSpec{Agent: "explore", Task: "one"}))
	second := onlyReport(t, f.spawn(t, tools.Call{ID: "call-2"},
		tools.SubagentSpec{Agent: "", Task: "two", Session: first.Session}))
	if second.Status != tools.SubagentCompleted || second.Text != "second run" {
		t.Fatalf("continuation report = %+v", second)
	}
	if second.Session != first.Session {
		t.Fatalf("continuation opened %q, want %q", second.Session, first.Session)
	}
	if second.Turns != 1 || second.Usage.Total() != 15 {
		t.Fatalf("continuation turns/usage = %d/%+v, want this run only", second.Turns, second.Usage)
	}
	runs := 0
	for _, ev := range f.readLog(t, first.Session) {
		if ev.Type == session.TypeRunStart {
			runs++
		}
	}
	if runs != 2 {
		t.Fatalf("child runs = %d, want 2", runs)
	}

	// A session recorded by a different parent is rejected before any call.
	other := newSpawnFixture(t, testConfig())
	other.spawner.opts.ParentSession = "another-parent"
	rejected := onlyReport(t, other.spawn(t, tools.Call{ID: "call-3"},
		tools.SubagentSpec{Agent: "explore", Task: "three", Session: first.Session}))
	if rejected.Status != tools.SubagentFailed || rejected.Code != tools.CodeInvalidArgs {
		t.Fatalf("foreign session report = %+v", rejected)
	}
	if len(other.completer.requests) != 0 {
		t.Fatal("a foreign child session was run")
	}
}

func TestSpawnerContinuationRefusesDisabledAgent(t *testing.T) {
	f := newSpawnFixture(t, testConfig())
	f.completer.steps = []scriptStep{completedStep("first run", model.Usage{InputTokens: 1, OutputTokens: 1})}
	first := onlyReport(t, f.spawn(t, tools.Call{ID: "call-1"}, tools.SubagentSpec{Agent: "explore", Task: "one"}))
	disabled := false
	applied, err := ApplyAgentOverrides(f.catalog, map[string]AgentOverride{
		"explore": {Enabled: &disabled},
	})
	if err != nil {
		t.Fatalf("ApplyAgentOverrides: %v", err)
	}
	f.spawner.opts.Definitions = applied
	report := onlyReport(t, f.spawn(t, tools.Call{ID: "call-2"},
		tools.SubagentSpec{Task: "two", Session: first.Session}))
	if report.Status != tools.SubagentFailed || report.Code != tools.CodeNotFound {
		t.Fatalf("disabled continuation = %+v, want not_found", report)
	}
	if !strings.Contains(report.Text, "disabled") || !strings.Contains(report.Text, "explore") {
		t.Fatalf("disabled continuation message = %q", report.Text)
	}
	if len(f.completer.requests) != 1 {
		t.Fatalf("model calls = %d, want only the first run", len(f.completer.requests))
	}
}

func TestSpawnerCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSpawnFixture(t, testConfig())
		f.completer.steps = []scriptStep{{blockOnContext: true}}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan tools.SubagentReport, 1)
		go func() {
			done <- onlyReport(t, f.spawner.Spawn(ctx, tools.Call{ID: "call-1"},
				[]tools.SubagentSpec{{Agent: "explore", Task: "block"}}).Reports)
		}()
		synctest.Wait()
		cancel()
		report := <-done
		if report.Status != tools.SubagentInterrupted {
			t.Fatalf("status = %q, want interrupted", report.Status)
		}
		if report.Code != tools.CodeCanceled {
			t.Fatalf("code = %s, want canceled", report.Code)
		}
		events := f.readLog(t, report.Session)
		if events[len(events)-1].Type != session.TypeRunEnd {
			t.Fatalf("last child event = %s, want run_end", events[len(events)-1].Type)
		}
		final := 0
		for _, ev := range events {
			if ev.Type == session.TypeFinal {
				final++
			}
		}
		if final != 1 {
			t.Fatalf("final events = %d, want 1", final)
		}
	})
}

func TestSpawnerDisplayOrderAndThrottle(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ticks := 0
	f := newSpawnFixture(t, testConfig())
	f.spawner.opts.Now = func() time.Time {
		ticks++
		return base.Add(time.Duration(ticks) * 2 * time.Second)
	}
	f.completer.steps = []scriptStep{
		{resp: model.Response{
			ToolCalls:    []model.ToolCall{toolCall("c1", "read_file", `{"intent":"r","path":"x"}`)},
			FinishReason: model.FinishToolCalls,
			Usage:        model.Usage{InputTokens: 10, OutputTokens: 2, Reported: true},
		}},
		completedStep("done", model.Usage{InputTokens: 12, OutputTokens: 3, Reported: true}),
	}
	report := onlyReport(t, f.spawn(t, tools.Call{ID: "call-1", Turn: 2},
		tools.SubagentSpec{Agent: "explore", Task: "  Look at the projection. More text."}))
	if report.Status != tools.SubagentCompleted {
		t.Fatalf("report = %+v", report)
	}
	var kinds []string
	for _, ev := range f.display {
		switch ev := ev.(type) {
		case SubagentStarted:
			kinds = append(kinds, "started")
			if ev.Intent != "Look at the projection. More text." || ev.Index != 0 || ev.Turn != 2 {
				t.Fatalf("started event = %+v", ev)
			}
			if len(ev.Tools) != 3 || ev.Tools[0] != "read_file" || ev.Tools[2] != "todo" {
				t.Fatalf("started grant = %v", ev.Tools)
			}
		case SubagentProgress:
			kinds = append(kinds, "progress")
			if ev.ChildTurns < 1 || ev.ContextTokens == 0 {
				t.Fatalf("progress event = %+v", ev)
			}
			if ev.LastTool != "" && ev.LastTool != "read_file" {
				t.Fatalf("progress last tool = %q", ev.LastTool)
			}
		case SubagentFinished:
			kinds = append(kinds, "finished")
			if ev.Status != tools.SubagentCompleted || ev.ChildTurns != 2 {
				t.Fatalf("finished event = %+v", ev)
			}
		}
	}
	if got := strings.Join(kinds, ","); got != "started,progress,progress,finished" {
		t.Fatalf("display order = %q", got)
	}

	// Two responses inside one second are throttled to a single progress event.
	throttled := newSpawnFixture(t, testConfig())
	fixed := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	throttled.spawner.opts.Now = func() time.Time { return fixed }
	throttled.completer.steps = []scriptStep{
		{resp: model.Response{
			ToolCalls:    []model.ToolCall{toolCall("c1", "read_file", `{"intent":"r","path":"x"}`)},
			FinishReason: model.FinishToolCalls,
			Usage:        model.Usage{InputTokens: 1, OutputTokens: 1},
		}},
		completedStep("done", model.Usage{InputTokens: 1, OutputTokens: 1}),
	}
	if got := onlyReport(t, throttled.spawn(t, tools.Call{ID: "call-2"}, tools.SubagentSpec{Agent: "explore", Task: "again"})); got.Status != tools.SubagentCompleted {
		t.Fatalf("throttled spawn = %+v", got)
	}
	progress := 0
	for _, ev := range throttled.display {
		if _, ok := ev.(SubagentProgress); ok {
			progress++
		}
	}
	if progress != 1 {
		t.Fatalf("progress events = %d, want the first response only", progress)
	}
}

func TestSpawnerRoutesSteeringToChild(t *testing.T) {
	f := newSpawnFixture(t, testConfig())
	steered := false
	f.spawner.opts.Display = func(ev DisplayEvent) error {
		progress, ok := ev.(SubagentProgress)
		if !ok || steered {
			return nil
		}
		steered = true
		return f.spawner.SteerChild(progress.Session, SteeringLine{ID: 1, Text: "check the parser instead"})
	}
	f.completer.steps = []scriptStep{
		{resp: model.Response{
			ToolCalls:    []model.ToolCall{toolCall("c1", "search", `{"intent":"s","pattern":"projection"}`)},
			FinishReason: model.FinishToolCalls,
			Usage:        model.Usage{InputTokens: 5, OutputTokens: 2, Reported: true},
		}},
		completedStep("done", model.Usage{InputTokens: 6, OutputTokens: 3, Reported: true}),
	}
	report := onlyReport(t, f.spawn(t, tools.Call{ID: "call-1"}, tools.SubagentSpec{Agent: "explore", Task: "find the projection"}))
	if report.Status != tools.SubagentCompleted {
		t.Fatalf("report = %+v", report)
	}
	if !steered {
		t.Fatal("no progress boundary to steer at")
	}
	if len(f.completer.requests) != 2 {
		t.Fatalf("model calls = %d, want 2", len(f.completer.requests))
	}
	found := false
	for _, message := range f.completer.requests[1].Messages {
		if message.Content == "check the parser instead" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("steering did not reach the next child request: %+v", f.completer.requests[1].Messages)
	}

	items, err := f.spawner.ChildHistory(report.Session)
	if err != nil {
		t.Fatalf("ChildHistory: %v", err)
	}
	steers := 0
	for _, item := range items {
		if item.Kind == HistoryUser && item.Source == SourceSubagentSteer {
			steers++
			if item.Text != "check the parser instead" {
				t.Fatalf("recorded steer = %q", item.Text)
			}
		}
	}
	if steers != 1 {
		t.Fatalf("recorded subagent steers = %d, want 1", steers)
	}
	// The channel is gone once the child store closes: a late line cannot be
	// silently queued for a run that no longer exists.
	if err := f.spawner.SteerChild(report.Session, SteeringLine{ID: 2, Text: "too late"}); !errors.Is(err, ErrSubagentNotRunning) {
		t.Fatalf("late SteerChild = %v, want ErrSubagentNotRunning", err)
	}

	// A child of another parent is not readable through this spawner.
	other := newSpawnFixture(t, testConfig())
	other.spawner.opts.ParentSession = "another-parent"
	if _, err := other.spawner.ChildHistory(report.Session); err == nil {
		t.Fatal("ChildHistory accepted a session from another parent")
	}
}

func TestSpawnerChildInheritsStuckDetection(t *testing.T) {
	f := newSpawnFixture(t, testConfig())
	call := model.Response{
		ToolCalls:    []model.ToolCall{toolCall("same", "read_file", `{"intent":"read","path":"missing.txt"}`)},
		FinishReason: model.FinishToolCalls,
		Usage:        model.Usage{InputTokens: 5, OutputTokens: 2, Reported: true},
	}
	f.completer.steps = []scriptStep{{resp: call}, {resp: call}, {resp: call}, {resp: call}, {resp: call}, {resp: call}}
	report := onlyReport(t, f.spawn(t, tools.Call{ID: "call-1"}, tools.SubagentSpec{Agent: "explore", Task: "repeat"}))
	if report.Status != tools.SubagentStuck {
		t.Fatalf("status = %q, want stuck", report.Status)
	}
	if len(f.completer.requests) != 5 {
		t.Fatalf("child model calls = %d, want five identical failures", len(f.completer.requests))
	}
}
