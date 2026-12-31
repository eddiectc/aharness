package model

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// anthropicVersion is the Anthropic Messages API version sent with every
// request. The adapter sends only fields supported across the 2023-06-01
// schema, which Anthropic and compatible gateways still accept.
const anthropicVersion = "2023-06-01"

// defaultAnthropicMaxTokens is the max_tokens value sent when the canonical
// request carries no output budget. Anthropic requires max_tokens on every
// Messages request; 8192 stays below every current Claude model's output
// ceiling and leaves room for thinking, while a host raises it explicitly
// through Limits.MaxOutputTokens.
const defaultAnthropicMaxTokens = 8192

// Anthropic is the dialect adapter for the Anthropic Messages API.
type Anthropic struct {
	transport    *httpTransport
	continuation continuationCache[[]jsontext.Value]
}

// NewAnthropic constructs an Anthropic Messages adapter. An empty baseURL
// uses DefaultBaseURL. An empty token omits Authorization and x-api-key.
// With a token, redirects must keep the original scheme, host, and port.
// userAgent is sent verbatim and is required. A non-positive timeout selects
// DefaultHTTPTimeout for buffered requests and streaming response headers;
// streaming bodies use the stream idle timeout instead of a total.
func NewAnthropic(baseURL, token, sessionID, userAgent string, timeout time.Duration) *Anthropic {
	return newAnthropic(baseURL, token, sessionID, userAgent, timeout, nil)
}

// NewAnthropicWithClient constructs an Anthropic Messages adapter with the
// caller's client on both paths; the timeout argument is then ignored. A nil
// client selects the default bounded clients. With a token, the adapter adds
// its redirect guard without modifying the supplied client. The caller's
// redirect policy can further restrict which redirects are followed.
func NewAnthropicWithClient(baseURL, token, sessionID, userAgent string, timeout time.Duration, client *http.Client) *Anthropic {
	return newAnthropic(baseURL, token, sessionID, userAgent, timeout, client)
}

func newAnthropic(baseURL, token, sessionID, userAgent string, timeout time.Duration, client *http.Client) *Anthropic {
	transport := newHTTPTransportWithClient(baseURL, "/messages", token, sessionID, userAgent, timeout, client)
	transport.headers = map[string]string{"anthropic-version": anthropicVersion}
	if token != "" {
		transport.headers["x-api-key"] = token
		transport.pinRedirectOrigin = true
	}
	return &Anthropic{
		transport:    transport,
		continuation: newContinuationCache(anthropicContinuationBytes),
	}
}

// WithSessionID returns a copy of the adapter that sends the given session ID
// in its provider header and in top-level metadata.user_id. The continuation
// cache is not shared, so a caller must build one adapter per session.
func (a *Anthropic) WithSessionID(sessionID string) *Anthropic {
	transport := *a.transport
	transport.sessionID = sessionID
	return &Anthropic{
		transport:    &transport,
		continuation: newContinuationCache(anthropicContinuationBytes),
	}
}

// WithUserAgent returns a copy of the adapter that sends the given User-Agent
// verbatim. An empty value leaves the current identity unchanged.
func (a *Anthropic) WithUserAgent(userAgent string) *Anthropic {
	if userAgent == "" {
		return a
	}
	transport := *a.transport
	transport.userAgent = userAgent
	return &Anthropic{
		transport:    &transport,
		continuation: newContinuationCache(anthropicContinuationBytes),
	}
}

// WithStreamIdleTimeout returns a copy of the adapter whose streaming
// responses fail after timeout without data. Zero disables the idle bound
// (the caller's context and the stream caps still apply); a negative value
// selects DefaultStreamIdleTimeout. The continuation cache is not shared.
func (a *Anthropic) WithStreamIdleTimeout(timeout time.Duration) *Anthropic {
	if timeout < 0 {
		timeout = DefaultStreamIdleTimeout
	}
	transport := *a.transport
	transport.streamIdle = timeout
	return &Anthropic{
		transport:    &transport,
		continuation: newContinuationCache(anthropicContinuationBytes),
	}
}

// WithStreamLoopGuard returns a copy of the adapter with the streamed-text
// loop guard enabled or disabled. The guard is on by default. The
// continuation cache is not shared.
func (a *Anthropic) WithStreamLoopGuard(enabled bool) *Anthropic {
	transport := *a.transport
	transport.loopGuard = enabled
	return &Anthropic{
		transport:    &transport,
		continuation: newContinuationCache(anthropicContinuationBytes),
	}
}

