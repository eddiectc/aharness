package tools

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/eddiectc/aharness/model"
)

// Image generation bounds. These are part of the runtime contract; changing
// one requires updating docs/limits.md.
const (
	// ImageTimeoutDefault is the default bound on one generate_image provider
	// request, covering connect, headers, and body reads.
	ImageTimeoutDefault = 120 * time.Second
	// ImageTimeoutMax is the largest accepted timeout; a larger value is
	// clamped to it.
	ImageTimeoutMax = 600 * time.Second
	// MaxImageEndpointBytes is the largest accepted image provider endpoint
	// base URL.
	MaxImageEndpointBytes = 8 << 10
	// MaxImageKeyBytes is the largest accepted image provider bearer token.
	MaxImageKeyBytes = 4 << 10
	// MaxImageModelBytes is the largest accepted image provider model name.
	MaxImageModelBytes = 256

	maxImageGenPromptBytes   = 8 << 10
	maxImageGenReferences    = 4
	maxImageGenCount         = 4
	maxImageGenSizeBytes     = 64
	maxImageGenResponseBytes = 32 << 20
	maxImageGenImageBytes    = 16 << 20
	maxImageGenErrorBytes    = 4 << 10
	maxImageGenErrorRunes    = 400
)

// generateImageArgs is the typed argument shape for generate_image. It must
// agree with the generate_image schema in schemas.go.
type generateImageArgs struct {
	Intent     string   `json:"intent,omitempty"`
	Prompt     string   `json:"prompt"`
	Path       string   `json:"path"`
	References []string `json:"references,omitempty"`
	Size       string   `json:"size,omitempty"`
	Count      *int     `json:"count,omitempty"`
}

// generateImageRequest is the validated call after defaults and caps.
type generateImageRequest struct {
	Prompt     string
	Path       string
	References []string
	Size       string
	Count      int
}

// generateImageReference is one validated, bounded reference image for the
// multipart edit request.
type generateImageReference struct {
	mediaType string
	filename  string
	data      []byte
}

// generateImageError is a coded generate_image failure. It carries an optional
// timeout flag so the result can mark TimedOut alongside CodeTimeout.
type generateImageError struct {
	code     Code
	msg      string
	timedOut bool
}

func (e *generateImageError) Error() string { return e.msg }

func imageGenErrorf(code Code, format string, args ...any) error {
	return &generateImageError{code: code, msg: fmt.Sprintf(format, args...)}
}

func imageGenTimeoutError(format string, args ...any) error {
	return &generateImageError{code: CodeTimeout, msg: fmt.Sprintf(format, args...), timedOut: true}
}

