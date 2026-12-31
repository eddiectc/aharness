package model

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

const (
	liteLLMToken = "gateway-test-token"
	liteLLMBody  = `{"data":[{"model_name":"example","model_info":{}}]}`
)

func liteLLMFixture(t testing.TB) []byte {
	t.Helper()
	body, err := os.ReadFile("testdata/litellm_model_info.json")
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func newLiteLLMTestSource(t *testing.T, options LiteLLMModelInfoOptions) *LiteLLMModelInfoSource {
	t.Helper()
	options.UserAgent = "catalog-test/1"
	if options.StateDir == "" {
		options.StateDir = t.TempDir()
	}
	source, err := NewLiteLLMModelInfoSource(options)
	if err != nil {
		t.Fatal(err)
	}
	return source
}

func TestLiteLLMModelInfoNormalizesPublicModels(t *testing.T) {
	fixture := liteLLMFixture(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/model/info" {
			t.Errorf("request = %s %s, want GET /model/info", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer "+liteLLMToken {
			t.Error("request missing configured bearer authorization")
		}
		if ua := r.UserAgent(); ua != "catalog-test/1" {
			t.Errorf("User-Agent = %q, want catalog-test/1", ua)
		}
		if _, err := w.Write(fixture); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	stateDir := t.TempDir()
	source := newLiteLLMTestSource(t, LiteLLMModelInfoOptions{URL: server.URL + "/model/info", Token: liteLLMToken, StateDir: stateDir})
	catalog, err := source.Load(t.Context(), "gateway")
	if err != nil {
		t.Fatal(err)
	}
	want := []CatalogModel{
		{ID: "fast/chat:free", Name: "Fast Chat", Provider: "gateway", Dialect: DialectChat,
			BaseURL: "https://gateway.example/v1", ContextWindow: 128000, InputLimit: 112000, OutputLimit: 16000,
			ToolCall: true, ImageInput: true, Reasoning: true, ReasoningEfforts: []string{"low", "high"}, Cost: &CatalogCost{}},
		{ID: "thinking", Name: "thinking", Provider: "gateway", Dialect: DialectAnthropic,
			BaseURL: "https://gateway.example/native/v1", ContextWindow: 200000, InputLimit: 200000, OutputLimit: 32000,
			ToolCall: true, ImageInput: true, Reasoning: true, ReasoningEfforts: []string{"low", "max"}, Status: "deprecated", Deprecated: true,
			Cost: &CatalogCost{InputMicroUSD: 1250000, OutputMicroUSD: 5000000, CacheReadMicroUSD: new(int64(125000)), CacheWriteMicroUSD: new(int64(1562500))}},
	}
	if got := catalog.Usable(); !reflect.DeepEqual(got, want) || len(catalog.Models) != len(want) {
		t.Errorf("catalog models = %+v, want %+v", catalog.Models, want)
	}
	cachePath := filepath.Join(stateDir, "cache", "litellm-model-info", "gateway.json")
	cache, err := os.ReadFile(cachePath)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{liteLLMToken, "masked-upstream-credential", "upstream.example", "deployment-1", "upstream-chat"} {
		if bytes.Contains(cache, []byte(forbidden)) {
			t.Error("cache includes unneeded deployment or credential data")
		}
	}
	for path, mode := range map[string]os.FileMode{cachePath: 0o600, filepath.Dir(cachePath): 0o700} {
		if info, err := os.Stat(path); err != nil {
			t.Error(err)
		} else if got := info.Mode().Perm(); got != mode {
			t.Errorf("path %s mode = %o, want %o", path, got, mode)
		}
	}
}

func TestLiteLLMModelInfoAcceptsWholeNumberLimits(t *testing.T) {
	fixture := liteLLMFixture(t)
	for _, form := range []string{`200000.0`, `"200000.0"`, `" 200000 "`, `"2e5"`} {
		t.Run(form, func(t *testing.T) {
			body := bytes.Replace(fixture, []byte(`"200000"`), []byte(form), 1)
			catalog, err := parseLiteLLMModelInfo(body, "gateway", "")
			if err != nil {
				t.Fatal(err)
			}
			if m := catalog.Models["thinking"]; m.InputLimit != 200000 || m.ContextWindow != 200000 || len(catalog.Usable()) != 2 {
				t.Errorf("catalog = %+v, want both usable models with an input and context limit of 200000 for thinking", catalog)
			}
		})
	}
}

func TestLiteLLMTokenLimitValidatesExactRange(t *testing.T) {
	for _, tc := range []struct {
		input string
		want  int
		valid bool
	}{
		{strconv.Itoa(math.MaxInt) + ".0", math.MaxInt, true},
		{strconv.FormatUint(uint64(math.MaxInt)+1, 10) + ".0", 0, false},
		{"1.5", 0, false},
		{"0e128", 0, true},
		{"0e129", 0, false},
		{"1." + strings.Repeat("0", maxLiteLLMLimitBytes-2), 1, true},
		{"1." + strings.Repeat("0", maxLiteLLMLimitBytes-1), 0, false},
	} {
		t.Run(tc.input, func(t *testing.T) {
			var limit liteLLMTokenLimit
			err := limit.UnmarshalJSON([]byte(tc.input))
			if (err == nil) != tc.valid || int(limit) != tc.want {
				t.Errorf("limit = %d, error = %v; want %d, valid = %t", limit, err, tc.want, tc.valid)
			}
		})
	}
}

func TestLiteLLMModelInfoReasoningCapabilityPrecedence(t *testing.T) {
	const flag = `"supports_reasoning": true,`
	const effortFlag = `"supports_max_reasoning_effort": true,`
	fixture := liteLLMFixture(t)
	for _, tc := range []struct {
		name, replaceFlag, replaceEffort string
		wantReasoning, wantEffort        bool
	}{
		{"missing general flag", "", effortFlag, true, true},
		{"null general flag", `"supports_reasoning": null,`, effortFlag, true, true},
		{"explicit false", `"supports_reasoning": false,`, effortFlag, false, false},
		{"empty list wins over flags", flag, effortFlag + `"reasoning_effort_levels": [],`, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := bytes.ReplaceAll(fixture, []byte(flag), []byte(tc.replaceFlag))
			body = bytes.Replace(body, []byte(effortFlag), []byte(tc.replaceEffort), 1)
			catalog, err := parseLiteLLMModelInfo(body, "gateway", "")
			if err != nil {
				t.Fatal(err)
			}
			m := catalog.Models["thinking"]
			if m.Reasoning != tc.wantReasoning || m.SupportsEffort("max") != tc.wantEffort || (!tc.wantEffort && len(m.ReasoningEfforts) != 0) {
				t.Errorf("model = %+v, want reasoning = %t, max effort support = %t", m, tc.wantReasoning, tc.wantEffort)
			}
		})
	}
}

func TestLiteLLMModelInfoExplainsUnavailableMetadata(t *testing.T) {
	info := `{"mode":"chat","max_input_tokens":8192,"max_output_tokens":4096,"supports_function_calling":true,"aharness":{"dialect":"openai-chat","base_url":"https://gateway.example/v1"}}`
	for _, tc := range []struct{ name, old, replacement, want string }{
		{"no model_info", info, `null`, "missing model_info"},
		{"no dialect", `"openai-chat"`, `null`, "missing dialect"},
		{"bad dialect", `"openai-chat"`, `"imaginary"`, "unsupported dialect"},
		{"no base URL", `"https://gateway.example/v1"`, `null`, "missing base URL"},
		{"unsafe base URL", `"https://gateway.example/v1"`, `"https://user:pass@gateway.example/v1"`, "must not include user information"},
		{"missing tool flag", `"supports_function_calling":true`, `"supports_function_calling":null`, "missing tool call"},
		{"unsupported tools", `"supports_function_calling":true`, `"supports_function_calling":false`, "tool calls are not supported"},
		{"embedding", `"chat"`, `"embedding"`, "text output not advertised"},
		{"nontext modalities", `"mode":"chat"`, `"mode":"chat","supported_output_modalities":["audio"]`, "text output not advertised"},
		{"explicit no text", `"dialect":`, `"text_output":false,"dialect":`, "text output not advertised"},
		{"missing context", `"max_input_tokens":8192`, `"max_tokens":8192`, "missing context limit"},
		{"bad context", `"max_input_tokens":8192`, `"max_input_tokens":-1`, "invalid context limit"},
		{"bad input limit", `"dialect":`, `"context_window":4096,"dialect":`, "invalid input limit"},
		{"bad output limit", "4096", "-1", "invalid output limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"data":[{"model_name":"demo","model_info":` + strings.Replace(info, tc.old, tc.replacement, 1) + `}]}`
			catalog, err := parseLiteLLMModelInfo([]byte(body), "gateway", "https://gateway.example/model/info")
			if err != nil {
				t.Fatal(err)
			}
			m, err := catalog.Lookup("demo")
			if err != nil {
				t.Fatal(err)
			}
			if err := m.Validate(); !errors.Is(err, ErrModelUnavailable) || !strings.Contains(m.Unavailable, tc.want) || len(catalog.Usable()) != 0 {
				t.Errorf("model = %+v, Validate = %v, want unavailable with reason containing %q", m, err, tc.want)
			}
		})
	}
}

