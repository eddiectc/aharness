package aharness_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eddiectc/aharness"
)

const catalogFixture = `{
  "testprovider": {
    "npm": "@ai-sdk/openai-compatible",
    "api": "https://opencode.ai/test/v1",
    "models": {
      "m1": {
        "name": "Model One",
        "tool_call": true,
        "limit": {"context": 1000, "input": 900, "output": 100},
        "modalities": {"output": ["text"]},
        "reasoning": true,
        "reasoning_options": [{"type": "effort", "values": ["low", "high"]}],
        "cost": {"input": 1.5, "output": 3.0},
        "provider": {"npm": "@ai-sdk/openai-compatible"}
      },
      "m2": {
        "name": "No Tools",
        "tool_call": false,
        "limit": {"context": 1000},
        "modalities": {"output": ["text"]},
        "provider": {"npm": "@ai-sdk/openai-compatible"}
      }
    }
  }
}`

func catalogServer(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got, want := r.Header.Get("User-Agent"), "aharness-test/1.0"; got != want {
			t.Errorf("catalog User-Agent = %q, want %q", got, want)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, catalogFixture)
	}))
	t.Cleanup(server.Close)
	return server
}

func TestListModelsAndDiscoverModel(t *testing.T) {
	server := catalogServer(t)
	cfg := aharness.CatalogConfig{
		URL:       server.URL,
		StateDir:  t.TempDir(),
		UserAgent: "aharness-test/1.0",
	}
	listing, err := aharness.ListModels(context.Background(), cfg, "testprovider")
	if err != nil {
		t.Fatalf("ListModels: %v", err)
	}
	if listing.Provider != "testprovider" || len(listing.Models) != 2 {
		t.Fatalf("listing = %+v", listing)
	}
	var usable, unavailable *aharness.CatalogModel
	for i := range listing.Models {
		switch listing.Models[i].ID {
		case "m1":
			usable = &listing.Models[i]
		case "m2":
			unavailable = &listing.Models[i]
		}
	}
	if usable == nil || !usable.ToolCall || usable.ContextWindow != 1000 || usable.MaxOutputTokens != 100 {
		t.Fatalf("usable entry = %+v", usable)
	}
	if !usable.Pricing.Available {
		t.Fatalf("usable pricing = %+v", usable.Pricing)
	}
	if len(usable.ThinkingEfforts) != 2 {
		t.Fatalf("usable efforts = %v", usable.ThinkingEfforts)
	}
	if unavailable == nil || unavailable.Unavailable == "" {
		t.Fatalf("unavailable entry = %+v", unavailable)
	}

	model, err := aharness.DiscoverModel(context.Background(), aharness.DiscoverModelOptions{
		Catalog:  cfg,
		Provider: "testprovider",
		Model:    "m1",
		APIKey:   "secret",
		BaseURL:  server.URL + "/v1",
	})
	if err != nil {
		t.Fatalf("DiscoverModel: %v", err)
	}
	if model.Spec.ID != "m1" || model.Spec.Dialect != aharness.DialectChat || model.Spec.BaseURL != server.URL+"/v1" {
		t.Fatalf("discovered model = %+v", model.Spec)
	}
	if model.Completer == nil {
		t.Fatal("discovered model has no completer")
	}
	if _, err := aharness.DiscoverModel(context.Background(), aharness.DiscoverModelOptions{
		Catalog:  cfg,
		Provider: "testprovider",
		Model:    "m2",
	}); err == nil {
		t.Fatal("DiscoverModel accepted an unusable entry")
	}
}

const geminiCatalogFixture = `{
  "testprovider": {
    "npm": "@ai-sdk/openai-compatible",
    "api": "https://opencode.ai/inference/go/openai/v1",
    "models": {
      "gemini-4-argon": {
        "name": "Gemini 4 Argon",
        "tool_call": true,
        "limit": {"context": 1048576, "output": 65536},
        "modalities": {"output": ["text"]},
        "reasoning": true,
        "reasoning_options": [{"type": "effort", "values": ["low", "medium", "high"]}],
        "provider": {
          "npm": "@ai-sdk/google",
          "api": "https://opencode.ai/inference/go/google/v1beta"
        }
      }
    }
  }
}`

