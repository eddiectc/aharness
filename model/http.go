package model

import (
	"bufio"
	"bytes"
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// maxResponseBody is the largest non-streaming provider response the
	// adapters decode.
	maxResponseBody = 1 << 20
	// maxErrorBody is the largest provider error body retained for logs.
	maxErrorBody = 4 << 10
	// DefaultHTTPTimeout bounds one buffered provider request, including
	// body reads, unless the adapter constructor is given another timeout.
	// Streaming requests made with the default client carry no total
	// timeout; they are bounded by DefaultStreamIdleTimeout instead.
	DefaultHTTPTimeout = 15 * time.Minute
	// DefaultStreamIdleTimeout bounds how long a streaming response may go
	// without producing data. Progressing streams are not bounded by it.
	DefaultStreamIdleTimeout = 2 * time.Minute
	// maxSSEEvent bounds one SSE event's data. A terminal Responses event
	// wraps the full response in JSON.
	maxSSEEvent = 4 << 20
	// maxStreamBytes bounds the total raw bytes read from one SSE stream.
	maxStreamBytes = 8 << 20
	// maxPartialText bounds diagnostics from a failed stream.
	maxPartialText = 64 << 10
)

// httpTransport is the shared HTTP plumbing for the dialect adapters. Each
// adapter owns one instance and therefore one buffered client and one
// streaming client.
type httpTransport struct {
	// client serves buffered requests. timeout is its total bound, or the
	// caller-supplied client's Timeout when a client was supplied.
	client       *http.Client
	timeout      time.Duration
	streamClient *http.Client
	// headerTimeout is the ResponseHeaderTimeout of the default streaming
	// transport; zero for a caller-supplied client, whose transport is used
	// exactly as supplied.
	headerTimeout time.Duration
	streamIdle    time.Duration
	loopGuard     bool
	url           string
	token         string
	sessionID     string
	userAgent     string
	// pinRedirectOrigin is set by adapters that require same-origin redirects.
	pinRedirectOrigin bool
	// headers carries dialect-specific request headers in addition to the
	// shared auth, content-type, session, and user-agent headers.
	headers map[string]string
}

// ValidateBaseURL checks an OpenAI-compatible endpoint. Empty selects
// DefaultBaseURL. A non-empty endpoint must be absolute http(s), include a
// host, and carry no fragment or opaque component.
func ValidateBaseURL(raw string) error {
	if raw == "" {
		return nil
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid URL: %w", err)
	}
	if parsed.Opaque != "" {
		return errors.New("URL must be hierarchical")
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return errors.New("URL must use http or https")
	}
	if parsed.Hostname() == "" {
		return errors.New("URL must include a host")
	}
	if parsed.Fragment != "" {
		return errors.New("URL must not include a fragment")
	}
	return nil
}

// newHTTPTransport builds the request target and client for one adapter. An
// empty baseURL selects DefaultBaseURL; a trailing slash on the base URL is
// trimmed so the dialect path is appended exactly once. A non-positive timeout
// selects DefaultHTTPTimeout for buffered requests and response headers.
// newHTTPTransportWithClient is newHTTPTransport with an optional caller
// client. A non-nil client is used exactly as supplied for both paths and
// the timeout argument is ignored, so a caller that wants a total bound on
// streaming sets Client.Timeout itself. With no client, buffered requests
// get the timeout as a total Client.Timeout while streaming requests get no
// total timeout: their headers are bounded by the same value via the
// transport and their bodies by the stream idle timeout.
func newHTTPTransportWithClient(baseURL, path, token, sessionID, userAgent string, timeout time.Duration, client *http.Client) *httpTransport {
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	return newHTTPTransportForTarget(strings.TrimRight(baseURL, "/")+path, token, sessionID, userAgent, timeout, client)
}