func TestLiteLLMModelInfoDuplicateDeployments(t *testing.T) {
	const row = `{"model_name":"chat","model_info":{"id":"one","mode":"chat","max_input_tokens":1000,"supports_function_calling":true,"input_cost_per_token":0,"output_cost_per_token":0,"aharness":{"dialect":"openai-chat","base_url":"https://gateway.example/v1"}}}`
	other := strings.Replace(row, `"one"`, `"two"`, 1)
	conflict := strings.Replace(other, `"max_input_tokens":1000`, `"max_input_tokens":2000`, 1)
	differentPrice := strings.Replace(other, `"input_cost_per_token":0`, `"input_cost_per_token":0.000001`, 1)
	noPrice := strings.Replace(other, `"input_cost_per_token":0`, `"input_cost_per_token":null`, 1)
	for _, tc := range []struct {
		name, rows            string
		wantUsable, wantPrice bool
	}{
		{"matching", row + "," + other, true, true},
		{"conflict first", row + "," + conflict + "," + other, false, false},
		{"conflict last", other + "," + row + "," + conflict, false, false},
		{"different price", row + "," + differentPrice + "," + other, true, false},
		{"missing price", noPrice + "," + row, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			catalog, err := parseLiteLLMModelInfo([]byte(`{"data":[`+tc.rows+`]}`), "gateway", "")
			if err != nil {
				t.Fatal(err)
			}
			m := catalog.Models["chat"]
			if len(catalog.Models) != 1 || m.ID != "chat" || m.Usable() != tc.wantUsable || (m.Cost != nil) != tc.wantPrice || (!tc.wantUsable && !strings.Contains(m.Unavailable, "deployments disagree")) {
				t.Errorf("catalog = %+v, want one chat model with usable = %t, priced = %t", catalog, tc.wantUsable, tc.wantPrice)
			}
		})
	}
}