func TestDiscoverGeminiModelRoute(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/api.json") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, geminiCatalogFixture)
	}))
	defer server.Close()

	discovered, err := aharness.DiscoverModel(context.Background(), aharness.DiscoverModelOptions{
		Catalog: aharness.CatalogConfig{
			URL:        server.URL + "/api.json",
			StateDir:   t.TempDir(),
			HTTPClient: server.Client(),
			UserAgent:  "aharness-test/1.0",
		},
		Provider: "testprovider",
		Model:    "gemini-4-argon",
	})
	if err != nil {
		t.Fatalf("DiscoverModel: %v", err)
	}
	wantBaseURL := "https://opencode.ai/inference/go/google/v1beta/models/gemini-4-argon"
	if discovered.Spec.Dialect != aharness.DialectGemini || discovered.Spec.BaseURL != wantBaseURL {
		t.Fatalf("discovered spec = %+v, want dialect gemini and base URL %q", discovered.Spec, wantBaseURL)
	}
}

func TestDiscoverGeminiModelBaseURLOverrideRuns(t *testing.T) {
	var sawAuth, sawUserAgent, sawPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/api.json"):
			_, _ = fmt.Fprint(w, geminiCatalogFixture)
		case r.URL.Path == "/v1beta/models/gemini-4-argon:generateContent":
			sawAuth = r.Header.Get("Authorization")
			sawUserAgent = r.Header.Get("User-Agent")
			sawPath = r.URL.Path
			_, _ = fmt.Fprint(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"gemini hello"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	discovered, err := aharness.DiscoverModel(context.Background(), aharness.DiscoverModelOptions{
		Catalog: aharness.CatalogConfig{
			URL:        server.URL + "/api.json",
			StateDir:   t.TempDir(),
			HTTPClient: server.Client(),
			UserAgent:  "aharness-test/1.0",
		},
		Provider:   "testprovider",
		Model:      "gemini-4-argon",
		APIKey:     "token-gemini",
		BaseURL:    server.URL + "/v1beta/models/gemini-4-argon",
		HTTPClient: server.Client(),
	})
	if err != nil {
		t.Fatalf("DiscoverModel: %v", err)
	}
	if discovered.Spec.Dialect != aharness.DialectGemini {
		t.Fatalf("dialect = %q, want gemini", discovered.Spec.Dialect)
	}
	ag, err := aharness.New(context.Background(), aharness.Config{
		Workspace: t.TempDir(),
		StateDir:  t.TempDir(),
		UserAgent: "aharness-test/1.0",
		Model:     discovered,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = ag.Close() }()
	result, err := ag.Run(context.Background(), "hello", aharness.RunOptions{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.Status != aharness.StopCompleted || result.FinalText != "gemini hello" {
		t.Fatalf("result = %+v", result)
	}
	if sawPath != "/v1beta/models/gemini-4-argon:generateContent" {
		t.Errorf("request path = %q, want the explicit BaseURL route", sawPath)
	}
	if sawAuth != "Bearer token-gemini" {
		t.Errorf("Authorization = %q, want bearer token", sawAuth)
	}
	if sawUserAgent != "aharness-test/1.0" {
		t.Errorf("User-Agent = %q, want aharness-test/1.0", sawUserAgent)
	}
}

const anthropicCatalogFixture = `{
  "testprovider": {
    "npm": "@ai-sdk/openai-compatible",
    "api": "https://opencode.ai/inference/go/openai/v1",
    "models": {
      "claude-haiku-5-5": {
        "name": "Claude Haiku 5.5",
        "tool_call": true,
        "limit": {"context": 200000, "output": 64000},
        "modalities": {"output": ["text"]},
        "reasoning": true,
        "reasoning_options": [{"type": "effort", "values": ["low", "medium", "high"]}],
        "provider": {
          "npm": "@ai-sdk/anthropic",
          "api": "https://opencode.ai/inference/go/anthropic/v1"
        }
      }
    }
  }
}`

func TestDiscoverAnthropicModelRoute(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/api.json") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, anthropicCatalogFixture)
	}))
	defer server.Close()

	discovered, err := aharness.DiscoverModel(context.Background(), aharness.DiscoverModelOptions{
		Catalog: aharness.CatalogConfig{
			URL:        server.URL + "/api.json",
			StateDir:   t.TempDir(),
			HTTPClient: server.Client(),
			UserAgent:  "aharness-test/1.0",
		},
		Provider: "testprovider",
		Model:    "claude-haiku-5-5",
	})
	if err != nil {
		t.Fatalf("DiscoverModel: %v", err)
	}
	wantBaseURL := "https://opencode.ai/inference/go/anthropic/v1"
	if discovered.Spec.Dialect != aharness.DialectAnthropic || discovered.Spec.BaseURL != wantBaseURL {
		t.Fatalf("discovered spec = %+v, want dialect anthropic and base URL %q", discovered.Spec, wantBaseURL)
	}
}

func TestDiscoverAnthropicModelBaseURLOverrideRuns(t *testing.T) {
	type capturedRequest struct {
		path      string
		auth      string
		apiKey    string
		version   string
		session   string
		userAgent string
		userID    string
	}
	var (
		mu       sync.Mutex
		captured capturedRequest
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/api.json"):
			_, _ = fmt.Fprint(w, anthropicCatalogFixture)
		case r.URL.Path == "/messages":
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read anthropic request: %v", err)
			}
			var body struct {
				Metadata *struct {
					UserID string `json:"user_id"`
				} `json:"metadata"`
			}
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Errorf("decode anthropic request: %v", err)
			}
			mu.Lock()
			captured = capturedRequest{
				path:      r.URL.Path,
				auth:      r.Header.Get("Authorization"),
				apiKey:    r.Header.Get("x-api-key"),
				version:   r.Header.Get("anthropic-version"),
				session:   r.Header.Get("x-opencode-session"),
				userAgent: r.Header.Get("User-Agent"),
			}
			if body.Metadata != nil {
				captured.userID = body.Metadata.UserID
			}
			mu.Unlock()
			_, _ = fmt.Fprint(w, `{"content":[{"type":"text","text":"anthropic hello"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":2}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	discovered, err := aharness.DiscoverModel(context.Background(), aharness.DiscoverModelOptions{
		Catalog: aharness.CatalogConfig{
			URL:        server.URL + "/api.json",
			StateDir:   t.TempDir(),
			HTTPClient: server.Client(),
			UserAgent:  "aharness-test/1.0",
		},
		Provider:   "testprovider",
		Model:      "claude-haiku-5-5",
		APIKey:     "token-anthropic",
		BaseURL:    server.URL,
		HTTPClient: server.Client(),
	})
	if err != nil {
		t.Fatalf("DiscoverModel: %v", err)
	}
	if discovered.Spec.Dialect != aharness.DialectAnthropic {
		t.Fatalf("dialect = %q, want anthropic", discovered.Spec.Dialect)
	}
	ag, err := aharness.New(context.Background(), aharness.Config{
		Workspace: t.TempDir(),
		StateDir:  t.TempDir(),
		UserAgent: "aharness-test/1.0",
		Model:     discovered,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = ag.Close() }()
	result, err := ag.Run(context.Background(), "hello", aharness.RunOptions{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.Status != aharness.StopCompleted || result.FinalText != "anthropic hello" {
		t.Fatalf("result = %+v", result)
	}
	mu.Lock()
	got := captured
	mu.Unlock()
	if got.path != "/messages" {
		t.Errorf("request path = %q, want /messages", got.path)
	}
	if got.auth != "Bearer token-anthropic" {
		t.Errorf("Authorization = %q, want bearer token", got.auth)
	}
	if got.apiKey != "token-anthropic" {
		t.Errorf("x-api-key = %q, want token-anthropic", got.apiKey)
	}
	if got.version == "" {
		t.Error("anthropic-version header is empty")
	}
	if got.userAgent != "aharness-test/1.0" {
		t.Errorf("User-Agent = %q, want aharness-test/1.0", got.userAgent)
	}
	if got.session == "" || got.userID != got.session {
		t.Errorf("x-opencode-session = %q, metadata.user_id = %q, want the run session ID in both", got.session, got.userID)
	}
}

func TestOpenAIModelRunsAndClassifiesProviderError(t *testing.T) {
	var sawAuth, sawUserAgent string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuth = r.Header.Get("Authorization")
		sawUserAgent = r.Header.Get("User-Agent")
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"id":"chatcmpl","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"adapter hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`)
	}))
	defer server.Close()

	model, err := aharness.OpenAIModel(aharness.OpenAIModelOptions{
		Spec: aharness.ModelSpec{
			ID:            "openai-test",
			Provider:      "test",
			Dialect:       aharness.DialectChat,
			BaseURL:       server.URL,
			ContextWindow: 10_000,
		},
		APIKey:     "token-1",
		UserAgent:  "aharness-test/1.0",
		HTTPClient: server.Client(),
	})
	if err != nil {
		t.Fatalf("OpenAIModel: %v", err)
	}
	ag, err := aharness.New(context.Background(), aharness.Config{
		Workspace: t.TempDir(),
		StateDir:  t.TempDir(),
		UserAgent: "aharness-test/1.0",
		Model:     model,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = ag.Close() }()
	result, err := ag.Run(context.Background(), "hello", aharness.RunOptions{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.Status != aharness.StopCompleted || result.FinalText != "adapter hello" {
		t.Fatalf("result = %+v", result)
	}
	if sawAuth != "Bearer token-1" {
		t.Fatalf("authorization = %q", sawAuth)
	}
	if sawUserAgent != "aharness-test/1.0" {
		t.Fatalf("User-Agent = %q, want aharness-test/1.0", sawUserAgent)
	}

	failServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = fmt.Fprint(w, `{"error":{"message":"bad key"}}`)
	}))
	defer failServer.Close()
	failModel, err := aharness.OpenAIModel(aharness.OpenAIModelOptions{
		Spec: aharness.ModelSpec{
			ID:            "openai-fail",
			Dialect:       aharness.DialectChat,
			BaseURL:       failServer.URL,
			ContextWindow: 10_000,
		},
		UserAgent:  "aharness-test/1.0",
		HTTPClient: failServer.Client(),
	})
	if err != nil {
		t.Fatalf("OpenAIModel(fail): %v", err)
	}
	failAgent, err := aharness.New(context.Background(), aharness.Config{
		Workspace: t.TempDir(),
		StateDir:  t.TempDir(),
		UserAgent: "aharness-test/1.0",
		Model:     failModel,
	})
	if err != nil {
		t.Fatalf("New(fail): %v", err)
	}
	defer func() { _ = failAgent.Close() }()
	failResult, failErr := failAgent.Run(context.Background(), "hello", aharness.RunOptions{})
	if failResult.Status != aharness.StopProviderError {
		t.Fatalf("failure status = %q (err %v)", failResult.Status, failErr)
	}
	var providerErr *aharness.ProviderError
	if !errors.As(failErr, &providerErr) {
		t.Fatalf("failure error = %v, want *ProviderError", failErr)
	}
	if providerErr.StatusCode != http.StatusUnauthorized {
		t.Fatalf("provider status = %d", providerErr.StatusCode)
	}
}

