package tools

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

// 3D model generation bounds. These are part of the runtime contract; changing
// one requires updating docs/limits.md.
const (
	// ModelGenerationTimeoutDefault is the default bound on one generate_model
	// provider request, covering connect, headers, and body reads.
	ModelGenerationTimeoutDefault = 300 * time.Second
	// ModelGenerationTimeoutMax is the largest accepted timeout; a larger value
	// is clamped to it.
	ModelGenerationTimeoutMax = 900 * time.Second
	// MaxModelGenerationEndpointBytes is the largest accepted 3D model provider
	// endpoint base URL.
	MaxModelGenerationEndpointBytes = 8 << 10
	// MaxModelGenerationKeyBytes is the largest accepted 3D model provider
	// bearer token.
	MaxModelGenerationKeyBytes = 4 << 10
	// MaxModelGenerationModelBytes is the largest accepted 3D model provider
	// model name.
	MaxModelGenerationModelBytes = 256

	maxModelGenPromptBytes   = 8 << 10
	maxModelGenReferences    = 4
	maxModelGenResponseBytes = 32 << 20
	maxModelGenGLBBytes      = 16 << 20
	maxModelGenErrorBytes    = 4 << 10
)

// generateModelArgs is the typed argument shape for generate_model. It must
// agree with the generate_model schema in schemas.go.
type generateModelArgs struct {
	Intent     string   `json:"intent,omitempty"`
	Prompt     string   `json:"prompt,omitempty"`
	Path       string   `json:"path"`
	References []string `json:"references,omitempty"`
}

// generateModelRequest is the validated call after defaults and caps.
type generateModelRequest struct {
	Prompt     string
	Path       string
	References []string
}

// ParseModelGenerationEndpoint validates and normalizes the operator-supplied
// 3D model provider base URL. An empty value is returned unchanged; the caller
// decides whether a provider is configured. The returned URL has no trailing
// slash so the tool can append /3d/generations.
func ParseModelGenerationEndpoint(raw string) (string, error) {
	return parseGenerationEndpoint(raw, "3D model generation", MaxModelGenerationEndpointBytes)
}

// ValidateModelGenerationConfig checks the 3D model provider configuration: the
// endpoint and model are required, the key is optional, and every value is
// bounded and header-safe.
func ValidateModelGenerationConfig(endpoint, key, model string) error {
	return validateGenerationConfig("3D model generation", endpoint, key, model,
		MaxModelGenerationEndpointBytes, MaxModelGenerationModelBytes, MaxModelGenerationKeyBytes)
}

// modelGenerationTool is the configured 3D model provider client. An
// unconfigured or inconsistent configuration fails closed with unavailable
// instead of guessing an endpoint.
type modelGenerationTool struct {
	configured bool
	configErr  error
	endpoint   string
	key        string
	model      string
	userAgent  string
	timeout    time.Duration
	client     *http.Client
}

func newModelGenerationTool(opts Options) *modelGenerationTool {
	t := &modelGenerationTool{
		userAgent: opts.UserAgent,
		endpoint:  opts.ModelGenerationURL,
		key:       opts.ModelGenerationKey,
		model:     opts.ModelGenerationModel,
		timeout:   opts.ModelGenerationTimeout,
	}
	t.configured = t.endpoint != "" || t.key != "" || t.model != ""
	if !t.configured {
		return t
	}
	endpoint, err := ParseModelGenerationEndpoint(t.endpoint)
	if err != nil {
		t.configErr = err
		return t
	}
	t.endpoint = endpoint
	if err := ValidateModelGenerationConfig(t.endpoint, t.key, t.model); err != nil {
		t.configErr = err
		return t
	}
	t.model = strings.TrimSpace(t.model)
	if t.timeout <= 0 {
		t.timeout = ModelGenerationTimeoutDefault
	}
	if t.timeout > ModelGenerationTimeoutMax {
		t.timeout = ModelGenerationTimeoutMax
	}
	t.client = newGenerationClient(t.timeout)
	return t
}

