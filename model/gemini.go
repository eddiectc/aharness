package model

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Gemini is the dialect adapter for the Google Gemini generateContent API.
type Gemini struct {
	transport    *httpTransport
	streamURL    string
	continuation continuationCache[[]geminiPart]
}

// NewGemini constructs a Gemini adapter for a model resource base URL such as
// https://opencode.ai/inference/go/google/v1beta/models/gemini-4-argon. The
// adapter appends :generateContent and :streamGenerateContent?alt=sse to
// baseURL. An empty baseURL uses DefaultBaseURL, an empty token omits
// Authorization, and userAgent is sent verbatim and is required. A non-positive
// timeout selects DefaultHTTPTimeout.
func NewGemini(baseURL, token, sessionID, userAgent string, timeout time.Duration) *Gemini {
	return newGemini(baseURL, token, sessionID, userAgent, timeout, nil)
}

// NewGeminiWithClient constructs a Gemini adapter that uses the caller's HTTP
// client exactly as supplied for buffered and streaming requests; the timeout
// argument is then ignored. A nil client selects the default bounded clients.
func NewGeminiWithClient(baseURL, token, sessionID, userAgent string, timeout time.Duration, client *http.Client) *Gemini {
	return newGemini(baseURL, token, sessionID, userAgent, timeout, client)
}

func newGemini(baseURL, token, sessionID, userAgent string, timeout time.Duration, client *http.Client) *Gemini {
	return &Gemini{
		transport:    newHTTPTransportForTarget(geminiTarget(baseURL, "generateContent", false), token, sessionID, userAgent, timeout, client),
		streamURL:    geminiTarget(baseURL, "streamGenerateContent", true),
		continuation: newContinuationCache(geminiContinuationBytes),
	}
}

// geminiTarget builds a Gemini method URL from a model resource base URL.
// Google suffixes the method onto the resource path with a colon; an empty
// path needs a separating slash so a loopback port is not read as part of the
// method.
func geminiTarget(baseURL, method string, sse bool) string {
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	trimmed := strings.TrimRight(baseURL, "/")
	if parsed, err := url.Parse(trimmed); err == nil && parsed.Path == "" {
		trimmed += "/"
	}
	target := trimmed + ":" + method
	if sse {
		target += "?alt=sse"
	}
	return target
}

// WithSessionID returns a copy of the adapter that sends the given session ID
// in its provider header. The continuation cache is not shared, so a caller
// must build one adapter per session.
func (a *Gemini) WithSessionID(sessionID string) *Gemini {
	transport := *a.transport
	transport.sessionID = sessionID
	return &Gemini{
		transport:    &transport,
		streamURL:    a.streamURL,
		continuation: newContinuationCache(geminiContinuationBytes),
	}
}

// WithUserAgent returns a copy of the adapter that sends the given User-Agent
// verbatim. An empty value leaves the current identity unchanged.
func (a *Gemini) WithUserAgent(userAgent string) *Gemini {
	if userAgent == "" {
		return a
	}
	transport := *a.transport
	transport.userAgent = userAgent
	return &Gemini{
		transport:    &transport,
		streamURL:    a.streamURL,
		continuation: newContinuationCache(geminiContinuationBytes),
	}
}

// WithStreamIdleTimeout returns a copy of the adapter whose streaming
// responses fail after timeout without data. Zero disables the idle bound
// (the caller's context and the stream caps still apply); a negative value
// selects DefaultStreamIdleTimeout. The continuation cache is not shared.
func (a *Gemini) WithStreamIdleTimeout(timeout time.Duration) *Gemini {
	if timeout < 0 {
		timeout = DefaultStreamIdleTimeout
	}
	transport := *a.transport
	transport.streamIdle = timeout
	return &Gemini{
		transport:    &transport,
		streamURL:    a.streamURL,
		continuation: newContinuationCache(geminiContinuationBytes),
	}
}

// WithStreamLoopGuard returns a copy of the adapter with the streamed-text
// loop guard enabled or disabled. The guard is on by default. The continuation
// cache is not shared.
func (a *Gemini) WithStreamLoopGuard(enabled bool) *Gemini {
	transport := *a.transport
	transport.loopGuard = enabled
	return &Gemini{
		transport:    &transport,
		streamURL:    a.streamURL,
		continuation: newContinuationCache(geminiContinuationBytes),
	}
}

