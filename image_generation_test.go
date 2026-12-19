package aharness_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/eddiectc/aharness"
)

// imageGenProvider serves one generated PNG and records requests.
func imageGenProvider(t *testing.T, src []byte, requests *atomic.Int32) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests != nil {
			requests.Add(1)
		}
		if r.Method != http.MethodPost || r.URL.Path != "/images/generations" {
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
		if req.Model == "" || req.Prompt == "" || req.ResponseFormat != "b64_json" {
			t.Errorf("provider request = %+v", req)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"data":[{"b64_json":%q}]}`, base64.StdEncoding.EncodeToString(src))
	}))
	t.Cleanup(server.Close)
	return server
}

func TestDefaultGrantDoesNotOfferGenerateImage(t *testing.T) {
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
	if bytes.Contains([]byte(state.SystemPrompt), []byte("generate_image")) {
		t.Errorf("default prompt mentions generate_image without image configuration")
	}
	if slices.Contains(state.Tools, aharness.ToolGenerateImage) {
		t.Errorf("default grant contains generate_image")
	}

	// Disabling the unconfigured builtin is accepted as a known tool name.
	disabled, _, _ := newTestAgent(t, &aharness.ToolsConfig{
		Disable: []aharness.ToolName{aharness.ToolGenerateImage},
	}, &scriptedModel{})
	if _, err := disabled.State(); err != nil {
		t.Fatalf("State with generate_image disabled: %v", err)
	}
}

func TestImageGenerationConfigAddsGenerateImageToGrant(t *testing.T) {
	ag, _, _ := newTestAgent(t, &aharness.ToolsConfig{
		ImageGeneration: &aharness.ImageGenerationConfig{
			Endpoint: "https://example.com/v1",
			Model:    "image-model",
		},
	}, &scriptedModel{})
	state, err := ag.State()
	if err != nil {
		t.Fatalf("State: %v", err)
	}
	if !slices.Contains(state.Tools, aharness.ToolGenerateImage) {
		t.Fatalf("configured Tools = %v, want generate_image", state.Tools)
	}
	if aharness.ToolGenerateImage != "generate_image" {
		t.Errorf("ToolGenerateImage = %q", aharness.ToolGenerateImage)
	}
}

func TestRootGrantCannotNameUnconfiguredGenerateImage(t *testing.T) {
	_, err := aharness.New(context.Background(), aharness.Config{
		Workspace: t.TempDir(),
		StateDir:  t.TempDir(),
		UserAgent: "aharness-test/1.0",
		Model:     testModel(&scriptedModel{}),
		Tools: &aharness.ToolsConfig{
			RootGrant: []aharness.ToolName{aharness.ToolGenerateImage},
		},
	})
	var configErr *aharness.ConfigError
	if !errors.As(err, &configErr) || configErr.Field != "Tools.RootGrant" {
		t.Fatalf("New error = %v, want ConfigError for Tools.RootGrant", err)
	}
}

func TestAgentGeneratesAndViewsImageInSameSession(t *testing.T) {
	src := capturePNG(t, 16, 16)
	var providerRequests atomic.Int32
	server := imageGenProvider(t, src, &providerRequests)
	workspace, stateDir := t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(workspace, "art"), 0o755); err != nil {
		t.Fatalf("mkdir art: %v", err)
	}
	model := &scriptedModel{responses: []aharness.Response{
		{
			ToolCalls: []aharness.ToolCall{{
				ID:        "gen-1",
				Name:      "generate_image",
				Arguments: json.RawMessage(`{"intent":"draw a logo","prompt":"a red logo","path":"art/logo.png"}`),
			}},
			FinishReason: aharness.FinishToolCalls,
			Usage:        aharness.Usage{InputTokens: 1, OutputTokens: 1, Reported: true},
		},
		{
			ToolCalls: []aharness.ToolCall{{
				ID:        "view-1",
				Name:      "read_image",
				Arguments: json.RawMessage(`{"intent":"view the logo","path":"art/logo.png"}`),
			}},
			FinishReason: aharness.FinishToolCalls,
			Usage:        aharness.Usage{InputTokens: 2, OutputTokens: 1, Reported: true},
		},
		{Text: "the logo is ready", FinishReason: aharness.FinishStop, Usage: aharness.Usage{InputTokens: 3, OutputTokens: 2, Reported: true}},
	}}
	ag, err := aharness.New(context.Background(), aharness.Config{
		Workspace: workspace,
		StateDir:  stateDir,
		UserAgent: "aharness-test/1.0",
		Model:     testModel(model),
		Tools: &aharness.ToolsConfig{
			ImageGeneration: &aharness.ImageGenerationConfig{
				Endpoint: server.URL,
				Key:      "image-secret",
				Model:    "image-model",
			},
		},
		Authorize: func(_ context.Context, req aharness.ToolRequest) error {
			if req.Tool == aharness.ToolGenerateImage && req.Path != filepath.Join(workspace, "art", "logo.png") {
				t.Errorf("generate_image policy path = %q, want the output path", req.Path)
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = ag.Close() }()

	result, err := ag.Run(context.Background(), "make a logo", aharness.RunOptions{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.Status != aharness.StopCompleted || providerRequests.Load() != 1 {
		t.Fatalf("result = %+v, provider requests = %d", result, providerRequests.Load())
	}
	results := recordedToolResults(t, stateDir, ag.ID())
	if len(results) != 2 {
		t.Fatalf("recorded tool results = %d, want 2", len(results))
	}
	if results[0].Name != "generate_image" || !results[0].OK || results[0].Code != "ok" {
		t.Fatalf("generate_image result = %+v", results[0])
	}
	if results[1].Name != "read_image" || !results[1].OK || len(results[1].Images) != 1 {
		t.Fatalf("read_image result = %+v, want one image", results[1])
	}
	img := results[1].Images[0]
	if img.MediaType != "image/png" || img.Width != 16 || img.Height != 16 {
		t.Errorf("viewed image = %s %dx%d, want image/png 16x16", img.MediaType, img.Width, img.Height)
	}
	if len(model.requests) != 3 {
		t.Fatalf("model calls = %d, want 3", len(model.requests))
	}
	found := false
	for _, msg := range model.requests[2].Messages {
		if msg.Role == aharness.RoleTool && msg.Name == "read_image" && len(msg.Images) == 1 {
			found = true
		}
	}
	if !found {
		t.Fatal("the model did not receive the generated image through read_image")
	}
}

func TestGenerateImageResumeRequiresProviderConfig(t *testing.T) {
	imageTools := func() *aharness.ToolsConfig {
		return &aharness.ToolsConfig{
			ImageGeneration: &aharness.ImageGenerationConfig{
				Endpoint: "https://example.com/v1",
				Model:    "image-model",
			},
		}
	}
	ag, _, stateDir := newTestAgent(t, imageTools(), &scriptedModel{})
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
		t.Fatalf("Resume without Tools.ImageGeneration error = %v, want ErrToolMismatch", err)
	}

	resumed, err := aharness.Resume(context.Background(), aharness.Config{
		StateDir:  stateDir,
		UserAgent: "aharness-test/1.0",
		Model:     testModel(&scriptedModel{}),
		Tools:     imageTools(),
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
	if slices.Contains(state.Tools, aharness.ToolGenerateImage) {
		t.Fatalf("forked Tools = %v, want generate_image removed", state.Tools)
	}
}

func TestGenerateImageConfigRejectsUnsafeEndpointAndKey(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  *aharness.ImageGenerationConfig
	}{
		{"userinfo endpoint", &aharness.ImageGenerationConfig{Endpoint: "https://user:pass@example.com/v1", Model: "m"}},
		{"query endpoint", &aharness.ImageGenerationConfig{Endpoint: "https://example.com/v1?x=1", Model: "m"}},
		{"control key", &aharness.ImageGenerationConfig{Endpoint: "https://example.com/v1", Model: "m", Key: "bad\nkey"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := aharness.New(context.Background(), aharness.Config{
				Workspace: t.TempDir(),
				StateDir:  t.TempDir(),
				UserAgent: "aharness-test/1.0",
				Model:     testModel(&scriptedModel{}),
				Tools:     &aharness.ToolsConfig{ImageGeneration: tc.cfg},
			})
			var configErr *aharness.ConfigError
			if !errors.As(err, &configErr) {
				t.Fatalf("New error = %v, want ConfigError", err)
			}
		})
	}
}
