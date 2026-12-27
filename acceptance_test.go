package aharness_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/eddiectc/aharness"
)

func deterministicTool(name, description string, safe bool) aharness.Tool {
	return aharness.Tool{
		Name:            name,
		Description:     description,
		InputSchema:     json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}},"additionalProperties":false}`),
		ConcurrencySafe: safe,
		Run: func(_ context.Context, call aharness.ToolCall) (aharness.ToolResult, error) {
			return aharness.ToolResult{OK: true, Code: "ok", Output: name + ":ok"}, nil
		},
	}
}

func TestResearchAcceptanceShape(t *testing.T) {
	tools := &aharness.ToolsConfig{
		Disable: []aharness.ToolName{aharness.ToolRunCommand, aharness.ToolEditFile},
		Extra: []aharness.Tool{
			deterministicTool("list_datasets", "List the workspace data sets.", false),
			deterministicTool("read_dataset", "Read one data set.", true),
			deterministicTool("summarize_table", "Summarize one table.", true),
			deterministicTool("validate_report", "Validate one report claim.", false),
		},
		Delegation: &aharness.DelegationConfig{
			Agents: []aharness.AgentDefinition{
				{Name: "data-reader", Description: "Read data.", Prompt: "Read the data and report.", Tools: []aharness.ToolName{"read_file", "search", "read_dataset"}},
				{Name: "summarizer", Description: "Summarize data.", Prompt: "Summarize the data.", Tools: []aharness.ToolName{"read_file", "summarize_table"}},
				{Name: "verifier", Description: "Verify claims.", Prompt: "Verify the report.", Tools: []aharness.ToolName{"read_file", "search"}},
			},
		},
	}
	model := &scriptedModel{responses: []aharness.Response{
		{
			ToolCalls: []aharness.ToolCall{{
				ID:        "list-1",
				Name:      "list_datasets",
				Arguments: json.RawMessage(`{"id":"all"}`),
			}},
			FinishReason: aharness.FinishToolCalls,
			Usage:        aharness.Usage{InputTokens: 4, OutputTokens: 2, Reported: true},
		},
		{Text: "report written", FinishReason: aharness.FinishStop, Usage: aharness.Usage{InputTokens: 6, OutputTokens: 3, Reported: true}},
	}}
	prompt := "You are a data-workspace research agent. Files in, files out. Never use a shell."
	ag, err := aharness.New(context.Background(), aharness.Config{
		Workspace:    t.TempDir(),
		StateDir:     t.TempDir(),
		UserAgent:    "aharness-test/1.0",
		Model:        testModel(model),
		Tools:        tools,
		SystemPrompt: prompt,
		Authorize: func(_ context.Context, req aharness.ToolRequest) error {
			if req.Tool == aharness.ToolRunCommand {
				return &aharness.Deny{Reason: "this host has no shell"}
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = ag.Close() }()
	result, err := ag.Run(context.Background(), "produce the report", aharness.RunOptions{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.Status != aharness.StopCompleted || result.FinalText != "report written" {
		t.Fatalf("result = %+v", result)
	}
	state, err := ag.State()
	if err != nil {
		t.Fatalf("State: %v", err)
	}
	if state.SystemPrompt != prompt {
		t.Fatalf("recorded prompt = %q", state.SystemPrompt)
	}
	enabled := make(map[aharness.ToolName]bool)
	for _, name := range state.Tools {
		enabled[name] = true
	}
	for _, want := range []aharness.ToolName{"read_file", "search", "list_datasets", "read_dataset"} {
		if !enabled[want] {
			t.Fatalf("grant missing %q: %v", want, state.Tools)
		}
	}
	for _, want := range []aharness.ToolName{aharness.ToolRunCommand, aharness.ToolEditFile} {
		if enabled[want] {
			t.Fatalf("disabled tool %q is in the grant", want)
		}
	}
}
