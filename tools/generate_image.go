package tools

import (
	"bytes"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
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

// ParseImageGenerationEndpoint validates and normalizes the operator-supplied
// OpenAI-compatible image API base URL. An empty value is returned unchanged;
// the caller decides whether a provider is configured. The returned URL has no
// trailing slash so the tool can append /images/generations or /images/edits.
func ParseImageGenerationEndpoint(raw string) (string, error) {
	return parseGenerationEndpoint(raw, "image generation", MaxImageEndpointBytes)
}

// ValidateImageGenerationConfig checks the image provider configuration: the
// endpoint and model are required, the key is optional, and every value is
// bounded and header-safe.
func ValidateImageGenerationConfig(endpoint, key, model string) error {
	return validateGenerationConfig("image generation", endpoint, key, model,
		MaxImageEndpointBytes, MaxImageModelBytes, MaxImageKeyBytes)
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
	t.client = newGenerationClient(t.timeout)
	return t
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
	refs, err := r.loadProviderImageReferences(req.References)
	if err != nil {
		return errorResult(err)
	}
	start := time.Now()
	images, err := tool.generate(ctx, req, refs)
	if err != nil {
		return providerErrorResult(err, start)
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
		if err := r.checkGeneratedTarget(target); err != nil {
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

// checkGeneratedTarget requires an existing real parent directory and either a
// missing trailing entry or a regular, non-symlink file.
func (r *Registry) checkGeneratedTarget(rel string) error {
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
func (t *imageGenerationTool) generate(ctx context.Context, req generateImageRequest, refs []providerImageReference) ([]normalizedImage, error) {
	rctx, cancel := context.WithTimeout(ctx, t.timeout)
	defer cancel()
	httpReq, err := t.buildRequest(rctx, req, refs)
	if err != nil {
		return nil, providerErrorf(CodeInternal, "generate_image: %v", err)
	}
	resp, err := t.client.Do(httpReq)
	if err != nil {
		return nil, providerRequestError(ctx, rctx, err, "generate_image", t.endpoint, t.timeout, "request")
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxImageGenErrorBytes))
		detail := providerErrorMessage(body, t.key)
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
			return nil, &providerToolError{code: CodeTimeout, msg: message, timedOut: true}
		}
		return nil, providerErrorf(CodeHTTPError, "%s", message)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxImageGenResponseBytes+1))
	if err != nil {
		return nil, providerRequestError(ctx, rctx, err, "generate_image", t.endpoint, t.timeout, "read response")
	}
	if len(data) > maxImageGenResponseBytes {
		return nil, providerErrorf(CodeTooLarge,
			"generate_image: provider response exceeds %d bytes", maxImageGenResponseBytes)
	}
	return t.decodeImages(data, req.Count)
}

// buildRequest constructs the JSON generations request or, with reference
// images, the multipart edits request.
func (t *imageGenerationTool) buildRequest(ctx context.Context, req generateImageRequest, refs []providerImageReference) (*http.Request, error) {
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

// decodeImages validates the provider envelope and prepares each returned
// image for the workspace.
func (t *imageGenerationTool) decodeImages(data []byte, requested int) ([]normalizedImage, error) {
	var envelope imageGenerationEnvelope
	if err := jsonv2.Unmarshal(data, &envelope); err != nil {
		return nil, providerErrorf(CodeFetchFailed, "%s",
			cleanProviderText(fmt.Sprintf("generate_image: decode provider response: %v", err), t.key))
	}
	if providerErrorPresent(envelope.Error) {
		detail := providerErrorMessage(envelope.Error, t.key)
		if detail == "" {
			detail = "unknown error"
		}
		return nil, providerErrorf(CodeFetchFailed, "generate_image: provider failed: %s", detail)
	}
	if len(envelope.Data) == 0 {
		return nil, providerErrorf(CodeFetchFailed, "generate_image: provider returned no images")
	}
	limit := min(len(envelope.Data), requested)
	out := make([]normalizedImage, 0, limit)
	for i := range limit {
		item := envelope.Data[i]
		label := fmt.Sprintf("generated image %d", i+1)
		if strings.TrimSpace(item.B64JSON) == "" {
			if item.URL != "" {
				return nil, providerErrorf(CodeFetchFailed,
					"generate_image: %s has no b64_json (the provider returned a URL; use an endpoint that returns base64 images)", label)
			}
			return nil, providerErrorf(CodeFetchFailed, "generate_image: %s has no b64_json", label)
		}
		raw, err := decodeGenerateImageBase64(item.B64JSON)
		if err != nil {
			if errors.Is(err, ErrTooLarge) {
				return nil, providerErrorf(CodeTooLarge, "generate_image: %s: %v", label, err)
			}
			return nil, providerErrorf(CodeFetchFailed, "generate_image: %s: %v", label, err)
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
	return decodeProviderBase64(s, maxImageGenImageBytes, "image")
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
			return providerErrorResult(providerErrorf(CodeInternal, "generate_image: more images than output paths"), start)
		}
		if err := r.ws.writeAtomic(targets[i], img.Data, 0o644); err != nil {
			return providerErrorResult(fmt.Errorf("write %s: %w", targets[i], err), start)
		}
		var summary imageDetails
		if err := jsonv2.Unmarshal(img.details, &summary); err != nil {
			return providerErrorResult(providerErrorf(CodeInternal, "generate_image: decode image details: %v", err), start)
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
		return providerErrorResult(providerErrorf(CodeInternal, "generate_image: encode details: %v", err), start)
	}
	return Result{
		OK:         true,
		Code:       CodeOK,
		Output:     b.String(),
		Details:    encoded,
		DurationMS: time.Since(start).Milliseconds(),
	}
}
