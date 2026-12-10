package model

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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

// dripChatServer writes one content delta, waits, then finishes. The
// total elapsed time exceeds the adapter's buffered timeout.
func dripChatServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	t.Cleanup(srv.Close)
	return srv
}

func TestStreamingSlowDripExceedsTotalTimeout(t *testing.T) {
	srv := dripChatServer(t)
	adapter := NewOpenAIChat(srv.URL, testToken, testSessionID, testVersion, 120*time.Millisecond)
	var emitted strings.Builder
	started := time.Now()
	resp, err := adapter.CompleteStream(t.Context(), Request{Model: "demo"}, StreamHandler{Text: func(d string) error {
		emitted.WriteString(d)
		return nil
	}})
	if err != nil {
		t.Fatalf("CompleteStream() error = %v, want success past the old total timeout", err)
	}
	if elapsed := time.Since(started); elapsed < 180*time.Millisecond {
		t.Errorf("elapsed = %v, want beyond the 120ms total timeout that used to fire", elapsed)
	}
	if resp.Text != "hello world" || emitted.String() != "hello world" {
		t.Errorf("text = %q emitted = %q, want hello world", resp.Text, emitted.String())
	}
}

func TestStreamingSilentStreamFailsOnIdle(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial\"}}]}\n\n"))
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	adapter := NewOpenAIChat(srv.URL, testToken, testSessionID, testVersion, 0).
		WithStreamIdleTimeout(80 * time.Millisecond)
	started := time.Now()
	_, err := adapter.CompleteStream(t.Context(), Request{Model: "demo"}, StreamHandler{})
	if !errors.Is(err, ErrStreamIdleTimeout) {
		t.Fatalf("error = %T %v, want ErrStreamIdleTimeout", err, err)
	}
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Errorf("elapsed = %v, want failure soon after the 80ms idle bound", elapsed)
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
}

func TestStreamingResponseHeaderTimeoutNamed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(500 * time.Millisecond):
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(srv.Close)
	adapter := NewOpenAIChat(srv.URL, testToken, testSessionID, testVersion, 120*time.Millisecond)
	_, err := adapter.CompleteStream(t.Context(), Request{Model: "demo"}, StreamHandler{})
	if err == nil {
		t.Fatal("CompleteStream() error = nil, want header timeout")
	}
	if !strings.Contains(err.Error(), "response header timeout") {
		t.Fatalf("error = %v, want the header bound named", err)
	}
}

func TestStreamingErrorBodyBoundedByIdle(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("x"))
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	adapter := NewOpenAIChat(srv.URL, testToken, testSessionID, testVersion, 0).
		WithStreamIdleTimeout(80 * time.Millisecond)
	_, err := adapter.CompleteStream(t.Context(), Request{Model: "demo"}, StreamHandler{})
	if !errors.Is(err, ErrStreamIdleTimeout) {
		t.Fatalf("error = %T %v, want ErrStreamIdleTimeout from the error body read", err, err)
	}
}

func TestStreamingSuppliedClientTotalTimeoutNamed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial\"}}]}\n\n"))
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	adapter := NewOpenAIChatWithClient(srv.URL, testToken, testSessionID, testVersion, 0,
		&http.Client{Timeout: 150 * time.Millisecond})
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
	ctx, cancel := context.WithCancel(context.Background())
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
}

func TestStreamingSuppliedClientElapsedFromRequestStart(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Headers arrive well into the client's total budget, then the
		// body stalls: the reported elapsed must be ~400ms (from request
		// start), not the ~150ms since the body wrapper was installed.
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
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	adapter := NewOpenAIChatWithClient(srv.URL, testToken, testSessionID, testVersion, 0,
		&http.Client{Timeout: 400 * time.Millisecond})
	_, err := adapter.CompleteStream(t.Context(), Request{Model: "demo"}, StreamHandler{})
	if err == nil {
		t.Fatal("CompleteStream() error = nil, want supplied-client total timeout")
	}
	if !strings.Contains(err.Error(), "total http timeout after 4") {
		t.Fatalf("error = %v, want elapsed ~400ms measured from request start", err)
	}
}

type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

func TestIdleReaderAnnotateUsesRequestStart(t *testing.T) {
	r := &idleReader{
		ctx:          context.Background(),
		r:            errReader{err: context.DeadlineExceeded},
		totalTimeout: time.Second,
		started:      time.Now().Add(-200 * time.Millisecond),
	}
	_, err := r.Read(make([]byte, 4))
	if err == nil || !strings.Contains(err.Error(), "total http timeout after 2") {
		t.Fatalf("Read() error = %v, want elapsed measured from request start (~200ms)", err)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want deadline preserved", err)
	}
}

func TestBufferedTotalTimeoutNamedWithBytes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"choices":`))
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	t.Cleanup(srv.Close)
	adapter := NewOpenAIChat(srv.URL, testToken, testSessionID, testVersion, 120*time.Millisecond)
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
}