func (r *Registry) executeGenerateModel(ctx context.Context, args json.RawMessage) Result {
	if err := ctx.Err(); err != nil {
		return errorResult(err)
	}
	var a generateModelArgs
	if err := decodeArgs("generate_model", args, &a); err != nil {
		return Failure(CodeInvalidArgs, err.Error())
	}
	req, err := validateGenerateModelArgs(a)
	if err != nil {
		return invalidArgs("generate_model", "%v", err)
	}
	tool := r.modelGen
	if tool == nil || !tool.configured {
		return Failure(CodeUnavailable,
			"generate_model: no 3D model provider is configured; set the model generation endpoint and model in the host configuration")
	}
	if tool.configErr != nil {
		return Failure(CodeUnavailable, sanitizeUTF8("generate_model: invalid provider configuration: "+tool.configErr.Error()))
	}
	if strings.TrimSpace(tool.userAgent) == "" {
		return Failure(CodeUnavailable,
			"generate_model: a User-Agent is required; set it in the host configuration")
	}
	target, err := r.prepareGenerateModelTarget(req.Path)
	if err != nil {
		return errorResult(err)
	}
	refs, err := r.loadProviderImageReferences(req.References)
	if err != nil {
		return errorResult(err)
	}
	start := time.Now()
	raw, err := tool.generate(ctx, req, refs)
	if err != nil {
		return providerErrorResult(err, start)
	}
	return r.writeGeneratedModel(target, raw, start)
}

// validateGenerateModelArgs enforces the argument contract and applies the caps
// before any path or provider work.
func validateGenerateModelArgs(a generateModelArgs) (generateModelRequest, error) {
	req := generateModelRequest{Path: a.Path}
	if !utf8.ValidString(a.Prompt) {
		return generateModelRequest{}, errors.New("prompt must be valid UTF-8")
	}
	if len(a.Prompt) > maxModelGenPromptBytes {
		return generateModelRequest{}, fmt.Errorf("prompt is %d bytes; the limit is %d", len(a.Prompt), maxModelGenPromptBytes)
	}
	if len(a.References) > maxModelGenReferences {
		return generateModelRequest{}, fmt.Errorf("references has %d entries; the limit is %d", len(a.References), maxModelGenReferences)
	}
	for i, ref := range a.References {
		if ref == "" {
			return generateModelRequest{}, fmt.Errorf("references[%d] is required", i)
		}
	}
	if strings.TrimSpace(a.Prompt) != "" {
		req.Prompt = a.Prompt
	}
	req.References = a.References
	if req.Prompt == "" && len(req.References) == 0 {
		return generateModelRequest{}, errors.New("prompt or references is required")
	}
	if req.Path == "" {
		return generateModelRequest{}, errors.New("path is required")
	}
	if !strings.EqualFold(filepath.Ext(req.Path), ".glb") {
		return generateModelRequest{}, errors.New("path must end with .glb")
	}
	return req, nil
}

// prepareGenerateModelTarget normalizes the output path and validates the
// target before any provider request, so an escape, symlink, .git component,
// non-regular target, or missing parent costs no generation.
func (r *Registry) prepareGenerateModelTarget(base string) (string, error) {
	rel, err := r.workspaceRel(base)
	if err != nil {
		return "", err
	}
	if err := r.checkGeneratedTarget(rel); err != nil {
		return "", err
	}
	return rel, nil
}

// modelGenerationRequest is the JSON body for /3d/generations.
type modelGenerationRequest struct {
	Model          string `json:"model"`
	Prompt         string `json:"prompt,omitempty"`
	ResponseFormat string `json:"response_format"`
}

// modelGenerationEnvelope is the subset of the 3D provider response the tool
// consumes. Extra provider fields are ignored.
type modelGenerationEnvelope struct {
	Data  []modelGenerationItem `json:"data"`
	Error json.RawMessage       `json:"error"`
}

type modelGenerationItem struct {
	B64GLB string `json:"b64_glb"`
	URL    string `json:"url"`
}

// generate performs one provider call. Model generation is never retried
// automatically; the model decides whether to try again.
func (t *modelGenerationTool) generate(ctx context.Context, req generateModelRequest, refs []providerImageReference) ([]byte, error) {
	rctx, cancel := context.WithTimeout(ctx, t.timeout)
	defer cancel()
	httpReq, err := t.buildRequest(rctx, req, refs)
	if err != nil {
		return nil, providerErrorf(CodeInternal, "generate_model: %v", err)
	}
	resp, err := t.client.Do(httpReq)
	if err != nil {
		return nil, providerRequestError(ctx, rctx, err, "generate_model", t.endpoint, t.timeout, "request")
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxModelGenErrorBytes))
		detail := providerErrorMessage(body, t.key)
		drainWebBody(resp.Body)
		message := fmt.Sprintf("generate_model: provider %s returned HTTP %s", providerHost(t.endpoint), resp.Status)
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

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxModelGenResponseBytes+1))
	if err != nil {
		return nil, providerRequestError(ctx, rctx, err, "generate_model", t.endpoint, t.timeout, "read response")
	}
	if len(data) > maxModelGenResponseBytes {
		return nil, providerErrorf(CodeTooLarge,
			"generate_model: provider response exceeds %d bytes", maxModelGenResponseBytes)
	}
	return t.decodeModel(data)
}

