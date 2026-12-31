package model

import (
	"context"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	liteLLMCatalogCacheVersion = 1
	maxLiteLLMLimitBytes       = 64
	maxLiteLLMLimitExponent    = 128
)

// LiteLLMModelInfoOptions configures a LiteLLM /model/info catalog source.
// URL, StateDir, and UserAgent are required.
type LiteLLMModelInfoOptions struct {
	// URL is the full /model/info endpoint. It must use HTTPS or loopback
	// HTTP, without user information, a query, or a fragment.
	URL string
	// StateDir holds the normalized cache at cache/litellm-model-info/<provider>.json.
	// Use a separate state directory or provider for distinct access scopes.
	StateDir string
	// Token is the optional bearer token for catalog requests only.
	Token string
	// Client is copied to enforce same-origin redirects without modifying the caller's client.
	// Nil selects a new HTTP client. Any client timeout also applies.
	Client *http.Client
	// UserAgent is sent with every request. Required.
	UserAgent string
	// Now supplies the clock. Nil selects time.Now.
	Now func() time.Time
	// TTL is the cache freshness window. Zero selects CatalogTTL.
	TTL time.Duration
	// Timeout bounds a request through redirects and body reads. Zero selects CatalogRequestTimeout.
	Timeout time.Duration
	// MaxBytes caps the response body. Zero selects MaxCatalogBytes.
	MaxBytes int64
}

// LiteLLMModelInfoSource normalizes configured LiteLLM deployments into a
// Catalog. Client-facing dialect and inference base URL come from the
// deployment's model_info.aharness metadata, not its upstream connection.
type LiteLLMModelInfoSource struct {
	endpoint endpointCatalog
}

var _ CatalogSource = (*LiteLLMModelInfoSource)(nil)

// NewLiteLLMModelInfoSource validates opts without touching the network or cache.
func NewLiteLLMModelInfoSource(opts LiteLLMModelInfoOptions) (*LiteLLMModelInfoSource, error) {
	if strings.TrimSpace(opts.URL) == "" {
		return nil, errors.New("litellm model info URL is required")
	}
	if opts.StateDir == "" {
		return nil, errors.New("catalog state directory is required")
	}
	if strings.TrimSpace(opts.UserAgent) == "" {
		return nil, errors.New("catalog user agent is required")
	}
	if opts.TTL < 0 || opts.Timeout < 0 || opts.MaxBytes < 0 {
		return nil, errors.New("catalog ttl, timeout, and body limit must not be negative")
	}
	parsed, err := url.Parse(opts.URL)
	// Do not echo a rejected endpoint; it may have credentials in it.
	if err != nil || parsed.Opaque != "" || parsed.Hostname() == "" || parsed.User != nil ||
		parsed.RawQuery != "" || parsed.ForceQuery || strings.Contains(opts.URL, "#") ||
		(parsed.Scheme != "https" && (parsed.Scheme != "http" || !isLoopbackCatalogHost(parsed.Hostname()))) {
		return nil, errors.New("invalid litellm model info URL: use https or loopback http without user information, query, or fragment")
	}
	return &LiteLLMModelInfoSource{endpoint: endpointCatalog{
		url:             parsed.String(),
		stateDir:        opts.StateDir,
		token:           opts.Token,
		client:          liteLLMCatalogClient(opts.Client, *parsed),
		userAgent:       opts.UserAgent,
		now:             opts.Now,
		ttl:             opts.TTL,
		timeout:         opts.Timeout,
		maxBytes:        opts.MaxBytes,
		cacheNamespace:  "litellm-model-info",
		cacheVersion:    liteLLMCatalogCacheVersion,
		parse:           parseLiteLLMModelInfo,
		redactErrors:    true,
		cacheTimeFormat: time.RFC3339Nano,
		cacheWriteLimit: MaxCatalogBytes,
	}.withDefaults()}, nil
}

