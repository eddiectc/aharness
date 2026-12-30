package model

import (
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const openAICatalogCacheVersion = 1

// OpenAIModelDefaults supplies catalog metadata that the OpenAI models
// endpoint does not provide. Zero values leave the corresponding field unset;
// missing required fields make a discovered model unavailable with a precise
// reason rather than guessed.
type OpenAIModelDefaults struct {
	Name             string
	Dialect          Dialect
	BaseURL          string
	ContextWindow    int
	InputLimit       int
	OutputLimit      int
	ToolCall         bool
	ImageInput       bool
	Reasoning        bool
	ReasoningEfforts []string
}

// OpenAIModelsOptions configures an OpenAI-compatible /v1/models catalog
// source. URL, StateDir, and UserAgent are required.
type OpenAIModelsOptions struct {
	// URL is the OpenAI-compatible models endpoint, for example
	// "https://api.example.com/v1/models". HTTPS is required except for a
	// loopback HTTP test server.
	URL string
	// StateDir is the persistent state directory. The cache lives under
	// <StateDir>/cache/openai-models/<provider>.json.
	StateDir string
	// Token is the bearer token sent as Authorization. It is never logged and
	// is not sent to a different host after a redirect.
	Token string
	// Client is the HTTP client. Nil selects a client bounded by Timeout that
	// refuses cross-host redirects.
	Client *http.Client
	// UserAgent is sent with every request. Required.
	UserAgent string
	// Now supplies the clock. Nil selects time.Now.
	Now func() time.Time
	// TTL is the cache freshness window. Zero selects CatalogTTL.
	TTL time.Duration
	// Timeout bounds one catalog request. Zero selects CatalogRequestTimeout.
	Timeout time.Duration
	// MaxBytes caps the response body. Zero selects MaxCatalogBytes.
	MaxBytes int64
	// Defaults applies to discovered IDs when no per-model override exists.
	Defaults OpenAIModelDefaults
	// Models supplies per-ID metadata overrides. A present entry is used
	// instead of Defaults for that ID.
	Models map[string]OpenAIModelDefaults
	// Seed supplies normalized metadata from another catalog (for example
	// models.dev). When a discovered ID exists in Seed, its metadata is used
	// after applying the endpoint's provider/name identity. Defaults and
	// Models take precedence over Seed when they supply a non-zero field.
	Seed map[string]CatalogModel
}

// Validate checks the options without allocating a source or touching the
// network.
func (o OpenAIModelsOptions) Validate() error {
	if strings.TrimSpace(o.URL) == "" {
		return errors.New("openai models URL is required")
	}
	if o.StateDir == "" {
		return errors.New("catalog state directory is required")
	}
	if strings.TrimSpace(o.UserAgent) == "" {
		return errors.New("catalog user agent is required")
	}
	_, err := normalizeCatalogURL(o.URL)
	return err
}

// OpenAIModelsSource loads model IDs from an OpenAI-compatible /v1/models
// endpoint and normalizes them into CatalogModel entries. Metadata missing
// from the endpoint is supplied by configured defaults/seed data; entries that
// still lack required metadata are returned as unavailable with a precise
// reason.
type OpenAIModelsSource struct {
	url       string
	stateDir  string
	token     string
	client    *http.Client
	userAgent string
	now       func() time.Time
	ttl       time.Duration
	timeout   time.Duration
	maxBytes  int64
	defaults  OpenAIModelDefaults
	models    map[string]OpenAIModelDefaults
	seed      map[string]CatalogModel
}

var _ CatalogSource = (*OpenAIModelsSource)(nil)

// NewOpenAIModelsSource validates opts and returns a catalog source.
func NewOpenAIModelsSource(opts OpenAIModelsOptions) (*OpenAIModelsSource, error) {
	if err := opts.Validate(); err != nil {
		return nil, err
	}
	normalizedURL, err := normalizeCatalogURL(opts.URL)
	if err != nil {
		return nil, err
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	ttl := opts.TTL
	if ttl <= 0 {
		ttl = CatalogTTL
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = CatalogRequestTimeout
	}
	maxBytes := opts.MaxBytes
	if maxBytes <= 0 {
		maxBytes = MaxCatalogBytes
	}
	client := opts.Client
	if client == nil {
		client = &http.Client{
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) == 0 {
					return nil
				}
				if req.URL.Host != via[0].URL.Host || req.URL.Scheme != via[0].URL.Scheme {
					return fmt.Errorf("refusing redirect from %s to %s", via[0].URL.Host, req.URL.Host)
				}
				if len(via) >= 10 {
					return errors.New("stopped after 10 redirects")
				}
				return nil
			},
		}
	}
	models := make(map[string]OpenAIModelDefaults, len(opts.Models))
	maps.Copy(models, opts.Models)
	seed := make(map[string]CatalogModel, len(opts.Seed))
	maps.Copy(seed, opts.Seed)
	return &OpenAIModelsSource{
		url:       normalizedURL,
		stateDir:  opts.StateDir,
		token:     opts.Token,
		client:    client,
		userAgent: opts.UserAgent,
		now:       now,
		ttl:       ttl,
		timeout:   timeout,
		maxBytes:  maxBytes,
		defaults:  opts.Defaults,
		models:    models,
		seed:      seed,
	}, nil
}