// buildRequest constructs the JSON request for a prompt-only call or the
// multipart request for a call with reference images.
func (t *modelGenerationTool) buildRequest(ctx context.Context, req generateModelRequest, refs []providerImageReference) (*http.Request, error) {
	var (
		body        io.Reader
		contentType string
	)
	endpoint := t.endpoint + "/3d/generations"
	if len(refs) == 0 {
		payload, err := jsonv2.Marshal(modelGenerationRequest{
			Model:          t.model,
			Prompt:         req.Prompt,
			ResponseFormat: "b64_glb",
		})
		if err != nil {
			return nil, fmt.Errorf("encode provider request: %w", err)
		}
		body = bytes.NewReader(payload)
		contentType = "application/json"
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
		if req.Prompt != "" {
			if err := writeField("prompt", req.Prompt); err != nil {
				return nil, err
			}
		}
		if err := writeField("response_format", "b64_glb"); err != nil {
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

// decodeModel validates the provider envelope and the returned GLB.
func (t *modelGenerationTool) decodeModel(data []byte) ([]byte, error) {
	var envelope modelGenerationEnvelope
	if err := jsonv2.Unmarshal(data, &envelope); err != nil {
		return nil, providerErrorf(CodeFetchFailed, "%s",
			cleanProviderText(fmt.Sprintf("generate_model: decode provider response: %v", err), t.key))
	}
	if providerErrorPresent(envelope.Error) {
		detail := providerErrorMessage(envelope.Error, t.key)
		if detail == "" {
			detail = "unknown error"
		}
		return nil, providerErrorf(CodeFetchFailed, "generate_model: provider failed: %s", detail)
	}
	if len(envelope.Data) == 0 {
		return nil, providerErrorf(CodeFetchFailed, "generate_model: provider returned no model")
	}
	item := envelope.Data[0]
	if strings.TrimSpace(item.B64GLB) == "" {
		if item.URL != "" {
			return nil, providerErrorf(CodeFetchFailed,
				"generate_model: provider returned a URL instead of b64_glb; use an endpoint that returns base64 GLB")
		}
		return nil, providerErrorf(CodeFetchFailed, "generate_model: provider returned no b64_glb")
	}
	raw, err := decodeProviderBase64(item.B64GLB, maxModelGenGLBBytes, "model")
	if err != nil {
		if errors.Is(err, ErrTooLarge) {
			return nil, providerErrorf(CodeTooLarge, "generate_model: %v", err)
		}
		return nil, providerErrorf(CodeFetchFailed, "generate_model: %v", err)
	}
	if err := validateGLB(raw); err != nil {
		return nil, providerErrorf(CodeInvalidModel, "generate_model: provider returned an invalid GLB: %s",
			cleanProviderText(err.Error(), t.key))
	}
	return raw, nil
}

// generateModelDetails is the structured summary recorded beside the path.
type generateModelDetails struct {
	Path   string `json:"path"`
	Bytes  int    `json:"bytes"`
	SHA256 string `json:"sha256"`
}

// writeGeneratedModel writes the validated GLB atomically and builds the
// model-visible summary and details.
func (r *Registry) writeGeneratedModel(target string, raw []byte, start time.Time) Result {
	if err := r.ws.writeAtomic(target, raw, 0o644); err != nil {
		return providerErrorResult(fmt.Errorf("write %s: %w", target, err), start)
	}
	sum := sha256.Sum256(raw)
	details := generateModelDetails{
		Path:   target,
		Bytes:  len(raw),
		SHA256: hex.EncodeToString(sum[:]),
	}
	encoded, err := jsonv2.Marshal(details)
	if err != nil {
		return providerErrorResult(providerErrorf(CodeInternal, "generate_model: encode details: %v", err), start)
	}
	output := fmt.Sprintf("Generated 3D model %s (GLB, %d bytes).\nThe saved file is a static, unrigged mesh, not an animated character.\n",
		target, len(raw))
	return Result{
		OK:         true,
		Code:       CodeOK,
		Output:     output,
		Details:    encoded,
		DurationMS: time.Since(start).Milliseconds(),
	}
}