// Load returns a fresh cached catalog or revalidates it, falling back to a
// valid stale cache with a warning on failure.
func (s *LiteLLMModelInfoSource) Load(ctx context.Context, provider string) (Catalog, error) {
	return s.endpoint.load(ctx, provider)
}

// Revalidate bypasses the TTL but keeps conditional fetch and stale fallback.
func (s *LiteLLMModelInfoSource) Revalidate(ctx context.Context, provider string) (Catalog, error) {
	return s.endpoint.revalidate(ctx, provider)
}

// Refresh fetches unconditionally without stale fallback. A successful fetch
// whose cache write fails returns the catalog with a warning.
func (s *LiteLLMModelInfoSource) Refresh(ctx context.Context, provider string) (Catalog, error) {
	return s.endpoint.refresh(ctx, provider)
}

func liteLLMCatalogClient(client *http.Client, origin url.URL) *http.Client {
	var copyClient http.Client
	if client != nil {
		copyClient = *client
	}
	check := copyClient.CheckRedirect
	copyClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		sameOrigin := func(target *url.URL) bool {
			return target != nil && target.User == nil && target.Opaque == "" &&
				target.Scheme == origin.Scheme && strings.EqualFold(target.Host, origin.Host) &&
				(req.Host == "" || strings.EqualFold(req.Host, origin.Host))
		}
		if !sameOrigin(req.URL) {
			return errors.New("refusing litellm catalog redirect outside the configured origin")
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if check != nil {
			if err := check(req, via); err != nil {
				return err
			}
			if !sameOrigin(req.URL) {
				return errors.New("refusing litellm catalog redirect outside the configured origin")
			}
		}
		return nil
	}
	return &copyClient
}

// Only the public name and allowlisted model_info fields enter the catalog.
// In particular, litellm_params describes upstream deployments, not client routes.
type liteLLMModelInfo struct {
	OutputModalities []string          `json:"supported_output_modalities"`
	InputModalities  []string          `json:"supported_modalities"`
	Mode             string            `json:"mode"`
	MaxInputTokens   liteLLMTokenLimit `json:"max_input_tokens"`
	MaxOutputTokens  liteLLMTokenLimit `json:"max_output_tokens"`
	ToolCall         *bool             `json:"supports_function_calling"`
	Vision           *bool             `json:"supports_vision"`
	Reasoning        *bool             `json:"supports_reasoning"`
	ReasoningEfforts []string          `json:"reasoning_effort_levels"`
	NoneEffort       bool              `json:"supports_none_reasoning_effort"`
	MinimalEffort    bool              `json:"supports_minimal_reasoning_effort"`
	LowEffort        bool              `json:"supports_low_reasoning_effort"`
	XHighEffort      bool              `json:"supports_xhigh_reasoning_effort"`
	MaxEffort        bool              `json:"supports_max_reasoning_effort"`
	InputCost        jsontext.Value    `json:"input_cost_per_token"`
	OutputCost       jsontext.Value    `json:"output_cost_per_token"`
	CacheReadCost    jsontext.Value    `json:"cache_read_input_token_cost"`
	CacheWriteCost   jsontext.Value    `json:"cache_creation_input_token_cost"`
	Aharness         liteLLMModelMeta  `json:"aharness"`
}

type liteLLMModelMeta struct {
	Name          string  `json:"name"`
	Dialect       Dialect `json:"dialect"`
	BaseURL       string  `json:"base_url"`
	ContextWindow *int    `json:"context_window"`
	TextOutput    *bool   `json:"text_output"`
	Status        string  `json:"status"`
}

// liteLLMTokenLimit accepts whole numbers from LiteLLM's numeric or string fields.
type liteLLMTokenLimit int

