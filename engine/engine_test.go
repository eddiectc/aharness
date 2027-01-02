package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/eddiectc/aharness/agent"
	"github.com/eddiectc/aharness/model"
	"github.com/eddiectc/aharness/session"
	"github.com/eddiectc/aharness/tools"
)

type engineModel struct{}

func (engineModel) Complete(context.Context, model.Request) (model.Response, error) {
	return model.Response{Text: "ok", FinishReason: model.FinishStop}, nil
}

func baseSpec(t *testing.T, mode Mode) Spec {
	t.Helper()
	return Spec{
		Workspace:      t.TempDir(),
		StateDir:       t.TempDir(),
		Mode:           mode,
		UserAgent:      "test-host/1.0",
		Provider:       "test",
		Dialect:        "custom",
		Model:          "engine-model",
		Limits:         agent.Limits{MaxContextTokens: 10_000, MaxOutputTokens: 100, SafetyMargin: 1000, MaxInputTokens: 9000, CompactionTarget: 9000},
		Grant:          []string{},
		GrantSet:       true,
		CustomToolsSet: true,
		NewCompleter: func(model.Dialect, string, string) model.Completer {
			return engineModel{}
		},
	}
}

type unavailableCommandRewriter struct{ err error }

func (r unavailableCommandRewriter) Available(context.Context) error { return r.err }

func (unavailableCommandRewriter) Rewrite(context.Context, string, string) (tools.CommandRewrite, error) {
	return tools.CommandRewrite{}, nil
}

func TestOpenRejectsUnavailableCommandRewriter(t *testing.T) {
	want := errors.New("optimizer unavailable")
	spec := baseSpec(t, ModeNew)
	spec.ToolOptions.CommandRewriter = unavailableCommandRewriter{err: want}
	_, err := Open(context.Background(), spec)
	if !errors.Is(err, want) {
		t.Fatalf("Open error = %v, want wrapped rewriter availability error", err)
	}
}

func TestOpenRejectsRewriterWithCustomRegistryFactory(t *testing.T) {
	spec := baseSpec(t, ModeNew)
	spec.ToolOptions.CommandRewriter = unavailableCommandRewriter{err: errors.New("must not check availability")}
	spec.NewRegistry = func(*tools.Workspace, string, string, string) (*tools.Registry, error) {
		t.Error("unexpected registry construction")
		return nil, nil
	}
	_, err := Open(t.Context(), spec)
	var configErr *ConfigError
	if !errors.As(err, &configErr) || configErr.Field != "ToolOptions.CommandRewriter" {
		t.Fatalf("Open error = %v, want a command rewriter configuration error", err)
	}
}

func TestOpenRejectsNegativeMaxConcurrentChildren(t *testing.T) {
	spec := baseSpec(t, ModeNew)
	spec.MaxConcurrentChildren = -1
	_, err := Open(context.Background(), spec)
	if err == nil {
		t.Fatal("Open accepted a negative MaxConcurrentChildren")
	}
	var configErr *ConfigError
	if !errors.As(err, &configErr) || configErr.Field != "MaxConcurrentChildren" {
		t.Fatalf("error = %v, want ConfigError for MaxConcurrentChildren", err)
	}
}

func TestOpenNewPreservesEmptyAndNilGrants(t *testing.T) {
	for _, tc := range []struct {
		name  string
		grant []string
		nil   bool
	}{
		{name: "empty", grant: []string{}},
		{name: "nil", grant: nil, nil: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := baseSpec(t, ModeNew)
			spec.Grant = tc.grant
			host, err := Open(context.Background(), spec)
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer func() { _ = host.Close() }()
			state, err := host.State()
			if err != nil {
				t.Fatalf("State: %v", err)
			}
			if tc.nil {
				if state.Tools != nil {
					t.Fatalf("nil grant recorded as %#v", state.Tools)
				}
			} else {
				if state.Tools == nil || len(state.Tools) != 0 {
					t.Fatalf("empty grant recorded as %#v", state.Tools)
				}
			}
		})
	}
}

func TestPromptTagValidatedBeforeDispatch(t *testing.T) {
	for _, tc := range []struct {
		name string
		tag  string
	}{
		{name: "space", tag: "acode prompt"},
		{name: "newline", tag: "acode\nprompt"},
		{name: "at sign", tag: "acode@prompt"},
		{name: "non ascii", tag: "acodé"},
		{name: "sixty five bytes", tag: strings.Repeat("a", 65)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := baseSpec(t, ModeNew)
			spec.PromptTag = tc.tag
			_, err := Open(context.Background(), spec)
			var configErr *ConfigError
			if !errors.As(err, &configErr) || configErr.Field != "PromptTag" {
				t.Fatalf("Open with PromptTag %q: err = %v, want ConfigError for PromptTag", tc.tag, err)
			}
			if paths, globErr := filepath.Glob(filepath.Join(spec.StateDir, "sessions", "*.jsonl")); globErr != nil || len(paths) != 0 {
				t.Fatalf("invalid tag created session logs %v (err %v)", paths, globErr)
			}
		})
	}

	spec := baseSpec(t, ModeNew)
	spec.PromptTag = "acode/prompt-v1"
	host, err := Open(context.Background(), spec)
	if err != nil {
		t.Fatalf("Open with valid tag: %v", err)
	}
	defer func() { _ = host.Close() }()
	state, err := host.State()
	if err != nil {
		t.Fatalf("State: %v", err)
	}
	if state.PromptTag != "acode/prompt-v1" {
		t.Fatalf("State.PromptTag = %q", state.PromptTag)
	}
	if host.Spec().PromptTag != "acode/prompt-v1" {
		t.Fatalf("Spec.PromptTag = %q", host.Spec().PromptTag)
	}

	// 64 bytes is the inclusive limit.
	long := baseSpec(t, ModeNew)
	long.PromptTag = strings.Repeat("a", 64)
	longHost, err := Open(context.Background(), long)
	if err != nil {
		t.Fatalf("Open with a 64-byte tag: %v", err)
	}
	defer func() { _ = longHost.Close() }()
	if state, stateErr := longHost.State(); stateErr != nil || state.PromptTag != long.PromptTag {
		t.Fatalf("64-byte tag state = %+v (err %v)", state, stateErr)
	}
}