// Load returns the provider catalog, using a fresh cache without a network
// request and conditionally refreshing a stale one.
func (s *OpenAIModelsSource) Load(ctx context.Context, provider string) (Catalog, error) {
	if err := validateCatalogProvider(provider); err != nil {
		return Catalog{}, err
	}
	cached, ok := s.readCache(provider)
	if ok && s.now().Sub(cached.FetchedAt) < s.ttl {
		return cached, nil
	}
	return s.refreshCached(ctx, provider, cached, ok)
}

// Revalidate bypasses the cache TTL while keeping the conditional request and
// stale-cache fallback.
func (s *OpenAIModelsSource) Revalidate(ctx context.Context, provider string) (Catalog, error) {
	if err := validateCatalogProvider(provider); err != nil {
		return Catalog{}, err
	}
	cached, ok := s.readCache(provider)
	return s.refreshCached(ctx, provider, cached, ok)
}

// Refresh performs an unconditional fetch and replaces the cache on success.
func (s *OpenAIModelsSource) Refresh(ctx context.Context, provider string) (Catalog, error) {
	if err := validateCatalogProvider(provider); err != nil {
		return Catalog{}, err
	}
	fetched, err := s.fetch(ctx, provider, "")
	if err != nil {
		return Catalog{}, err
	}
	if fetched.notModified {
		return Catalog{}, fmt.Errorf("%w: refresh catalog %s (cache %s): unexpected 304 not modified", ErrCatalogInvalid, s.url, s.cachePath(provider))
	}
	catalog, err := s.decodeCatalog(provider, fetched)
	if err != nil {
		return Catalog{}, err
	}
	if err := s.writeCache(catalog); err != nil {
		catalog.Warnings = append(catalog.Warnings, fmt.Sprintf("catalog cache write failed: %v", err))
	}
	return catalog, nil
}