func (limit *liteLLMTokenLimit) UnmarshalJSON(data []byte) error {
	raw := jsontext.Value(data)
	if raw.Kind() == 'n' {
		*limit = 0
		return nil
	}
	value := string(data)
	switch raw.Kind() {
	case '"':
		if err := jsonv2.Unmarshal(data, &value); err != nil {
			return fmt.Errorf("decode token limit: %w", err)
		}
		value = strings.TrimSpace(value)
	case '0':
	default:
		return errors.New("token limit must be a number or a numeric string")
	}
	if tokens, err := strconv.Atoi(value); err == nil {
		*limit = liteLLMTokenLimit(tokens)
		return nil
	}
	// Bound exact decimal parsing; floating-point rounding could hide fractions.
	if len(value) > maxLiteLLMLimitBytes {
		return fmt.Errorf("token limit representation exceeds %d bytes", maxLiteLLMLimitBytes)
	}
	if strings.ContainsAny(value, ".eE") && strings.IndexFunc(value, func(r rune) bool {
		return (r < '0' || r > '9') && !strings.ContainsRune(".+-eE", r)
	}) == -1 {
		if _, exp, ok := strings.Cut(strings.ToLower(value), "e"); ok {
			power, err := strconv.Atoi(exp)
			if err != nil || power < -maxLiteLLMLimitExponent || power > maxLiteLLMLimitExponent {
				return errors.New("token limit exponent is out of range")
			}
		}
		if number, ok := new(big.Rat).SetString(value); ok && number.IsInt() && number.Num().IsInt64() {
			tokens := number.Num().Int64()
			if int64(int(tokens)) == tokens {
				*limit = liteLLMTokenLimit(tokens)
				return nil
			}
		}
	}
	return errors.New("token limit must be a whole number in range")
}

func parseLiteLLMModelInfo(data []byte, provider, source string) (Catalog, error) {
	var response struct {
		Data []struct {
			Name string            `json:"model_name"`
			Info *liteLLMModelInfo `json:"model_info"`
		} `json:"data"`
	}
	if err := jsonv2.Unmarshal(data, &response); err != nil {
		return Catalog{}, fmt.Errorf("decode litellm model info response: %w", err)
	}
	if len(response.Data) == 0 {
		return Catalog{}, fmt.Errorf("provider %q has no models", provider)
	}
	models := make(map[string]CatalogModel, len(response.Data))
	for _, deployment := range response.Data {
		id := deployment.Name
		if reason := catalogModelIDReason(id); reason != "" {
			return Catalog{}, errors.New(reason)
		}
		entry := normalizeLiteLLMModel(provider, id, deployment.Info)
		if prior, ok := models[id]; ok {
			entry = mergeLiteLLMDeployments(prior, entry)
		}
		models[id] = entry
	}
	return Catalog{Provider: provider, Source: source, Models: models}, nil
}

func mergeLiteLLMDeployments(a, b CatalogModel) CatalogModel {
	priceA, priceB := a.Cost, b.Cost
	a.Cost, b.Cost = nil, nil
	if !reflect.DeepEqual(a, b) {
		return CatalogModel{ID: a.ID, Name: a.ID, Provider: a.Provider, Unavailable: "deployments disagree on catalog metadata"}
	}
	if reflect.DeepEqual(priceA, priceB) {
		a.Cost = priceA
	}
	return a
}

