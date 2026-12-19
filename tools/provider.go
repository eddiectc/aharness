package tools

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/eddiectc/aharness/model"
)

// maxProviderDetailRunes bounds one sanitized provider error detail in a
// model-visible result.
const maxProviderDetailRunes = 400

// providerToolError is a coded provider failure. It carries an optional timeout
// flag so the result can mark TimedOut alongside CodeTimeout.
type providerToolError struct {
	code     Code
	msg      string
	timedOut bool
}

func (e *providerToolError) Error() string { return e.msg }

func providerErrorf(code Code, format string, args ...any) error {
	return &providerToolError{code: code, msg: fmt.Sprintf(format, args...)}
}

func providerTimeoutErrorf(format string, args ...any) error {
	return &providerToolError{code: CodeTimeout, msg: fmt.Sprintf(format, args...), timedOut: true}
}

func providerErrorResult(err error, start time.Time) Result {
	elapsed := time.Since(start).Milliseconds()
	var pe *providerToolError
	if errors.As(err, &pe) {
		res := Failure(pe.code, sanitizeUTF8(pe.msg))
		res.TimedOut = pe.timedOut
		res.DurationMS = elapsed
		return res
	}
	res := errorResult(err)
	res.DurationMS = elapsed
	return res
}

// parseGenerationEndpoint validates and normalizes an operator-supplied
// provider base URL. An empty value is returned unchanged; the caller decides
// whether a provider is configured.
func parseGenerationEndpoint(raw, kind string, maxBytes int) (string, error) {
	if raw == "" {
		return "", nil
	}
	if len(raw) > maxBytes {
		return "", fmt.Errorf("invalid %s endpoint: %d bytes exceeds the %d-byte limit", kind, len(raw), maxBytes)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid %s endpoint %q: %w", kind, raw, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("invalid %s endpoint %q: scheme must be http or https", kind, raw)
	}
	if u.Host == "" || u.Hostname() == "" {
		return "", fmt.Errorf("invalid %s endpoint %q: missing host", kind, raw)
	}
	if u.User != nil {
		return "", fmt.Errorf("invalid %s endpoint %q: userinfo is not allowed", kind, raw)
	}
	if u.RawQuery != "" || u.ForceQuery {
		return "", fmt.Errorf("invalid %s endpoint %q: query is not allowed", kind, raw)
	}
	if u.Fragment != "" {
		return "", fmt.Errorf("invalid %s endpoint %q: fragment is not allowed", kind, raw)
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath = ""
	u.Fragment = ""
	u.RawFragment = ""
	return u.String(), nil
}

// validateGenerationConfig checks a generation provider configuration: the
// endpoint and model are required, the key is optional, and every value is
// bounded and header-safe.
func validateGenerationConfig(kind, endpoint, key, model string, maxEndpointBytes, maxModelBytes, maxKeyBytes int) error {
	if endpoint == "" {
		return fmt.Errorf("%s endpoint is required", kind)
	}
	if _, err := parseGenerationEndpoint(endpoint, kind, maxEndpointBytes); err != nil {
		return err
	}
	if strings.TrimSpace(model) == "" {
		return fmt.Errorf("%s model is required", kind)
	}
	if len(model) > maxModelBytes {
		return fmt.Errorf("invalid %s model: %d bytes exceeds the %d-byte limit", kind, len(model), maxModelBytes)
	}
	if !utf8.ValidString(model) {
		return fmt.Errorf("invalid %s model: must be valid UTF-8", kind)
	}
	if hasControl(model) {
		return fmt.Errorf("invalid %s model: control characters are not allowed", kind)
	}
	if len(key) > maxKeyBytes {
		return fmt.Errorf("invalid %s key: %d bytes exceeds the %d-byte limit", kind, len(key), maxKeyBytes)
	}
	if hasControl(key) {
		return fmt.Errorf("invalid %s key: control characters are not allowed", kind)
	}
	return nil
}

// newGenerationClient builds the dedicated provider client. It never uses
// http.DefaultClient, never reads proxy environment variables, never disables
// TLS verification, keeps no cookie jar, and never follows a redirect, so the
// bearer key cannot leave the configured endpoint.
func newGenerationClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy:                  nil,
			ForceAttemptHTTP2:      true,
			TLSHandshakeTimeout:    min(10*time.Second, timeout),
			MaxResponseHeaderBytes: maxWebHeaderBytes,
			MaxIdleConns:           2,
			IdleConnTimeout:        30 * time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// providerRequestError classifies a provider transport failure without matching
// error strings.
func providerRequestError(parent, timeoutCtx context.Context, err error, toolName, endpoint string, timeout time.Duration, operation string) error {
	if perr := parent.Err(); perr != nil {
		return perr
	}
	if errors.Is(timeoutCtx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) || isWebTimeout(err) {
		return providerTimeoutErrorf("%s: provider %s %s timed out after %s",
			toolName, providerHost(endpoint), operation, timeout)
	}
	return providerErrorf(CodeFetchFailed, "%s: provider %s %s: %v",
		toolName, providerHost(endpoint), operation, err)
}

// providerImageReference is one validated, bounded reference image for a
// multipart provider request.
type providerImageReference struct {
	mediaType string
	filename  string
	data      []byte
}

// loadProviderImageReferences reads, validates, and bounds every reference
// image. PNG and JPEG sources within the read_image source cap are forwarded
// unchanged; other accepted sources are normalized for the provider.
func (r *Registry) loadProviderImageReferences(paths []string) ([]providerImageReference, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	refs := make([]providerImageReference, 0, len(paths))
	for i, refPath := range paths {
		raw, err := r.readCappedFile(refPath, maxReadFileBytes)
		if err != nil {
			return nil, err
		}
		label := fmt.Sprintf("reference %s", refPath)
		srcImg, err := decodeImageSource(label, raw, "")
		if err != nil {
			return nil, err
		}
		data := raw
		mediaType := srcImg.mediaType
		if mediaType == "image/gif" {
			img, err := normalizeSourceImage(label, raw, srcImg)
			if err != nil {
				return nil, err
			}
			data = img.Data
			mediaType = img.MediaType
		}
		refs = append(refs, providerImageReference{
			mediaType: mediaType,
			filename:  fmt.Sprintf("reference-%d%s", i+1, imageFileExtension(mediaType)),
			data:      data,
		})
	}
	return refs, nil
}

func imageFileExtension(mediaType string) string {
	switch mediaType {
	case model.MediaTypePNG:
		return ".png"
	case model.MediaTypeJPEG:
		return ".jpg"
	case "image/gif":
		return ".gif"
	default:
		return ".img"
	}
}

// decodeProviderBase64 decodes a base64 or data-URL payload under a decoded
// byte cap, naming the payload in the error.
func decodeProviderBase64(s string, maxBytes int, what string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "data:") {
		comma := strings.IndexByte(s, ',')
		if comma < 0 {
			return nil, errors.New("malformed data URL")
		}
		s = s[comma+1:]
	}
	if base64.StdEncoding.DecodedLen(len(s)) > maxBytes {
		return nil, fmt.Errorf("%w: decoded %s exceeds %d bytes", ErrTooLarge, what, maxBytes)
	}
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("invalid base64: %w", err)
	}
	if len(raw) > maxBytes {
		return nil, fmt.Errorf("%w: decoded %s is %d bytes (limit %d)", ErrTooLarge, what, len(raw), maxBytes)
	}
	return raw, nil
}