type anthropicRequest struct {
	Model        string                 `json:"model"`
	MaxTokens    int                    `json:"max_tokens"`
	System       string                 `json:"system,omitempty"`
	Messages     []anthropicMessage     `json:"messages"`
	Tools        []anthropicTool        `json:"tools,omitempty"`
	ToolChoice   *anthropicToolChoice   `json:"tool_choice,omitempty"`
	Thinking     *anthropicThinking     `json:"thinking,omitempty"`
	OutputConfig *anthropicOutputConfig `json:"output_config,omitempty"`
	Metadata     *anthropicMetadata     `json:"metadata,omitempty"`
	Stream       bool                   `json:"stream,omitempty"`
}

type anthropicMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

// anthropicBlock is one request content block. Input uses omitzero so an
// empty JSON object survives the encoder; omitempty would drop tool_use input.
type anthropicBlock struct {
	Type      string                `json:"type"`
	Text      string                `json:"text,omitempty"`
	Source    *anthropicImageSource `json:"source,omitempty"`
	ID        string                `json:"id,omitempty"`
	Name      string                `json:"name,omitempty"`
	Input     json.RawMessage       `json:"input,omitzero"`
	ToolUseID string                `json:"tool_use_id,omitempty"`
	Content   any                   `json:"content,omitempty"`
}

type anthropicImageSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
}

type anthropicTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema"`
}

type anthropicToolChoice struct {
	Type string `json:"type"`
}

type anthropicThinking struct {
	Type string `json:"type"`
}

type anthropicOutputConfig struct {
	Effort string `json:"effort,omitempty"`
}

type anthropicMetadata struct {
	UserID string `json:"user_id"`
}

type anthropicThinkingBlock struct {
	Type      string `json:"type"`
	Thinking  string `json:"thinking"`
	Signature string `json:"signature"`
}

type anthropicRedactedThinkingBlock struct {
	Type string `json:"type"`
	Data string `json:"data"`
}

type anthropicError struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

