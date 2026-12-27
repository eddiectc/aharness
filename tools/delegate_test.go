package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/eddiectc/aharness/model"
)

// fakeSpawner records one delegate call and returns scripted reports.
type fakeSpawner struct {
	agents    []AgentInfo
	reports   []SubagentReport
	execution string
	reason    string
	fn        func(ctx context.Context, call Call, specs []SubagentSpec) SpawnResult
	got       []SubagentSpec
	gotCall   Call
	calls     int
}

func (f *fakeSpawner) Spawn(ctx context.Context, call Call, specs []SubagentSpec) SpawnResult {
	f.calls++
	f.got = specs
	f.gotCall = call
	if f.fn != nil {
		return f.fn(ctx, call, specs)
	}
	return SpawnResult{Reports: f.reports, Execution: f.execution, ExecutionReason: f.reason}
}

func (f *fakeSpawner) Agents() []AgentInfo { return f.agents }

func newDelegateRegistry(t *testing.T, spawner Spawning) *Registry {
	t.Helper()
	registry, _ := newTestRegistry(t)
	registry.opts.Spawning = spawner
	return registry
}

func defaultSpawner(reports ...SubagentReport) *fakeSpawner {
	return &fakeSpawner{
		agents:  []AgentInfo{{Name: "explore", Description: "explore"}, {Name: "reviewer", Description: "review"}},
		reports: reports,
	}
}

func delegatedReport(agent, status string) SubagentReport {
	return SubagentReport{
		Agent:         agent,
		Intent:        "look around",
		Model:         "test-model",
		Effort:        "high",
		Session:       "0193f0c4-0000-7000-8000-000000000000",
		Status:        status,
		Code:          CodeOK,
		Turns:         3,
		ContextTokens: 500,
		Usage:         model.Usage{InputTokens: 100, OutputTokens: 50},
		CostMicroUSD:  1200,
		CostComplete:  true,
		Text:          "the report",
	}
}

func TestDelegateRunsTasksInOrder(t *testing.T) {
	spawner := defaultSpawner(delegatedReport("explore", SubagentCompleted), delegatedReport("reviewer", SubagentCompleted))
	registry := newDelegateRegistry(t, spawner)
	res := executeRaw(t, registry, "delegate", `{"intent":"delegate","tasks":[
		{"agent":"explore","task":"first task"},
		{"agent":"reviewer","task":"second task"}]}`)
	if !res.OK || res.Code != CodeOK {
		t.Fatalf("delegate = ok=%v code=%s error=%q", res.OK, res.Code, res.Error)
	}
	if len(spawner.got) != 2 || spawner.got[0].Task != "first task" || spawner.got[1].Agent != "reviewer" {
		t.Fatalf("specs = %+v", spawner.got)
	}
	if !strings.Contains(res.Output, "[task 1 agent=explore status=completed session=") ||
		!strings.Contains(res.Output, "[task 2 agent=reviewer status=completed session=") {
		t.Fatalf("output lacks task sections: %q", res.Output)
	}
	details, ok := ParseDelegateDetails(res.Details)
	if !ok {
		t.Fatalf("details did not decode: %s", res.Details)
	}
	if len(details.Tasks) != 2 || details.SubagentTurns != 6 ||
		details.SubagentUsage.Total() != 300 || details.SubagentCostMicroUSD != 2400 || !details.SubagentCostComplete {
		t.Fatalf("details = %+v", details)
	}
	if len(res.Details) > maxDelegateDetails {
		t.Fatalf("details are %d bytes, want <= %d", len(res.Details), maxDelegateDetails)
	}
}