const outputCeilingFixture = `{
  "testprovider": {
    "npm": "@ai-sdk/openai-compatible",
    "api": "https://opencode.ai/test/v1",
    "models": {
      "m1": {
        "name": "Model One",
        "tool_call": true,
        "limit": {"context": 10000, "output": 500},
        "modalities": {"output": ["text"]},
        "provider": {"npm": "@ai-sdk/openai-compatible"}
      }
    }
  }
}`

// TestDiscoveredOutputCeilingIsNotARequestBudget is the reported bug: a
// discovered model sent its advertised ceiling as max_tokens even though the
// catalog ceiling is display metadata.
func TestDiscoveredOutputCeilingIsNotARequestBudget(t *testing.T) {
	var chatRequest map[string]json.RawMessage
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/api.json"):
			_, _ = fmt.Fprint(w, outputCeilingFixture)
		case strings.HasSuffix(r.URL.Path, "/chat/completions"):
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read chat request: %v", err)
			}
			if err := json.Unmarshal(raw, &chatRequest); err != nil {
				t.Errorf("decode chat request: %v", err)
			}
			_, _ = fmt.Fprint(w, `{"id":"chatcmpl","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"discovered hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	cfg := aharness.CatalogConfig{
		URL:        server.URL + "/api.json",
		StateDir:   t.TempDir(),
		HTTPClient: server.Client(),
		UserAgent:  "aharness-test/1.0",
	}
	discovered, err := aharness.DiscoverModel(context.Background(), aharness.DiscoverModelOptions{
		Catalog:    cfg,
		Provider:   "testprovider",
		Model:      "m1",
		BaseURL:    server.URL,
		HTTPClient: server.Client(),
	})
	if err != nil {
		t.Fatalf("DiscoverModel: %v", err)
	}
	if discovered.Spec.MaxOutputTokens != 500 {
		t.Errorf("discovered spec MaxOutputTokens = %d, want the advertised ceiling 500", discovered.Spec.MaxOutputTokens)
	}
	ag, err := aharness.New(context.Background(), aharness.Config{
		Workspace: t.TempDir(),
		StateDir:  t.TempDir(),
		UserAgent: "aharness-test/1.0",
		Model:     discovered,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = ag.Close() }()
	result, err := ag.Run(context.Background(), "hello", aharness.RunOptions{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.FinalText != "discovered hello" {
		t.Errorf("final text = %q", result.FinalText)
	}
	if raw, ok := chatRequest["max_tokens"]; ok {
		t.Errorf("chat request carried max_tokens = %s, want the field omitted", raw)
	}
}

func TestOpenAIModelRequiresUserAgent(t *testing.T) {
	_, err := aharness.OpenAIModel(aharness.OpenAIModelOptions{
		Spec: aharness.ModelSpec{
			ID:            "openai-test",
			Dialect:       aharness.DialectChat,
			BaseURL:       "https://provider.example",
			ContextWindow: 10_000,
		},
	})
	var configErr *aharness.ConfigError
	if !errors.As(err, &configErr) || configErr.Field != "Model.UserAgent" {
		t.Fatalf("error = %v, want ConfigError for Model.UserAgent", err)
	}
}

func TestCatalogRequiresUserAgent(t *testing.T) {
	_, err := aharness.ListModels(context.Background(), aharness.CatalogConfig{
		URL:      "https://models.dev/api.json",
		StateDir: t.TempDir(),
	}, "testprovider")
	var configErr *aharness.ConfigError
	if !errors.As(err, &configErr) || configErr.Field != "Catalog.UserAgent" {
		t.Fatalf("error = %v, want ConfigError for Catalog.UserAgent", err)
	}
}

func TestOpenAIModelStreamIdleTimeoutPlumbing(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"part\"}}]}\n\n"))
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		<-r.Context().Done()
	}))
	defer server.Close()

	mc, err := aharness.OpenAIModel(aharness.OpenAIModelOptions{
		Spec: aharness.ModelSpec{
			ID:            "openai-test",
			Dialect:       aharness.DialectChat,
			BaseURL:       server.URL,
			ContextWindow: 10_000,
		},
		UserAgent:         "aharness-test/1.0",
		HTTPClient:        server.Client(),
		StreamIdleTimeout: 80 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("OpenAIModel: %v", err)
	}
	streamer, ok := mc.Completer.(aharness.StreamingModel)
	if !ok {
		t.Fatal("completer does not implement StreamingModel")
	}
	_, err = streamer.CompleteStream(context.Background(), aharness.Request{Model: "openai-test"}, aharness.StreamHandler{})
	if !errors.Is(err, aharness.ErrStreamIdleTimeout) {
		t.Fatalf("error = %T %v, want ErrStreamIdleTimeout through the facade", err, err)
	}
}