func TestResumeRejectsReadImageOnFrozenToolset(t *testing.T) {
	stateDir := t.TempDir()
	workspace := t.TempDir()
	id := session.NewID()
	store, err := session.Create(stateDir, id)
	if err != nil {
		t.Fatalf("Create session: %v", err)
	}
	start := map[string]any{
		"prompt_version":  agent.PromptVersion,
		"toolset_version": "toolset-v2",
		"workspace":       workspace,
		"state_dir":       stateDir,
		"provider":        "test",
		"dialect":         "custom",
		"model":           "engine-model",
		"tools":           []string{"read_file", "read_image"},
		"limits":          agent.Limits{MaxContextTokens: 10_000, MaxOutputTokens: 100, SafetyMargin: 1000, MaxInputTokens: 9000, CompactionTarget: 9000},
	}
	ev, err := session.NewEvent(session.TypeSessionStart, 0, "", start)
	if err != nil {
		t.Fatalf("build session_start: %v", err)
	}
	if err := store.Append(ev); err != nil {
		t.Fatalf("append session_start: %v", err)
	}
	if err := store.Sync(); err != nil {
		t.Fatalf("sync session_start: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	spec := baseSpec(t, ModeResume)
	spec.StateDir = stateDir
	spec.Workspace = workspace
	spec.SessionID = id
	if _, err := Open(context.Background(), spec); err == nil {
		t.Fatal("Open resumed a toolset-v2 session granted read_image")
	} else if !strings.Contains(err.Error(), "read_image") {
		t.Errorf("error = %v, want it to name read_image", err)
	}
}

func TestForkInstructionsAppendToRenderedPromptForLegacyLog(t *testing.T) {
	stateDir := t.TempDir()
	workspace := t.TempDir()
	id := session.NewID()
	store, err := session.Create(stateDir, id)
	if err != nil {
		t.Fatalf("Create session: %v", err)
	}
	// A log written before system_prompt was recorded: the fork must render the
	// version's prompt and append to that.
	start := map[string]any{
		"prompt_version":  agent.PromptVersion,
		"toolset_version": tools.Version,
		"workspace":       workspace,
		"state_dir":       stateDir,
		"provider":        "test",
		"dialect":         "custom",
		"model":           "engine-model",
		"limits":          agent.Limits{MaxContextTokens: 10_000, MaxOutputTokens: 100, SafetyMargin: 1000, MaxInputTokens: 9000, CompactionTarget: 9000},
	}
	ev, err := session.NewEvent(session.TypeSessionStart, 0, "", start)
	if err != nil {
		t.Fatalf("build session_start: %v", err)
	}
	if err := store.Append(ev); err != nil {
		t.Fatalf("append session_start: %v", err)
	}
	if err := store.Sync(); err != nil {
		t.Fatalf("sync session_start: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	spec := baseSpec(t, ModeFork)
	spec.StateDir = stateDir
	spec.Workspace = workspace
	spec.SessionID = id
	spec.AppendPrompt = "extra rule"
	spec.AppendPromptSet = true
	host, err := Open(context.Background(), spec)
	if err != nil {
		t.Fatalf("Open fork: %v", err)
	}
	defer func() { _ = host.Close() }()
	state, err := host.State()
	if err != nil {
		t.Fatalf("State: %v", err)
	}
	if !strings.HasPrefix(state.SystemPrompt, "You are aharness,") {
		t.Fatalf("fork prompt = %q, want the rendered prompt first", state.SystemPrompt)
	}
	if !strings.Contains(state.SystemPrompt, "extra rule") {
		t.Fatalf("fork prompt = %q, want the appended instructions", state.SystemPrompt)
	}
	if state.ContractOverride == nil || !state.ContractOverride.Prompt {
		t.Fatalf("fork contract override = %+v, want a prompt override", state.ContractOverride)
	}
}

func TestOpenNewRecordsAppendedPrompt(t *testing.T) {
	const hostText = "Workspace rules:\n- Read AGENTS.md before editing."
	spec := baseSpec(t, ModeNew)
	spec.AppendPrompt = hostText
	spec.AppendPromptSet = true
	host, err := Open(context.Background(), spec)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = host.Close() }()
	state, err := host.State()
	if err != nil {
		t.Fatalf("State: %v", err)
	}
	if state.AppendedPrompt != hostText {
		t.Fatalf("State.AppendedPrompt = %q, want %q", state.AppendedPrompt, hostText)
	}
	if !strings.Contains(state.SystemPrompt, hostText) {
		t.Fatalf("recorded prompt lacks the instructions: %q", state.SystemPrompt)
	}
	if !strings.Contains(string(host.Store().Events()[0].Data), `"appended_prompt"`) {
		t.Fatal("session_start JSON omits appended_prompt when set")
	}
}

func TestResumeCarriesAppendedPromptWithoutRewriting(t *testing.T) {
	const hostText = "Workspace rules."
	spec := baseSpec(t, ModeNew)
	spec.AppendPrompt = hostText
	spec.AppendPromptSet = true
	original, err := Open(context.Background(), spec)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	id, stateDir := original.ID(), original.StateDir()
	before := string(original.Store().Events()[0].Data)
	if err := original.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	resumed, err := Open(context.Background(), Spec{
		StateDir:  stateDir,
		Mode:      ModeResume,
		SessionID: id,
		UserAgent: "test-host/1.0",
		NewCompleter: func(model.Dialect, string, string) model.Completer {
			return engineModel{}
		},
	})
	if err != nil {
		t.Fatalf("Open resume: %v", err)
	}
	defer func() { _ = resumed.Close() }()
	state, err := resumed.State()
	if err != nil {
		t.Fatalf("State: %v", err)
	}
	if state.AppendedPrompt != hostText {
		t.Fatalf("resumed AppendedPrompt = %q, want %q", state.AppendedPrompt, hostText)
	}
	events := resumed.Store().Events()
	if len(events) == 0 || string(events[0].Data) != before {
		t.Fatal("resume rewrote session_start")
	}
	count := 0
	for _, ev := range events {
		if ev.Type == session.TypeSessionStart {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("session_start events = %d, want 1", count)
	}
	cfg, err := resumed.runConfig(RunSpec{}, nil, nil, nil)
	if err != nil {
		t.Fatalf("runConfig: %v", err)
	}
	if cfg.AppendedPrompt != hostText {
		t.Fatalf("run config AppendedPrompt = %q, want %q", cfg.AppendedPrompt, hostText)
	}
}

func TestForkCarriesAppendedPrompt(t *testing.T) {
	const hostText = "Workspace rules."
	parentSpec := baseSpec(t, ModeNew)
	parentSpec.AppendPrompt = hostText
	parentSpec.AppendPromptSet = true
	parent, err := Open(context.Background(), parentSpec)
	if err != nil {
		t.Fatalf("Open parent: %v", err)
	}
	parentID, stateDir := parent.ID(), parent.StateDir()
	parentState, err := parent.State()
	if err != nil {
		t.Fatalf("parent State: %v", err)
	}
	if err := parent.Close(); err != nil {
		t.Fatalf("Close parent: %v", err)
	}

	inheritedSpec := baseSpec(t, ModeFork)
	inheritedSpec.StateDir = stateDir
	inheritedSpec.Workspace = ""
	inheritedSpec.SessionID = parentID
	inherited, err := Open(context.Background(), inheritedSpec)
	if err != nil {
		t.Fatalf("Open inherited fork: %v", err)
	}
	state, err := inherited.State()
	if err != nil {
		t.Fatalf("inherited State: %v", err)
	}
	if state.SystemPrompt != parentState.SystemPrompt {
		t.Fatal("a fork without Instructions changed the inherited prompt")
	}
	if state.AppendedPrompt != hostText {
		t.Fatalf("inherited fork AppendedPrompt = %q, want %q", state.AppendedPrompt, hostText)
	}
	if err := inherited.Close(); err != nil {
		t.Fatalf("Close inherited fork: %v", err)
	}

	appendSpec := baseSpec(t, ModeFork)
	appendSpec.StateDir = stateDir
	appendSpec.Workspace = ""
	appendSpec.SessionID = parentID
	appendSpec.AppendPrompt = "additional rule"
	appendSpec.AppendPromptSet = true
	appended, err := Open(context.Background(), appendSpec)
	if err != nil {
		t.Fatalf("Open appended fork: %v", err)
	}
	state, err = appended.State()
	if err != nil {
		t.Fatalf("appended State: %v", err)
	}
	if want := parentState.SystemPrompt + "\n\nadditional rule"; state.SystemPrompt != want {
		t.Fatalf("fork with Instructions prompt = %q, want %q", state.SystemPrompt, want)
	}
	if want := hostText + "\n\nadditional rule"; state.AppendedPrompt != want {
		t.Fatalf("fork with Instructions AppendedPrompt = %q, want %q", state.AppendedPrompt, want)
	}
	if err := appended.Close(); err != nil {
		t.Fatalf("Close appended fork: %v", err)
	}

	explicitSpec := baseSpec(t, ModeFork)
	explicitSpec.StateDir = stateDir
	explicitSpec.Workspace = ""
	explicitSpec.SessionID = parentID
	explicitSpec.SystemPrompt = "host-written contract"
	explicitSpec.SystemPromptSet = true
	explicit, err := Open(context.Background(), explicitSpec)
	if err != nil {
		t.Fatalf("Open explicit fork: %v", err)
	}
	defer func() { _ = explicit.Close() }()
	state, err = explicit.State()
	if err != nil {
		t.Fatalf("explicit State: %v", err)
	}
	if state.SystemPrompt != "host-written contract" || state.AppendedPrompt != "" {
		t.Fatalf("explicit fork state = %+v", state)
	}
}

func TestLegacyLogWithoutAppendedPrompt(t *testing.T) {
	if session.Version != 2 {
		t.Fatalf("session.Version = %d, want 2", session.Version)
	}
	stateDir := t.TempDir()
	workspace := t.TempDir()
	id := session.NewID()
	store, err := session.Create(stateDir, id)
	if err != nil {
		t.Fatalf("Create session: %v", err)
	}
	start := map[string]any{
		"prompt_version":  agent.PromptVersion,
		"toolset_version": tools.Version,
		"workspace":       workspace,
		"state_dir":       stateDir,
		"provider":        "test",
		"dialect":         "custom",
		"model":           "engine-model",
		"limits":          agent.Limits{MaxContextTokens: 10_000, MaxOutputTokens: 100, SafetyMargin: 1000, MaxInputTokens: 9000, CompactionTarget: 9000},
		"system_prompt":   "recorded legacy prompt",
	}
	ev, err := session.NewEvent(session.TypeSessionStart, 0, "", start)
	if err != nil {
		t.Fatalf("build session_start: %v", err)
	}
	if err := store.Append(ev); err != nil {
		t.Fatalf("append session_start: %v", err)
	}
	if err := store.Sync(); err != nil {
		t.Fatalf("sync session_start: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	resumeSpec := baseSpec(t, ModeResume)
	resumeSpec.StateDir = stateDir
	resumeSpec.SessionID = id
	resumeSpec.Workspace = ""
	resumeSpec.Grant = nil
	resumeSpec.GrantSet = false
	resumed, err := Open(context.Background(), resumeSpec)
	if err != nil {
		t.Fatalf("Open resume: %v", err)
	}
	state, err := resumed.State()
	if err != nil {
		t.Fatalf("resume State: %v", err)
	}
	if state.SystemPrompt != "recorded legacy prompt" || state.AppendedPrompt != "" {
		t.Fatalf("legacy resume state = %+v", state)
	}
	if err := resumed.Close(); err != nil {
		t.Fatalf("Close resume: %v", err)
	}

	forkSpec := baseSpec(t, ModeFork)
	forkSpec.StateDir = stateDir
	forkSpec.SessionID = id
	forkSpec.Workspace = ""
	forkSpec.Grant = nil
	forkSpec.GrantSet = false
	forked, err := Open(context.Background(), forkSpec)
	if err != nil {
		t.Fatalf("Open fork: %v", err)
	}
	defer func() { _ = forked.Close() }()
	state, err = forked.State()
	if err != nil {
		t.Fatalf("fork State: %v", err)
	}
	if state.SystemPrompt != "recorded legacy prompt" || state.AppendedPrompt != "" {
		t.Fatalf("legacy fork state = %+v", state)
	}
}

func TestOpenRequiresUserAgentAndFillsToolOptions(t *testing.T) {
	for _, value := range []string{"", "   "} {
		spec := baseSpec(t, ModeNew)
		spec.UserAgent = value
		_, err := Open(context.Background(), spec)
		var configErr *ConfigError
		if !errors.As(err, &configErr) || configErr.Field != "UserAgent" {
			t.Fatalf("Open with UserAgent %q: err = %v, want ConfigError for UserAgent", value, err)
		}
	}

	spec := baseSpec(t, ModeNew)
	spec.UserAgent = "host/1.0"
	host, err := Open(context.Background(), spec)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = host.Close() }()
	if got := host.Spec().ToolOptions.UserAgent; got != "host/1.0" {
		t.Fatalf("ToolOptions.UserAgent = %q, want the host identity", got)
	}

	spec = baseSpec(t, ModeNew)
	spec.UserAgent = "host/1.0"
	spec.ToolOptions.UserAgent = "other/2.0"
	_, err = Open(context.Background(), spec)
	var configErr *ConfigError
	if !errors.As(err, &configErr) || configErr.Field != "ToolOptions.UserAgent" {
		t.Fatalf("mismatched ToolOptions.UserAgent: err = %v, want ConfigError", err)
	}
}

func TestOpenRejectsNegativeMaxTaskBytes(t *testing.T) {
	spec := baseSpec(t, ModeNew)
	spec.ToolOptions.MaxTaskBytes = -1
	_, err := Open(context.Background(), spec)
	var configErr *ConfigError
	if !errors.As(err, &configErr) || configErr.Field != "ToolOptions.MaxTaskBytes" {
		t.Fatalf("Open with negative MaxTaskBytes: err = %v, want ConfigError for ToolOptions.MaxTaskBytes", err)
	}
}

func TestIdentityDefaultsTrimsAndValidates(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
		want string
	}{
		{name: "empty", in: "", want: "aharness"},
		{name: "whitespace only", in: " \t\n ", want: "aharness"},
		{name: "trimmed", in: "  acode  ", want: "acode"},
		{name: "sixty four bytes", in: strings.Repeat("a", 64), want: strings.Repeat("a", 64)},
		{name: "printable non ascii", in: "acode-日本", want: "acode-日本"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := baseSpec(t, ModeNew)
			spec.Identity = tc.in
			host, err := Open(context.Background(), spec)
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer func() { _ = host.Close() }()
			if got := host.Spec().Identity; got != tc.want {
				t.Fatalf("Spec.Identity = %q, want %q", got, tc.want)
			}
			state, err := host.State()
			if err != nil {
				t.Fatalf("State: %v", err)
			}
			wantFirst := fmt.Sprintf("You are %s, a coding harness working in the workspace %q.", tc.want, host.Workspace())
			first, _, _ := strings.Cut(state.SystemPrompt, "\n")
			if first != wantFirst {
				t.Fatalf("recorded prompt first line = %q, want %q", first, wantFirst)
			}
		})
	}

	for _, tc := range []struct {
		name string
		in   string
	}{
		{name: "newline", in: "aco\nde"},
		{name: "carriage return", in: "aco\rde"},
		{name: "tab", in: "aco\tde"},
		{name: "control", in: "aco\x01de"},
		{name: "delete", in: "aco\x7fde"},
		{name: "c1 control", in: "aco\u0085de"},
		{name: "invalid utf8", in: string([]byte{0xff})},
		{name: "too long", in: strings.Repeat("a", 65)},
		{name: "too many bytes not runes", in: strings.Repeat("日", 22)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := baseSpec(t, ModeNew)
			spec.Identity = tc.in
			_, err := Open(context.Background(), spec)
			var configErr *ConfigError
			if !errors.As(err, &configErr) || configErr.Field != "Identity" {
				t.Fatalf("Open with Identity %q: err = %v, want ConfigError for Identity", tc.in, err)
			}
		})
	}
}

func TestNewSessionRecordsCurrentPromptBody(t *testing.T) {
	spec := baseSpec(t, ModeNew)
	host, err := Open(context.Background(), spec)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = host.Close() }()
	state, err := host.State()
	if err != nil {
		t.Fatalf("State: %v", err)
	}
	if state.PromptVersion != agent.PromptVersion || agent.PromptVersion != "prompt-v3" {
		t.Fatalf("recorded prompt version = %q", state.PromptVersion)
	}
	for _, want := range []string{
		"Every tool call receives exactly one result.",
		"If the workspace carries project instructions (AGENTS.md or the file it names)",
		"Run the relevant tests before reporting the change done",
		"when the conclusion must be reached without the context that produced the work",
	} {
		if !strings.Contains(state.SystemPrompt, want) {
			t.Fatalf("recorded v3 prompt lacks %q", want)
		}
	}
	if strings.Contains(state.SystemPrompt, "Run the relevant tests after changing code") {
		t.Fatal("recorded prompt still carries the frozen v2 test rule")
	}
}

func TestCleanupWorkRemovesAndBuildRunnerRecreates(t *testing.T) {
	spec := baseSpec(t, ModeNew)
	host, err := Open(context.Background(), spec)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = host.Close() }()
	if _, err := host.BuildRunner(RunSpec{}, nil, nil, nil); err != nil {
		t.Fatalf("BuildRunner: %v", err)
	}
	workDir := host.WorkDir()
	expected := filepath.Join(host.StateDir(), "work", host.ID())
	if workDir != expected {
		t.Fatalf("WorkDir = %q, want %q", workDir, expected)
	}
	if _, err := os.Stat(filepath.Join(workDir, "tmp")); err != nil {
		t.Fatalf("tmp dir missing: %v", err)
	}
	// A child command may leave a read-only directory with contents behind.
	readOnly := filepath.Join(workDir, "locked")
	if err := os.MkdirAll(filepath.Join(readOnly, "nested"), 0o700); err != nil {
		t.Fatalf("mkdir read-only: %v", err)
	}
	if err := os.WriteFile(filepath.Join(readOnly, "nested", "file"), []byte("x"), 0o600); err != nil {
		t.Fatalf("write read-only file: %v", err)
	}
	if err := os.Chmod(readOnly, 0o500); err != nil {
		t.Fatalf("chmod read-only: %v", err)
	}
	if err := host.CleanupWork(); err != nil {
		t.Fatalf("CleanupWork: %v", err)
	}
	if _, err := os.Stat(workDir); !os.IsNotExist(err) {
		t.Fatalf("work dir still exists: %v", err)
	}
	if _, err := host.BuildRunner(RunSpec{}, nil, nil, nil); err != nil {
		t.Fatalf("BuildRunner after cleanup: %v", err)
	}
	if _, err := os.Stat(filepath.Join(workDir, "tmp")); err != nil {
		t.Fatalf("tmp dir was not recreated: %v", err)
	}
	if err := host.CleanupWork(); err != nil {
		t.Fatalf("second CleanupWork: %v", err)
	}
}