// ParseImageGenerationEndpoint validates and normalizes the operator-supplied
// OpenAI-compatible image API base URL. An empty value is returned unchanged;
// the caller decides whether a provider is configured. The returned URL has no
// trailing slash so the tool can append /images/generations or /images/edits.
func ParseImageGenerationEndpoint(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	if len(raw) > MaxImageEndpointBytes {
		return "", fmt.Errorf("invalid image generation endpoint: %d bytes exceeds the %d-byte limit", len(raw), MaxImageEndpointBytes)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid image generation endpoint %q: %w", raw, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("invalid image generation endpoint %q: scheme must be http or https", raw)
	}
	if u.Host == "" || u.Hostname() == "" {
		return "", fmt.Errorf("invalid image generation endpoint %q: missing host", raw)
	}
	if u.User != nil {
		return "", fmt.Errorf("invalid image generation endpoint %q: userinfo is not allowed", raw)
	}
	if u.RawQuery != "" || u.ForceQuery {
		return "", fmt.Errorf("invalid image generation endpoint %q: query is not allowed", raw)
	}
	if u.Fragment != "" {
		return "", fmt.Errorf("invalid image generation endpoint %q: fragment is not allowed", raw)
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath = ""
	u.Fragment = ""
	u.RawFragment = ""
	return u.String(), nil
}

// ValidateImageGenerationConfig checks the image provider configuration: the
// endpoint and model are required, the key is optional, and every value is
// bounded and header-safe.
func ValidateImageGenerationConfig(endpoint, key, model string) error {
	if endpoint == "" {
		return errors.New("image generation endpoint is required")
	}
	if _, err := ParseImageGenerationEndpoint(endpoint); err != nil {
		return err
	}
	if strings.TrimSpace(model) == "" {
		return errors.New("image generation model is required")
	}
	if len(model) > MaxImageModelBytes {
		return fmt.Errorf("invalid image generation model: %d bytes exceeds the %d-byte limit", len(model), MaxImageModelBytes)
	}
	if !utf8.ValidString(model) {
		return errors.New("invalid image generation model: must be valid UTF-8")
	}
	if hasControl(model) {
		return errors.New("invalid image generation model: control characters are not allowed")
	}
	if len(key) > MaxImageKeyBytes {
		return fmt.Errorf("invalid image generation key: %d bytes exceeds the %d-byte limit", len(key), MaxImageKeyBytes)
	}
	if hasControl(key) {
		return errors.New("invalid image generation key: control characters are not allowed")
	}
	return nil
}

// imageGenerationTool is the configured OpenAI-compatible image provider client.
// An unconfigured or inconsistent configuration fails closed with unavailable
// instead of guessing an endpoint.
type imageGenerationTool struct {
	configured bool
	configErr  error
	endpoint   string
	key        string
	model      string
	userAgent  string
	timeout    time.Duration
	client     *http.Client
}

func newImageGenerationTool(opts Options) *imageGenerationTool {
	t := &imageGenerationTool{
		userAgent: opts.UserAgent,
		endpoint:  opts.ImageGenerationURL,
		key:       opts.ImageGenerationKey,
		model:     opts.ImageGenerationModel,
		timeout:   opts.ImageGenerationTimeout,
	}
	t.configured = t.endpoint != "" || t.key != "" || t.model != ""
	if !t.configured {
		return t
	}
	endpoint, err := ParseImageGenerationEndpoint(t.endpoint)
	if err != nil {
		t.configErr = err
		return t
	}
	t.endpoint = endpoint
	if err := ValidateImageGenerationConfig(t.endpoint, t.key, t.model); err != nil {
		t.configErr = err
		return t
	}
	t.model = strings.TrimSpace(t.model)
	if t.timeout <= 0 {
		t.timeout = ImageTimeoutDefault
	}
	if t.timeout > ImageTimeoutMax {
		t.timeout = ImageTimeoutMax
	}
	t.client = newImageGenerationClient(t.timeout)
	return t
}

// newImageGenerationClient builds the dedicated provider client. It never uses
// http.DefaultClient, never reads proxy environment variables, never disables
// TLS verification, keeps no cookie jar, and never follows a redirect, so the
// bearer key cannot leave the configured endpoint.
func newImageGenerationClient(timeout time.Duration) *http.Client {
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

func (r *Registry) executeGenerateImage(ctx context.Context, args json.RawMessage) Result {
	if err := ctx.Err(); err != nil {
		return errorResult(err)
	}
	var a generateImageArgs
	if err := decodeArgs("generate_image", args, &a); err != nil {
		return Failure(CodeInvalidArgs, err.Error())
	}
	req, err := validateGenerateImageArgs(a)
	if err != nil {
		return invalidArgs("generate_image", "%v", err)
	}
	tool := r.imageGen
	if tool == nil || !tool.configured {
		return Failure(CodeUnavailable,
			"generate_image: no image provider is configured; set the image generation endpoint and model in the host configuration")
	}
	if tool.configErr != nil {
		return Failure(CodeUnavailable, sanitizeUTF8("generate_image: invalid provider configuration: "+tool.configErr.Error()))
	}
	if strings.TrimSpace(tool.userAgent) == "" {
		return Failure(CodeUnavailable,
			"generate_image: a User-Agent is required; set it in the host configuration")
	}
	targets, err := r.prepareGenerateImageTargets(req.Path, req.Count)
	if err != nil {
		return errorResult(err)
	}
	refs, err := r.loadGenerateImageReferences(req.References)
	if err != nil {
		return errorResult(err)
	}
	start := time.Now()
	images, err := tool.generate(ctx, req, refs)
	if err != nil {
		return generateImageErrorResult(err, start)
	}
	return r.writeGenerateImages(targets, images, req.Count, start)
}

// validateGenerateImageArgs enforces the argument contract and applies the
// default/cap policy before any path or provider work.
func validateGenerateImageArgs(a generateImageArgs) (generateImageRequest, error) {
	req := generateImageRequest{Path: a.Path}
	if strings.TrimSpace(a.Prompt) == "" {
		return generateImageRequest{}, errors.New("prompt is required")
	}
	if !utf8.ValidString(a.Prompt) {
		return generateImageRequest{}, errors.New("prompt must be valid UTF-8")
	}
	if len(a.Prompt) > maxImageGenPromptBytes {
		return generateImageRequest{}, fmt.Errorf("prompt is %d bytes; the limit is %d", len(a.Prompt), maxImageGenPromptBytes)
	}
	if req.Path == "" {
		return generateImageRequest{}, errors.New("path is required")
	}
	if len(a.References) > maxImageGenReferences {
		return generateImageRequest{}, fmt.Errorf("references has %d entries; the limit is %d", len(a.References), maxImageGenReferences)
	}
	for i, ref := range a.References {
		if ref == "" {
			return generateImageRequest{}, fmt.Errorf("references[%d] is required", i)
		}
	}
	req.References = a.References
	req.Size = strings.TrimSpace(a.Size)
	if len(req.Size) > maxImageGenSizeBytes {
		return generateImageRequest{}, fmt.Errorf("size is %d bytes; the limit is %d", len(req.Size), maxImageGenSizeBytes)
	}
	if !utf8.ValidString(req.Size) {
		return generateImageRequest{}, errors.New("size must be valid UTF-8")
	}
	if hasControl(req.Size) {
		return generateImageRequest{}, errors.New("size must not contain control characters")
	}
	req.Count = 1
	if a.Count != nil {
		req.Count = *a.Count
		if req.Count < 1 || req.Count > maxImageGenCount {
			return generateImageRequest{}, fmt.Errorf("count must be between 1 and %d", maxImageGenCount)
		}
	}
	req.Prompt = a.Prompt
	return req, nil
}

// prepareGenerateImageTargets normalizes the output path and validates every
// target before any provider request, so an escape, symlink, .git component,
// non-regular target, or missing parent costs no generation.
func (r *Registry) prepareGenerateImageTargets(base string, count int) ([]string, error) {
	rel, err := r.workspaceRel(base)
	if err != nil {
		return nil, err
	}
	targets := make([]string, 0, count)
	for i := range count {
		target := generatedImageTarget(rel, i)
		if err := r.checkGenerateImageTarget(target); err != nil {
			return nil, err
		}
		targets = append(targets, target)
	}
	return targets, nil
}

// generatedImageTarget derives one output path. count > 1 appends -2, -3, and
// so on before the extension.
func generatedImageTarget(base string, index int) string {
	if index == 0 {
		return base
	}
	ext := filepath.Ext(base)
	return fmt.Sprintf("%s-%d%s", strings.TrimSuffix(base, ext), index+1, ext)
}

// checkGenerateImageTarget requires an existing real parent directory and
// either a missing trailing entry or a regular, non-symlink file.
func (r *Registry) checkGenerateImageTarget(rel string) error {
	if dir := filepath.Dir(rel); dir != "." {
		info, err := r.ws.lstatComponents(dir)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("%w: %s", errNotDir, dir)
		}
	}
	info, err := r.ws.lstatComponents(rel)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%w: %s", errNotRegular, rel)
	}
	return nil
}