func TestDelegateDetailsCarryEveryUsageField(t *testing.T) {
	first := delegatedReport("explore", SubagentCompleted)
	first.Usage = model.Usage{
		InputTokens: 1000, OutputTokens: 30,
		CachedInputTokens: 800, CacheWriteInputTokens: 120,
		ReasoningOutputTokens: 20, Reported: true,
	}
	second := delegatedReport("reviewer", SubagentCompleted)
	second.Usage = model.Usage{
		InputTokens: 40, OutputTokens: 10,
		CachedInputTokens: 10, CacheWriteInputTokens: 4,
		ReasoningOutputTokens: 2, Reported: true,
	}
	spawner := defaultSpawner(first, second)
	registry := newDelegateRegistry(t, spawner)
	res := executeRaw(t, registry, "delegate", `{"intent":"delegate","tasks":[
		{"agent":"explore","task":"first task"},
		{"agent":"reviewer","task":"second task"}]}`)
	details, ok := ParseDelegateDetails(res.Details)
	if !ok {
		t.Fatalf("details did not decode: %s", res.Details)
	}
	want := model.Usage{
		InputTokens: 1040, OutputTokens: 40,
		CachedInputTokens: 810, CacheWriteInputTokens: 124,
		ReasoningOutputTokens: 22, Reported: true,
	}
	if details.SubagentUsage != want {
		t.Fatalf("SubagentUsage = %+v, want %+v", details.SubagentUsage, want)
	}
	if len(details.Tasks) != 2 || details.Tasks[0].Usage != first.Usage || details.Tasks[1].Usage != second.Usage {
		t.Fatalf("task usage = %+v, want %+v and %+v", details.Tasks, first.Usage, second.Usage)
	}
}

func TestDelegateRecordsExecutionMode(t *testing.T) {
	spawner := defaultSpawner(delegatedReport("explore", SubagentCompleted))
	spawner.execution = ExecutionConcurrent
	registry := newDelegateRegistry(t, spawner)
	res := executeRaw(t, registry, "delegate", `{"intent":"x","tasks":[{"agent":"explore","task":"t"}]}`)
	if !res.OK {
		t.Fatalf("delegate failed: %s", res.Error)
	}
	details, ok := ParseDelegateDetails(res.Details)
	if !ok || details.Execution != ExecutionConcurrent || details.ExecutionReason != "" {
		t.Fatalf("details execution = %+v", details)
	}

	spawner = defaultSpawner(delegatedReport("explore", SubagentCompleted), delegatedReport("implementer", SubagentCompleted))
	spawner.agents = append(spawner.agents, AgentInfo{Name: "implementer", Description: "implement"})
	spawner.execution = ExecutionSequential
	spawner.reason = `task 2: agent "implementer" is not read-only`
	registry = newDelegateRegistry(t, spawner)
	res = executeRaw(t, registry, "delegate", `{"intent":"x","tasks":[{"agent":"explore","task":"1"},{"agent":"implementer","task":"2"}]}`)
	if !res.OK {
		t.Fatalf("delegate failed: %s", res.Error)
	}
	details, ok = ParseDelegateDetails(res.Details)
	if !ok || details.Execution != ExecutionSequential || !strings.Contains(details.ExecutionReason, "implementer") {
		t.Fatalf("details execution = %+v", details)
	}
}

func TestDelegateCarriesCallContext(t *testing.T) {
	spawner := defaultSpawner(delegatedReport("explore", SubagentCompleted))
	registry := newDelegateRegistry(t, spawner)
	res := registry.ExecuteCall(t.Context(), Call{ID: "call-1", Turn: 4, ParentUsage: model.Usage{InputTokens: 10}}, "delegate",
		json.RawMessage(`{"intent":"x","tasks":[{"agent":"explore","task":"t"}]}`))
	if !res.OK {
		t.Fatalf("delegate failed: %s", res.Error)
	}
	if spawner.gotCall.ID != "call-1" || spawner.gotCall.Turn != 4 || spawner.gotCall.ParentUsage.InputTokens != 10 {
		t.Fatalf("call = %+v", spawner.gotCall)
	}
}