func (s *OpenAIModelsSource) refreshCached(ctx context.Context, provider string, cached Catalog, haveCache bool) (Catalog, error) {
	ifNoneMatch := ""
	if haveCache {
		ifNoneMatch = cached.ETag
	}
	fetched, err := s.fetch(ctx, provider, ifNoneMatch)
	if err != nil {
		if haveCache {
			return withStaleWarning(cached, err), nil
		}
		return Catalog{}, err
	}
	if fetched.notModified {
		unexpected := fmt.Errorf("%w: fetch catalog %s (cache %s): unexpected 304 not modified", ErrCatalogInvalid, s.url, s.cachePath(provider))
		if ifNoneMatch == "" {
			if haveCache {
				return withStaleWarning(cached, unexpected), nil
			}
			return Catalog{}, unexpected
		}
		updated := cached
		updated.FetchedAt = s.now().UTC()
		if fetched.etag != "" {
			updated.ETag = fetched.etag
		}
		updated.Warnings = nil
		if err := s.writeCache(updated); err != nil {
			updated.Warnings = append(updated.Warnings, fmt.Sprintf("catalog cache write failed: %v", err))
		}
		return updated, nil
	}
	catalog, err := s.decodeCatalog(provider, fetched)
	if err != nil {
		if haveCache {
			return withStaleWarning(cached, err), nil
		}
		return Catalog{}, err
	}
	if err := s.writeCache(catalog); err != nil {
		catalog.Warnings = append(catalog.Warnings, fmt.Sprintf("catalog cache write failed: %v", err))
	}
	return catalog, nil
}

func (s *OpenAIModelsSource) fetch(ctx context.Context, provider, ifNoneMatch string) (catalogFetch, error) {
	requestCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, s.url, nil)
	if err != nil {
		return catalogFetch{}, fmt.Errorf("build catalog request %s (cache %s): %w", s.url, s.cachePath(provider), err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", s.userAgent)
	if s.token != "" {
		req.Header.Set("Authorization", "Bearer "+s.token)
	}
	if ifNoneMatch != "" {
		req.Header.Set("If-None-Match", ifNoneMatch)
	}

	resp, err := s.client.Do(req)
	if err != nil {
		return catalogFetch{}, fmt.Errorf("%w: fetch catalog %s (cache %s): %w", ErrCatalogUnavailable, s.url, s.cachePath(provider), err)
	}
	defer func() { _ = resp.Body.Close() }()

	switch resp.StatusCode {
	case http.StatusNotModified:
		return catalogFetch{notModified: true, etag: resp.Header.Get("ETag")}, nil
	case http.StatusOK:
	default:
		return catalogFetch{}, fmt.Errorf("%w: fetch catalog %s (cache %s): server returned status %d", ErrCatalogUnavailable, s.url, s.cachePath(provider), resp.StatusCode)
	}

	bodyLimit := s.maxBytes
	if bodyLimit < math.MaxInt64 {
		bodyLimit++
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, bodyLimit))
	if err != nil {
		return catalogFetch{}, fmt.Errorf("%w: read catalog %s (cache %s): %w", ErrCatalogUnavailable, s.url, s.cachePath(provider), err)
	}
	if int64(len(body)) > s.maxBytes {
		return catalogFetch{}, fmt.Errorf("%w: read catalog %s (cache %s): body exceeds %d bytes", ErrCatalogInvalid, s.url, s.cachePath(provider), s.maxBytes)
	}
	return catalogFetch{body: body, etag: resp.Header.Get("ETag")}, nil
}

func (s *OpenAIModelsSource) decodeCatalog(provider string, fetched catalogFetch) (Catalog, error) {
	catalog, err := parseOpenAIModelsCatalog(fetched.body, provider, s.url, s.defaults, s.models, s.seed)
	if err != nil {
		return Catalog{}, fmt.Errorf("%w: parse catalog %s (cache %s): %w", ErrCatalogInvalid, s.url, s.cachePath(provider), err)
	}
	catalog.ETag = fetched.etag
	catalog.FetchedAt = s.now().UTC()
	return catalog, nil
}

func (s *OpenAIModelsSource) cachePath(provider string) string {
	return filepath.Join(s.stateDir, "cache", "openai-models", provider+".json")
}

type openAIModelsCacheFile struct {
	CacheVersion int            `json:"cache_version"`
	Source       string         `json:"source"`
	Provider     string         `json:"provider"`
	FetchedAt    string         `json:"fetched_at"`
	ETag         string         `json:"etag"`
	Models       []CatalogModel `json:"models"`
}