// newHTTPTransportForTarget builds one adapter transport for an already
// resolved request target. Gemini builds its generateContent and
// streamGenerateContent targets separately because Google suffixes the method
// onto the model resource URL.
func newHTTPTransportForTarget(target, token, sessionID, userAgent string, timeout time.Duration, client *http.Client) *httpTransport {
	if timeout <= 0 {
		timeout = DefaultHTTPTimeout
	}
	tr := &httpTransport{
		url:        target,
		token:      token,
		sessionID:  sessionID,
		userAgent:  userAgent,
		streamIdle: DefaultStreamIdleTimeout,
		loopGuard:  true,
	}
	if client == nil {
		tr.client = &http.Client{Timeout: timeout}
		tr.timeout = timeout
		tr.streamClient = &http.Client{}
		if def, ok := http.DefaultTransport.(*http.Transport); ok {
			transport := def.Clone()
			transport.ResponseHeaderTimeout = timeout
			tr.headerTimeout = timeout
			tr.streamClient.Transport = transport
		} else {
			// A host replaced http.DefaultTransport with a non-Transport
			// RoundTripper: keep the no-total streaming rule and lose only
			// the header bound, which the idle bound and caller context
			// still cover.
			tr.streamClient.Transport = http.DefaultTransport
		}
	} else {
		tr.client = client
		tr.streamClient = client
		tr.timeout = client.Timeout
	}
	return tr
}

var errInferenceRedirectOrigin = errors.New("refusing inference redirect outside the configured origin")

func inferenceOriginClient(client *http.Client, origin *url.URL) *http.Client {
	copyClient := *client
	check := client.CheckRedirect
	// Capture the original values before caller code can modify the request chain.
	scheme, authority := origin.Scheme, origin.Host
	originAuthority := inferenceOriginAuthority(origin)
	copyClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		sameOrigin := func() bool {
			u := req.URL
			return u != nil && u.Opaque == "" && u.User == nil && u.Scheme == scheme &&
				inferenceOriginAuthority(u) == originAuthority &&
				(req.Host == "" || req.Host == u.Host || req.Host == authority)
		}
		if !sameOrigin() {
			return errInferenceRedirectOrigin
		}
		if check != nil {
			if err := check(req, via); err != nil {
				return err
			}
			if !sameOrigin() {
				return errInferenceRedirectOrigin
			}
		} else if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	return &copyClient
}

func inferenceOriginAuthority(u *url.URL) string {
	authority := u.Host
	if port := u.Port(); (u.Scheme == "http" && port == "80") || (u.Scheme == "https" && port == "443") {
		authority = strings.TrimSuffix(authority, ":"+port)
	}
	// Fold ASCII hostnames, not Unicode aliases or IPv6 zone identifiers.
	for i := range len(authority) {
		if authority[i] >= utf8.RuneSelf || authority[i] == '%' {
			return authority
		}
	}
	return strings.ToLower(authority)
}

// post marshals payload, performs one POST, and returns the capped response
// body for dialect-specific decoding and the request start time. HTTP and
// transport failures are normalized into the typed errors the retry policy
// consumes.
func (t *httpTransport) post(ctx context.Context, payload any) ([]byte, time.Time, error) {
	resp, started, err := t.do(ctx, t.url, payload, false)
	if err != nil {
		return nil, started, err
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	counting := &countingReader{r: resp.Body}
	body, err := io.ReadAll(io.LimitReader(counting, maxResponseBody+1))
	if err != nil {
		if t.timeout > 0 && ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			return nil, started, &TransportError{Err: fmt.Errorf("read provider response: total http timeout after %s (%d bytes received): %w", time.Since(started).Round(time.Millisecond), counting.n, err)}
		}
		return nil, started, &TransportError{Err: fmt.Errorf("read provider response: %w", err)}
	}
	if len(body) > maxResponseBody {
		return nil, started, &ProtocolError{Err: fmt.Errorf("provider response exceeds %d bytes", maxResponseBody)}
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, started, t.responseError(resp, body)
	}
	return body, started, nil
}

// postStream performs one POST and returns the open response for SSE
// consumption, its body already wrapped with the stream idle bound. A
// non-2xx response is read, capped, redacted, and converted to a typed
// error. The caller closes the body. The idle wrapper's elapsed time is
// measured from before the request, so a caller-supplied client's total
// timeout is reported against the bound that actually fired.
func (t *httpTransport) postStream(ctx context.Context, cancel context.CancelFunc, payload any) (*http.Response, time.Time, error) {
	return t.postStreamAt(ctx, cancel, t.url, payload)
}