func TestHostReadSurface(t *testing.T) {
	spec := baseSpec(t, ModeNew)
	host, err := Open(context.Background(), spec)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = host.Close() }()
	todoDetails := json.RawMessage(`{"items":[{"content":"one","status":"pending"}]}`)
	events := []struct {
		typ     session.EventType
		role    string
		payload any
	}{
		{session.TypeUserMessage, "user", map[string]string{"text": "hello", "source": "task"}},
		{session.TypeToolResult, "tool", map[string]any{
			"call_id": "call-1", "name": "todo", "ok": true, "code": "ok", "details": todoDetails,
		}},
	}
	for _, item := range events {
		ev, err := session.NewEvent(item.typ, 1, item.role, item.payload)
		if err != nil {
			t.Fatalf("NewEvent: %v", err)
		}
		if err := host.Store().Append(ev); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}
	history, err := host.History()
	if err != nil {
		t.Fatalf("History: %v", err)
	}
	if len(history) == 0 || history[0].Text != "hello" {
		t.Fatalf("history = %+v", history)
	}
	todo := host.Todo()
	if len(todo) != 1 || todo[0].Content != "one" || todo[0].Status != "pending" {
		t.Fatalf("todo = %+v", todo)
	}
	if got, want := host.LastSeq(), host.Store().LastSeq(); got != want {
		t.Fatalf("LastSeq = %d, want %d", got, want)
	}
	if err := host.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := host.History(); err == nil {
		t.Fatal("History after Close succeeded")
	}
}