func normalizeLiteLLMModel(provider, id string, raw *liteLLMModelInfo) CatalogModel {
	m := CatalogModel{ID: id, Name: id, Provider: provider}
	if raw == nil {
		m.Unavailable = "missing model_info metadata"
		return m
	}
	meta := raw.Aharness
	m.Dialect = meta.Dialect
	m.BaseURL, m.Unavailable = discoveredBaseURL(meta.BaseURL)
	m.InputLimit = int(raw.MaxInputTokens)
	m.OutputLimit = int(raw.MaxOutputTokens)
	m.ContextWindow = m.InputLimit
	if meta.ContextWindow != nil {
		m.ContextWindow = *meta.ContextWindow
	}
	if meta.Name != "" {
		m.Name = meta.Name
	}
	m.Status = meta.Status
	m.Deprecated = meta.Status == "deprecated"
	m.ToolCall = raw.ToolCall != nil && *raw.ToolCall
	m.ImageInput = hasImageModality(raw.InputModalities)
	if raw.Vision != nil {
		m.ImageInput = *raw.Vision
	}
	m.ReasoningEfforts = raw.efforts()
	m.Reasoning = len(m.ReasoningEfforts) != 0
	if raw.Reasoning != nil {
		m.Reasoning = *raw.Reasoning
	}
	if !m.Reasoning {
		m.ReasoningEfforts = nil
	}
	m.Cost = liteLLMModelCost(raw)
	textOutput := raw.Mode == "chat" || raw.Mode == "responses"
	if raw.OutputModalities != nil {
		textOutput = slices.Contains(raw.OutputModalities, "text")
	}
	if meta.TextOutput != nil {
		textOutput = *meta.TextOutput
	}

	switch {
	case m.Dialect == "":
		m.Unavailable = "missing dialect (model_info.aharness.dialect)"
	case !supportedDialect(m.Dialect):
		m.Unavailable = fmt.Sprintf("unsupported dialect %q (model_info.aharness.dialect)", diagnosticValue(string(m.Dialect)))
	case m.Unavailable != "":
		m.Unavailable += " (model_info.aharness.base_url)"
	case raw.ToolCall == nil:
		m.Unavailable = "missing tool call capability (model_info.supports_function_calling)"
	case !m.ToolCall:
		m.Unavailable = "tool calls are not supported"
	case !textOutput:
		m.Unavailable = "text output not advertised (model_info.supported_output_modalities, mode, or aharness.text_output)"
	case m.ContextWindow == 0:
		m.Unavailable = "missing context limit (model_info.aharness.context_window or model_info.max_input_tokens)"
	case m.ContextWindow < 0:
		m.Unavailable = fmt.Sprintf("invalid context limit %d", m.ContextWindow)
	default:
		m.Unavailable = m.validationReason()
	}
	return m
}

func (raw *liteLLMModelInfo) efforts() []string {
	if raw.ReasoningEfforts != nil {
		return normalizeReasoningEffortValues(raw.ReasoningEfforts)
	}
	var values []string
	for _, effort := range []struct {
		name      string
		supported bool
	}{
		{"none", raw.NoneEffort}, {"minimal", raw.MinimalEffort}, {"low", raw.LowEffort},
		{"xhigh", raw.XHighEffort}, {"max", raw.MaxEffort},
	} {
		if effort.supported {
			values = append(values, effort.name)
		}
	}
	return values
}

func liteLLMModelCost(raw *liteLLMModelInfo) *CatalogCost {
	input, okInput := liteLLMPrice(raw.InputCost)
	output, okOutput := liteLLMPrice(raw.OutputCost)
	cacheRead, okRead := liteLLMPrice(raw.CacheReadCost)
	cacheWrite, okWrite := liteLLMPrice(raw.CacheWriteCost)
	if !okInput || !okOutput || !okRead || !okWrite || input == nil || output == nil {
		return nil
	}
	return &CatalogCost{
		InputMicroUSD: *input, OutputMicroUSD: *output,
		CacheReadMicroUSD: cacheRead, CacheWriteMicroUSD: cacheWrite,
	}
}

func liteLLMPrice(raw jsontext.Value) (*int64, bool) {
	if len(raw) == 0 || raw.Kind() == 'n' {
		return nil, true
	}
	var rate float64
	if err := jsonv2.Unmarshal(raw, &rate); err != nil {
		return nil, false
	}
	// LiteLLM returns USD per token, not USD per million tokens.
	value := math.Round(rate * (microUSDPerCurrencyUnit * 1_000_000))
	if rate < 0 || math.IsNaN(value) || value >= float64(math.MaxInt64) {
		return nil, false
	}
	return new(int64(value)), true
}