type geminiRequest struct {
	Contents          []geminiContent         `json:"contents"`
	SystemInstruction *geminiContent          `json:"systemInstruction,omitempty"`
	Tools             []geminiTool            `json:"tools,omitempty"`
	GenerationConfig  *geminiGenerationConfig `json:"generationConfig,omitempty"`
}

type geminiContent struct {
	Role  string       `json:"role,omitempty"`
	Parts []geminiPart `json:"parts,omitempty"`
}

type geminiPart struct {
	Text             string                  `json:"text,omitempty"`
	Thought          bool                    `json:"thought,omitzero"`
	ThoughtSignature string                  `json:"thoughtSignature,omitempty"`
	FunctionCall     *geminiFunctionCall     `json:"functionCall,omitempty"`
	FunctionResponse *geminiFunctionResponse `json:"functionResponse,omitempty"`
	InlineData       *geminiInlineData       `json:"inlineData,omitempty"`
}

type geminiFunctionCall struct {
	ID   string          `json:"id,omitempty"`
	Name string          `json:"name"`
	Args json.RawMessage `json:"args"`
}

type geminiFunctionResponse struct {
	ID       string                     `json:"id,omitempty"`
	Name     string                     `json:"name"`
	Response geminiFunctionResponseBody `json:"response"`
}

type geminiFunctionResponseBody struct {
	Name    string `json:"name,omitempty"`
	Content string `json:"content"`
}

type geminiInlineData struct {
	MimeType string `json:"mimeType"`
	Data     string `json:"data"`
}

type geminiTool struct {
	FunctionDeclarations []geminiFunctionDeclaration `json:"functionDeclarations"`
}

type geminiFunctionDeclaration struct {
	Name                 string          `json:"name"`
	Description          string          `json:"description,omitempty"`
	ParametersJSONSchema json.RawMessage `json:"parametersJsonSchema"`
}

type geminiGenerationConfig struct {
	MaxOutputTokens int                   `json:"maxOutputTokens,omitzero"`
	ThinkingConfig  *geminiThinkingConfig `json:"thinkingConfig,omitempty"`
}

type geminiThinkingConfig struct {
	ThinkingLevel   string `json:"thinkingLevel,omitempty"`
	IncludeThoughts bool   `json:"includeThoughts"`
}

type geminiResponse struct {
	Candidates     []geminiCandidate     `json:"candidates"`
	PromptFeedback *geminiPromptFeedback `json:"promptFeedback"`
	UsageMetadata  *geminiUsage          `json:"usageMetadata"`
	ResponseID     string                `json:"responseId"`
	Error          *geminiError          `json:"error"`
}

type geminiCandidate struct {
	Content      geminiContent `json:"content"`
	FinishReason string        `json:"finishReason"`
	Index        int           `json:"index"`
}

type geminiPromptFeedback struct {
	BlockReason string `json:"blockReason"`
}

type geminiError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Status  string `json:"status"`
}

type geminiUsage struct {
	PromptTokenCount        int `json:"promptTokenCount"`
	CandidatesTokenCount    int `json:"candidatesTokenCount"`
	CachedContentTokenCount int `json:"cachedContentTokenCount"`
	ThoughtsTokenCount      int `json:"thoughtsTokenCount"`
	ToolUsePromptTokenCount int `json:"toolUsePromptTokenCount"`
}

// canonical maps Gemini usage into canonical accounting. Gemini reports tool
// prompt tokens separately from prompt tokens and thought tokens separately
// from candidates, so both are folded into the canonical totals while the
// cached and reasoning counts remain disjoint subsets.
func (u *geminiUsage) canonical() Usage {
	if u == nil {
		return Usage{}
	}
	return Usage{
		InputTokens:           u.PromptTokenCount + u.ToolUsePromptTokenCount,
		OutputTokens:          u.CandidatesTokenCount + u.ThoughtsTokenCount,
		CachedInputTokens:     u.CachedContentTokenCount,
		ReasoningOutputTokens: u.ThoughtsTokenCount,
		Reported:              true,
	}
}