func (s *OpenAIModelsSource) readCache(provider string) (Catalog, bool) {
	path := s.cachePath(provider)
	file, err := os.Open(path)
	if err != nil {
		return Catalog{}, false
	}
	defer func() { _ = file.Close() }()

	data, err := io.ReadAll(io.LimitReader(file, MaxCatalogBytes+1))
	if err != nil || len(data) > MaxCatalogBytes {
		return Catalog{}, false
	}
	var cached openAIModelsCacheFile
	if err := jsonv2.Unmarshal(data, &cached); err != nil {
		return Catalog{}, false
	}
	if cached.CacheVersion != openAICatalogCacheVersion || cached.Source != s.url || cached.Provider != provider {
		return Catalog{}, false
	}
	if len(cached.Models) == 0 {
		return Catalog{}, false
	}
	fetchedAt, err := time.Parse(time.RFC3339, cached.FetchedAt)
	if err != nil {
		return Catalog{}, false
	}
	models := make(map[string]CatalogModel, len(cached.Models))
	for _, m := range cached.Models {
		if !validCatalogModelID(m.ID) || m.Provider != provider {
			return Catalog{}, false
		}
		if _, exists := models[m.ID]; exists {
			return Catalog{}, false
		}
		if m.Unavailable == "" && !validUsableCachedModel(m) {
			return Catalog{}, false
		}
		models[m.ID] = m
	}
	return Catalog{
		Provider:  provider,
		Source:    cached.Source,
		FetchedAt: fetchedAt.UTC(),
		ETag:      cached.ETag,
		Models:    models,
	}, true
}

func (s *OpenAIModelsSource) writeCache(catalog Catalog) error {
	path := s.cachePath(catalog.Provider)
	models := catalog.SortedModels()
	data, err := jsonv2.Marshal(openAIModelsCacheFile{
		CacheVersion: openAICatalogCacheVersion,
		Source:       s.url,
		Provider:     catalog.Provider,
		FetchedAt:    catalog.FetchedAt.UTC().Format(time.RFC3339),
		ETag:         catalog.ETag,
		Models:       models,
	})
	if err != nil {
		return fmt.Errorf("write catalog cache %s: %w", path, err)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, catalogCacheDirMode); err != nil {
		return fmt.Errorf("write catalog cache %s: %w", path, err)
	}
	if err := os.Chmod(dir, catalogCacheDirMode); err != nil {
		return fmt.Errorf("write catalog cache %s: %w", path, err)
	}
	temp, err := os.CreateTemp(dir, ".catalog-*.tmp")
	if err != nil {
		return fmt.Errorf("write catalog cache %s: %w", path, err)
	}
	tempName := temp.Name()
	removeTemp := true
	defer func() {
		if removeTemp {
			_ = os.Remove(tempName)
		}
	}()
	if _, err := temp.Write(data); err != nil {
		_ = temp.Close()
		return fmt.Errorf("write catalog cache %s: %w", path, err)
	}
	if err := temp.Chmod(catalogCacheFileMode); err != nil {
		_ = temp.Close()
		return fmt.Errorf("write catalog cache %s: %w", path, err)
	}
	if err := temp.Sync(); err != nil {
		_ = temp.Close()
		return fmt.Errorf("write catalog cache %s: %w", path, err)
	}
	if err := temp.Close(); err != nil {
		return fmt.Errorf("write catalog cache %s: %w", path, err)
	}
	if err := os.Rename(tempName, path); err != nil {
		return fmt.Errorf("write catalog cache %s: %w", path, err)
	}
	removeTemp = false
	return nil
}

type openAIModelsResponse struct {
	Data []openAIModelEntry `json:"data"`
}

type openAIModelEntry struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	OwnedBy string `json:"owned_by"`
}

