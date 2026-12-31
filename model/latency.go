package model

import "time"

// firstTokenTimer records the first content timestamp before any display callback.
// A nil timer lets decoder tests consume fixtures without measuring latency.
type firstTokenTimer struct {
	started time.Time
	first   time.Time
}

func (t *firstTokenTimer) mark() {
	if t != nil && t.first.IsZero() {
		t.first = time.Now()
	}
}

// markAt considers output confirmed after its arrival.
func (t *firstTokenTimer) markAt(at time.Time) {
	if t != nil && !at.IsZero() && (t.first.IsZero() || at.Before(t.first)) {
		t.first = at
	}
}

func (t *firstTokenTimer) latency() time.Duration {
	if t.first.IsZero() {
		return 0
	}
	return t.first.Sub(t.started)
}

func bufferedFirstTokenLatency(started time.Time, resp Response) time.Duration {
	if !resp.hasContent() {
		return 0
	}
	return time.Since(started)
}

func (r Response) hasContent() bool {
	return r.Text != "" || r.Reasoning != "" || len(r.ToolCalls) > 0
}