type anthropicUsage struct {
	InputTokens              int                         `json:"input_tokens"`
	OutputTokens             int                         `json:"output_tokens"`
	CacheCreationInputTokens int                         `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int                         `json:"cache_read_input_tokens"`
	OutputTokensDetails      *anthropicOutputTokenDetail `json:"output_tokens_details,omitempty"`
}

type anthropicOutputTokenDetail struct {
	ThinkingTokens int `json:"thinking_tokens"`
}

// canonical maps one Anthropic usage object into canonical accounting.
// Anthropic's input_tokens excludes cache reads and writes, so the adapter
// adds them to the canonical input total while keeping both as disjoint
// subsets.
func (u *anthropicUsage) canonical() Usage {
	if u == nil {
		return Usage{}
	}
	usage := Usage{
		InputTokens:           u.InputTokens + u.CacheCreationInputTokens + u.CacheReadInputTokens,
		OutputTokens:          u.OutputTokens,
		CachedInputTokens:     u.CacheReadInputTokens,
		CacheWriteInputTokens: u.CacheCreationInputTokens,
		Reported:              true,
	}
	if details := u.OutputTokensDetails; details != nil {
		usage.ReasoningOutputTokens = details.ThinkingTokens
	}
	return usage
}

// mergeAnthropicUsage folds a streamed cumulative usage object into dst.
// message_start carries the input and cache counts and message_delta carries
// the final output count; each field keeps the largest reported value.
func mergeAnthropicUsage(dst **anthropicUsage, src *anthropicUsage) {
	if src == nil {
		return
	}
	if *dst == nil {
		copied := *src
		if src.OutputTokensDetails != nil {
			details := *src.OutputTokensDetails
			copied.OutputTokensDetails = &details
		}
		*dst = &copied
		return
	}
	merged := **dst
	merged.InputTokens = max(merged.InputTokens, src.InputTokens)
	merged.OutputTokens = max(merged.OutputTokens, src.OutputTokens)
	merged.CacheCreationInputTokens = max(merged.CacheCreationInputTokens, src.CacheCreationInputTokens)
	merged.CacheReadInputTokens = max(merged.CacheReadInputTokens, src.CacheReadInputTokens)
	if src.OutputTokensDetails != nil {
		if merged.OutputTokensDetails == nil {
			merged.OutputTokensDetails = &anthropicOutputTokenDetail{}
		}
		merged.OutputTokensDetails.ThinkingTokens = max(merged.OutputTokensDetails.ThinkingTokens, src.OutputTokensDetails.ThinkingTokens)
	}
	*dst = &merged
}

type anthropicResponse struct {
	Type       string           `json:"type"`
	Content    []jsontext.Value `json:"content"`
	StopReason string           `json:"stop_reason"`
	Usage      *anthropicUsage  `json:"usage"`
	Error      *anthropicError  `json:"error"`
}

// anthropicCompletion is one decoded response plus the signed thinking blocks
// retained for a tool-round continuation. Response.Reasoning is the display
// copy.
type anthropicCompletion struct {
	Response     Response
	continuation []jsontext.Value
}

// Complete sends one canonical request through the Anthropic Messages wire
// format and maps the response content into the canonical response.
func (a *Anthropic) Complete(ctx context.Context, req Request) (Response, error) {
	payload, err := a.payload(req)
	if err != nil {
		return Response{}, err
	}
	body, started, err := a.transport.post(ctx, payload)
	if err != nil {
		return Response{}, err
	}
	completion, err := decodeAnthropicCompletion(body, a.transport.token)
	if err != nil {
		return Response{}, err
	}
	completion.Response.FirstTokenLatency = bufferedFirstTokenLatency(started, completion.Response)
	a.rememberContinuation(completion.Response, completion.continuation)
	return completion.Response, nil
}

// CompleteStream sends a streaming Anthropic Messages request. Text and
// thinking deltas are display-only; the assembled response is authoritative.
func (a *Anthropic) CompleteStream(ctx context.Context, req Request, stream StreamHandler) (Response, error) {
	payload, err := a.payload(req)
	if err != nil {
		return Response{}, err
	}
	payload.Stream = true
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	resp, started, err := a.transport.postStream(streamCtx, cancel, payload)
	if err != nil {
		return Response{}, err
	}
	if !isEventStream(resp.Header.Get("Content-Type")) {
		data, err := readBodyCapped(resp.Body)
		if err != nil {
			return Response{}, err
		}
		completion, err := decodeAnthropicCompletion(data, a.transport.token)
		if err != nil {
			return Response{}, err
		}
		completion.Response.FirstTokenLatency = bufferedFirstTokenLatency(started, completion.Response)
		a.rememberContinuation(completion.Response, completion.continuation)
		return completion.Response, nil
	}
	defer func() {
		_ = resp.Body.Close()
	}()
	timer := firstTokenTimer{started: started}
	completion, err := consumeAnthropicStream(resp.Body, stream, a.transport.token, a.transport.loopGuard, &timer)
	if err != nil {
		return Response{}, err
	}
	completion.Response.FirstTokenLatency = timer.latency()
	a.rememberContinuation(completion.Response, completion.continuation)
	return completion.Response, nil
}

func (a *Anthropic) payload(req Request) (anthropicRequest, error) {
	maxTokens := req.MaxOutputTokens
	if maxTokens <= 0 {
		maxTokens = defaultAnthropicMaxTokens
	}
	payload := anthropicRequest{
		Model:     req.Model,
		MaxTokens: maxTokens,
		Messages:  make([]anthropicMessage, 0, len(req.Messages)),
	}
	if req.ThinkingEffort != "" {
		payload.Thinking = &anthropicThinking{Type: "adaptive"}
		payload.OutputConfig = &anthropicOutputConfig{Effort: req.ThinkingEffort}
	}
	if a.transport.sessionID != "" {
		payload.Metadata = &anthropicMetadata{UserID: a.transport.sessionID}
	}
	for _, tool := range req.Tools {
		payload.Tools = append(payload.Tools, anthropicTool{
			Name:        tool.Name,
			Description: tool.Description,
			InputSchema: anthropicJSONObject(tool.Parameters),
		})
	}
	if len(payload.Tools) > 0 {
		payload.ToolChoice = &anthropicToolChoice{Type: "auto"}
	}

	var toolResults []any
	flushToolResults := func() {
		if len(toolResults) == 0 {
			return
		}
		payload.Messages = append(payload.Messages, anthropicMessage{Role: "user", Content: toolResults})
		toolResults = nil
	}
	for i, msg := range req.Messages {
		switch msg.Role {
		case RoleSystem:
			if i == 0 && msg.Content != "" {
				payload.System = msg.Content
			}
		case RoleUser:
			flushToolResults()
			content, err := anthropicUserContent(msg)
			if err != nil {
				return anthropicRequest{}, err
			}
			if content != nil {
				payload.Messages = append(payload.Messages, anthropicMessage{Role: "user", Content: content})
			}
		case RoleAssistant:
			flushToolResults()
			if msg.Content == "" && len(msg.ToolCalls) == 0 {
				continue
			}
			blocks := make([]any, 0, len(msg.ToolCalls)+2)
			if cached, ok := a.continuation.lookup(continuationKey(msg.Content, msg.ToolCalls)); ok {
				for _, raw := range cached {
					blocks = append(blocks, raw)
				}
			}
			if msg.Content != "" {
				blocks = append(blocks, anthropicBlock{Type: "text", Text: msg.Content})
			}
			for _, call := range msg.ToolCalls {
				blocks = append(blocks, anthropicBlock{
					Type:  "tool_use",
					ID:    call.ID,
					Name:  call.Name,
					Input: anthropicJSONObject(call.Arguments),
				})
			}
			if len(blocks) > 0 {
				payload.Messages = append(payload.Messages, anthropicMessage{Role: "assistant", Content: blocks})
			}
		case RoleTool:
			block, err := anthropicToolResultBlock(msg)
			if err != nil {
				return anthropicRequest{}, err
			}
			toolResults = append(toolResults, block)
		}
	}
	flushToolResults()
	return payload, nil
}

func anthropicUserContent(msg Message) (any, error) {
	if len(msg.Images) == 0 {
		if msg.Content == "" {
			return nil, nil
		}
		return msg.Content, nil
	}
	blocks := make([]any, 0, len(msg.Images)+1)
	if msg.Content != "" {
		blocks = append(blocks, anthropicBlock{Type: "text", Text: msg.Content})
	}
	for _, img := range msg.Images {
		block, err := anthropicImageBlock(img)
		if err != nil {
			return nil, &ProtocolError{Err: fmt.Errorf("encode anthropic request: %w", err)}
		}
		blocks = append(blocks, block)
	}
	return blocks, nil
}

func anthropicToolResultBlock(msg Message) (anthropicBlock, error) {
	block := anthropicBlock{Type: "tool_result", ToolUseID: msg.ToolCallID}
	if len(msg.Images) == 0 {
		if msg.Content != "" {
			block.Content = msg.Content
		}
		return block, nil
	}
	parts := make([]any, 0, len(msg.Images)+2)
	if msg.Content != "" {
		parts = append(parts, anthropicBlock{Type: "text", Text: msg.Content})
	}
	parts = append(parts, anthropicBlock{Type: "text", Text: toolImageCaption(msg)})
	for _, img := range msg.Images {
		image, err := anthropicImageBlock(img)
		if err != nil {
			return anthropicBlock{}, &ProtocolError{Err: fmt.Errorf("encode anthropic request: %w", err)}
		}
		parts = append(parts, image)
	}
	block.Content = parts
	return block, nil
}

func anthropicImageBlock(img ImagePart) (anthropicBlock, error) {
	data, err := imageBase64(img)
	if err != nil {
		return anthropicBlock{}, err
	}
	return anthropicBlock{
		Type: "image",
		Source: &anthropicImageSource{
			Type:      "base64",
			MediaType: img.MediaType,
			Data:      data,
		},
	}, nil
}

// anthropicJSONObject defaults a missing or null JSON value to an empty
// object, which Anthropic requires for tool input and input schemas.
func anthropicJSONObject(raw json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return json.RawMessage("{}")
	}
	return raw
}

// anthropicToolArguments defaults a missing or null tool input to an empty
// object and requires the result to be a valid JSON object.
func anthropicToolArguments(raw json.RawMessage) (json.RawMessage, error) {
	args := anthropicJSONObject(raw)
	if !jsontext.Value(args).IsValid() {
		return nil, errors.New("invalid json arguments")
	}
	trimmed := bytes.TrimSpace(args)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, errors.New("arguments must be a json object")
	}
	return args, nil
}

// rememberContinuation retains one response's signed thinking blocks for the
// next tool round.
func (a *Anthropic) rememberContinuation(resp Response, blocks []jsontext.Value) {
	if len(blocks) == 0 {
		return
	}
	a.continuation.remember(continuationKey(resp.Text, resp.ToolCalls), blocks)
}

// anthropicContinuationBytes is the cache weight of one response's signed
// thinking blocks.
func anthropicContinuationBytes(blocks []jsontext.Value) int {
	n := 0
	for _, block := range blocks {
		n += len(block)
	}
	return n
}

func decodeAnthropicCompletion(body []byte, token string) (anthropicCompletion, error) {
	var decoded anthropicResponse
	if err := jsonv2.Unmarshal(body, &decoded); err != nil {
		return anthropicCompletion{}, &ProtocolError{Err: fmt.Errorf("decode anthropic completion: %w", err)}
	}
	return anthropicFromResponse(decoded, token)
}

func anthropicFromResponse(decoded anthropicResponse, token string) (anthropicCompletion, error) {
	if decoded.Error != nil {
		return anthropicCompletion{}, anthropicProviderError(decoded.Error, token)
	}
	if decoded.Type == "error" {
		return anthropicCompletion{}, &ProtocolError{Err: errors.New("anthropic error response has no error object")}
	}
	usage := decoded.Usage.canonical()
	if err := validateUsage(usage); err != nil {
		return anthropicCompletion{}, err
	}

	var (
		text         strings.Builder
		reasoning    strings.Builder
		calls        []ToolCall
		continuation []jsontext.Value
		seen         = make(map[string]struct{})
	)
	for _, raw := range decoded.Content {
		var kind struct {
			Type string `json:"type"`
		}
		if err := jsonv2.Unmarshal(raw, &kind); err != nil {
			return anthropicCompletion{}, &ProtocolError{Err: fmt.Errorf("decode anthropic content block: %w", err)}
		}
		switch kind.Type {
		case "text":
			var block struct {
				Text string `json:"text"`
			}
			if err := jsonv2.Unmarshal(raw, &block); err != nil {
				return anthropicCompletion{}, &ProtocolError{Err: fmt.Errorf("decode anthropic text block: %w", err)}
			}
			text.WriteString(block.Text)
		case "thinking":
			var block struct {
				Thinking  string `json:"thinking"`
				Signature string `json:"signature"`
			}
			if err := jsonv2.Unmarshal(raw, &block); err != nil {
				return anthropicCompletion{}, &ProtocolError{Err: fmt.Errorf("decode anthropic thinking block: %w", err)}
			}
			if delta := acceptReasoning(reasoning.Len(), block.Thinking); delta != "" {
				reasoning.WriteString(delta)
			}
			if block.Signature != "" {
				continuation = append(continuation, append(jsontext.Value(nil), raw...))
			}
		case "redacted_thinking":
			var block struct {
				Data string `json:"data"`
			}
			if err := jsonv2.Unmarshal(raw, &block); err != nil {
				return anthropicCompletion{}, &ProtocolError{Err: fmt.Errorf("decode anthropic redacted_thinking block: %w", err)}
			}
			if block.Data != "" {
				continuation = append(continuation, append(jsontext.Value(nil), raw...))
			}
		case "tool_use":
			call, err := anthropicToolCallFromBlock(raw, seen)
			if err != nil {
				return anthropicCompletion{}, err
			}
			calls = append(calls, call)
		}
	}
	resp := Response{
		Text:         text.String(),
		Reasoning:    capReasoning(reasoning.String()),
		ToolCalls:    calls,
		FinishReason: anthropicFinishReason(decoded.StopReason, len(calls) > 0),
		Usage:        usage,
	}
	if responseContentBytes(resp) > MaxCanonicalResponse {
		return anthropicCompletion{}, &ProtocolError{Err: fmt.Errorf("assembled response exceeds %d bytes", MaxCanonicalResponse)}
	}
	return anthropicCompletion{Response: resp, continuation: continuation}, nil
}

func anthropicToolCallFromBlock(raw jsontext.Value, seen map[string]struct{}) (ToolCall, error) {
	var block struct {
		ID    string          `json:"id"`
		Name  string          `json:"name"`
		Input json.RawMessage `json:"input"`
	}
	if err := jsonv2.Unmarshal(raw, &block); err != nil {
		return ToolCall{}, &ProtocolError{Err: fmt.Errorf("decode anthropic tool_use block: %w", err)}
	}
	if block.ID == "" {
		return ToolCall{}, &ProtocolError{Err: errors.New("tool call is missing an id")}
	}
	if _, ok := seen[block.ID]; ok {
		return ToolCall{}, &ProtocolError{Err: fmt.Errorf("duplicate tool call id %q", block.ID)}
	}
	if block.Name == "" {
		return ToolCall{}, &ProtocolError{Err: fmt.Errorf("tool call %q is missing a name", block.ID)}
	}
	args, err := anthropicToolArguments(block.Input)
	if err != nil {
		return ToolCall{}, &ProtocolError{Err: fmt.Errorf("tool call %q has %w", block.ID, err)}
	}
	seen[block.ID] = struct{}{}
	return ToolCall{ID: block.ID, Name: block.Name, Arguments: args}, nil
}

func anthropicFinishReason(reason string, hasToolCalls bool) FinishReason {
	var finish FinishReason
	switch reason {
	case "", "end_turn", "stop_sequence":
		finish = FinishStop
	case "max_tokens", "model_context_window_exceeded", "server_timeout":
		// Truncated output: the agent continues once, then token_limit.
		finish = FinishLength
	case "tool_use":
		finish = FinishToolCalls
	case "refusal":
		finish = FinishContentFilter
	default:
		finish = FinishOther
	}
	if hasToolCalls && finish == FinishStop {
		finish = FinishToolCalls
	}
	return finish
}

// anthropicProviderError converts an Anthropic error object inside a 2xx body
// or stream event into a typed error. Known error types map to their HTTP
// status so the retry policy sees overload and rate-limit failures.
func anthropicProviderError(providerErr *anthropicError, token string) error {
	if providerErr == nil {
		return &ProtocolError{Err: errors.New("provider stream error")}
	}
	message := redactBody(providerErr.Message, token)
	status := anthropicErrorStatus(providerErr.Type)
	if status > 0 {
		statusText := http.StatusText(status)
		if statusText == "" {
			statusText = "Overloaded"
		}
		httpErr := &HTTPError{
			StatusCode: status,
			Status:     fmt.Sprintf("%d %s", status, statusText),
			Body:       message,
		}
		if isContextOverflow(message) {
			return &ContextOverflowError{Err: httpErr}
		}
		return httpErr
	}
	detail := "provider error"
	if kind := diagnosticValue(redactBody(providerErr.Type, token)); kind != "" {
		detail += ": " + kind
	}
	if message != "" {
		detail = "provider error: " + message
	}
	return &ProtocolError{Err: errors.New(detail)}
}

func anthropicErrorStatus(kind string) int {
	switch kind {
	case "invalid_request_error":
		return http.StatusBadRequest
	case "authentication_error":
		return http.StatusUnauthorized
	case "billing_error":
		return http.StatusPaymentRequired
	case "permission_error":
		return http.StatusForbidden
	case "not_found_error":
		return http.StatusNotFound
	case "request_too_large":
		return http.StatusRequestEntityTooLarge
	case "rate_limit_error":
		return http.StatusTooManyRequests
	case "api_error":
		return http.StatusInternalServerError
	case "timeout_error":
		return http.StatusGatewayTimeout
	case "overloaded_error":
		return 529
	default:
		return 0
	}
}

type anthropicStreamEvent struct {
	Type         string                `json:"type"`
	Index        int                   `json:"index"`
	Message      *anthropicResponse    `json:"message"`
	ContentBlock *anthropicBlockStart  `json:"content_block"`
	Delta        *anthropicStreamDelta `json:"delta"`
	Usage        *anthropicUsage       `json:"usage"`
	Error        *anthropicError       `json:"error"`
}

type anthropicBlockStart struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	Signature string          `json:"signature"`
	Data      string          `json:"data"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
}