func parseOpenAIModelsCatalog(data []byte, provider, source string, defaults OpenAIModelDefaults, overrides map[string]OpenAIModelDefaults, seed map[string]CatalogModel) (Catalog, error) {
	var document openAIModelsResponse
	if err := jsonv2.Unmarshal(data, &document); err != nil {
		return Catalog{}, fmt.Errorf("decode openai models response: %w", err)
	}
	if len(document.Data) == 0 {
		return Catalog{}, fmt.Errorf("provider %q has no models", provider)
	}
	models := make(map[string]CatalogModel, len(document.Data))
	for _, raw := range document.Data {
		if reason := catalogModelIDReason(raw.ID); reason != "" {
			return Catalog{}, errors.New(reason)
		}
		if _, exists := models[raw.ID]; exists {
			return Catalog{}, fmt.Errorf("model %q is duplicated", raw.ID)
		}
		models[raw.ID] = normalizeOpenAIModel(provider, raw.ID, defaults, overrides[raw.ID], seed[raw.ID])
	}
	return Catalog{
		Provider: provider,
		Source:   source,
		Models:   models,
	}, nil
}

func normalizeOpenAIModel(provider, id string, defaults, override OpenAIModelDefaults, seed CatalogModel) CatalogModel {
	meta := defaults
	// apply seed
	if seed.ID != "" {
		meta = mergeOpenAIDefaults(meta, seedToDefaults(seed))
	}
	// override wins over seed/default for non-zero fields
	meta = mergeOpenAIDefaults(meta, override)

	model := CatalogModel{
		ID:               id,
		Name:             meta.Name,
		Provider:         provider,
		Dialect:          meta.Dialect,
		BaseURL:          meta.BaseURL,
		ContextWindow:    meta.ContextWindow,
		InputLimit:       meta.InputLimit,
		OutputLimit:      meta.OutputLimit,
		ToolCall:         meta.ToolCall,
		ImageInput:       meta.ImageInput,
		Reasoning:        meta.Reasoning,
		ReasoningEfforts: normalizeReasoningEffortValues(meta.ReasoningEfforts),
	}
	if model.Name == "" {
		if seed.Name != "" {
			model.Name = seed.Name
		} else {
			model.Name = id
		}
	}
	// If seed provided values not representable in defaults (cost, status, deprecated, native fields) copy them.
	if seed.ID != "" {
		model.Status = seed.Status
		model.Deprecated = seed.Deprecated
		model.NativeSDK = seed.NativeSDK
		model.NativeDialect = seed.NativeDialect
		model.Translated = seed.Translated
		model.Cost = seed.Cost
		if model.Dialect == "" {
			model.Dialect = seed.Dialect
		}
		if model.BaseURL == "" {
			model.BaseURL = seed.BaseURL
		}
		if model.ContextWindow == 0 {
			model.ContextWindow = seed.ContextWindow
		}
		if model.InputLimit == 0 {
			model.InputLimit = seed.InputLimit
		}
		if model.OutputLimit == 0 {
			model.OutputLimit = seed.OutputLimit
		}
		if !model.ToolCall {
			model.ToolCall = seed.ToolCall
		}
		if !model.ImageInput {
			model.ImageInput = seed.ImageInput
		}
		if !model.Reasoning {
			model.Reasoning = seed.Reasoning
		}
		if len(model.ReasoningEfforts) == 0 {
			model.ReasoningEfforts = append([]string(nil), seed.ReasoningEfforts...)
		}
	}
	// Per-model override should win over seed for fields it sets (already merged),
	// but we copied seed fields above for missing ones; re-apply override for explicit zero? no, zero means unset.
	if override.Name != "" {
		model.Name = override.Name
	}
	if override.Dialect != "" {
		model.Dialect = override.Dialect
	}
	if override.BaseURL != "" {
		model.BaseURL = override.BaseURL
	}
	if override.ContextWindow != 0 {
		model.ContextWindow = override.ContextWindow
	}
	if override.InputLimit != 0 {
		model.InputLimit = override.InputLimit
	}
	if override.OutputLimit != 0 {
		model.OutputLimit = override.OutputLimit
	}
	if override.ToolCall {
		model.ToolCall = override.ToolCall
	}
	if override.ImageInput {
		model.ImageInput = override.ImageInput
	}
	if override.Reasoning {
		model.Reasoning = override.Reasoning
	}
	if len(override.ReasoningEfforts) > 0 {
		model.ReasoningEfforts = normalizeReasoningEffortValues(override.ReasoningEfforts)
	}

	// Validate/mark unavailable.
	reason := openAIModelUnavailableReason(model)
	model.Unavailable = reason
	if reason == "" {
		// Normalize/validate base URL the same way as models.dev.
		baseURL, baseReason := discoveredBaseURL(model.BaseURL)
		if baseReason != "" {
			model.Unavailable = baseReason
			model.BaseURL = ""
		} else {
			model.BaseURL = baseURL
		}
	}
	if model.Unavailable == "" {
		if err := model.Validate(); err != nil {
			// Keep reason stable/precise.
			model.Unavailable = strings.TrimPrefix(err.Error(), "model is not usable: ")
		}
	}
	return model
}