func TestLiteLLMModelInfoInvalidOrMissingPricesAreUnavailable(t *testing.T) {
	for _, tc := range []struct{ name, rate string }{
		{"null", "null"}, {"negative", "-0.00000001"}, {"overflow", "9223372.036854776"}, {"outside float range", "1e999"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := bytes.Replace(liteLLMFixture(t), []byte("0.00000125,"), []byte(tc.rate+","), 1)
			catalog, err := parseLiteLLMModelInfo(body, "gateway", "")
			if err != nil {
				t.Fatal(err)
			}
			m := catalog.Models["thinking"]
			if !m.Usable() || m.Cost != nil || len(catalog.Usable()) != 2 {
				t.Errorf("model = %+v, want usable without cost snapshot", m)
			}
		})
	}
}

func TestLiteLLMModelInfoRejectsInvalidResponses(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		cap        int64
		want       error
	}{
		{"auth failure", liteLLMToken, http.StatusUnauthorized, 0, ErrCatalogUnavailable},
		{"over body cap", liteLLMBody + " ", http.StatusOK, int64(len(liteLLMBody)), ErrCatalogInvalid},
		{"no deployments", `{"data":[]}`, http.StatusOK, 0, ErrCatalogInvalid},
		{"control in ID", `{"data":[{"model_name":"x\u0000y"}]}`, http.StatusOK, 0, ErrCatalogInvalid},
		{"oversized ID", `{"data":[{"model_name":"` + strings.Repeat("a", maxCatalogModelIDBytes+1) + `"}]}`, http.StatusOK, 0, ErrCatalogInvalid},
		{"invalid model_info", `{"data":[{"model_name":"m","model_info":{"max_input_tokens":"bad"}}]}`, http.StatusOK, 0, ErrCatalogInvalid},
		{"fractional token limit", `{"data":[{"model_name":"m","model_info":{"max_input_tokens":"100.000000000000000001"}}]}`, http.StatusOK, 0, ErrCatalogInvalid},
		{"overflow token limit", `{"data":[{"model_name":"m","model_info":{"max_output_tokens":1e999}}]}`, http.StatusOK, 0, ErrCatalogInvalid},
		{"boolean token limit", `{"data":[{"model_name":"m","model_info":{"max_input_tokens":true}}]}`, http.StatusOK, 0, ErrCatalogInvalid},
		{"duplicate JSON key", `{"data":[{"model_name":"m","model_name":"n"}]}`, http.StatusOK, 0, ErrCatalogInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "" {
					t.Error("unexpected authorization for empty token")
				}
				w.WriteHeader(tc.status)
				if _, err := io.WriteString(w, tc.body); err != nil {
					t.Error(err)
				}
			}))
			t.Cleanup(server.Close)
			source := newLiteLLMTestSource(t, LiteLLMModelInfoOptions{URL: server.URL + "/model/info", MaxBytes: tc.cap})
			if _, err := source.Load(t.Context(), "gateway"); !errors.Is(err, tc.want) || strings.Contains(err.Error(), liteLLMToken) {
				t.Errorf("Load error = %v, want %v without credential text", err, tc.want)
			}
		})
	}
}

