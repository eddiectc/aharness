package aharness_test

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/eddiectc/aharness"
	"github.com/eddiectc/aharness/model"
)

type timedModel struct {
	*scriptedModel
	attempts []time.Time
}

func (m *timedModel) Complete(ctx context.Context, req aharness.Request) (aharness.Response, error) {
	m.attempts = append(m.attempts, time.Now())
	return m.scriptedModel.Complete(ctx, req)
}

func TestModelRetryPolicyAppliesIndependentlyToRootAndChild(t *testing.T) {
	for _, tc := range []struct {
		name   string
		policy aharness.ModelRetryPolicy
		delays []time.Duration
	}{
		{name: "count only", policy: aharness.ModelRetryPolicy{MaxRetries: 1}, delays: []time.Duration{time.Second}},
		{name: "base only", policy: aharness.ModelRetryPolicy{BaseDelay: 10 * time.Millisecond}, delays: []time.Duration{10 * time.Millisecond, 20 * time.Millisecond, 40 * time.Millisecond, 80 * time.Millisecond}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				failure := &model.HTTPError{StatusCode: 503, Status: "503 Service Unavailable"}
				failures := make([]error, 6)
				for i := range failures {
					failures[i] = failure
				}
				child := &timedModel{scriptedModel: &scriptedModel{errs: failures}}
				root := &timedModel{scriptedModel: &scriptedModel{
					responses: []aharness.Response{{
						FinishReason: aharness.FinishToolCalls,
						ToolCalls: []aharness.ToolCall{{ID: "delegate-1", Name: "delegate",
							Arguments: delegateArgs(map[string]string{"agent": "analyst", "task": "read the data"})}},
					}},
					errs: append([]error{nil}, failures...),
				}}
				modelCfg := testModel(root)
				modelCfg.NewCompleter = func(string) aharness.Model { return child }
				ag, err := aharness.New(t.Context(), aharness.Config{
					Workspace: t.TempDir(), StateDir: t.TempDir(), UserAgent: "test", Model: modelCfg,
					ModelRetry: tc.policy,
					Tools: &aharness.ToolsConfig{Delegation: &aharness.DelegationConfig{Agents: []aharness.AgentDefinition{{
						Name: "analyst", Description: "Read-only analyst.", Prompt: "Read the data.",
					}}}},
				})
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				t.Cleanup(func() {
					if err := ag.Close(); err != nil {
						t.Errorf("Close: %v", err)
					}
				})
				result, err := ag.Run(t.Context(), "delegate a task", aharness.RunOptions{})
				if result.Status != aharness.StopProviderError || !errors.Is(err, failure) {
					t.Fatalf("Run = %s, %v; want provider failure", result.Status, err)
				}
				if len(result.Children) != 1 || result.Children[0].Status != aharness.SubagentProviderError {
					t.Fatalf("children = %+v, want one provider failure", result.Children)
				}
				assertRetrySchedule(t, "root", root.attempts[1:], tc.delays)
				assertRetrySchedule(t, "child", child.attempts, tc.delays)
			})
		})
	}
}

func assertRetrySchedule(t *testing.T, who string, attempts []time.Time, delays []time.Duration) {
	t.Helper()
	if len(attempts) != 1+len(delays) {
		t.Fatalf("%s attempts = %d, want %d", who, len(attempts), 1+len(delays))
	}
	for i, delay := range delays {
		if got := attempts[i+1].Sub(attempts[i]); got < delay || got > delay+delay/4 {
			t.Errorf("%s retry %d delay = %v, want %v to %v", who, i+1, got, delay, delay+delay/4)
		}
	}
}

func TestModelRetryPolicyRejectsNegativeFields(t *testing.T) {
	for _, tc := range []struct {
		field  string
		policy aharness.ModelRetryPolicy
	}{
		{field: "ModelRetry.MaxRetries", policy: aharness.ModelRetryPolicy{MaxRetries: -1}},
		{field: "ModelRetry.BaseDelay", policy: aharness.ModelRetryPolicy{BaseDelay: -1}},
	} {
		t.Run(tc.field, func(t *testing.T) {
			ag, err := aharness.New(t.Context(), aharness.Config{
				Workspace: t.TempDir(), StateDir: t.TempDir(), UserAgent: "test",
				Model: testModel(&scriptedModel{}), ModelRetry: tc.policy,
			})
			if ag != nil {
				if err := ag.Close(); err != nil {
					t.Errorf("Close: %v", err)
				}
			}
			if cfgErr, ok := errors.AsType[*aharness.ConfigError](err); !ok || cfgErr.Field != tc.field {
				t.Fatalf("New error = %v, want ConfigError for %s", err, tc.field)
			}
		})
	}
}

func TestModelRetryPolicyOnReopen(t *testing.T) {
	type openFunc func(context.Context, aharness.Config, string) (*aharness.Agent, error)
	for _, tc := range []struct {
		name   string
		open   openFunc
		policy aharness.ModelRetryPolicy
		delays []time.Duration
	}{
		{name: "resume with override", open: aharness.Resume, policy: aharness.ModelRetryPolicy{MaxRetries: 1, BaseDelay: time.Millisecond}, delays: []time.Duration{time.Millisecond}},
		{name: "resume with defaults", open: aharness.Resume, delays: []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second}},
		{name: "fork with override", open: aharness.Fork, policy: aharness.ModelRetryPolicy{MaxRetries: 1, BaseDelay: time.Millisecond}, delays: []time.Duration{time.Millisecond}},
		{name: "fork with defaults", open: aharness.Fork, delays: []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg := aharness.Config{
					Workspace: t.TempDir(), StateDir: t.TempDir(), UserAgent: "test", Model: testModel(&scriptedModel{}),
					ModelRetry: aharness.ModelRetryPolicy{MaxRetries: 2, BaseDelay: 10 * time.Millisecond},
				}
				original, err := aharness.New(t.Context(), cfg)
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				id := original.ID()
				if err := original.Close(); err != nil {
					t.Fatalf("close original: %v", err)
				}
				failure := &model.HTTPError{StatusCode: 503, Status: "503 Service Unavailable"}
				comp := &timedModel{scriptedModel: &scriptedModel{errs: []error{failure, failure, failure, failure, failure}}}
				cfg.ModelRetry = tc.policy
				cfg.Model = testModel(comp)
				ag, err := tc.open(t.Context(), cfg, id)
				if err != nil {
					t.Fatalf("reopen: %v", err)
				}
				t.Cleanup(func() {
					if err := ag.Close(); err != nil {
						t.Errorf("close reopened agent: %v", err)
					}
				})
				result, err := ag.Run(t.Context(), "retry this call", aharness.RunOptions{})
				if result.Status != aharness.StopProviderError || !errors.Is(err, failure) {
					t.Fatalf("Run = %s, %v; want provider failure", result.Status, err)
				}
				assertRetrySchedule(t, "reopened agent", comp.attempts, tc.delays)
			})
		})
	}
}
