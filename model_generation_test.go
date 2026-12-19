package aharness_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/eddiectc/aharness"
)

func rootMinimalGLB() []byte {
	bin := make([]byte, 36)
	for i, v := range []float32{0, 0, 0, 1, 0, 0, 0, 1, 0} {
		binary.LittleEndian.PutUint32(bin[i*4:], math.Float32bits(v))
	}
	doc := []byte(`{"asset":{"version":"2.0"},"scene":0,"scenes":[{"nodes":[0]}],"nodes":[{"mesh":0}],"meshes":[{"primitives":[{"attributes":{"POSITION":0}}]}],"buffers":[{"byteLength":36}],"bufferViews":[{"buffer":0,"byteOffset":0,"byteLength":36,"target":34962}],"accessors":[{"bufferView":0,"componentType":5126,"count":3,"type":"VEC3","min":[0,0,0],"max":[1,1,0]}]}`)
	for len(doc)%4 != 0 {
		doc = append(doc, ' ')
	}
	total := 12 + 8 + len(doc) + 8 + len(bin)
	out := make([]byte, 0, total)
	out = binary.LittleEndian.AppendUint32(out, 0x46546C67)
	out = binary.LittleEndian.AppendUint32(out, 2)
	out = binary.LittleEndian.AppendUint32(out, uint32(total))
	out = binary.LittleEndian.AppendUint32(out, uint32(len(doc)))
	out = binary.LittleEndian.AppendUint32(out, 0x4E4F534A)
	out = append(out, doc...)
	out = binary.LittleEndian.AppendUint32(out, uint32(len(bin)))
	out = binary.LittleEndian.AppendUint32(out, 0x004E4942)
	out = append(out, bin...)
	return out
}

// modelGenProvider serves one generated GLB and records requests.
func modelGenProvider(t *testing.T, glb []byte, requests *atomic.Int32) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests != nil {
			requests.Add(1)
		}
		if r.Method != http.MethodPost || r.URL.Path != "/3d/generations" {
			t.Errorf("provider request = %s %s", r.Method, r.URL.Path)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read provider request: %v", err)
		}
		var req struct {
			Model          string `json:"model"`
			Prompt         string `json:"prompt"`
			ResponseFormat string `json:"response_format"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			t.Errorf("decode provider request: %v", err)
		}
		if req.Model == "" || req.Prompt == "" || req.ResponseFormat != "b64_glb" {
			t.Errorf("provider request = %+v", req)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"data":[{"b64_glb":%q}]}`, base64.StdEncoding.EncodeToString(glb))
	}))
	t.Cleanup(server.Close)
	return server
}

func TestDefaultGrantDoesNotOfferGenerateModel(t *testing.T) {
	ag, _, _ := newTestAgent(t, nil, &scriptedModel{})
	state, err := ag.State()
	if err != nil {
		t.Fatalf("State: %v", err)
	}
	want := []aharness.ToolName{
		aharness.ToolReadFile, aharness.ToolEditFile, aharness.ToolSearch,
		aharness.ToolRunCommand, aharness.ToolWebSearch, aharness.ToolWebFetch,
		aharness.ToolTodo, aharness.ToolReadImage,
	}
	if !slices.Equal(state.Tools, want) {
		t.Fatalf("default Tools = %v, want %v", state.Tools, want)
	}
	if bytes.Contains([]byte(state.SystemPrompt), []byte("generate_model")) {
		t.Errorf("default prompt mentions generate_model without model configuration")
	}
	if slices.Contains(state.Tools, aharness.ToolGenerateModel) {
		t.Errorf("default grant contains generate_model")
	}

	// Disabling the unconfigured builtin is accepted as a known tool name.
	disabled, _, _ := newTestAgent(t, &aharness.ToolsConfig{
		Disable: []aharness.ToolName{aharness.ToolGenerateModel},
	}, &scriptedModel{})
	if _, err := disabled.State(); err != nil {
		t.Fatalf("State with generate_model disabled: %v", err)
	}
}

func TestModelGenerationConfigAddsGenerateModelToGrant(t *testing.T) {
	ag, _, _ := newTestAgent(t, &aharness.ToolsConfig{
		ModelGeneration: &aharness.ModelGenerationConfig{
			Endpoint: "https://example.com/v1",
			Model:    "model-3d",
		},
	}, &scriptedModel{})
	state, err := ag.State()
	if err != nil {
		t.Fatalf("State: %v", err)
	}
	if !slices.Contains(state.Tools, aharness.ToolGenerateModel) {
		t.Fatalf("configured Tools = %v, want generate_model", state.Tools)
	}
	if aharness.ToolGenerateModel != "generate_model" {
		t.Errorf("ToolGenerateModel = %q", aharness.ToolGenerateModel)
	}
}

func TestRootGrantCannotNameUnconfiguredGenerateModel(t *testing.T) {
	_, err := aharness.New(context.Background(), aharness.Config{
		Workspace: t.TempDir(),
		StateDir:  t.TempDir(),
		UserAgent: "aharness-test/1.0",
		Model:     testModel(&scriptedModel{}),
		Tools: &aharness.ToolsConfig{
			RootGrant: []aharness.ToolName{aharness.ToolGenerateModel},
		},
	})
	var configErr *aharness.ConfigError
	if !errors.As(err, &configErr) || configErr.Field != "Tools.RootGrant" {
		t.Fatalf("New error = %v, want ConfigError for Tools.RootGrant", err)
	}
}