// postStreamAt is postStream for a caller-chosen request target.
func (t *httpTransport) postStreamAt(ctx context.Context, cancel context.CancelFunc, target string, payload any) (*http.Response, time.Time, error) {
	resp, started, err := t.do(ctx, target, payload, true)
	if err != nil {
		return nil, started, err
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		// The streaming client carries no total timeout, so the error
		// body gets the same idle bound as a streamed body.
		readCtx, readCancel := context.WithCancel(ctx)
		body, readErr := io.ReadAll(io.LimitReader(t.idleBody(readCtx, readCancel, resp.Body, started), maxErrorBody+1))
		readCancel()
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, started, &TransportError{Err: fmt.Errorf("read provider error response: %w", readErr)}
		}
		if len(body) > maxErrorBody {
			body = body[:maxErrorBody]
		}
		return nil, started, t.responseError(resp, body)
	}
	resp.Body = &idleReadCloser{
		Reader: t.idleBody(ctx, cancel, resp.Body, started),
		closer: resp.Body,
	}
	return resp, started, nil
}

// idleReadCloser pairs the idle-bounded reader with the response body it
// wraps, so closing it closes the underlying body.
type idleReadCloser struct {
	io.Reader
	closer io.Closer
}

func (c *idleReadCloser) Close() error { return c.closer.Close() }

func (t *httpTransport) do(ctx context.Context, target string, payload any, stream bool) (*http.Response, time.Time, error) {
	if strings.TrimSpace(t.userAgent) == "" {
		return nil, time.Time{}, &ProtocolError{Err: ErrUserAgentRequired}
	}
	requestBody, err := jsonv2.Marshal(payload)
	if err != nil {
		return nil, time.Time{}, &ProtocolError{Err: fmt.Errorf("encode provider request: %w", err)}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(requestBody))
	if err != nil {
		return nil, time.Time{}, &TransportError{Err: fmt.Errorf("build provider request: %w", err)}
	}
	req.Header.Set("Content-Type", "application/json")
	if t.token != "" {
		req.Header.Set("Authorization", "Bearer "+t.token)
	}
	req.Header.Set("x-opencode-session", t.sessionID)
	req.Header.Set("User-Agent", t.userAgent)
	for name, value := range t.headers {
		req.Header.Set(name, value)
	}

	client := t.client
	if stream {
		client = t.streamClient
	}
	if t.pinRedirectOrigin {
		client = inferenceOriginClient(client, req.URL)
	}
	started := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, errInferenceRedirectOrigin) {
			// Do not expose the redirect's untrusted Location through url.Error.
			return nil, started, &ProtocolError{Err: errInferenceRedirectOrigin}
		}
		// A deadline with a live caller context fired inside the client:
		// the total timeout on the buffered path, or the response-header
		// timeout on the streaming path. Name the bound that fired; the
		// caller context's own deadline is reported unchanged.
		if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			elapsed := time.Since(started).Round(time.Millisecond)
			switch {
			case stream && t.headerTimeout > 0:
				return nil, started, &TransportError{Err: fmt.Errorf("await provider response headers: response header timeout after %s: %w", elapsed, err)}
			case t.timeout > 0:
				return nil, started, &TransportError{Err: fmt.Errorf("await provider response: total http timeout after %s: %w", elapsed, err)}
			}
		}
		return nil, started, &TransportError{Err: err}
	}
	return resp, started, nil
}

// responseError converts a non-2xx response and its capped body into a typed
// error. The body is redacted and capped before it can reach a log.
func (t *httpTransport) responseError(resp *http.Response, body []byte) error {
	text := redactBody(string(body), t.token)
	httpErr := &HTTPError{
		StatusCode: resp.StatusCode,
		Status:     resp.Status,
		Body:       text,
	}
	if retryAfter, ok := parseRetryAfter(resp.Header.Get("Retry-After")); ok {
		httpErr.RetryAfter = retryAfter
		httpErr.RetryAfterSet = true
	}
	if isContextOverflow(text) {
		return &ContextOverflowError{Err: httpErr}
	}
	return httpErr
}

// readBodyCapped reads and closes a non-SSE 2xx response body, which the
// streaming path has already wrapped with the idle bound.
func readBodyCapped(body io.ReadCloser) ([]byte, error) {
	defer func() {
		_ = body.Close()
	}()
	data, err := io.ReadAll(io.LimitReader(body, maxResponseBody+1))
	if err != nil {
		return nil, &TransportError{Err: fmt.Errorf("read provider response: %w", err)}
	}
	if len(data) > maxResponseBody {
		return nil, &ProtocolError{Err: fmt.Errorf("provider response exceeds %d bytes", maxResponseBody)}
	}
	return data, nil
}