// providerErrorPresent reports whether a provider error member carries a value:
// a missing, null, false, zero, empty-string, empty-array, or empty-object
// member is not an error.
func providerErrorPresent(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return false
	}
	var value any
	if err := jsonv2.Unmarshal(trimmed, &value); err != nil {
		return true
	}
	switch v := value.(type) {
	case nil:
		return false
	case bool:
		return v
	case string:
		return strings.TrimSpace(v) != ""
	case float64:
		return v != 0
	case []any:
		return len(v) > 0
	case map[string]any:
		return len(v) > 0
	default:
		return true
	}
}

// redactProviderKey removes the configured key from model-visible text.
func redactProviderKey(text, key string) string {
	if key == "" {
		return text
	}
	return strings.ReplaceAll(text, key, "[redacted]")
}

// cleanProviderText sanitizes, collapses, redacts, and caps provider text.
// Redaction runs after sanitization and whitespace collapse so a key split by
// control characters or newlines cannot reassemble into the secret in the
// result.
func cleanProviderText(text, key string) string {
	text = strings.Join(strings.Fields(sanitizeWebText(text)), " ")
	text = redactProviderKey(text, key)
	return truncateRunes(text, maxProviderDetailRunes)
}

// providerErrorText prefers the message inside a JSON error object or a
// top-level detail/message member, falling back to the sanitized body.
func providerErrorText(body []byte) string {
	var envelope struct {
		Error   json.RawMessage `json:"error"`
		Message string          `json:"message"`
		Detail  string          `json:"detail"`
	}
	if err := jsonv2.Unmarshal(body, &envelope); err != nil {
		return string(body)
	}
	if len(envelope.Error) > 0 {
		var nested struct {
			Message string `json:"message"`
		}
		if err := jsonv2.Unmarshal(envelope.Error, &nested); err == nil && strings.TrimSpace(nested.Message) != "" {
			return nested.Message
		}
		var asString string
		if err := jsonv2.Unmarshal(envelope.Error, &asString); err == nil && strings.TrimSpace(asString) != "" {
			return asString
		}
	}
	for _, candidate := range []string{envelope.Detail, envelope.Message} {
		if strings.TrimSpace(candidate) != "" {
			return candidate
		}
	}
	return string(body)
}

// providerErrorMessage extracts, sanitizes, redacts, and caps the provider's
// error text. The configured key is never returned, even if the provider splits
// or echoes it.
func providerErrorMessage(body []byte, key string) string {
	if len(body) == 0 {
		return ""
	}
	return cleanProviderText(providerErrorText(body), key)
}