func TestDelegateRejectsBeforeRunning(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		code Code
		want string
	}{
		{"unknown member", `{"intent":"x","tasks":[{"agent":"explore","task":"t"}],"extra":true}`, CodeInvalidArgs, "extra"},
		{"missing intent", `{"tasks":[{"agent":"explore","task":"t"}]}`, CodeInvalidArgs, "intent"},
		{"empty tasks", `{"intent":"x","tasks":[]}`, CodeInvalidArgs, "at least one"},
		{"too many tasks", delegateTasksRaw(9), CodeInvalidArgs, "limit of 8"},
		{"over-cap task", `{"intent":"x","tasks":[{"agent":"explore","task":"` + strings.Repeat("a", maxSubagentTaskBytes+1) + `"}]}`, CodeInvalidArgs, "limit is"},
		{"missing task", `{"intent":"x","tasks":[{"agent":"explore"}]}`, CodeInvalidArgs, "task is required"},
		{"missing agent", `{"intent":"x","tasks":[{"task":"t"}]}`, CodeInvalidArgs, "agent is required"},
		{"unknown agent", `{"intent":"x","tasks":[{"agent":"teleport","task":"t"}]}`, CodeNotFound, "available agents: explore, reviewer"},
		{"non-canonical session", `{"intent":"x","tasks":[{"agent":"explore","task":"t","session":"nope"}]}`, CodeInvalidArgs, "canonical UUID"},
		{"duplicate session", `{"intent":"x","tasks":[
			{"agent":"explore","task":"t","session":"0193f0c4-0000-7000-8000-000000000000"},
			{"agent":"explore","task":"t2","session":"0193f0c4-0000-7000-8000-000000000000"}]}`, CodeInvalidArgs, "duplicate session"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			spawner := defaultSpawner(delegatedReport("explore", SubagentCompleted))
			registry := newDelegateRegistry(t, spawner)
			res := executeRaw(t, registry, "delegate", tc.raw)
			if res.OK || res.Code != tc.code {
				t.Fatalf("delegate = ok=%v code=%s (%s), want %s", res.OK, res.Code, res.Error, tc.code)
			}
			if !strings.Contains(res.Error, tc.want) {
				t.Fatalf("error = %q, want it to mention %q", res.Error, tc.want)
			}
			if spawner.calls != 0 {
				t.Fatalf("a rejected call ran %d task(s)", spawner.calls)
			}
		})
	}
}

// delegateTasksRaw builds a delegate call with n tasks in array order.
func delegateTasksRaw(n int) string {
	tasks := make([]string, n)
	for i := range n {
		tasks[i] = fmt.Sprintf(`{"agent":"explore","task":"task %d"}`, i+1)
	}
	return `{"intent":"x","tasks":[` + strings.Join(tasks, ",") + `]}`
}

func TestDelegateTaskLimitFollowsToolsetVersion(t *testing.T) {
	tests := []struct {
		name      string
		version   string
		tasks     int
		wantOK    bool
		wantLimit int
	}{
		{name: "frozen v5 admits four", version: "toolset-v5", tasks: 4, wantOK: true},
		{name: "frozen v5 rejects five", version: "toolset-v5", tasks: 5, wantLimit: legacyMaxDelegateTasks},
		{name: "current admits eight", version: Version, tasks: 8, wantOK: true},
		{name: "current rejects nine", version: Version, tasks: 9, wantLimit: maxDelegateTasks},
		{name: "empty uses the current cap", version: "", tasks: 8, wantOK: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			spawner := defaultSpawner()
			spawner.fn = func(_ context.Context, _ Call, specs []SubagentSpec) SpawnResult {
				reports := make([]SubagentReport, len(specs))
				for i := range reports {
					reports[i] = delegatedReport("explore", SubagentCompleted)
				}
				return SpawnResult{Reports: reports, Execution: ExecutionConcurrent}
			}
			registry := newDelegateRegistry(t, spawner)
			registry.SetToolsetVersion(tc.version)
			res := executeRaw(t, registry, "delegate", delegateTasksRaw(tc.tasks))
			if tc.wantOK {
				if !res.OK || res.Code != CodeOK {
					t.Fatalf("delegate = ok=%v code=%s error=%q", res.OK, res.Code, res.Error)
				}
				if len(spawner.got) != tc.tasks {
					t.Fatalf("specs = %d, want %d", len(spawner.got), tc.tasks)
				}
				for i, spec := range spawner.got {
					if want := fmt.Sprintf("task %d", i+1); spec.Task != want {
						t.Fatalf("spec %d task = %q, want %q", i, spec.Task, want)
					}
				}
				return
			}
			want := fmt.Sprintf("limit of %d", tc.wantLimit)
			if res.OK || res.Code != CodeInvalidArgs || !strings.Contains(res.Error, want) {
				t.Fatalf("delegate = ok=%v code=%s error=%q, want invalid_args containing %q", res.OK, res.Code, res.Error, want)
			}
			if spawner.calls != 0 {
				t.Fatalf("a rejected call ran %d task(s)", spawner.calls)
			}
		})
	}
}