func TestListSummariesFiltersAndReadsHeads(t *testing.T) {
	parentSpec := baseSpec(t, ModeNew)
	parent, err := Open(context.Background(), parentSpec)
	if err != nil {
		t.Fatalf("Open parent: %v", err)
	}
	parentID := parent.ID()
	stateDir := parent.StateDir()
	workspace := parent.Workspace()
	ev, err := session.NewEvent(session.TypeUserMessage, 0, "user", map[string]string{"text": "first message", "source": "task"})
	if err != nil {
		t.Fatalf("NewEvent: %v", err)
	}
	if err := parent.Store().Append(ev); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err := parent.Close(); err != nil {
		t.Fatalf("Close parent: %v", err)
	}
	forkSpec := baseSpec(t, ModeFork)
	forkSpec.StateDir = stateDir
	forkSpec.Workspace = workspace
	forkSpec.SessionID = parentID
	fork, err := Open(context.Background(), forkSpec)
	if err != nil {
		t.Fatalf("Open fork: %v", err)
	}
	forkID := fork.ID()
	if err := fork.Close(); err != nil {
		t.Fatalf("Close fork: %v", err)
	}

	roots, err := ListSummaries(context.Background(), stateDir, ListOptions{})
	if err != nil {
		t.Fatalf("ListSummaries roots: %v", err)
	}
	if len(roots) != 1 || roots[0].ID != parentID {
		t.Fatalf("root summaries = %+v", roots)
	}
	root := roots[0]
	if root.Workspace != workspace || root.Model != "engine-model" || root.FirstMessage != "first message" || root.ParentSession != "" {
		t.Fatalf("root summary = %+v", root)
	}
	if root.CreatedAt.IsZero() || root.UpdatedAt.IsZero() {
		t.Fatalf("summary timestamps = %v / %v", root.CreatedAt, root.UpdatedAt)
	}

	all, err := ListSummaries(context.Background(), stateDir, ListOptions{IncludeChildren: true, Workspace: workspace})
	if err != nil {
		t.Fatalf("ListSummaries all: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("all summaries = %+v", all)
	}
	var child *Summary
	for i := range all {
		if all[i].ID == forkID {
			child = &all[i]
		}
	}
	if child == nil || child.ParentSession != parentID {
		t.Fatalf("child summary = %+v", child)
	}
	if got, err := ListSummaries(context.Background(), stateDir, ListOptions{Workspace: "/other/workspace"}); err != nil || len(got) != 0 {
		t.Fatalf("workspace filter = %+v, %v", got, err)
	}
	if got, err := ListSummaries(context.Background(), stateDir, ListOptions{IncludeChildren: true, Limit: 1}); err != nil || len(got) != 1 {
		t.Fatalf("limit = %+v, %v", got, err)
	}

	// A corrupt tail is outside the head read, so MaxEvents still succeeds
	// while a full snapshot skips the log.
	file, err := os.OpenFile(filepath.Join(stateDir, "sessions", parentID+".jsonl"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open parent log: %v", err)
	}
	if _, err := file.WriteString("{not-json\n{\"more\":true}\n"); err != nil {
		t.Fatalf("write corrupt tail: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("close parent log: %v", err)
	}
	head, err := ListSummaries(context.Background(), stateDir, ListOptions{MaxEvents: 1})
	if err != nil || len(head) != 1 || head[0].ID != parentID {
		t.Fatalf("head summaries = %+v, %v", head, err)
	}
	full, err := ListSummaries(context.Background(), stateDir, ListOptions{})
	if err != nil || len(full) != 0 {
		t.Fatalf("full summaries = %+v, %v; want the corrupt log skipped", full, err)
	}
}

func TestDisplayStopsAtRunFinished(t *testing.T) {
	spec := baseSpec(t, ModeNew)
	host, err := Open(context.Background(), spec)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = host.Close() }()
	var (
		mu       sync.Mutex
		kinds    []string
		returned bool
	)
	display := func(ev agent.DisplayEvent) error {
		mu.Lock()
		defer mu.Unlock()
		if returned {
			t.Errorf("display event %T after Run returned", ev)
		}
		kinds = append(kinds, fmt.Sprintf("%T", ev))
		return nil
	}
	runner, err := host.BuildRunner(RunSpec{}, display, nil, nil)
	if err != nil {
		t.Fatalf("BuildRunner: %v", err)
	}
	if _, err := runner.Run(context.Background(), agent.RunOptions{Task: "work", TaskSet: true}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	mu.Lock()
	returned = true
	last := kinds[len(kinds)-1]
	mu.Unlock()
	if last != "agent.RunFinished" {
		t.Fatalf("last display event = %s, want agent.RunFinished", last)
	}
}

// TestInheritedOutputBudgetOverride covers the published rule for Resume and
// Fork: the recorded output budget is inherited only when no explicit limits
// are supplied, an explicit zero clears it, and a negative value is a
// configuration error.
func TestInheritedOutputBudgetOverride(t *testing.T) {
	newHost, err := Open(context.Background(), baseSpec(t, ModeNew))
	if err != nil {
		t.Fatalf("Open new: %v", err)
	}
	sessionID := newHost.ID()
	stateDir := newHost.StateDir()
	workspace := newHost.Workspace()
	if err := newHost.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	for _, mode := range []struct {
		name string
		mode Mode
	}{
		{name: "resume", mode: ModeResume},
		{name: "fork", mode: ModeFork},
	} {
		for _, tc := range []struct {
			name       string
			limits     agent.Limits
			wantErr    bool
			wantOutput int
			wantInput  int
		}{
			{name: "no override inherits", wantOutput: 100, wantInput: 9000},
			{name: "explicit override clears with zero", limits: agent.Limits{MaxContextTokens: 8_000}, wantInput: 7000},
			{name: "positive override replaces", limits: agent.Limits{MaxOutputTokens: 250}, wantOutput: 250, wantInput: 9000},
			{name: "negative override is rejected", limits: agent.Limits{MaxOutputTokens: -1}, wantErr: true},
		} {
			t.Run(mode.name+"/"+tc.name, func(t *testing.T) {
				spec := baseSpec(t, mode.mode)
				spec.StateDir = stateDir
				spec.Workspace = workspace
				spec.SessionID = sessionID
				spec.Model = ""
				spec.Limits = tc.limits
				host, err := Open(context.Background(), spec)
				if tc.wantErr {
					if host != nil {
						_ = host.Close()
					}
					var configErr *ConfigError
					if !errors.As(err, &configErr) || configErr.Field != "Limits.MaxOutputTokens" {
						t.Fatalf("Open %s error = %v, want ConfigError for Limits.MaxOutputTokens", mode.name, err)
					}
					return
				}
				if err != nil {
					t.Fatalf("Open %s: %v", mode.name, err)
				}
				defer func() { _ = host.Close() }()
				got := host.Spec().Limits
				if got.MaxOutputTokens != tc.wantOutput {
					t.Errorf("%s MaxOutputTokens = %d, want %d", mode.name, got.MaxOutputTokens, tc.wantOutput)
				}
				if got.MaxInputTokens != tc.wantInput {
					t.Errorf("%s MaxInputTokens = %d, want %d", mode.name, got.MaxInputTokens, tc.wantInput)
				}
			})
		}
	}
}

func TestOpenNewRejectsNegativeOutputBudget(t *testing.T) {
	spec := baseSpec(t, ModeNew)
	spec.Limits.MaxOutputTokens = -1
	_, err := Open(context.Background(), spec)
	var configErr *ConfigError
	if !errors.As(err, &configErr) || configErr.Field != "Limits.MaxOutputTokens" {
		t.Fatalf("Open error = %v, want ConfigError for Limits.MaxOutputTokens", err)
	}
}

func TestRunConfigRejectsNegativeOutputBudget(t *testing.T) {
	host, err := Open(context.Background(), baseSpec(t, ModeNew))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = host.Close() }()
	_, err = host.runConfig(RunSpec{
		Model:   "other-model",
		Dialect: "custom",
		Limits:  agent.Limits{MaxContextTokens: 8_000, MaxInputTokens: 7_000, MaxOutputTokens: -1},
	}, nil, nil, nil)
	var configErr *ConfigError
	if !errors.As(err, &configErr) || configErr.Field != "Limits.MaxOutputTokens" {
		t.Fatalf("runConfig error = %v, want ConfigError for Limits.MaxOutputTokens", err)
	}
}

func TestResumeInheritsModelAndLimits(t *testing.T) {
	spec := baseSpec(t, ModeNew)
	host, err := Open(context.Background(), spec)
	if err != nil {
		t.Fatalf("Open new: %v", err)
	}
	sessionID := host.ID()
	stateDir := host.StateDir()
	if err := host.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	resumed, err := Open(context.Background(), Spec{
		StateDir:  stateDir,
		Mode:      ModeResume,
		SessionID: sessionID,
		UserAgent: "test-host/1.0",
		NewCompleter: func(model.Dialect, string, string) model.Completer {
			return engineModel{}
		},
	})
	if err != nil {
		t.Fatalf("Open resume: %v", err)
	}
	defer func() { _ = resumed.Close() }()
	got := resumed.Spec()
	if got.Model != "engine-model" || got.Limits.MaxContextTokens != 10_000 {
		t.Fatalf("resumed spec = %+v", got)
	}
	if got.Grant == nil || len(got.Grant) != 0 {
		t.Fatalf("resumed grant = %#v, want explicit empty", got.Grant)
	}
}

func TestBuildRunnerCreatesAndCloseRemovesWorkDir(t *testing.T) {
	spec := baseSpec(t, ModeNew)
	host, err := Open(context.Background(), spec)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	workDir := host.workDir
	if _, err := host.BuildRunner(RunSpec{}, nil, nil, nil); err != nil {
		t.Fatalf("BuildRunner: %v", err)
	}
	if info, err := os.Stat(host.tmpDir); err != nil || !info.IsDir() {
		t.Fatalf("tmp dir missing: %v", err)
	}
	if err := host.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(workDir); !os.IsNotExist(err) {
		t.Fatalf("work dir still exists after Close: %v", err)
	}
}

// delegateScriptModel calls the delegate tool once, then answers.
type delegateScriptModel struct {
	mu    sync.Mutex
	calls int
}

func (m *delegateScriptModel) Complete(context.Context, model.Request) (model.Response, error) {
	m.mu.Lock()
	m.calls++
	call := m.calls
	m.mu.Unlock()
	if call > 1 {
		return model.Response{Text: "parent done", FinishReason: model.FinishStop,
			Usage: model.Usage{InputTokens: 1, OutputTokens: 1, Reported: true}}, nil
	}
	return model.Response{
		ToolCalls: []model.ToolCall{{
			ID:        "delegate-1",
			Name:      "delegate",
			Arguments: json.RawMessage(`{"intent":"look","tasks":[{"agent":"reader","task":"read it"}]}`),
		}},
		FinishReason: model.FinishToolCalls,
		Usage:        model.Usage{InputTokens: 1, OutputTokens: 1, Reported: true},
	}, nil
}

func TestBuildRunnerWiresChildObservation(t *testing.T) {
	spec := baseSpec(t, ModeNew)
	spec.Grant = []string{"delegate", "read_file"}
	spec.Definitions = []agent.AgentDefinition{{
		Name:        "reader",
		Description: "Test-only reader.",
		Prompt:      "Read the assigned input.\n",
		Tools:       []string{"read_file"},
	}}
	spec.NewChildCompleter = func(agent.AgentDefinition, agent.ModelResolution, string) model.Completer {
		return engineModel{}
	}
	var (
		mu            sync.Mutex
		observations  []agent.ChildObservation
		sinkEvents    int
		operationHook int
	)
	spec.ObserveChild = func(observation agent.ChildObservation) agent.ChildSink {
		mu.Lock()
		observations = append(observations, observation)
		mu.Unlock()
		return func(agent.DisplayEvent) error {
			mu.Lock()
			sinkEvents++
			mu.Unlock()
			return nil
		}
	}
	host, err := Open(context.Background(), spec)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = host.Close() }()

	runOnce := func(run RunSpec) {
		t.Helper()
		run.NewCompleter = func(model.Dialect, string, string) model.Completer { return &delegateScriptModel{} }
		runner, err := host.BuildRunner(run, nil, nil, nil)
		if err != nil {
			t.Fatalf("BuildRunner: %v", err)
		}
		if _, err := runner.Run(context.Background(), agent.RunOptions{Task: "delegate", TaskSet: true}); err != nil {
			t.Fatalf("Run: %v", err)
		}
	}

	runOnce(RunSpec{})
	mu.Lock()
	if len(observations) != 1 {
		mu.Unlock()
		t.Fatalf("registrations = %d, want one per child", len(observations))
	}
	observation := observations[0]
	gotEvents := sinkEvents
	mu.Unlock()
	if observation.Agent != "reader" || observation.Session == "" || observation.CallID != "delegate-1" {
		t.Fatalf("observation = %+v", observation)
	}
	if gotEvents == 0 {
		t.Fatal("the child sink received no events")
	}

	// A per-run hook replaces the construction hook.
	runOnce(RunSpec{ObserveChild: func(agent.ChildObservation) agent.ChildSink {
		mu.Lock()
		operationHook++
		mu.Unlock()
		return nil
	}})
	mu.Lock()
	defer mu.Unlock()
	if operationHook != 1 {
		t.Fatalf("per-run registrations = %d, want 1", operationHook)
	}
	if len(observations) != 1 {
		t.Fatalf("construction registrations = %d, want the per-run hook to win", len(observations))
	}
}

// sizedDelegateModel calls delegate once with a task of a fixed byte size,
// then answers.
type sizedDelegateModel struct {
	mu    sync.Mutex
	calls int
	task  string
}

func (m *sizedDelegateModel) Complete(context.Context, model.Request) (model.Response, error) {
	m.mu.Lock()
	m.calls++
	call := m.calls
	m.mu.Unlock()
	usage := model.Usage{InputTokens: 1, OutputTokens: 1, Reported: true}
	if call > 1 {
		return model.Response{Text: "parent done", FinishReason: model.FinishStop, Usage: usage}, nil
	}
	args, _ := json.Marshal(map[string]any{
		"intent": "look",
		"tasks":  []map[string]string{{"agent": "reader", "task": m.task}},
	})
	return model.Response{
		ToolCalls: []model.ToolCall{{
			ID:        "delegate-1",
			Name:      "delegate",
			Arguments: args,
		}},
		FinishReason: model.FinishToolCalls,
		Usage:        usage,
	}, nil
}

// taskCountDelegateModel calls delegate once with a fixed task count, then
// answers.
type taskCountDelegateModel struct {
	mu    sync.Mutex
	calls int
	tasks int
}

func (m *taskCountDelegateModel) Complete(context.Context, model.Request) (model.Response, error) {
	m.mu.Lock()
	m.calls++
	call := m.calls
	m.mu.Unlock()
	usage := model.Usage{InputTokens: 1, OutputTokens: 1, Reported: true}
	if call > 1 {
		return model.Response{Text: "parent done", FinishReason: model.FinishStop, Usage: usage}, nil
	}
	tasks := make([]map[string]string, m.tasks)
	for i := range tasks {
		tasks[i] = map[string]string{"agent": "reader", "task": "read it"}
	}
	args, _ := json.Marshal(map[string]any{"intent": "look", "tasks": tasks})
	return model.Response{
		ToolCalls: []model.ToolCall{{
			ID:        "delegate-1",
			Name:      "delegate",
			Arguments: args,
		}},
		FinishReason: model.FinishToolCalls,
		Usage:        usage,
	}, nil
}

// TestBuildRunnerDelegateCapFollowsRecordedToolset pins the engine seam: the
// registry enforces the task cap of the recorded toolset version.
func TestBuildRunnerDelegateCapFollowsRecordedToolset(t *testing.T) {
	tests := []struct {
		name         string
		version      string
		tasks        int
		wantChildren int
	}{
		{name: "toolset-v5 admits four", version: "toolset-v5", tasks: 4, wantChildren: 4},
		{name: "toolset-v5 rejects five", version: "toolset-v5", tasks: 5, wantChildren: 0},
		{name: "current admits eight", version: tools.Version, tasks: 8, wantChildren: 8},
		{name: "current rejects nine", version: tools.Version, tasks: 9, wantChildren: 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			spec := baseSpec(t, ModeNew)
			spec.ToolsetVersion = tc.version
			spec.Grant = []string{"delegate", "read_file"}
			spec.Definitions = []agent.AgentDefinition{{
				Name:        "reader",
				Description: "Test-only reader.",
				Prompt:      "Read the assigned input.\n",
				Tools:       []string{"read_file"},
			}}
			var mu sync.Mutex
			children := 0
			spec.NewChildCompleter = func(agent.AgentDefinition, agent.ModelResolution, string) model.Completer {
				mu.Lock()
				children++
				mu.Unlock()
				return engineModel{}
			}
			host, err := Open(context.Background(), spec)
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer func() { _ = host.Close() }()
			if got := host.Spec().ToolsetVersion; got != tc.version {
				t.Fatalf("host toolset version = %q, want %q", got, tc.version)
			}
			run := RunSpec{NewCompleter: func(model.Dialect, string, string) model.Completer {
				return &taskCountDelegateModel{tasks: tc.tasks}
			}}
			runner, err := host.BuildRunner(run, nil, nil, nil)
			if err != nil {
				t.Fatalf("BuildRunner: %v", err)
			}
			if _, err := runner.Run(context.Background(), agent.RunOptions{Task: "delegate", TaskSet: true}); err != nil {
				t.Fatalf("Run: %v", err)
			}
			mu.Lock()
			got := children
			mu.Unlock()
			if got != tc.wantChildren {
				t.Fatalf("children started = %d, want %d", got, tc.wantChildren)
			}
		})
	}
}