// loadGenerateImageReferences reads, validates, and bounds every reference
// image. PNG and JPEG sources within the read_image source cap are forwarded
// unchanged; other accepted sources are normalized for the provider.
func (r *Registry) loadGenerateImageReferences(paths []string) ([]generateImageReference, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	refs := make([]generateImageReference, 0, len(paths))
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
		refs = append(refs, generateImageReference{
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

// imageGenerationRequest is the JSON body for /images/generations.
type imageGenerationRequest struct {
	Model          string `json:"model"`
	Prompt         string `json:"prompt"`
	N              int    `json:"n"`
	Size           string `json:"size,omitempty"`
	ResponseFormat string `json:"response_format"`
}

// imageGenerationEnvelope is the subset of the OpenAI-compatible images
// response the tool consumes. Extra provider fields are ignored.
type imageGenerationEnvelope struct {
	Data  []imageGenerationItem `json:"data"`
	Error json.RawMessage       `json:"error"`
}

type imageGenerationItem struct {
	B64JSON string `json:"b64_json"`
	URL     string `json:"url"`
}

// generate performs one provider call. Generate images is never retried
// automatically; the model decides whether to try again.
func (t *imageGenerationTool) generate(ctx context.Context, req generateImageRequest, refs []generateImageReference) ([]normalizedImage, error) {
	rctx, cancel := context.WithTimeout(ctx, t.timeout)
	defer cancel()
	httpReq, err := t.buildRequest(rctx, req, refs)
	if err != nil {
		return nil, imageGenErrorf(CodeInternal, "generate_image: %v", err)
	}
	resp, err := t.client.Do(httpReq)
	if err != nil {
		return nil, t.requestError(ctx, rctx, err, "request")
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxImageGenErrorBytes))
		detail := t.providerDetail(body)
		drainWebBody(resp.Body)
		message := fmt.Sprintf("generate_image: provider %s returned HTTP %s", providerHost(t.endpoint), resp.Status)
		switch resp.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden:
			if t.key != "" {
				message += " (the provider rejected the configured key)"
			} else {
				message += " (the provider rejected the request)"
			}
		case http.StatusTooManyRequests:
			message += " (the provider is rate limiting)"
		}
		if detail != "" {
			message += ": " + detail
		}
		if resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode == http.StatusGatewayTimeout {
			return nil, &generateImageError{code: CodeTimeout, msg: message, timedOut: true}
		}
		return nil, imageGenErrorf(CodeHTTPError, "%s", message)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxImageGenResponseBytes+1))
	if err != nil {
		return nil, t.requestError(ctx, rctx, err, "read response")
	}
	if len(data) > maxImageGenResponseBytes {
		return nil, imageGenErrorf(CodeTooLarge,
			"generate_image: provider response exceeds %d bytes", maxImageGenResponseBytes)
	}
	return t.decodeImages(data, req.Count)
}