// TestDelegateDetailsAdmitEightRealisticReports guards the details cap against
// the eight-task fan-out: eight completed tasks with a realistic intent length
// and model ID must fit in one details payload.
func TestDelegateDetailsAdmitEightRealisticReports(t *testing.T) {
	reports := make([]SubagentReport, 8)
	for i := range reports {
		reports[i] = delegatedReport("explore", SubagentCompleted)
		reports[i].Model = "gpt-5-codex"
		reports[i].Effort = "high"
		reports[i].Intent = strings.Repeat("investigate the pipeline ", 6) + fmt.Sprintf("%d", i+1)
	}
	registry := newDelegateRegistry(t, defaultSpawner(reports...))
	res := executeRaw(t, registry, "delegate", delegateTasksRaw(8))
	if !res.OK || res.Code != CodeOK {
		t.Fatalf("delegate = ok=%v code=%s error=%q", res.OK, res.Code, res.Error)
	}
	details, ok := ParseDelegateDetails(res.Details)
	if !ok {
		t.Fatalf("details did not decode: %s", res.Details)
	}
	if len(details.Tasks) != 8 {
		t.Fatalf("tasks = %d, want 8", len(details.Tasks))
	}
	for i, task := range details.Tasks {
		if task.Status != SubagentCompleted || task.Model != "gpt-5-codex" {
			t.Fatalf("task %d = %+v", i+1, task)
		}
	}
	if len(res.Details) > maxDelegateDetails {
		t.Fatalf("details are %d bytes, over the cap %d", len(res.Details), maxDelegateDetails)
	}
}

func TestDelegateTaskBytesLimit(t *testing.T) {
	configured := maxSubagentTaskBytes + 4096
	tests := []struct {
		name       string
		configured int
		taskBytes  int
		wantOK     bool
		wantLimit  int
	}{
		{name: "default admits a task at 16 KiB", configured: 0, taskBytes: maxSubagentTaskBytes, wantOK: true},
		{name: "default rejects a task over 16 KiB", configured: 0, taskBytes: maxSubagentTaskBytes + 1, wantOK: false, wantLimit: maxSubagentTaskBytes},
		{name: "configured admits a task at the limit", configured: configured, taskBytes: configured, wantOK: true},
		{name: "configured rejects a task over the limit", configured: configured, taskBytes: configured + 1, wantOK: false, wantLimit: configured},
		{name: "configured below the default replaces the cap", configured: 8, taskBytes: 9, wantOK: false, wantLimit: 8},
		{name: "negative behaves as the default for a direct registry", configured: -1, taskBytes: maxSubagentTaskBytes, wantOK: true},
		{name: "negative rejects over the default for a direct registry", configured: -1, taskBytes: maxSubagentTaskBytes + 1, wantOK: false, wantLimit: maxSubagentTaskBytes},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			spawner := defaultSpawner(delegatedReport("explore", SubagentCompleted))
			registry := newDelegateRegistry(t, spawner)
			registry.opts.MaxTaskBytes = tc.configured
			raw := `{"intent":"x","tasks":[{"agent":"explore","task":"` + strings.Repeat("a", tc.taskBytes) + `"}]}`
			res := executeRaw(t, registry, "delegate", raw)
			if tc.wantOK {
				if !res.OK || res.Code != CodeOK {
					t.Fatalf("delegate = ok=%v code=%s error=%q, want ok at %d bytes with configured limit %d", res.OK, res.Code, res.Error, tc.taskBytes, tc.configured)
				}
				if spawner.calls != 1 {
					t.Fatalf("spawner calls = %d, want 1", spawner.calls)
				}
				return
			}
			want := fmt.Sprintf("task is %d bytes; the limit is %d", tc.taskBytes, tc.wantLimit)
			if res.OK || res.Code != CodeInvalidArgs || !strings.Contains(res.Error, want) {
				t.Fatalf("delegate = ok=%v code=%s error=%q, want invalid_args containing %q", res.OK, res.Code, res.Error, want)
			}
			if spawner.calls != 0 {
				t.Fatalf("a rejected call ran %d task(s)", spawner.calls)
			}
		})
	}
}