// TestBuildRunnerThreadsToolOptionsMaxTaskBytes pins the engine-direct seam:
// a host that sets Spec.ToolOptions.MaxTaskBytes without a registry factory
// gets the configured delegated-task cap in the registry BuildRunner builds.
func TestBuildRunnerThreadsToolOptionsMaxTaskBytes(t *testing.T) {
	const limit = 20 << 10
	tests := []struct {
		name         string
		taskBytes    int
		wantChildren int
	}{
		{name: "admits a task at the configured limit", taskBytes: limit, wantChildren: 1},
		{name: "rejects a task over the configured limit", taskBytes: limit + 1, wantChildren: 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			spec := baseSpec(t, ModeNew)
			spec.Limits = agent.Limits{MaxContextTokens: 100_000, MaxOutputTokens: 100_000, SafetyMargin: 1000, MaxInputTokens: 90_000, CompactionTarget: 90_000}
			spec.Grant = []string{"delegate", "read_file"}
			spec.Definitions = []agent.AgentDefinition{{
				Name:        "reader",
				Description: "Test-only reader.",
				Prompt:      "Read the assigned input.\n",
				Tools:       []string{"read_file"},
			}}
			spec.ToolOptions.MaxTaskBytes = limit
			var mu sync.Mutex
			children := 0
			spec.NewChildCompleter = func(agent.AgentDefinition, agent.ModelResolution, string) model.Completer {
				mu.Lock()
				children++
				mu.Unlock()
				return engineModel{}
			}
			host, err := Open(context.Background(), spec)
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer func() { _ = host.Close() }()
			run := RunSpec{NewCompleter: func(model.Dialect, string, string) model.Completer {
				return &sizedDelegateModel{task: strings.Repeat("a", tc.taskBytes)}
			}}
			runner, err := host.BuildRunner(run, nil, nil, nil)
			if err != nil {
				t.Fatalf("BuildRunner: %v", err)
			}
			if _, err := runner.Run(context.Background(), agent.RunOptions{Task: "delegate", TaskSet: true}); err != nil {
				t.Fatalf("Run: %v", err)
			}
			mu.Lock()
			got := children
			mu.Unlock()
			if got != tc.wantChildren {
				t.Fatalf("children started = %d, want %d", got, tc.wantChildren)
			}
		})
	}
}