func seedToDefaults(seed CatalogModel) OpenAIModelDefaults {
	return OpenAIModelDefaults{
		Name:             seed.Name,
		Dialect:          seed.Dialect,
		BaseURL:          seed.BaseURL,
		ContextWindow:    seed.ContextWindow,
		InputLimit:       seed.InputLimit,
		OutputLimit:      seed.OutputLimit,
		ToolCall:         seed.ToolCall,
		ImageInput:       seed.ImageInput,
		Reasoning:        seed.Reasoning,
		ReasoningEfforts: append([]string(nil), seed.ReasoningEfforts...),
	}
}

func mergeOpenAIDefaults(base, override OpenAIModelDefaults) OpenAIModelDefaults {
	out := base
	if override.Name != "" {
		out.Name = override.Name
	}
	if override.Dialect != "" {
		out.Dialect = override.Dialect
	}
	if override.BaseURL != "" {
		out.BaseURL = override.BaseURL
	}
	if override.ContextWindow != 0 {
		out.ContextWindow = override.ContextWindow
	}
	if override.InputLimit != 0 {
		out.InputLimit = override.InputLimit
	}
	if override.OutputLimit != 0 {
		out.OutputLimit = override.OutputLimit
	}
	if override.ToolCall {
		out.ToolCall = true
	}
	if override.ImageInput {
		out.ImageInput = true
	}
	if override.Reasoning {
		out.Reasoning = true
	}
	if len(override.ReasoningEfforts) > 0 {
		out.ReasoningEfforts = append([]string(nil), override.ReasoningEfforts...)
	}
	return out
}

func normalizeReasoningEffortValues(values []string) []string {
	out := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, candidate := range values {
		value := strings.TrimSpace(candidate)
		if !ValidReasoningEffort(value) {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	slices.SortFunc(out, compareReasoningEfforts)
	if len(out) > MaxReasoningEfforts {
		out = out[:MaxReasoningEfforts]
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func openAIModelUnavailableReason(m CatalogModel) string {
	switch {
	case m.Dialect == "":
		return "missing dialect metadata (set OpenAIModelDefaults.Dialect or a per-model override)"
	case m.BaseURL == "":
		return "missing base URL metadata (set OpenAIModelDefaults.BaseURL or a per-model override)"
	case m.ContextWindow <= 0:
		return "missing context limit metadata (set OpenAIModelDefaults.ContextWindow or a per-model override)"
	case !m.ToolCall:
		return "tool calls are not configured for this model (set ToolCall in defaults/override)"
	default:
		return ""
	}
}

func validateCatalogProvider(provider string) error {
	if provider == "" {
		return fmt.Errorf("invalid catalog provider %q: must match [a-z0-9-]+", provider)
	}
	for _, r := range provider {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			continue
		}
		return fmt.Errorf("invalid catalog provider %q: must match [a-z0-9-]+", provider)
	}
	return nil
}
