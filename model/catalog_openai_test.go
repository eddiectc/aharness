package model

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestOpenAIModelsSourceNormalize(t *testing.T) {
	data := []byte(`{"object":"list","data":[{"id":"m1","object":"model"},{"id":"m2","object":"model"}]}`)
	catalog, err := parseOpenAIModelsCatalog(data, "unorouter", "https://api.unorouter.com/v1/models", OpenAIModelDefaults{
		Dialect:       DialectChat,
		BaseURL:       "https://api.unorouter.com/v1",
		ContextWindow: 8192,
		ToolCall:      true,
	}, nil, nil)
	if err != nil {
		t.Fatalf("parseOpenAIModelsCatalog: %v", err)
	}
	if len(catalog.Models) != 2 {
		t.Fatalf("models=%d", len(catalog.Models))
	}
	m := catalog.Models["m1"]
	if !m.Usable() {
		t.Fatalf("model unusable: %s", m.Unavailable)
	}
	if m.Dialect != DialectChat || m.BaseURL != "https://api.unorouter.com/v1" || m.ContextWindow != 8192 || !m.ToolCall {
		t.Fatalf("model=%+v", m)
	}
}

func TestOpenAIModelsSourceMissingMetadata(t *testing.T) {
	data := []byte(`{"data":[{"id":"m1","object":"model"}]}`)
	catalog, err := parseOpenAIModelsCatalog(data, "prov", "https://x.test/v1/models", OpenAIModelDefaults{}, nil, nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	m := catalog.Models["m1"]
	if m.Usable() {
		t.Fatalf("expected unavailable model: %+v", m)
	}
	if !strings.Contains(m.Unavailable, "missing dialect metadata") {
		t.Fatalf("unavailable=%q", m.Unavailable)
	}
}

func TestOpenAIModelsSourceSeedAndOverride(t *testing.T) {
	data := []byte(`{"data":[{"id":"m1","object":"model"},{"id":"m2","object":"model"}]}`)
	seed := map[string]CatalogModel{
		"m1": {ID: "m1", Name: "Seed Name", Dialect: DialectChat, BaseURL: "https://api.unorouter.com/v1", ContextWindow: 100, ToolCall: true, Reasoning: true, ReasoningEfforts: []string{"low", "high"}, Status: "beta"},
	}
	overrides := map[string]OpenAIModelDefaults{
		"m2": {Dialect: DialectResponses, BaseURL: "https://api.unorouter.com/v1", ContextWindow: 200, ToolCall: true, Name: "Override"},
	}
	catalog, err := parseOpenAIModelsCatalog(data, "prov", "https://x.test/v1/models", OpenAIModelDefaults{ToolCall: false}, overrides, seed)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	m1 := catalog.Models["m1"]
	if !m1.Usable() || m1.Name != "Seed Name" || m1.ContextWindow != 100 || !m1.Reasoning || m1.Status != "beta" {
		t.Fatalf("m1=%+v", m1)
	}
	m2 := catalog.Models["m2"]
	if !m2.Usable() || m2.Name != "Override" || m2.Dialect != DialectResponses || m2.ContextWindow != 200 {
		t.Fatalf("m2=%+v", m2)
	}
}

func TestOpenAIModelsSourceFetchAuthAndCache(t *testing.T) {
	var gotAuth string
	var hits int
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("ETag", `"e1"`)
		_, _ = w.Write([]byte(`{"data":[{"id":"m1","object":"model"}]}`))
	}))
	defer srv.Close()

	source, err := NewOpenAIModelsSource(OpenAIModelsOptions{
		URL:       srv.URL + "/v1/models",
		StateDir:  t.TempDir(),
		Token:     "secret-token",
		Client:    srv.Client(),
		UserAgent: "test/1.0",
		Now:       time.Now,
		Defaults: OpenAIModelDefaults{
			Dialect: DialectChat, BaseURL: "https://api.example.com/v1", ContextWindow: 4096, ToolCall: true,
		},
	})
	if err != nil {
		t.Fatalf("NewOpenAIModelsSource: %v", err)
	}
	ctx := context.Background()
	cat, err := source.Load(ctx, "prov")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if gotAuth != "Bearer secret-token" {
		t.Fatalf("auth=%q", gotAuth)
	}
	if len(cat.Models) != 1 || !cat.Models["m1"].Usable() {
		t.Fatalf("catalog=%+v", cat)
	}
	// second load should use fresh cache
	_, err = source.Load(ctx, "prov")
	if err != nil {
		t.Fatalf("Load2: %v", err)
	}
	if hits != 1 {
		t.Fatalf("hits=%d", hits)
	}
}

func TestOpenAIModelsSourceRejectsBadURL(t *testing.T) {
	_, err := NewOpenAIModelsSource(OpenAIModelsOptions{StateDir: t.TempDir(), UserAgent: "x"})
	if err == nil {
		t.Fatal("expected error")
	}
}