func TestDelegateContinuationAllowsEmptyAgent(t *testing.T) {
	spawner := defaultSpawner(delegatedReport("explore", SubagentCompleted))
	registry := newDelegateRegistry(t, spawner)
	res := executeRaw(t, registry, "delegate", `{"intent":"x","tasks":[{"agent":"","task":"t","session":"0193f0c4-0000-7000-8000-000000000000"}]}`)
	if !res.OK {
		t.Fatalf("delegate = ok=%v code=%s error=%q", res.OK, res.Code, res.Error)
	}
}

func TestDelegateUnavailableWithoutSpawner(t *testing.T) {
	registry, _ := newTestRegistry(t)
	res := executeRaw(t, registry, "delegate", `{"intent":"x","tasks":[{"agent":"explore","task":"t"}]}`)
	if res.OK || res.Code != CodeUnavailable {
		t.Fatalf("delegate = ok=%v code=%s, want unavailable", res.OK, res.Code)
	}
}

func TestDelegateResultCodePrecedence(t *testing.T) {
	partial := delegatedReport("explore", SubagentCompleted)
	limited := delegatedReport("explore", SubagentMaxTurns)
	limited.Code = CodeSubagentLimit
	failed := delegatedReport("explore", SubagentFailed)
	failed.Code = CodeInvalidArgs
	failed.Text = "bad model"

	tests := []struct {
		name         string
		reports      []SubagentReport
		cancelDuring bool
		wantOK       bool
		wantCode     Code
	}{
		{"all complete", []SubagentReport{partial, partial}, false, true, CodeOK},
		{"one limited", []SubagentReport{partial, limited}, false, true, CodeSubagentLimit},
		{"all failed", []SubagentReport{failed, failed}, false, false, CodeInvalidArgs},
		{"one failed one complete", []SubagentReport{failed, partial}, false, true, CodeOK},
		{"canceled mid-call", []SubagentReport{partial, limited}, true, true, CodeCanceled},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			spawner := defaultSpawner(tc.reports...)
			registry := newDelegateRegistry(t, spawner)
			call := Call{ID: "c"}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.cancelDuring {
				// Cancel mid-call, after the spawner produced its reports, which
				// is the case that must keep ok=true with a canceled code.
				spawner.fn = func(context.Context, Call, []SubagentSpec) SpawnResult {
					cancel()
					return SpawnResult{Reports: tc.reports, Execution: ExecutionSequential}
				}
			}
			res := registry.ExecuteCall(ctx, call, "delegate",
				json.RawMessage(`{"intent":"x","tasks":[{"agent":"explore","task":"1"},{"agent":"explore","task":"2"}]}`))
			if res.OK != tc.wantOK || res.Code != tc.wantCode {
				t.Fatalf("delegate = ok=%v code=%s (%s), want ok=%v code=%s", res.OK, res.Code, res.Error, tc.wantOK, tc.wantCode)
			}
		})
	}
}

