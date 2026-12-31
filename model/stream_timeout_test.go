package model

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestAdapterStreamingClientsHaveNoTotalTimeout(t *testing.T) {
	chat := NewOpenAIChat("", testToken, testSessionID, testVersion, 0)
	if got := chat.transport.client.Timeout; got != DefaultHTTPTimeout {
		t.Errorf("buffered timeout = %v, want %v", got, DefaultHTTPTimeout)
	}
	if got := chat.transport.streamClient.Timeout; got != 0 {
		t.Errorf("streaming timeout = %v, want 0 (no total bound)", got)
	}
	if got := chat.transport.headerTimeout; got != DefaultHTTPTimeout {
		t.Errorf("header timeout = %v, want %v", got, DefaultHTTPTimeout)
	}
	if got := chat.transport.streamIdle; got != DefaultStreamIdleTimeout {
		t.Errorf("stream idle = %v, want %v", got, DefaultStreamIdleTimeout)
	}

	responses := NewOpenAIResponses("", testToken, testSessionID, testVersion, 90*time.Second)
	if got := responses.transport.client.Timeout; got != 90*time.Second {
		t.Errorf("buffered timeout = %v, want 90s", got)
	}
	if got := responses.transport.streamClient.Timeout; got != 0 {
		t.Errorf("streaming timeout = %v, want 0", got)
	}
	if got := responses.transport.headerTimeout; got != 90*time.Second {
		t.Errorf("header timeout = %v, want 90s", got)
	}

	gemini := NewGemini("", testToken, testSessionID, testVersion, 90*time.Second)
	if got := gemini.transport.client.Timeout; got != 90*time.Second {
		t.Errorf("gemini buffered timeout = %v, want 90s", got)
	}
	if got := gemini.transport.streamClient.Timeout; got != 0 {
		t.Errorf("gemini streaming timeout = %v, want 0", got)
	}
	if got := gemini.transport.headerTimeout; got != 90*time.Second {
		t.Errorf("gemini header timeout = %v, want 90s", got)
	}

	anthropic := NewAnthropic("", testToken, testSessionID, testVersion, 90*time.Second)
	if got := anthropic.transport.client.Timeout; got != 90*time.Second {
		t.Errorf("anthropic buffered timeout = %v, want 90s", got)
	}
	if got := anthropic.transport.streamClient.Timeout; got != 0 {
		t.Errorf("anthropic streaming timeout = %v, want 0", got)
	}
	if got := anthropic.transport.headerTimeout; got != 90*time.Second {
		t.Errorf("anthropic header timeout = %v, want 90s", got)
	}
}

func TestAdapterSuppliedClientUsedExactly(t *testing.T) {
	supplied := &http.Client{}
	chat := NewOpenAIChatWithClient("", testToken, testSessionID, testVersion, 5*time.Second, supplied)
	if chat.transport.client != supplied || chat.transport.streamClient != supplied {
		t.Fatal("supplied client was cloned or replaced, want used exactly as supplied")
	}
	if chat.transport.timeout != 0 {
		t.Errorf("effective timeout = %v, want 0 from the supplied client", chat.transport.timeout)
	}
	if chat.transport.headerTimeout != 0 {
		t.Errorf("header timeout = %v, want 0 for a supplied client", chat.transport.headerTimeout)
	}
}

func TestWithStreamIdleTimeoutCopies(t *testing.T) {
	chat := NewOpenAIChat("", testToken, testSessionID, testVersion, 0)
	cp := chat.WithStreamIdleTimeout(50 * time.Millisecond)
	if got := cp.transport.streamIdle; got != 50*time.Millisecond {
		t.Errorf("copy idle = %v, want 50ms", got)
	}
	if got := chat.transport.streamIdle; got != DefaultStreamIdleTimeout {
		t.Errorf("original idle = %v, want unchanged %v", got, DefaultStreamIdleTimeout)
	}
	if got := chat.WithStreamIdleTimeout(0).transport.streamIdle; got != 0 {
		t.Errorf("zero idle = %v, want disabled (0)", got)
	}
	if got := chat.WithStreamIdleTimeout(-time.Second).transport.streamIdle; got != DefaultStreamIdleTimeout {
		t.Errorf("negative idle = %v, want default %v", got, DefaultStreamIdleTimeout)
	}
	responses := NewOpenAIResponses("", testToken, testSessionID, testVersion, 0)
	if got := responses.WithStreamIdleTimeout(time.Second).transport.streamIdle; got != time.Second {
		t.Errorf("responses copy idle = %v, want 1s", got)
	}
}