func TestLiteLLMModelInfoRedirectKeepsTokenOnConfiguredOrigin(t *testing.T) {
	var externalHits atomic.Int32
	external := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		externalHits.Add(1)
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(external.Close)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+liteLLMToken {
			t.Error("configured origin missing bearer authorization")
		}
		switch r.URL.Path {
		case "/model/info":
			http.Redirect(w, r, "/models/info", http.StatusFound)
		case "/models/info":
			http.Redirect(w, r, external.URL, http.StatusFound)
		case "/same-origin":
			http.Redirect(w, r, "/same-target", http.StatusFound)
		case "/same-target":
			if _, err := io.WriteString(w, liteLLMBody); err != nil {
				t.Error(err)
			}
		case "/bad-location":
			w.Header().Set("Location", "/"+liteLLMToken+"%z")
			w.WriteHeader(http.StatusFound)
		default:
			t.Errorf("unexpected redirect path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(origin.Close)
	for _, tc := range []struct {
		name, path string
		check      func(*http.Request, []*http.Request) error
		want       error
	}{
		{"same origin", "/same-origin", nil, nil},
		{"cross origin default client", "/model/info", nil, ErrCatalogUnavailable},
		{"cross origin caller client", "/model/info", func(*http.Request, []*http.Request) error { return nil }, ErrCatalogUnavailable},
		{"client rewrites target", "/same-origin", func(req *http.Request, _ []*http.Request) error {
			req.URL.Host = strings.TrimPrefix(external.URL, "http://")
			return nil
		}, ErrCatalogUnavailable},
		{"malformed location cannot echo token", "/bad-location", nil, ErrCatalogUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := LiteLLMModelInfoOptions{URL: origin.URL + tc.path, Token: liteLLMToken}
			if tc.check != nil {
				opts.Client = &http.Client{CheckRedirect: tc.check}
			}
			source := newLiteLLMTestSource(t, opts)
			catalog, err := source.Load(t.Context(), "gateway")
			if !errors.Is(err, tc.want) || (err != nil && strings.Contains(err.Error(), liteLLMToken)) {
				t.Fatalf("Load error = %v, want %v without credential text", err, tc.want)
			}
			if tc.want == nil && catalog.Models["example"].ID != "example" {
				t.Errorf("Load = %+v, want example model from redirect target", catalog)
			}
			if got := externalHits.Load(); got != 0 {
				t.Errorf("cross-origin target received %d requests, want none", got)
			}
		})
	}
}

func TestLiteLLMModelInfoTimeoutIncludesBody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var started atomic.Bool
		server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if _, err := io.WriteString(w, `{"data":[`); err != nil {
				t.Error(err)
			}
			w.(http.Flusher).Flush()
			started.Store(true)
			<-r.Context().Done()
		}))
		source := newLiteLLMTestSource(t, LiteLLMModelInfoOptions{
			URL: "http://127.0.0.1:1/model/info", Client: server.Client(), Timeout: 10 * time.Millisecond,
		})
		_, err := source.Load(t.Context(), "gateway")
		if !started.Load() || !errors.Is(err, ErrCatalogUnavailable) || !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("body started = %t, Load error = %v, want stalled body timeout", started.Load(), err)
		}
	})
}