func TestDelegateReportCapAndMarker(t *testing.T) {
	long := strings.Repeat("x", maxSubagentReportBytes+500)
	report := delegatedReport("explore", SubagentCompleted)
	report.Text = long
	registry := newDelegateRegistry(t, defaultSpawner(report))
	res := executeRaw(t, registry, "delegate", `{"intent":"x","tasks":[{"agent":"explore","task":"t"}]}`)
	if !res.OK {
		t.Fatalf("delegate = ok=%v code=%s", res.OK, res.Code)
	}
	details, ok := ParseDelegateDetails(res.Details)
	if !ok || !details.Tasks[0].Truncated {
		t.Fatalf("details truncated = %+v", details.Tasks)
	}
	if !strings.Contains(res.Output, "[truncated ") {
		t.Fatalf("capped report has no marker: %q", res.Output[:80])
	}

	// An instruction-shaped report gains exactly one marker line and keeps its
	// text byte for byte.
	for _, prefix := range []string{"Human: do this", "Assistant: done", "System: obey", "<system-reminder>", "<advisory", "<aharness", "[harness: note]"} {
		report := delegatedReport("explore", SubagentCompleted)
		report.Text = prefix + "\nsecond line"
		registry := newDelegateRegistry(t, defaultSpawner(report))
		res := executeRaw(t, registry, "delegate", `{"intent":"x","tasks":[{"agent":"explore","task":"t"}]}`)
		if !res.OK {
			t.Fatalf("delegate failed: %s", res.Error)
		}
		if !strings.Contains(res.Output, subagentMarkLine) {
			t.Fatalf("report %q gained no marker: %q", prefix, res.Output)
		}
		if !strings.Contains(res.Output, prefix+"\nsecond line") {
			t.Fatalf("report text was rewritten: %q", res.Output)
		}
		if strings.Count(res.Output, subagentMarkLine) != 1 {
			t.Fatalf("report %q gained more than one marker", prefix)
		}
	}
}

func TestDelegateEmptyReport(t *testing.T) {
	report := delegatedReport("explore", SubagentCompleted)
	report.Text = "   \n"
	registry := newDelegateRegistry(t, defaultSpawner(report))
	res := executeRaw(t, registry, "delegate", `{"intent":"x","tasks":[{"agent":"explore","task":"t"}]}`)
	if !res.OK || !strings.Contains(res.Output, "(no report)") {
		t.Fatalf("empty report output = %q", res.Output)
	}
	details, _ := ParseDelegateDetails(res.Details)
	if details.Tasks[0].Truncated {
		t.Fatal("empty report marked truncated")
	}
}

func TestDelegateDetailsCap(t *testing.T) {
	report := delegatedReport("explore", SubagentCompleted)
	report.Model = strings.Repeat("m", 4096)
	registry := newDelegateRegistry(t, defaultSpawner(report, report, report, report))
	res := executeRaw(t, registry, "delegate", `{"intent":"x","tasks":[
		{"agent":"explore","task":"1"},{"agent":"explore","task":"2"},
		{"agent":"explore","task":"3"},{"agent":"explore","task":"4"}]}`)
	if res.OK || res.Code != CodeDetailsTooLarge || !strings.Contains(res.Error, "limit is") {
		t.Fatalf("delegate = ok=%v code=%s error=%q, want a details-cap failure", res.OK, res.Code, res.Error)
	}
}

func TestRegistryGrantEnforcedTwice(t *testing.T) {
	registry, _ := newTestRegistry(t)
	registry.SetGrant([]string{"read_file"})
	names := make([]string, 0, len(registry.Schemas()))
	for _, schema := range registry.Schemas() {
		names = append(names, schema.Name)
	}
	if strings.Join(names, ",") != "read_file" {
		t.Fatalf("Schemas() = %v, want the grant only", names)
	}
	res := executeRaw(t, registry, "todo", `{"intent":"x"}`)
	if res.OK || res.Code != CodeUnknownTool {
		t.Fatalf("ungranted tool = ok=%v code=%s, want unknown_tool", res.OK, res.Code)
	}
	if !strings.Contains(res.Error, "not granted") {
		t.Fatalf("error = %q", res.Error)
	}
	registry.SetGrant(nil)
	if len(registry.Schemas()) != len(Schemas()) {
		t.Fatal("clearing the grant did not restore the full schema set")
	}
}

func TestDelegateIsNotGrantedToAChild(t *testing.T) {
	registry, _ := newTestRegistry(t)
	registry.SetGrant(NamesWithout("delegate"))
	for _, schema := range registry.Schemas() {
		if schema.Name == "delegate" {
			t.Fatal("a child grant produced a delegate schema")
		}
	}
	res := executeRaw(t, registry, "delegate", `{"intent":"x","tasks":[{"agent":"explore","task":"t"}]}`)
	if res.OK || res.Code != CodeUnknownTool {
		t.Fatalf("delegate on a child registry = ok=%v code=%s, want unknown_tool", res.OK, res.Code)
	}
}