type anthropicStreamDelta struct {
	Type        string `json:"type"`
	Text        string `json:"text"`
	PartialJSON string `json:"partial_json"`
	Thinking    string `json:"thinking"`
	Signature   string `json:"signature"`
	StopReason  string `json:"stop_reason"`
}

type anthropicStreamBlock struct {
	kind         string
	id           string
	name         string
	startInput   json.RawMessage
	emptyInputAt time.Time
	thinking     strings.Builder
	signature    strings.Builder
	data         string
	partialJSON  strings.Builder
	overflow     bool
	stopped      bool
}

func (b *anthropicStreamBlock) addThinking(delta string) {
	if b.overflow || delta == "" {
		return
	}
	if b.thinking.Len()+b.signature.Len()+len(delta) > maxContinuationBytes {
		b.overflow = true
		return
	}
	b.thinking.WriteString(delta)
}

func (b *anthropicStreamBlock) addSignature(delta string) {
	if b.overflow || delta == "" {
		return
	}
	if b.thinking.Len()+b.signature.Len()+len(delta) > maxContinuationBytes {
		b.overflow = true
		return
	}
	b.signature.WriteString(delta)
}

func (b *anthropicStreamBlock) toolCall() (ToolCall, error) {
	if b.id == "" {
		return ToolCall{}, &ProtocolError{Err: errors.New("tool call is missing an id")}
	}
	if b.name == "" {
		return ToolCall{}, &ProtocolError{Err: fmt.Errorf("tool call %q is missing a name", b.id)}
	}
	args := json.RawMessage(b.partialJSON.String())
	if b.partialJSON.Len() == 0 {
		args = b.startInput
	}
	validated, err := anthropicToolArguments(args)
	if err != nil {
		return ToolCall{}, &ProtocolError{Err: fmt.Errorf("tool call %q has %w", b.id, err)}
	}
	return ToolCall{ID: b.id, Name: b.name, Arguments: validated}, nil
}