// buildRequest constructs the JSON generations request or, with reference
// images, the multipart edits request.
func (t *imageGenerationTool) buildRequest(ctx context.Context, req generateImageRequest, refs []generateImageReference) (*http.Request, error) {
	var (
		body        io.Reader
		contentType string
		endpoint    string
	)
	if len(refs) == 0 {
		payload, err := jsonv2.Marshal(imageGenerationRequest{
			Model:          t.model,
			Prompt:         req.Prompt,
			N:              req.Count,
			Size:           req.Size,
			ResponseFormat: "b64_json",
		})
		if err != nil {
			return nil, fmt.Errorf("encode provider request: %w", err)
		}
		body = bytes.NewReader(payload)
		contentType = "application/json"
		endpoint = t.endpoint + "/images/generations"
	} else {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		writeField := func(name, value string) error {
			if err := mw.WriteField(name, value); err != nil {
				return fmt.Errorf("encode multipart field %s: %w", name, err)
			}
			return nil
		}
		if err := writeField("model", t.model); err != nil {
			return nil, err
		}
		if err := writeField("prompt", req.Prompt); err != nil {
			return nil, err
		}
		if req.Size != "" {
			if err := writeField("size", req.Size); err != nil {
				return nil, err
			}
		}
		if err := writeField("n", strconv.Itoa(req.Count)); err != nil {
			return nil, err
		}
		if err := writeField("response_format", "b64_json"); err != nil {
			return nil, err
		}
		field := "image"
		if len(refs) > 1 {
			field = "image[]"
		}
		for _, ref := range refs {
			header := make(textproto.MIMEHeader)
			header.Set("Content-Disposition", mime.FormatMediaType("form-data", map[string]string{
				"name":     field,
				"filename": ref.filename,
			}))
			header.Set("Content-Type", ref.mediaType)
			part, err := mw.CreatePart(header)
			if err != nil {
				return nil, fmt.Errorf("encode multipart image: %w", err)
			}
			if _, err := part.Write(ref.data); err != nil {
				return nil, fmt.Errorf("encode multipart image: %w", err)
			}
		}
		if err := mw.Close(); err != nil {
			return nil, fmt.Errorf("finish multipart body: %w", err)
		}
		body = &buf
		contentType = mw.FormDataContentType()
		endpoint = t.endpoint + "/images/edits"
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, body)
	if err != nil {
		return nil, fmt.Errorf("build provider request: %w", err)
	}
	httpReq.Header.Set("Content-Type", contentType)
	httpReq.Header.Set("Accept", "application/json")
	httpReq.Header.Set("User-Agent", t.userAgent)
	if t.key != "" {
		httpReq.Header.Set("Authorization", "Bearer "+t.key)
	}
	return httpReq, nil
}

// requestError classifies a provider transport failure without matching error
// strings.
func (t *imageGenerationTool) requestError(parent, timeoutCtx context.Context, err error, operation string) error {
	if perr := parent.Err(); perr != nil {
		return perr
	}
	if errors.Is(timeoutCtx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) || isWebTimeout(err) {
		return imageGenTimeoutError("generate_image: provider %s %s timed out after %s",
			providerHost(t.endpoint), operation, t.timeout)
	}
	return imageGenErrorf(CodeFetchFailed, "generate_image: provider %s %s: %v",
		providerHost(t.endpoint), operation, err)
}