// geminiCompletion is one decoded Gemini response plus the native model parts
// retained for a tool-round continuation. Response.Reasoning is the display
// copy.
type geminiCompletion struct {
	Response     Response
	continuation []geminiPart
}

type geminiPendingCall struct {
	id   string
	name string
	args json.RawMessage
}

// Complete sends one canonical request through the Gemini generateContent wire
// format and maps the first candidate into the canonical response.
func (a *Gemini) Complete(ctx context.Context, req Request) (Response, error) {
	payload, err := a.payload(req)
	if err != nil {
		return Response{}, err
	}
	body, started, err := a.transport.post(ctx, payload)
	if err != nil {
		return Response{}, err
	}
	completion, err := decodeGeminiCompletion(body, a.transport.token)
	if err != nil {
		return Response{}, err
	}
	completion.Response.FirstTokenLatency = bufferedFirstTokenLatency(started, completion.Response)
	a.rememberContinuation(completion.Response, completion.continuation)
	return completion.Response, nil
}

// CompleteStream sends a streaming Gemini streamGenerateContent request.
// Assistant-text and thinking deltas are display-only; the assembled response
// is authoritative.
func (a *Gemini) CompleteStream(ctx context.Context, req Request, stream StreamHandler) (Response, error) {
	payload, err := a.payload(req)
	if err != nil {
		return Response{}, err
	}
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	resp, started, err := a.transport.postStreamAt(streamCtx, cancel, a.streamURL, payload)
	if err != nil {
		return Response{}, err
	}
	if !isEventStream(resp.Header.Get("Content-Type")) {
		data, err := readBodyCapped(resp.Body)
		if err != nil {
			return Response{}, err
		}
		completion, err := decodeGeminiCompletion(data, a.transport.token)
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
	completion, err := consumeGeminiStream(resp.Body, stream, a.transport.token, a.transport.loopGuard, &timer)
	if err != nil {
		return Response{}, err
	}
	completion.Response.FirstTokenLatency = timer.latency()
	a.rememberContinuation(completion.Response, completion.continuation)
	return completion.Response, nil
}

func (a *Gemini) payload(req Request) (geminiRequest, error) {
	payload := geminiRequest{
		Contents: make([]geminiContent, 0, len(req.Messages)),
		GenerationConfig: &geminiGenerationConfig{
			MaxOutputTokens: req.MaxOutputTokens,
			ThinkingConfig: &geminiThinkingConfig{
				ThinkingLevel:   req.ThinkingEffort,
				IncludeThoughts: true,
			},
		},
	}
	if len(req.Tools) > 0 {
		declarations := make([]geminiFunctionDeclaration, 0, len(req.Tools))
		for _, tool := range req.Tools {
			declarations = append(declarations, geminiFunctionDeclaration{
				Name:                 tool.Name,
				Description:          tool.Description,
				ParametersJSONSchema: geminiJSONObject(tool.Parameters),
			})
		}
		payload.Tools = []geminiTool{{FunctionDeclarations: declarations}}
	}

	callNames := make(map[string]string)
	var toolParts []geminiPart
	flushToolParts := func() {
		if len(toolParts) == 0 {
			return
		}
		payload.Contents = append(payload.Contents, geminiContent{Role: "user", Parts: toolParts})
		toolParts = nil
	}
	for i, msg := range req.Messages {
		switch msg.Role {
		case RoleSystem:
			if i == 0 && msg.Content != "" {
				payload.SystemInstruction = &geminiContent{Parts: []geminiPart{{Text: msg.Content}}}
			}
		case RoleUser:
			flushToolParts()
			parts := make([]geminiPart, 0, len(msg.Images)+1)
			if msg.Content != "" {
				parts = append(parts, geminiPart{Text: msg.Content})
			}
			imageParts, err := geminiImageParts(msg.Images)
			if err != nil {
				return geminiRequest{}, &ProtocolError{Err: fmt.Errorf("encode gemini request: %w", err)}
			}
			parts = append(parts, imageParts...)
			if len(parts) > 0 {
				payload.Contents = append(payload.Contents, geminiContent{Role: "user", Parts: parts})
			}
		case RoleAssistant:
			flushToolParts()
			for _, call := range msg.ToolCalls {
				callNames[call.ID] = call.Name
			}
			if msg.Content != "" || len(msg.ToolCalls) > 0 {
				if cached, ok := a.continuation.lookup(continuationKey(msg.Content, msg.ToolCalls)); ok && len(cached) > 0 {
					payload.Contents = append(payload.Contents, geminiContent{Role: "model", Parts: cached})
					continue
				}
			}
			parts := make([]geminiPart, 0, len(msg.ToolCalls)+1)
			if msg.Content != "" {
				parts = append(parts, geminiPart{Text: msg.Content})
			}
			for _, call := range msg.ToolCalls {
				parts = append(parts, geminiPart{FunctionCall: &geminiFunctionCall{
					ID:   call.ID,
					Name: call.Name,
					Args: geminiJSONObject(call.Arguments),
				}})
			}
			if len(parts) > 0 {
				payload.Contents = append(payload.Contents, geminiContent{Role: "model", Parts: parts})
			}
		case RoleTool:
			name := msg.Name
			if name == "" {
				name = callNames[msg.ToolCallID]
			}
			toolParts = append(toolParts, geminiPart{FunctionResponse: &geminiFunctionResponse{
				ID:       msg.ToolCallID,
				Name:     name,
				Response: geminiFunctionResponseBody{Name: name, Content: msg.Content},
			}})
			if len(msg.Images) > 0 {
				imageParts, err := geminiImageParts(msg.Images)
				if err != nil {
					return geminiRequest{}, &ProtocolError{Err: fmt.Errorf("encode gemini request: %w", err)}
				}
				toolParts = append(toolParts, geminiPart{Text: toolImageCaption(msg)})
				toolParts = append(toolParts, imageParts...)
			}
		}
	}
	flushToolParts()
	return payload, nil
}

// geminiImageParts maps image parts to Gemini inlineData parts.
func geminiImageParts(images []ImagePart) ([]geminiPart, error) {
	if len(images) == 0 {
		return nil, nil
	}
	parts := make([]geminiPart, 0, len(images))
	for _, img := range images {
		data, err := imageBase64(img)
		if err != nil {
			return nil, err
		}
		parts = append(parts, geminiPart{InlineData: &geminiInlineData{
			MimeType: img.MediaType,
			Data:     data,
		}})
	}
	return parts, nil
}

// rememberContinuation retains one response's native model parts for the next
// tool round.
func (a *Gemini) rememberContinuation(resp Response, parts []geminiPart) {
	if len(parts) == 0 {
		return
	}
	a.continuation.remember(continuationKey(resp.Text, resp.ToolCalls), parts)
}

// geminiContinuationBytes is the cache weight of one response's native parts.
func geminiContinuationBytes(parts []geminiPart) int {
	n := 0
	for _, part := range parts {
		n += len(part.Text) + len(part.ThoughtSignature) + 32
		if fc := part.FunctionCall; fc != nil {
			n += len(fc.ID) + len(fc.Name) + len(fc.Args) + 32
		}
	}
	return n
}

func decodeGeminiCompletion(body []byte, token string) (geminiCompletion, error) {
	var decoded geminiResponse
	if err := jsonv2.Unmarshal(body, &decoded); err != nil {
		return geminiCompletion{}, &ProtocolError{Err: fmt.Errorf("decode gemini completion: %w", err)}
	}
	return geminiFromResponse(decoded, token, false)
}

func geminiFromResponse(decoded geminiResponse, token string, streamed bool) (geminiCompletion, error) {
	if decoded.Error != nil {
		return geminiCompletion{}, geminiProviderError(decoded.Error, token)
	}
	if len(decoded.Candidates) == 0 {
		if geminiPromptBlocked(decoded.PromptFeedback) {
			return geminiFinalize(geminiState{usage: decoded.UsageMetadata, promptBlocked: true, responseID: decoded.ResponseID}, streamed)
		}
		return geminiCompletion{}, &ProtocolError{Err: errors.New("gemini completion has no candidates")}
	}
	candidate := decoded.Candidates[0]
	state := geminiState{
		seenIDs:       make(map[string]struct{}),
		usage:         decoded.UsageMetadata,
		finishReason:  candidate.FinishReason,
		promptBlocked: geminiPromptBlocked(decoded.PromptFeedback),
		responseID:    decoded.ResponseID,
	}
	for _, part := range candidate.Content.Parts {
		if err := state.addPart(part); err != nil {
			return geminiCompletion{}, err
		}
	}
	return geminiFinalize(state, streamed)
}

// geminiState accumulates one response's canonical fields and its native parts
// for continuation.
type geminiState struct {
	text            strings.Builder
	reasoning       strings.Builder
	calls           []geminiPendingCall
	parts           []geminiPart
	callPartIndexes []int
	seenIDs         map[string]struct{}
	hasContinuation bool
	usage           *geminiUsage
	finishReason    string
	promptBlocked   bool
	responseID      string
}

func (s *geminiState) addPart(part geminiPart) error {
	switch {
	case part.Thought:
		s.hasContinuation = true
		if delta := acceptReasoning(s.reasoning.Len(), part.Text); delta != "" {
			s.reasoning.WriteString(delta)
		}
		s.parts = append(s.parts, geminiPart{
			Text:             part.Text,
			Thought:          true,
			ThoughtSignature: part.ThoughtSignature,
		})
	case part.FunctionCall != nil:
		call, replayed, err := geminiFunctionCallPart(part, s.seenIDs)
		if err != nil {
			return err
		}
		s.calls = append(s.calls, call)
		s.callPartIndexes = append(s.callPartIndexes, len(s.parts))
		s.parts = append(s.parts, replayed)
		if part.ThoughtSignature != "" {
			s.hasContinuation = true
		}
	case part.Text != "" || part.ThoughtSignature != "":
		if part.Text != "" {
			s.text.WriteString(part.Text)
		}
		if part.ThoughtSignature != "" {
			s.hasContinuation = true
		}
		s.parts = append(s.parts, geminiPart{
			Text:             part.Text,
			ThoughtSignature: part.ThoughtSignature,
		})
	}
	return nil
}

func geminiJSONObject(raw json.RawMessage) json.RawMessage {
	if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return json.RawMessage("{}")
	}
	return raw
}