func consumeAnthropicStream(r io.Reader, stream StreamHandler, token string, loopGuardEnabled bool, timer *firstTokenTimer) (anthropicCompletion, error) {
	dec := newSSEDecoder(r)
	var (
		text         strings.Builder
		emittedText  strings.Builder
		reasoning    strings.Builder
		emittedBytes int
		argBytes     int
		blocks       = make(map[int]*anthropicStreamBlock)
		order        []int
		stopReason   string
		usage        *anthropicUsage
		sawStop      bool
		loopGuard    streamLoopGuard
	)
	fail := func(err error) (anthropicCompletion, error) {
		if emittedBytes > 0 {
			return anthropicCompletion{}, &PartialError{Err: err, Text: partialStreamText(emittedText.String()), Bytes: emittedBytes}
		}
		return anthropicCompletion{}, err
	}
	addText := func(delta string) error {
		if delta == "" {
			return nil
		}
		timer.mark()
		if text.Len()+argBytes+len(delta) > MaxCanonicalResponse {
			return &ProtocolError{Err: fmt.Errorf("assembled response exceeds %d bytes", MaxCanonicalResponse)}
		}
		if loopGuardEnabled && loopGuard.observe(delta) {
			return &ProtocolError{Err: fmt.Errorf("%w after %d bytes of repeated assistant text", ErrStreamLoop, loopGuard.total)}
		}
		text.WriteString(delta)
		emittedText.WriteString(delta)
		emittedBytes += len(delta)
		return nil
	}
	addReasoning := func(delta string) error {
		if delta != "" {
			timer.mark()
		}
		delta = acceptReasoning(reasoning.Len(), delta)
		if delta == "" {
			return nil
		}
		reasoning.WriteString(delta)
		return stream.reasoning(delta)
	}

	for {
		event, err := dec.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fail(err)
		}
		if string(event.Data) == "[DONE]" {
			break
		}
		var chunk anthropicStreamEvent
		if err := jsonv2.Unmarshal(event.Data, &chunk); err != nil {
			return fail(&ProtocolError{Err: fmt.Errorf("decode anthropic stream event: %w", err)})
		}
		kind := chunk.Type
		if kind == "" {
			kind = event.Name
		}
		switch kind {
		case "ping":
		case "error":
			return fail(anthropicProviderError(chunk.Error, token))
		case "message_start":
			if chunk.Message == nil {
				return fail(&ProtocolError{Err: errors.New("anthropic message_start is missing a message")})
			}
			if chunk.Message.Error != nil {
				return fail(anthropicProviderError(chunk.Message.Error, token))
			}
			mergeAnthropicUsage(&usage, chunk.Message.Usage)
			if chunk.Message.StopReason != "" {
				stopReason = chunk.Message.StopReason
			}
		case "content_block_start":
			if _, exists := blocks[chunk.Index]; exists {
				return fail(&ProtocolError{Err: fmt.Errorf("duplicate content block index %d", chunk.Index)})
			}
			start := chunk.ContentBlock
			if start == nil {
				return fail(&ProtocolError{Err: errors.New("content block start is missing a block")})
			}
			block := &anthropicStreamBlock{
				kind:       start.Type,
				id:         start.ID,
				name:       start.Name,
				startInput: start.Input,
				data:       start.Data,
			}
			switch start.Type {
			case "text":
				if start.Text != "" {
					if err := addText(start.Text); err != nil {
						return fail(err)
					}
					if err := stream.text(start.Text); err != nil {
						return anthropicCompletion{}, err
					}
				}
			case "thinking":
				block.addThinking(start.Thinking)
				block.addSignature(start.Signature)
				if err := addReasoning(start.Thinking); err != nil {
					return anthropicCompletion{}, err
				}
			case "tool_use":
				input := bytes.TrimSpace(start.Input)
				if timer != nil && len(input) >= 2 && input[0] == '{' {
					if len(bytes.TrimSpace(input[1:len(input)-1])) == 0 {
						// An empty object is a placeholder if argument deltas follow.
						block.emptyInputAt = time.Now()
					} else {
						timer.mark()
					}
				}
			}
			blocks[chunk.Index] = block
			order = append(order, chunk.Index)
		case "content_block_delta":
			block := blocks[chunk.Index]
			if block == nil {
				return fail(&ProtocolError{Err: fmt.Errorf("delta for unknown content block index %d", chunk.Index)})
			}
			if chunk.Delta == nil {
				continue
			}
			delta := chunk.Delta
			switch delta.Type {
			case "text_delta":
				if block.kind != "text" {
					continue
				}
				if err := addText(delta.Text); err != nil {
					return fail(err)
				}
				if err := stream.text(delta.Text); err != nil {
					return anthropicCompletion{}, err
				}
			case "input_json_delta":
				if block.kind != "tool_use" || delta.PartialJSON == "" {
					continue
				}
				timer.mark()
				if text.Len()+argBytes+len(delta.PartialJSON) > MaxCanonicalResponse {
					return fail(&ProtocolError{Err: fmt.Errorf("assembled response exceeds %d bytes", MaxCanonicalResponse)})
				}
				block.partialJSON.WriteString(delta.PartialJSON)
				argBytes += len(delta.PartialJSON)
			case "thinking_delta":
				if block.kind != "thinking" {
					continue
				}
				block.addThinking(delta.Thinking)
				if err := addReasoning(delta.Thinking); err != nil {
					return anthropicCompletion{}, err
				}
			case "signature_delta":
				if block.kind != "thinking" {
					continue
				}
				block.addSignature(delta.Signature)
			}
		case "content_block_stop":
			block := blocks[chunk.Index]
			if block == nil {
				return fail(&ProtocolError{Err: fmt.Errorf("stop for unknown content block index %d", chunk.Index)})
			}
			if block.stopped {
				return fail(&ProtocolError{Err: fmt.Errorf("content block %d stopped twice", chunk.Index)})
			}
			block.stopped = true
		case "message_delta":
			if chunk.Delta != nil && chunk.Delta.StopReason != "" {
				stopReason = chunk.Delta.StopReason
			}
			mergeAnthropicUsage(&usage, chunk.Usage)
		case "message_stop":
			sawStop = true
		}
		if sawStop {
			break
		}
	}
	if !sawStop {
		return fail(&ProtocolError{Err: errors.New("anthropic stream ended without message_stop")})
	}
	if usage == nil {
		return fail(&ProtocolError{Err: errors.New("anthropic stream completed without usage")})
	}
	usageValue := usage.canonical()
	if err := validateUsage(usageValue); err != nil {
		return fail(err)
	}

	var (
		calls            []ToolCall
		continuation     []jsontext.Value
		seen             = make(map[string]struct{})
		dropContinuation bool
	)
	for _, index := range order {
		block := blocks[index]
		switch block.kind {
		case "thinking":
			if block.overflow {
				dropContinuation = true
				continue
			}
			signature := block.signature.String()
			if signature == "" {
				continue
			}
			raw, err := jsonv2.Marshal(anthropicThinkingBlock{
				Type:      "thinking",
				Thinking:  block.thinking.String(),
				Signature: signature,
			})
			if err != nil {
				return fail(&ProtocolError{Err: fmt.Errorf("encode anthropic thinking block: %w", err)})
			}
			continuation = append(continuation, jsontext.Value(raw))
		case "redacted_thinking":
			if block.data == "" {
				continue
			}
			raw, err := jsonv2.Marshal(anthropicRedactedThinkingBlock{
				Type: "redacted_thinking",
				Data: block.data,
			})
			if err != nil {
				return fail(&ProtocolError{Err: fmt.Errorf("encode anthropic redacted_thinking block: %w", err)})
			}
			continuation = append(continuation, jsontext.Value(raw))
		case "tool_use":
			call, err := block.toolCall()
			if err != nil {
				return fail(err)
			}
			if _, ok := seen[call.ID]; ok {
				return fail(&ProtocolError{Err: fmt.Errorf("duplicate tool call id %q", call.ID)})
			}
			seen[call.ID] = struct{}{}
			if block.partialJSON.Len() == 0 {
				timer.markAt(block.emptyInputAt)
			}
			calls = append(calls, call)
		}
	}
	out := Response{
		Text:         text.String(),
		Reasoning:    capReasoning(reasoning.String()),
		ToolCalls:    calls,
		FinishReason: anthropicFinishReason(stopReason, len(calls) > 0),
		Usage:        usageValue,
		Streamed:     true,
	}
	if responseContentBytes(out) > MaxCanonicalResponse {
		return fail(&ProtocolError{Err: fmt.Errorf("assembled response exceeds %d bytes", MaxCanonicalResponse)})
	}
	if dropContinuation {
		continuation = nil
	}
	return anthropicCompletion{Response: out, continuation: continuation}, nil
}