// decodeImages validates the provider envelope and prepares each returned
// image for the workspace.
func (t *imageGenerationTool) decodeImages(data []byte, requested int) ([]normalizedImage, error) {
	var envelope imageGenerationEnvelope
	if err := jsonv2.Unmarshal(data, &envelope); err != nil {
		return nil, imageGenErrorf(CodeFetchFailed, "%s",
			t.cleanDetail(fmt.Sprintf("generate_image: decode provider response: %v", err)))
	}
	if imageErrorPresent(envelope.Error) {
		detail := t.providerDetail(envelope.Error)
		if detail == "" {
			detail = "unknown error"
		}
		return nil, imageGenErrorf(CodeFetchFailed, "generate_image: provider failed: %s", detail)
	}
	if len(envelope.Data) == 0 {
		return nil, imageGenErrorf(CodeFetchFailed, "generate_image: provider returned no images")
	}
	limit := min(len(envelope.Data), requested)
	out := make([]normalizedImage, 0, limit)
	for i := range limit {
		item := envelope.Data[i]
		label := fmt.Sprintf("generated image %d", i+1)
		if strings.TrimSpace(item.B64JSON) == "" {
			if item.URL != "" {
				return nil, imageGenErrorf(CodeFetchFailed,
					"generate_image: %s has no b64_json (the provider returned a URL; use an endpoint that returns base64 images)", label)
			}
			return nil, imageGenErrorf(CodeFetchFailed, "generate_image: %s has no b64_json", label)
		}
		raw, err := decodeGenerateImageBase64(item.B64JSON)
		if err != nil {
			if errors.Is(err, ErrTooLarge) {
				return nil, imageGenErrorf(CodeTooLarge, "generate_image: %s: %v", label, err)
			}
			return nil, imageGenErrorf(CodeFetchFailed, "generate_image: %s: %v", label, err)
		}
		img, err := prepareGeneratedImage(label, raw)
		if err != nil {
			return nil, fmt.Errorf("generate_image: %w", err)
		}
		out = append(out, img)
	}
	return out, nil
}

func decodeGenerateImageBase64(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "data:") {
		comma := strings.IndexByte(s, ',')
		if comma < 0 {
			return nil, errors.New("malformed data URL")
		}
		s = s[comma+1:]
	}
	if base64.StdEncoding.DecodedLen(len(s)) > maxImageGenImageBytes {
		return nil, fmt.Errorf("%w: decoded image exceeds %d bytes", ErrTooLarge, maxImageGenImageBytes)
	}
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("invalid base64: %w", err)
	}
	if len(raw) > maxImageGenImageBytes {
		return nil, fmt.Errorf("%w: decoded image is %d bytes (limit %d)", ErrTooLarge, len(raw), maxImageGenImageBytes)
	}
	return raw, nil
}

// prepareGeneratedImage fully validates one provider image and makes it
// readable by read_image in the same session. A PNG or JPEG within the
// read_image source byte cap is saved unchanged, preserving alpha; a larger
// image is normalized to the delivered caps.
func prepareGeneratedImage(label string, raw []byte) (normalizedImage, error) {
	if len(raw) == 0 {
		return normalizedImage{}, fmt.Errorf("%w: %s is empty", ErrInvalidImage, label)
	}
	srcImg, err := decodeImageSource(label, raw, "")
	if err != nil {
		return normalizedImage{}, err
	}
	if (srcImg.mediaType == model.MediaTypePNG || srcImg.mediaType == model.MediaTypeJPEG) && len(raw) <= maxReadFileBytes {
		return newNormalizedImage(label, srcImg.mediaType, srcImg.width, srcImg.height, len(raw),
			raw, srcImg.mediaType, srcImg.width, srcImg.height, transformPassthrough)
	}
	return normalizeSourceImage(label, raw, srcImg)
}

