package model

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

// feedGuard feeds text in fixed-size chunks, as streamed deltas would
// arrive, and reports the total byte count when the guard first trips.
func feedGuard(t *testing.T, text string, chunk int) (int, bool) {
	t.Helper()
	g := &streamLoopGuard{}
	for i := 0; i < len(text); i += chunk {
		end := min(i+chunk, len(text))
		if g.observe(text[i:end]) {
			return g.total, true
		}
	}
	return g.total, false
}

func TestStreamLoopGuardExactCycle(t *testing.T) {
	text := strings.Repeat("Emit the tool call now and proceed. ", 4000)
	total, tripped := feedGuard(t, text, 7)
	if !tripped {
		t.Fatalf("guard did not trip on exact repetition (%d bytes fed)", total)
	}
	if total >= 64<<10 {
		t.Fatalf("guard tripped at %d bytes, want well before 64KiB", total)
	}
}

func TestStreamLoopGuardSemanticRepetition(t *testing.T) {
	pool := []string{
		"please", "emit", "the", "tool", "call", "now", "and", "proceed",
		"to", "pin", "check", "the", "file", "before", "reading", "it",
		"again", "then", "report", "back", "with", "the", "result", "soon",
	}
	var b strings.Builder
	seed := uint32(12345)
	for b.Len() < 80<<10 {
		seed = seed*1664525 + 1013904223
		b.WriteString(pool[int(seed>>16)%len(pool)])
		b.WriteByte(' ')
	}
	total, tripped := feedGuard(t, b.String(), 13)
	if !tripped {
		t.Fatalf("guard did not trip on low-information repetition (%d bytes fed)", total)
	}
	if total >= 64<<10 {
		t.Fatalf("guard tripped at %d bytes, want well before 64KiB", total)
	}
}

func TestStreamLoopGuardNumberedLoop(t *testing.T) {
	var b strings.Builder
	for i := 1; b.Len() < 80<<10; i++ {
		fmt.Fprintf(&b, "%d. Emit the tool call now and proceed. ", i)
	}
	total, tripped := feedGuard(t, b.String(), 11)
	if !tripped {
		t.Fatalf("guard did not trip on numbered repetition (%d bytes fed)", total)
	}
	if total >= 64<<10 {
		t.Fatalf("guard tripped at %d bytes, want well before 64KiB", total)
	}
}

func TestStreamLoopGuardLegitimateVariedText(t *testing.T) {
	// 800 distinct letter-only tokens in a stride permutation.
	words := make([]string, 800)
	for i := range words {
		words[i] = string([]byte{
			byte('a' + i%26),
			byte('a' + (i/26)%26),
			byte('a' + (i/(26*26))%26),
			'x',
		})
	}
	var b strings.Builder
	for i := 0; b.Len() < 96<<10; i++ {
		b.WriteString(words[(i*37)%len(words)])
		b.WriteByte(' ')
	}
	total, tripped := feedGuard(t, b.String(), 17)
	if tripped {
		t.Fatalf("guard tripped on varied text at %d bytes", total)
	}
}

func TestStreamLoopGuardNumericTablePasses(t *testing.T) {
	// Rows differ only in digits: legitimate structured output, not a cycle.
	// Sized past the semantic threshold so both detectors have their chance.
	var b strings.Builder
	b.WriteString("| run | p50 | p99 |\n|---|---|---|\n")
	for i := 1; i <= 2000; i++ {
		fmt.Fprintf(&b, "| %d | %d.%02d | %d.%02d |\n", i, i%97, i%89, (i*7)%103, (i*3)%101)
	}
	if b.Len() < streamLoopSemanticMinBytes {
		t.Fatalf("table = %d bytes, want past the semantic threshold", b.Len())
	}
	_, tripped := feedGuard(t, b.String(), 13)
	if tripped {
		t.Fatalf("guard tripped on a %d-byte numeric table", b.Len())
	}
}

func TestStreamLoopGuardShortRepetitionPasses(t *testing.T) {
	text := strings.Repeat("same line again. ", 20)
	_, tripped := feedGuard(t, text, 5)
	if tripped {
		t.Fatal("guard tripped on short repetition below the minimum span")
	}
}

func TestResponsesStreamLoopAbortsEarly(t *testing.T) {
	delta := "Emit the tool call now and proceed. "
	var body strings.Builder
	for i := 0; i < 6000; i++ {
		fmt.Fprintf(&body, "data: {\"type\":\"response.output_text.delta\",\"delta\":%q}\n\n", delta)
	}
	srv := newSSEServer(t, body.String())
	adapter := NewOpenAIResponses(srv.URL, testToken, testSessionID, testVersion, 0)
	var emitted strings.Builder
	_, err := adapter.CompleteStream(t.Context(), Request{Model: "demo"}, StreamHandler{Text: func(d string) error {
		emitted.WriteString(d)
		return nil
	}})
	if err == nil {
		t.Fatal("CompleteStream() error = nil, want loop abort")
	}
	if !errors.Is(err, ErrStreamLoop) {
		t.Fatalf("error = %T %v, want ErrStreamLoop", err, err)
	}
	var partial *PartialError
	if !errors.As(err, &partial) {
		t.Fatalf("error = %T %v, want *PartialError", err, err)
	}
	if partial.Bytes != emitted.Len() {
		t.Errorf("partial bytes = %d, want emitted %d", partial.Bytes, emitted.Len())
	}
	if partial.Bytes == 0 || partial.Bytes >= 64<<10 {
		t.Errorf("partial bytes = %d, want between 0 and 64KiB", partial.Bytes)
	}
}

func TestChatStreamLoopGuardDisabledStreamsToCompletion(t *testing.T) {
	delta := "Pin check the file and read it again now. "
	var body strings.Builder
	for i := 0; i < 3000; i++ {
		fmt.Fprintf(&body, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":%q}}]}\n\n", delta)
	}
	body.WriteString("data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
	body.WriteString("data: {\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2}}\n\n")
	body.WriteString("data: [DONE]\n\n")
	srv := newSSEServer(t, body.String())
	adapter := NewOpenAIChat(srv.URL, testToken, testSessionID, testVersion, 0).WithStreamLoopGuard(false)
	if adapter.transport.loopGuard {
		t.Fatal("loopGuard = true, want disabled copy")
	}
	resp, err := adapter.CompleteStream(t.Context(), Request{Model: "demo"}, StreamHandler{})
	if err != nil {
		t.Fatalf("CompleteStream() error = %v, want success with guard disabled", err)
	}
	if want := strings.Repeat(delta, 3000); resp.Text != want {
		t.Fatalf("text = %d bytes, want %d bytes of repeated text", len(resp.Text), len(want))
	}
}

func TestChatStreamLoopAbortsEarly(t *testing.T) {
	delta := "Pin check the file and read it again now. "
	var body strings.Builder
	for i := 0; i < 6000; i++ {
		fmt.Fprintf(&body, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":%q}}]}\n\n", delta)
	}
	srv := newSSEServer(t, body.String())
	adapter := NewOpenAIChat(srv.URL, testToken, testSessionID, testVersion, 0)
	_, err := adapter.CompleteStream(t.Context(), Request{Model: "demo"}, StreamHandler{})
	if !errors.Is(err, ErrStreamLoop) {
		t.Fatalf("error = %T %v, want ErrStreamLoop", err, err)
	}
	var partial *PartialError
	if !errors.As(err, &partial) || partial.Bytes == 0 || partial.Bytes >= 64<<10 {
		t.Fatalf("partial = %+v, want aborted early with partial diagnostics", partial)
	}
}