func geminiFunctionCallPart(part geminiPart, seen map[string]struct{}) (geminiPendingCall, geminiPart, error) {
	call := part.FunctionCall
	if call.Name == "" {
		return geminiPendingCall{}, geminiPart{}, &ProtocolError{Err: errors.New("function call is missing a name")}
	}
	if call.ID != "" {
		if _, ok := seen[call.ID]; ok {
			return geminiPendingCall{}, geminiPart{}, &ProtocolError{Err: fmt.Errorf("duplicate tool call id %q", call.ID)}
		}
		seen[call.ID] = struct{}{}
	}
	args := geminiJSONObject(call.Args)
	if !jsontext.Value(args).IsValid() {
		label := call.ID
		if label == "" {
			label = call.Name
		}
		return geminiPendingCall{}, geminiPart{}, &ProtocolError{Err: fmt.Errorf("tool call %q has invalid json arguments", label)}
	}
	pending := geminiPendingCall{id: call.ID, name: call.Name, args: args}
	replayed := geminiPart{
		ThoughtSignature: part.ThoughtSignature,
		FunctionCall: &geminiFunctionCall{
			ID:   call.ID,
			Name: call.Name,
			Args: args,
		},
	}
	return pending, replayed, nil
}

func geminiFinalize(state geminiState, streamed bool) (geminiCompletion, error) {
	if streamed && state.usage == nil {
		return geminiCompletion{}, &ProtocolError{Err: errors.New("gemini stream completed without usage")}
	}
	usage := state.usage.canonical()
	if err := validateUsage(usage); err != nil {
		return geminiCompletion{}, err
	}
	used := make(map[string]struct{}, len(state.calls))
	for id := range state.seenIDs {
		used[id] = struct{}{}
	}
	seed := state.responseID
	if seed == "" {
		seed = geminiCallSeed(state.parts)
	}
	calls := make([]ToolCall, 0, len(state.calls))
	for i, call := range state.calls {
		id := call.id
		if id == "" {
			id = geminiSyntheticID(seed, i, used)
			if idx := state.callPartIndexes[i]; idx >= 0 && idx < len(state.parts) && state.parts[idx].FunctionCall != nil {
				state.parts[idx].FunctionCall.ID = id
			}
		}
		calls = append(calls, ToolCall{ID: id, Name: call.name, Arguments: call.args})
	}
	resp := Response{
		Text:         state.text.String(),
		Reasoning:    capReasoning(state.reasoning.String()),
		ToolCalls:    calls,
		FinishReason: geminiFinishReason(state.finishReason, state.promptBlocked, len(calls) > 0),
		Usage:        usage,
		Streamed:     streamed,
	}
	if responseContentBytes(resp) > MaxCanonicalResponse {
		return geminiCompletion{}, &ProtocolError{Err: fmt.Errorf("assembled response exceeds %d bytes", MaxCanonicalResponse)}
	}
	var continuation []geminiPart
	if state.hasContinuation && len(state.parts) > 0 {
		continuation = state.parts
	}
	return geminiCompletion{Response: resp, continuation: continuation}, nil
}