// imageErrorPresent reports whether a provider error member carries a value:
// a missing, null, false, zero, empty-string, empty-array, or empty-object
// member is not an error.
func imageErrorPresent(raw json.RawMessage) bool {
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

// redact removes the configured key from model-visible text.
func (t *imageGenerationTool) redact(text string) string {
	if t.key == "" {
		return text
	}
	return strings.ReplaceAll(text, t.key, "[redacted]")
}

// cleanDetail sanitizes, collapses, redacts, and caps provider text. Redaction
// runs after sanitization and whitespace collapse so a key split by control
// characters or newlines cannot reassemble into the secret in the result.
func (t *imageGenerationTool) cleanDetail(text string) string {
	text = strings.Join(strings.Fields(sanitizeWebText(text)), " ")
	text = t.redact(text)
	return truncateRunes(text, maxImageGenErrorRunes)
}

// providerDetail extracts, sanitizes, redacts, and caps the provider's error
// text. The configured key is never returned, even if the provider splits or
// echoes it.
func (t *imageGenerationTool) providerDetail(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	return t.cleanDetail(imageProviderErrorText(body))
}

// imageProviderErrorText prefers the message inside a JSON error object or a
// top-level detail/message member, falling back to the sanitized body.
func imageProviderErrorText(body []byte) string {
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

// generateImageDetails is the structured summary recorded beside the paths.
type generateImageDetails struct {
	Requested int                   `json:"requested"`
	Returned  int                   `json:"returned"`
	Images    []generateImageDetail `json:"images"`
}

type generateImageDetail struct {
	Path            string `json:"path"`
	SourceMediaType string `json:"source_media_type"`
	SourceWidth     int    `json:"source_width"`
	SourceHeight    int    `json:"source_height"`
	SourceBytes     int    `json:"source_bytes"`
	MediaType       string `json:"media_type"`
	Width           int    `json:"width"`
	Height          int    `json:"height"`
	Bytes           int    `json:"bytes"`
	SHA256          string `json:"sha256"`
	Transform       string `json:"transform"`
}

// writeGenerateImages writes each validated image atomically to its target and
// builds the model-visible path summary and details.
func (r *Registry) writeGenerateImages(targets []string, images []normalizedImage, requested int, start time.Time) Result {
	details := generateImageDetails{Requested: requested, Returned: len(images), Images: make([]generateImageDetail, 0, len(images))}
	var b strings.Builder
	if len(images) < requested {
		fmt.Fprintf(&b, "Generated %d of %d requested images (the provider returned fewer).\n", len(images), requested)
	} else {
		fmt.Fprintf(&b, "Generated %d image(s):\n", len(images))
	}
	for i, img := range images {
		if i >= len(targets) {
			return generateImageErrorResult(imageGenErrorf(CodeInternal, "generate_image: more images than output paths"), start)
		}
		if err := r.ws.writeAtomic(targets[i], img.Data, 0o644); err != nil {
			return generateImageErrorResult(fmt.Errorf("write %s: %w", targets[i], err), start)
		}
		var summary imageDetails
		if err := jsonv2.Unmarshal(img.details, &summary); err != nil {
			return generateImageErrorResult(imageGenErrorf(CodeInternal, "generate_image: decode image details: %v", err), start)
		}
		details.Images = append(details.Images, generateImageDetail{
			Path:            targets[i],
			SourceMediaType: summary.SourceMediaType,
			SourceWidth:     summary.SourceWidth,
			SourceHeight:    summary.SourceHeight,
			SourceBytes:     summary.SourceBytes,
			MediaType:       summary.MediaType,
			Width:           summary.Width,
			Height:          summary.Height,
			Bytes:           summary.Bytes,
			SHA256:          summary.SHA256,
			Transform:       summary.Transform,
		})
		fmt.Fprintf(&b, "- %s: %s %dx%d (%.0f KiB, %s)\n",
			targets[i], summary.MediaType, summary.Width, summary.Height, float64(summary.Bytes)/1024, summary.Transform)
	}
	b.WriteString("Use read_image on a saved path to view it.\n")
	encoded, err := jsonv2.Marshal(details)
	if err != nil {
		return generateImageErrorResult(imageGenErrorf(CodeInternal, "generate_image: encode details: %v", err), start)
	}
	return Result{
		OK:         true,
		Code:       CodeOK,
		Output:     b.String(),
		Details:    encoded,
		DurationMS: time.Since(start).Milliseconds(),
	}
}

func generateImageErrorResult(err error, start time.Time) Result {
	elapsed := time.Since(start).Milliseconds()
	var ge *generateImageError
	if errors.As(err, &ge) {
		res := Failure(ge.code, sanitizeUTF8(ge.msg))
		res.TimedOut = ge.timedOut
		res.DurationMS = elapsed
		return res
	}
	res := errorResult(err)
	res.DurationMS = elapsed
	return res
}