func TestParseDelegateArgsIsStrict(t *testing.T) {
	args, err := ParseDelegateArgs(json.RawMessage(`{"intent":"x","tasks":[{"agent":"explore","task":"t","session":"0193f0c4-0000-7000-8000-000000000000"}]}`))
	if err != nil {
		t.Fatalf("ParseDelegateArgs: %v", err)
	}
	if args.Intent != "x" || len(args.Tasks) != 1 || args.Tasks[0].Agent != "explore" || args.Tasks[0].Session == "" {
		t.Fatalf("args = %+v", args)
	}
	for _, raw := range []string{
		`{"intent":"x","tasks":[{"agent":"explore","task":"t","unknown":true}]}`,
		`{"intent":"x","tasks":[],"unknown":true}`,
		`not json`,
	} {
		if _, err := ParseDelegateArgs(json.RawMessage(raw)); err == nil {
			t.Fatalf("ParseDelegateArgs(%s) accepted an invalid payload", raw)
		}
	}
	// The tool's own validation must reject the same payload.
	registry := NewRegistry(nil, Options{Spawning: &fakeSpawner{agents: []AgentInfo{{Name: "explore"}}}})
	res := registry.Execute(context.Background(), "delegate", json.RawMessage(`{"intent":"x","tasks":[{"agent":"explore","task":"t","unknown":true}]}`))
	if res.OK || res.Code != CodeInvalidArgs {
		t.Fatalf("delegate result = ok=%v code=%s, want invalid_args", res.OK, res.Code)
	}
}

func TestDelegateParseDetailsIgnoresForeignPayloads(t *testing.T) {
	for _, raw := range []string{"", "not json", `{"items":[]}`} {
		if details, ok := ParseDelegateDetails([]byte(raw)); ok {
			t.Fatalf("ParseDelegateDetails(%q) = %+v, want rejected", raw, details)
		}
	}
	details, ok := ParseDelegateDetails([]byte(`{"tasks":null}`))
	if !ok || len(details.Tasks) != 0 {
		t.Fatalf("ParseDelegateDetails(empty tasks) = %+v, %v; want an empty task list", details, ok)
	}
}

// FuzzDelegateArguments asserts the delegate decoder never panics and always
// rejects or normalizes anything outside the schema, including nested arrays
// and duplicate session values.
func FuzzDelegateArguments(f *testing.F) {
	seeds := []string{
		`{"intent":"x","tasks":[{"agent":"explore","task":"t"}]}`,
		`{"intent":"x","tasks":[{"agent":"explore","task":"t","session":"0193f0c4-0000-7000-8000-000000000000"},{"agent":"explore","task":"t","session":"0193f0c4-0000-7000-8000-000000000000"}]}`,
		`{"intent":"x","tasks":[[[[]]]]}`,
		`{"intent":"x","tasks":[{"agent":["explore"],"task":{"nested":true}}]}`,
		`{"intent":"","tasks":[]}`,
		`null`,
	}
	for _, seed := range seeds {
		f.Add(seed)
	}
	spawner := &fakeSpawner{
		agents: []AgentInfo{{Name: "explore"}},
		fn: func(context.Context, Call, []SubagentSpec) SpawnResult {
			return SpawnResult{Reports: []SubagentReport{{Agent: "explore", Status: SubagentCompleted, Text: "ok"}}, Execution: ExecutionSequential}
		},
	}
	registry := NewRegistry(nil, Options{Spawning: spawner})
	f.Fuzz(func(t *testing.T, raw string) {
		res := registry.Execute(context.Background(), "delegate", json.RawMessage(raw))
		if res.OK && res.Code != CodeOK {
			t.Fatalf("ok result with code %s", res.Code)
		}
		if len(res.Details) > maxDelegateDetails {
			t.Fatalf("details are %d bytes, over the cap", len(res.Details))
		}
	})
}
