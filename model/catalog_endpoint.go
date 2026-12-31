package model

import (
	"context"
	jsonv2 "encoding/json/v2"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

type endpointCatalog struct {
	url             string
	stateDir        string
	token           string
	client          *http.Client
	userAgent       string
	now             func() time.Time
	ttl             time.Duration
	timeout         time.Duration
	maxBytes        int64
	cacheNamespace  string
	cacheVersion    int
	cacheTimeFormat string
	cacheWriteLimit int
	redactErrors    bool
	parse           func(body []byte, provider, source string) (Catalog, error)
}

func (s endpointCatalog) withDefaults() endpointCatalog {
	if s.now == nil {
		s.now = time.Now
	}
	if s.ttl <= 0 {
		s.ttl = CatalogTTL
	}
	if s.timeout <= 0 {
		s.timeout = CatalogRequestTimeout
	}
	if s.maxBytes <= 0 {
		s.maxBytes = MaxCatalogBytes
	}
	if s.cacheTimeFormat == "" {
		s.cacheTimeFormat = time.RFC3339
	}
	return s
}

func (s *endpointCatalog) load(ctx context.Context, provider string) (Catalog, error) {
	if err := validateCatalogProvider(provider); err != nil {
		return Catalog{}, err
	}
	cached, ok := s.readCache(provider)
	if ok && s.now().Sub(cached.FetchedAt) < s.ttl {
		return cached, nil
	}
	return s.refreshCached(ctx, provider, cached, ok)
}

func (s *endpointCatalog) revalidate(ctx context.Context, provider string) (Catalog, error) {
	if err := validateCatalogProvider(provider); err != nil {
		return Catalog{}, err
	}
	cached, ok := s.readCache(provider)
	return s.refreshCached(ctx, provider, cached, ok)
}

func (s *endpointCatalog) refresh(ctx context.Context, provider string) (Catalog, error) {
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

func (s *endpointCatalog) refreshCached(ctx context.Context, provider string, cached Catalog, haveCache bool) (Catalog, error) {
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

func (s *endpointCatalog) fetch(ctx context.Context, provider, ifNoneMatch string) (catalogFetch, error) {
	requestCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, s.url, nil)
	if err != nil {
		return catalogFetch{}, fmt.Errorf("build catalog request %s (cache %s): %w", s.url, s.cachePath(provider), s.diagnosticError(err))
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
		return catalogFetch{}, fmt.Errorf("%w: fetch catalog %s (cache %s): %w", ErrCatalogUnavailable, s.url, s.cachePath(provider), s.diagnosticError(err))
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
		return catalogFetch{}, fmt.Errorf("%w: read catalog %s (cache %s): %w", ErrCatalogUnavailable, s.url, s.cachePath(provider), s.diagnosticError(err))
	}
	if int64(len(body)) > s.maxBytes {
		return catalogFetch{}, fmt.Errorf("%w: read catalog %s (cache %s): body exceeds %d bytes", ErrCatalogInvalid, s.url, s.cachePath(provider), s.maxBytes)
	}
	return catalogFetch{body: body, etag: resp.Header.Get("ETag")}, nil
}

func (s *endpointCatalog) decodeCatalog(provider string, fetched catalogFetch) (Catalog, error) {
	catalog, err := s.parse(fetched.body, provider, s.url)
	if err != nil {
		return Catalog{}, fmt.Errorf("%w: parse catalog %s (cache %s): %w", ErrCatalogInvalid, s.url, s.cachePath(provider), s.diagnosticError(err))
	}
	catalog.ETag = fetched.etag
	catalog.FetchedAt = s.now().UTC()
	return catalog, nil
}

// diagnosticError bounds and redacts untrusted text without losing error identity.
func (s *endpointCatalog) diagnosticError(err error) error {
	if !s.redactErrors {
		return err
	}
	return catalogDiagnosticError{cause: err, message: redactBody(err.Error(), s.token)}
}

type catalogDiagnosticError struct {
	cause   error
	message string
}

func (e catalogDiagnosticError) Error() string { return e.message }
func (e catalogDiagnosticError) Unwrap() error { return e.cause }

func (s *endpointCatalog) cachePath(provider string) string {
	return filepath.Join(s.stateDir, "cache", s.cacheNamespace, provider+".json")
}

func (s *endpointCatalog) readCache(provider string) (Catalog, bool) {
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
	var cached catalogCacheFile
	if err := jsonv2.Unmarshal(data, &cached); err != nil {
		return Catalog{}, false
	}
	if cached.CacheVersion != s.cacheVersion || cached.Source != s.url || cached.Provider != provider {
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

func (s *endpointCatalog) writeCache(catalog Catalog) error {
	path := s.cachePath(catalog.Provider)
	models := catalog.SortedModels()
	data, err := jsonv2.Marshal(catalogCacheFile{
		CacheVersion: s.cacheVersion,
		Source:       s.url,
		Provider:     catalog.Provider,
		FetchedAt:    catalog.FetchedAt.UTC().Format(s.cacheTimeFormat),
		ETag:         catalog.ETag,
		Models:       models,
	})
	if err != nil {
		return fmt.Errorf("write catalog cache %s: %w", path, err)
	}
	if s.cacheWriteLimit > 0 && len(data) > s.cacheWriteLimit {
		return fmt.Errorf("write catalog cache %s: normalized snapshot exceeds %d bytes", path, s.cacheWriteLimit)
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