// routeTestServer points a default-constructed adapter's clients at the
// in-memory server while keeping the constructor's timeout and header-timeout
// configuration.
func routeTestServer(t *testing.T, tr *httpTransport, srv *httptest.Server) {
	t.Helper()
	base, ok := srv.Client().Transport.(*http.Transport)
	if !ok {
		t.Fatalf("test server transport = %T, want *http.Transport", srv.Client().Transport)
	}
	for _, client := range []*http.Client{tr.client, tr.streamClient} {
		clone := base.Clone()
		clone.ResponseHeaderTimeout = 0
		if client == tr.streamClient {
			clone.ResponseHeaderTimeout = tr.headerTimeout
		}
		client.Transport = clone
		t.Cleanup(client.CloseIdleConnections)
	}
}

// stalledStreamServer sends one chunk and then blocks until the request is
// canceled, or until a second of fake time passes so test cleanup cannot hang.
func stalledStreamServer(t *testing.T, status int, contentType, chunk string) *httptest.Server {
	t.Helper()
	return httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if contentType != "" {
			w.Header().Set("Content-Type", contentType)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, chunk)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		select {
		case <-r.Context().Done():
		case <-time.After(time.Second):
		}
	}))
}

func TestStreamingSlowDripExceedsTotalTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher, _ := w.(http.Flusher)
			write := func(s string) {
				_, _ = w.Write([]byte(s))
				if flusher != nil {
					flusher.Flush()
				}
			}
			write("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"}}]}\n\n")
			for range 4 {
				select {
				case <-r.Context().Done():
					return
				case <-time.After(60 * time.Millisecond):
				}
			}
			write("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\" world\"},\"finish_reason\":\"stop\"}]}\n\n")
			write("data: {\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2}}\n\n")
			write("data: [DONE]\n\n")
		}))
		adapter := NewOpenAIChat("http://example.com", testToken, testSessionID, testVersion, 120*time.Millisecond)
		routeTestServer(t, adapter.transport, srv)
		var emitted strings.Builder
		started := time.Now()
		resp, err := adapter.CompleteStream(t.Context(), Request{Model: "demo"}, StreamHandler{Text: func(d string) error {
			emitted.WriteString(d)
			return nil
		}})
		if err != nil {
			t.Fatalf("CompleteStream() error = %v, want success past the 120ms header bound", err)
		}
		if elapsed := time.Since(started); elapsed < 240*time.Millisecond {
			t.Errorf("elapsed = %v, want the full 240ms drip", elapsed)
		}
		if resp.Text != "hello world" || emitted.String() != "hello world" {
			t.Errorf("text = %q emitted = %q, want hello world", resp.Text, emitted.String())
		}
	})
}

func TestStreamingSilentStreamFailsOnIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := stalledStreamServer(t, http.StatusOK, "text/event-stream",
			"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial\"}}]}\n\n")
		adapter := NewOpenAIChatWithClient("http://example.com", testToken, testSessionID, testVersion, 0, srv.Client()).
			WithStreamIdleTimeout(80 * time.Millisecond)
		_, err := adapter.CompleteStream(t.Context(), Request{Model: "demo"}, StreamHandler{})
		if !errors.Is(err, ErrStreamIdleTimeout) {
			t.Fatalf("error = %T %v, want ErrStreamIdleTimeout", err, err)
		}
		if !strings.Contains(err.Error(), "bytes received") {
			t.Errorf("error = %q, want bytes received named", err)
		}
		var partial *PartialError
		if !errors.As(err, &partial) {
			t.Fatalf("error = %T %v, want *PartialError", err, err)
		}
		if partial.Text != "partial" || partial.Bytes != len("partial") {
			t.Errorf("partial = %+v, want the one emitted delta", partial)
		}
	})
}

func TestStreamingResponseHeaderTimeoutNamed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(500 * time.Millisecond):
				w.WriteHeader(http.StatusOK)
			}
		}))
		adapter := NewOpenAIChat("http://example.com", testToken, testSessionID, testVersion, 120*time.Millisecond)
		routeTestServer(t, adapter.transport, srv)
		_, err := adapter.CompleteStream(t.Context(), Request{Model: "demo"}, StreamHandler{})
		if err == nil {
			t.Fatal("CompleteStream() error = nil, want header timeout")
		}
		if !strings.Contains(err.Error(), "response header timeout") {
			t.Fatalf("error = %v, want the header bound named", err)
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// blockingBody stalls a response body until released so an idle read can be
// abandoned without real network or net/http body draining.
type blockingBody struct{ release chan struct{} }

func (b *blockingBody) Read([]byte) (int, error) {
	<-b.release
	return 0, io.EOF
}

func (b *blockingBody) Close() error { return nil }

func TestStreamingErrorBodyBoundedByIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		body := &blockingBody{release: make(chan struct{})}
		client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				Status:     "502 Bad Gateway",
				StatusCode: http.StatusBadGateway,
				Header:     http.Header{},
				Body:       body,
			}, nil
		})}
		adapter := NewOpenAIChatWithClient("http://example.com", testToken, testSessionID, testVersion, 0, client).
			WithStreamIdleTimeout(80 * time.Millisecond)
		_, err := adapter.CompleteStream(t.Context(), Request{Model: "demo"}, StreamHandler{})
		close(body.release)
		if !errors.Is(err, ErrStreamIdleTimeout) {
			t.Fatalf("error = %T %v, want ErrStreamIdleTimeout from the error body read", err, err)
		}
	})
}