func TestLiteLLMModelInfoCacheLifecycle(t *testing.T) {
	type request struct {
		etag string
	}
	var hits atomic.Int32
	requests := make(chan request, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- request{etag: r.Header.Get("If-None-Match")}
		body := liteLLMBody
		switch hits.Add(1) {
		case 1:
			w.Header().Set("ETag", `"first"`)
		case 2, 3:
			w.Header().Set("ETag", `"validated"`)
			w.WriteHeader(http.StatusNotModified)
			return
		case 4:
			w.WriteHeader(http.StatusBadGateway)
			return
		case 5:
			w.Header().Set("ETag", `"replacement"`)
			body = strings.ReplaceAll(body, "example", "replacement")
		default:
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		if _, err := io.WriteString(w, body); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)

	now := time.Date(2026, 1, 1, 0, 0, 0, 500_000_000, time.UTC)
	opts := LiteLLMModelInfoOptions{URL: server.URL + "/model/info", StateDir: t.TempDir(), Now: func() time.Time { return now }, TTL: 250 * time.Millisecond}
	source := newLiteLLMTestSource(t, opts)
	lastFetched := now
	for _, step := range []struct {
		name             string
		advance          time.Duration
		call             func(context.Context, string) (Catalog, error)
		request          *request
		wantID, wantETag string
		updated, warning bool
		wantErr          error
	}{
		{"cold load", 0, source.Load, &request{}, "example", `"first"`, true, false, nil},
		{"fresh cache across construction", time.Millisecond, newLiteLLMTestSource(t, opts).Load, nil, "example", `"first"`, false, false, nil},
		{"revalidate fresh cache", time.Millisecond, source.Revalidate, &request{`"first"`}, "example", `"validated"`, true, false, nil},
		{"stale load revalidates", 250 * time.Millisecond, source.Load, &request{`"validated"`}, "example", `"validated"`, true, false, nil},
		{"stale fallback", 250 * time.Millisecond, source.Load, &request{`"validated"`}, "example", `"validated"`, false, true, nil},
		{"unconditional refresh replaces models", time.Millisecond, source.Refresh, &request{}, "replacement", `"replacement"`, true, false, nil},
		{"failed refresh returns the error", time.Millisecond, source.Refresh, &request{}, "", "", false, false, ErrCatalogUnavailable},
		{"fresh cache survives failed refresh", time.Millisecond, source.Load, nil, "replacement", `"replacement"`, false, false, nil},
	} {
		t.Run(step.name, func(t *testing.T) {
			now = now.Add(step.advance)
			catalog, err := step.call(t.Context(), "gateway")
			if !errors.Is(err, step.wantErr) {
				t.Fatalf("error = %v, want %v", err, step.wantErr)
			}
			select {
			case got := <-requests:
				if step.request == nil || got != *step.request {
					t.Errorf("request = %+v, want %+v", got, step.request)
				}
			default:
				if step.request != nil {
					t.Errorf("no HTTP request, want %+v", step.request)
				}
			}
			if step.wantErr != nil {
				if len(catalog.Models) != 0 {
					t.Errorf("catalog = %+v, want no stale results on refresh error", catalog)
				}
				return
			}
			if step.updated {
				lastFetched = now
			}
			if len(catalog.Models) != 1 || catalog.Models[step.wantID].ID != step.wantID || catalog.ETag != step.wantETag ||
				!catalog.FetchedAt.Equal(lastFetched) || (len(catalog.Warnings) != 0) != step.warning {
				t.Errorf("catalog = %+v, want id %q, ETag %q, fetched %v, warning %t", catalog, step.wantID, step.wantETag, lastFetched, step.warning)
			}
		})
	}
	if got := hits.Load(); got != 6 {
		t.Errorf("requests = %d, want 6", got)
	}
}

func TestLiteLLMModelInfoOversizedSnapshotKeepsPriorCache(t *testing.T) {
	var replacement atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := liteLLMBody
		if replacement.Load() {
			body = strings.Replace(body, "example", strings.Repeat("x", maxCatalogModelIDBytes), 1)
		}
		if _, err := io.WriteString(w, body); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	source := newLiteLLMTestSource(t, LiteLLMModelInfoOptions{URL: server.URL})
	// Lower the cache limit without changing the response cap.
	source.endpoint.cacheWriteLimit = 500
	if first, err := source.Load(t.Context(), "gateway"); err != nil || len(first.Warnings) != 0 {
		t.Fatalf("Load = %+v, %v, want cached first snapshot", first, err)
	}
	replacement.Store(true)
	catalog, err := source.Refresh(t.Context(), "gateway")
	if err != nil || len(catalog.Models) != 1 || len(catalog.Warnings) != 1 || !strings.Contains(catalog.Warnings[0], "normalized snapshot exceeds") {
		t.Fatalf("Refresh = %+v, %v, want fetched snapshot with cache warning", catalog, err)
	}
	cached, err := source.Load(t.Context(), "gateway")
	if err != nil || cached.Models["example"].ID != "example" || len(cached.Warnings) != 0 {
		t.Errorf("Load = %+v, %v, want prior snapshot", cached, err)
	}
}

func FuzzLiteLLMModelInfo(f *testing.F) {
	f.Add(liteLLMFixture(f))
	f.Add([]byte(liteLLMBody))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > MaxCatalogBytes {
			return
		}
		catalog, err := parseLiteLLMModelInfo(data, "gateway", "https://gateway.example/model/info")
		if err != nil {
			return
		}
		if len(catalog.Models) == 0 {
			t.Fatal("accepted an empty catalog")
		}
		for id, m := range catalog.Models {
			if id != m.ID || !validCatalogModelID(id) || (m.Usable() && !validUsableCachedModel(m)) {
				t.Fatalf("accepted invalid model %q: %+v", id, m)
			}
		}
	})
}