// countingReader counts bytes read for timeout diagnostics.
type countingReader struct {
	r io.Reader
	n int64
}

func (r *countingReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	r.n += int64(n)
	return n, err
}

// idleBody wraps a streaming response body with the stream idle bound and
// total-timeout naming for a caller-supplied client. The wrapper is always
// installed; a non-positive idle timeout reads through directly.
func (t *httpTransport) idleBody(ctx context.Context, cancel context.CancelFunc, body io.Reader, started time.Time) io.Reader {
	return &idleReader{
		ctx:          ctx,
		cancel:       cancel,
		r:            body,
		timeout:      t.streamIdle,
		totalTimeout: t.timeout,
		started:      started,
	}
}

// idleReader fails a read that produces no data within timeout. The read
// runs in a goroutine because an io.Reader read cannot be interrupted
// otherwise; on expiry it cancels the request context so the blocked read
// ends. The goroutine reads into a private scratch buffer, never the
// caller's slice, so an abandoned read cannot mutate caller memory after
// Read has returned; the reader is dead after an abandonment, so the
// scratch is never reused underneath a live goroutine. Whether the
// goroutine exits promptly still depends on the wrapped reader honouring
// cancellation, as an http response body does. A deadline from a
// caller-supplied client's total timeout is reworded to name that bound
// and the bytes received, instead of the standard library's ambiguous
// Client.Timeout text.
type idleReader struct {
	ctx          context.Context
	cancel       context.CancelFunc
	r            io.Reader
	timeout      time.Duration
	totalTimeout time.Duration
	started      time.Time
	received     int64
	scratch      []byte
	dead         bool
	termErr      error
}

func (r *idleReader) Read(p []byte) (int, error) {
	if r.dead {
		return 0, r.termErr
	}
	if r.timeout <= 0 {
		n, err := r.r.Read(p)
		r.received += int64(n)
		return n, r.annotate(err)
	}
	if len(r.scratch) < len(p) {
		r.scratch = make([]byte, len(p))
	}
	buf := r.scratch[:len(p)]
	type result struct {
		n   int
		err error
	}
	done := make(chan result, 1)
	go func() {
		n, err := r.r.Read(buf)
		done <- result{n: n, err: err}
	}()
	timer := time.NewTimer(r.timeout)
	defer timer.Stop()
	select {
	case res := <-done:
		copy(p, buf[:res.n])
		r.received += int64(res.n)
		return res.n, r.annotate(res.err)
	case <-timer.C:
		r.cancel()
		r.dead = true
		r.termErr = fmt.Errorf("%w after %s with no data (%d bytes received)", ErrStreamIdleTimeout, r.timeout, r.received)
		return 0, r.termErr
	case <-r.ctx.Done():
		r.dead = true
		r.termErr = r.ctx.Err()
		return 0, r.termErr
	}
}

// annotate rewords a caller-client total-timeout failure to name the bound.
func (r *idleReader) annotate(err error) error {
	if err != nil && r.totalTimeout > 0 && r.ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("total http timeout after %s (%d bytes received): %w", time.Since(r.started).Round(time.Millisecond), r.received, err)
	}
	return err
}

// isEventStream reports whether a 2xx response carries SSE.
func isEventStream(header string) bool {
	mediaType, _, err := mime.ParseMediaType(header)
	if err != nil {
		return false
	}
	return strings.EqualFold(mediaType, "text/event-stream")
}

// parseRetryAfter accepts delta-seconds or an HTTP-date and reports whether
// the header was present in a recognized form. A past date yields zero; the
// retry policy owns any upper bound.
func parseRetryAfter(value string) (time.Duration, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, false
	}
	if seconds, err := strconv.Atoi(value); err == nil {
		if seconds < 0 {
			return 0, true
		}
		return time.Duration(seconds) * time.Second, true
	}
	if when, err := http.ParseTime(value); err == nil {
		delay := time.Until(when)
		if delay < 0 {
			return 0, true
		}
		return delay, true
	}
	return 0, false
}