func TestStreamingSuppliedClientTotalTimeoutNamed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := stalledStreamServer(t, http.StatusOK, "text/event-stream",
			"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial\"}}]}\n\n")
		client := srv.Client()
		client.Timeout = 150 * time.Millisecond
		adapter := NewOpenAIChatWithClient("http://example.com", testToken, testSessionID, testVersion, 0, client)
		_, err := adapter.CompleteStream(t.Context(), Request{Model: "demo"}, StreamHandler{})
		if err == nil {
			t.Fatal("CompleteStream() error = nil, want supplied-client total timeout")
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %T %v, want context deadline preserved", err, err)
		}
		if !strings.Contains(err.Error(), "total http timeout") || !strings.Contains(err.Error(), "bytes received") {
			t.Fatalf("error = %v, want bound and bytes received named for a supplied client", err)
		}
	})
}

// blockingReader blocks until released, then fills the buffer it was
// handed. It ignores context, like a non-http RoundTripper body can.
type blockingReader struct {
	release chan struct{}
	filled  chan struct{}
}

func (r *blockingReader) Read(p []byte) (int, error) {
	<-r.release
	for i := range p {
		p[i] = 'x'
	}
	close(r.filled)
	return len(p), nil
}

func TestIdleReaderAbandonedReadDoesNotTouchCallerBuffer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		br := &blockingReader{release: make(chan struct{}), filled: make(chan struct{})}
		r := &idleReader{ctx: ctx, cancel: cancel, r: br, timeout: 20 * time.Millisecond, started: time.Now()}
		p := make([]byte, 8)
		if _, err := r.Read(p); !errors.Is(err, ErrStreamIdleTimeout) {
			t.Fatalf("Read() error = %v, want idle timeout", err)
		}
		close(br.release)
		<-br.filled
		for i, b := range p {
			if b != 0 {
				t.Fatalf("caller buffer byte %d = %q after abandoned read wrote into scratch, want untouched", i, b)
			}
		}
		if _, err := r.Read(p); !errors.Is(err, ErrStreamIdleTimeout) {
			t.Fatalf("second Read() error = %v, want the terminal idle error", err)
		}
	})
}

func TestStreamingSuppliedClientElapsedFromRequestStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Headers arrive well into the client's total budget, then the
			// body stalls: the reported elapsed must be 400ms (from request
			// start), not the 150ms since the body wrapper was installed.
			select {
			case <-r.Context().Done():
				return
			case <-time.After(250 * time.Millisecond):
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial\"}}]}\n\n"))
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			select {
			case <-r.Context().Done():
			case <-time.After(time.Second):
			}
		}))
		client := srv.Client()
		client.Timeout = 400 * time.Millisecond
		adapter := NewOpenAIChatWithClient("http://example.com", testToken, testSessionID, testVersion, 0, client)
		_, err := adapter.CompleteStream(t.Context(), Request{Model: "demo"}, StreamHandler{})
		if err == nil {
			t.Fatal("CompleteStream() error = nil, want supplied-client total timeout")
		}
		if !strings.Contains(err.Error(), "total http timeout after 400ms") {
			t.Fatalf("error = %v, want elapsed 400ms measured from request start", err)
		}
	})
}

type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

func TestIdleReaderAnnotateUsesRequestStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &idleReader{
			ctx:          t.Context(),
			r:            errReader{err: context.DeadlineExceeded},
			totalTimeout: time.Second,
			started:      time.Now().Add(-200 * time.Millisecond),
		}
		_, err := r.Read(make([]byte, 4))
		if err == nil || !strings.Contains(err.Error(), "total http timeout after 200ms") {
			t.Fatalf("Read() error = %v, want elapsed 200ms measured from request start", err)
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %v, want deadline preserved", err)
		}
	})
}

func TestBufferedTotalTimeoutNamedWithBytes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := stalledStreamServer(t, http.StatusOK, "", `{"choices":`)
		adapter := NewOpenAIChat("http://example.com", testToken, testSessionID, testVersion, 120*time.Millisecond)
		routeTestServer(t, adapter.transport, srv)
		_, err := adapter.Complete(t.Context(), Request{Model: "demo"})
		if err == nil {
			t.Fatal("Complete() error = nil, want total timeout")
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %T %v, want context deadline preserved", err, err)
		}
		if !strings.Contains(err.Error(), "total http timeout") || !strings.Contains(err.Error(), "bytes received") {
			t.Fatalf("error = %v, want bound, elapsed bound, and bytes received named", err)
		}
	})
}