func TestAgentGeneratesModelIntoWorkspace(t *testing.T) {
	src := rootMinimalGLB()
	var providerRequests atomic.Int32
	server := modelGenProvider(t, src, &providerRequests)
	workspace, stateDir := t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(workspace, "art"), 0o755); err != nil {
		t.Fatalf("mkdir art: %v", err)
	}
	model := &scriptedModel{responses: []aharness.Response{
		{
			ToolCalls: []aharness.ToolCall{{
				ID:        "gen-1",
				Name:      "generate_model",
				Arguments: json.RawMessage(`{"intent":"make a crate","prompt":"a wooden crate","path":"art/crate.glb"}`),
			}},
			FinishReason: aharness.FinishToolCalls,
			Usage:        aharness.Usage{InputTokens: 1, OutputTokens: 1, Reported: true},
		},
		{Text: "the crate is ready", FinishReason: aharness.FinishStop, Usage: aharness.Usage{InputTokens: 2, OutputTokens: 2, Reported: true}},
	}}
	ag, err := aharness.New(context.Background(), aharness.Config{
		Workspace: workspace,
		StateDir:  stateDir,
		UserAgent: "aharness-test/1.0",
		Model:     testModel(model),
		Tools: &aharness.ToolsConfig{
			ModelGeneration: &aharness.ModelGenerationConfig{
				Endpoint: server.URL,
				Key:      "model-secret",
				Model:    "model-3d",
			},
		},
		Authorize: func(_ context.Context, req aharness.ToolRequest) error {
			if req.Tool == aharness.ToolGenerateModel && req.Path != filepath.Join(workspace, "art", "crate.glb") {
				t.Errorf("generate_model policy path = %q, want the output path", req.Path)
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = ag.Close() }()

	result, err := ag.Run(context.Background(), "make a crate", aharness.RunOptions{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.Status != aharness.StopCompleted || providerRequests.Load() != 1 {
		t.Fatalf("result = %+v, provider requests = %d", result, providerRequests.Load())
	}
	results := recordedToolResults(t, stateDir, ag.ID())
	if len(results) != 1 || results[0].Name != "generate_model" || !results[0].OK || results[0].Code != "ok" {
		t.Fatalf("recorded tool results = %+v, want one ok generate_model result", results)
	}
	saved, err := os.ReadFile(filepath.Join(workspace, "art", "crate.glb"))
	if err != nil {
		t.Fatalf("read saved model: %v", err)
	}
	if !bytes.Equal(saved, src) {
		t.Errorf("saved GLB bytes differ from the provider payload")
	}
	if len(model.requests) != 2 {
		t.Fatalf("model calls = %d, want 2", len(model.requests))
	}
}

func TestGenerateModelResumeRequiresProviderConfig(t *testing.T) {
	modelTools := func() *aharness.ToolsConfig {
		return &aharness.ToolsConfig{
			ModelGeneration: &aharness.ModelGenerationConfig{
				Endpoint: "https://example.com/v1",
				Model:    "model-3d",
			},
		}
	}
	ag, _, stateDir := newTestAgent(t, modelTools(), &scriptedModel{})
	id := ag.ID()
	if err := ag.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	_, err := aharness.Resume(context.Background(), aharness.Config{
		StateDir:  stateDir,
		UserAgent: "aharness-test/1.0",
		Model:     testModel(&scriptedModel{}),
	}, id)
	if !errors.Is(err, aharness.ErrToolMismatch) {
		t.Fatalf("Resume without Tools.ModelGeneration error = %v, want ErrToolMismatch", err)
	}

	resumed, err := aharness.Resume(context.Background(), aharness.Config{
		StateDir:  stateDir,
		UserAgent: "aharness-test/1.0",
		Model:     testModel(&scriptedModel{}),
		Tools:     modelTools(),
	}, id)
	if err != nil {
		t.Fatalf("Resume with matching Tools configuration: %v", err)
	}
	_ = resumed.Close()

	forked, err := aharness.Fork(context.Background(), aharness.Config{
		StateDir:  stateDir,
		UserAgent: "aharness-test/1.0",
		Model:     testModel(&scriptedModel{}),
		Tools:     &aharness.ToolsConfig{},
	}, id)
	if err != nil {
		t.Fatalf("Fork with explicit Tools: %v", err)
	}
	defer func() { _ = forked.Close() }()
	state, err := forked.State()
	if err != nil {
		t.Fatalf("fork State: %v", err)
	}
	if slices.Contains(state.Tools, aharness.ToolGenerateModel) {
		t.Fatalf("forked Tools = %v, want generate_model removed", state.Tools)
	}
}

func TestGenerateModelConfigRejectsUnsafeEndpointAndKey(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  *aharness.ModelGenerationConfig
	}{
		{"userinfo endpoint", &aharness.ModelGenerationConfig{Endpoint: "https://user:pass@example.com/v1", Model: "m"}},
		{"query endpoint", &aharness.ModelGenerationConfig{Endpoint: "https://example.com/v1?x=1", Model: "m"}},
		{"control key", &aharness.ModelGenerationConfig{Endpoint: "https://example.com/v1", Model: "m", Key: "bad\nkey"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := aharness.New(context.Background(), aharness.Config{
				Workspace: t.TempDir(),
				StateDir:  t.TempDir(),
				UserAgent: "aharness-test/1.0",
				Model:     testModel(&scriptedModel{}),
				Tools:     &aharness.ToolsConfig{ModelGeneration: tc.cfg},
			})
			if _, ok := errors.AsType[*aharness.ConfigError](err); !ok {
				t.Fatalf("New error = %v, want ConfigError", err)
			}
		})
	}
}