// geminiCallSeed fingerprints the wire response parts so synthesized call IDs
// are deterministic for the same response and distinct across turns with
// different thought material.
func geminiCallSeed(parts []geminiPart) string {
	h := sha256.New()
	writeGeminiSeedString := func(value string) {
		var size [8]byte
		n := uint64(len(value))
		for i := range size {
			size[i] = byte(n >> (8 * i))
		}
		_, _ = h.Write(size[:])
		_, _ = h.Write([]byte(value))
	}
	for _, part := range parts {
		writeGeminiSeedString(part.Text)
		writeGeminiSeedString(part.ThoughtSignature)
		if part.Thought {
			writeGeminiSeedString("thought")
		}
		if fc := part.FunctionCall; fc != nil {
			writeGeminiSeedString(fc.ID)
			writeGeminiSeedString(fc.Name)
			writeGeminiSeedString(string(fc.Args))
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

func geminiSyntheticID(seed string, index int, used map[string]struct{}) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d", seed, index)))
	base := "gemini_call_" + hex.EncodeToString(sum[:8])
	id := base
	for suffix := 1; ; suffix++ {
		if _, ok := used[id]; !ok {
			used[id] = struct{}{}
			return id
		}
		id = fmt.Sprintf("%s_%d", base, suffix)
	}
}

func geminiPromptBlocked(feedback *geminiPromptFeedback) bool {
	if feedback == nil {
		return false
	}
	switch strings.ToUpper(feedback.BlockReason) {
	case "", "BLOCK_REASON_UNSPECIFIED":
		return false
	default:
		return true
	}
}

func geminiFinishReason(reason string, promptBlocked, hasToolCalls bool) FinishReason {
	var finish FinishReason
	switch strings.ToUpper(reason) {
	case "", "FINISH_REASON_UNSPECIFIED", "STOP":
		finish = FinishStop
	case "MAX_TOKENS", "CONTINUATION":
		finish = FinishLength
	case "SAFETY", "RECITATION", "LANGUAGE", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII",
		"IMAGE_SAFETY", "IMAGE_PROHIBITED_CONTENT", "IMAGE_OTHER", "NO_IMAGE", "IMAGE_RECITATION":
		finish = FinishContentFilter
	default:
		finish = FinishOther
	}
	if reason == "" && promptBlocked {
		finish = FinishContentFilter
	}
	if hasToolCalls && finish == FinishStop {
		finish = FinishToolCalls
	}
	return finish
}

// geminiProviderError converts a provider error object inside a 2xx body or
// stream into a typed error.
func geminiProviderError(providerErr *geminiError, token string) error {
	if providerErr == nil {
		return &ProtocolError{Err: errors.New("provider stream error")}
	}
	message := redactBody(providerErr.Message, token)
	status := strings.TrimSpace(providerErr.Status)
	if providerErr.Code > 0 {
		if status == "" {
			status = http.StatusText(providerErr.Code)
		}
		httpErr := &HTTPError{
			StatusCode: providerErr.Code,
			Status:     fmt.Sprintf("%d %s", providerErr.Code, status),
			Body:       message,
		}
		if isContextOverflow(message) {
			return &ContextOverflowError{Err: httpErr}
		}
		return httpErr
	}
	detail := "provider error"
	switch {
	case message != "":
		detail += ": " + message
	case status != "":
		detail += ": " + status
	}
	return &ProtocolError{Err: errors.New(detail)}
}

func consumeGeminiStream(r io.Reader, stream StreamHandler, token string, loopGuardEnabled bool, timer *firstTokenTimer) (geminiCompletion, error) {
	dec := newSSEDecoder(r)
	state := geminiState{seenIDs: make(map[string]struct{})}
	var (
		emittedText  strings.Builder
		emittedBytes int
		argBytes     int
		loopGuard    streamLoopGuard
	)
	fail := func(err error) (geminiCompletion, error) {
		if emittedBytes > 0 {
			return geminiCompletion{}, &PartialError{Err: err, Text: partialStreamText(emittedText.String()), Bytes: emittedBytes}
		}
		return geminiCompletion{}, err
	}

	for {
		event, err := dec.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fail(err)
		}
		data := string(event.Data)
		if data == "[DONE]" {
			break
		}
		var chunk geminiResponse
		if err := jsonv2.Unmarshal(event.Data, &chunk); err != nil {
			return fail(&ProtocolError{Err: fmt.Errorf("decode gemini stream event: %w", err)})
		}
		if chunk.Error != nil {
			return fail(geminiProviderError(chunk.Error, token))
		}
		if chunk.ResponseID != "" {
			state.responseID = chunk.ResponseID
		}
		if chunk.UsageMetadata != nil {
			state.usage = chunk.UsageMetadata
		}
		if geminiPromptBlocked(chunk.PromptFeedback) {
			state.promptBlocked = true
		}
		if len(chunk.Candidates) == 0 {
			continue
		}
		candidate := chunk.Candidates[0]
		if candidate.FinishReason != "" {
			state.finishReason = candidate.FinishReason
		}
		for _, part := range candidate.Content.Parts {
			switch {
			case part.Thought:
				state.hasContinuation = true
				if part.Text != "" {
					timer.mark()
				}
				if delta := acceptReasoning(state.reasoning.Len(), part.Text); delta != "" {
					state.reasoning.WriteString(delta)
					if err := stream.reasoning(delta); err != nil {
						return geminiCompletion{}, err
					}
				}
				state.parts = append(state.parts, geminiPart{
					Text:             part.Text,
					Thought:          true,
					ThoughtSignature: part.ThoughtSignature,
				})
			case part.FunctionCall != nil:
				call, replayed, err := geminiFunctionCallPart(part, state.seenIDs)
				if err != nil {
					return fail(err)
				}
				// Gemini delivers function calls with their arguments as whole parts.
				timer.mark()
				if state.text.Len()+argBytes+len(call.name)+len(call.args) > MaxCanonicalResponse {
					return fail(&ProtocolError{Err: fmt.Errorf("assembled response exceeds %d bytes", MaxCanonicalResponse)})
				}
				argBytes += len(call.name) + len(call.args)
				state.calls = append(state.calls, call)
				state.callPartIndexes = append(state.callPartIndexes, len(state.parts))
				state.parts = append(state.parts, replayed)
				if part.ThoughtSignature != "" {
					state.hasContinuation = true
				}
			case part.Text != "" || part.ThoughtSignature != "":
				if part.Text != "" {
					timer.mark()
					if state.text.Len()+argBytes+len(part.Text) > MaxCanonicalResponse {
						return fail(&ProtocolError{Err: fmt.Errorf("assembled response exceeds %d bytes", MaxCanonicalResponse)})
					}
					if loopGuardEnabled && loopGuard.observe(part.Text) {
						return fail(&ProtocolError{Err: fmt.Errorf("%w after %d bytes of repeated assistant text", ErrStreamLoop, loopGuard.total)})
					}
					state.text.WriteString(part.Text)
					emittedText.WriteString(part.Text)
					emittedBytes += len(part.Text)
					if err := stream.text(part.Text); err != nil {
						return geminiCompletion{}, err
					}
				}
				if part.ThoughtSignature != "" {
					state.hasContinuation = true
				}
				state.parts = append(state.parts, geminiPart{
					Text:             part.Text,
					ThoughtSignature: part.ThoughtSignature,
				})
			}
		}
	}
	completion, err := geminiFinalize(state, true)
	if err != nil {
		return fail(err)
	}
	return completion, nil
}