// isContextOverflow reports whether a provider error body names a context
// window rejection. Matching is case-insensitive because providers vary.
func isContextOverflow(body string) bool {
	lower := strings.ToLower(body)
	for _, marker := range [...]string{
		"context_length_exceeded",
		"context window",
		"maximum context length",
		"too many tokens",
		"prompt is too long",
		"exceed context limit",
		"exceeds the maximum number of tokens",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// redactBody removes the provider token from an error body, sanitizes it to
// valid UTF-8, and caps it to maxErrorBody bytes. The truncation marker is
// included in the cap.
func redactBody(body, token string) string {
	if token != "" {
		body = strings.ReplaceAll(body, token, "[REDACTED]")
	}
	body = strings.ToValidUTF8(body, "\uFFFD")
	const marker = "…[truncated]"
	if len(body) <= maxErrorBody {
		return body
	}
	keep := maxErrorBody - len(marker)
	for keep > 0 && !utf8.RuneStart(body[keep]) {
		keep--
	}
	return body[:keep] + marker
}

// sseEvent is one dispatched server-sent event.
type sseEvent struct {
	Name string
	Data []byte
}

// sseDecoder reads SSE events with event and total-stream caps. It tolerates
// comments, CRLF, multi-line data, and a final event without a trailing blank
// line.
type sseDecoder struct {
	br    *bufio.Reader
	total int64
	done  bool
}

func newSSEDecoder(r io.Reader) *sseDecoder {
	return &sseDecoder{br: bufio.NewReaderSize(r, 64<<10)}
}

// Next returns the next SSE event or io.EOF.
func (d *sseDecoder) Next() (sseEvent, error) {
	if d.done {
		return sseEvent{}, io.EOF
	}
	var (
		name string
		data []byte
	)
	for {
		line, err := d.readLine()
		if errors.Is(err, io.EOF) {
			d.done = true
			if len(data) > 0 {
				return d.dispatch(name, data)
			}
			return sseEvent{}, io.EOF
		}
		if err != nil {
			return sseEvent{}, err
		}
		if line == "" {
			if len(data) == 0 {
				name = ""
				continue
			}
			return d.dispatch(name, data)
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, value, hasValue := strings.Cut(line, ":")
		if hasValue && strings.HasPrefix(value, " ") {
			value = value[1:]
		}
		switch field {
		case "event":
			name = value
		case "data":
			if len(data)+len(value)+1 > maxSSEEvent {
				return sseEvent{}, &ProtocolError{Err: fmt.Errorf("SSE event exceeds %d bytes", maxSSEEvent)}
			}
			if len(data) > 0 {
				data = append(data, '\n')
			}
			data = append(data, value...)
		}
	}
}

func (d *sseDecoder) dispatch(name string, data []byte) (sseEvent, error) {
	if !utf8.Valid(data) {
		return sseEvent{}, &ProtocolError{Err: errors.New("SSE event contains invalid UTF-8")}
	}
	return sseEvent{Name: name, Data: data}, nil
}

// readLine reads one SSE line, strips CR, and enforces the total-stream cap.
func (d *sseDecoder) readLine() (string, error) {
	var line []byte
	for {
		chunk, err := d.br.ReadSlice('\n')
		d.total += int64(len(chunk))
		if d.total > maxStreamBytes {
			return "", &ProtocolError{Err: fmt.Errorf("provider stream exceeds %d bytes", maxStreamBytes)}
		}
		if len(chunk) > 0 {
			if len(line)+len(chunk) > maxSSEEvent+64 {
				return "", &ProtocolError{Err: fmt.Errorf("SSE line exceeds %d bytes", maxSSEEvent)}
			}
			line = append(line, chunk...)
		}
		switch {
		case err == nil:
			line = line[:len(line)-1]
			if len(line) > 0 && line[len(line)-1] == '\r' {
				line = line[:len(line)-1]
			}
			return string(line), nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF):
			if len(line) == 0 {
				return "", io.EOF
			}
			if line[len(line)-1] == '\r' {
				line = line[:len(line)-1]
			}
			return string(line), nil
		default:
			return "", &TransportError{Err: fmt.Errorf("read provider stream: %w", err)}
		}
	}
}

// partialStreamText caps the display text attached to a failed stream.
func partialStreamText(s string) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	if len(s) <= maxPartialText {
		return s
	}
	cut := maxPartialText
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
