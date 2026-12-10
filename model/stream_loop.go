package model

import (
	"bytes"
	"unicode"
	"unicode/utf8"
)

// Stream loop guard constants. A loop must repeat text for at least
// streamLoopMinSpan bytes (exact cycle) or fill a whole
// streamLoopWindowWords detection window (semantic), so ordinary short
// repetition in legitimate text never reaches the checks.
const (
	streamLoopTailBytes        = 8 << 10
	streamLoopMinSpan          = 4 << 10
	streamLoopMinRepeats       = 8
	streamLoopMaxPeriod        = 2048
	streamLoopCheckEvery       = 512
	streamLoopSemanticMinBytes = 32 << 10
	streamLoopWindowWords      = 1024
	streamLoopMaxDistinctRatio = 0.20
	streamLoopTokenCap         = 64
)

// streamLoopGuard watches streamed assistant text for degenerate
// repetition. It keeps a bounded tail for exact-cycle detection and a
// sliding word window for low-information (semantic) repetition, where
// the model rephrases the same few words without advancing. All-digit
// tokens never enter the semantic window, so advancing numeric content
// cannot by itself look like repetition there.
type streamLoopGuard struct {
	total     int
	tail      []byte
	sinceChk  int
	token     []byte
	tokenLong bool
	ring      [streamLoopWindowWords]string
	ringAt    int
	ringLen   int
	counts    map[string]int
}

// observe feeds one text delta and reports whether the accumulated text
// has degenerated into a loop. total counts every byte fed, including
// the delta that tripped the guard.
func (g *streamLoopGuard) observe(delta string) bool {
	g.total += len(delta)
	g.tail = append(g.tail, delta...)
	if len(g.tail) > 2*streamLoopTailBytes {
		g.tail = append([]byte(nil), g.tail[len(g.tail)-streamLoopTailBytes:]...)
	}
	for _, r := range delta {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
			if len(g.token) < streamLoopTokenCap {
				g.token = utf8.AppendRune(g.token, unicode.ToLower(r))
			} else {
				g.tokenLong = true
			}
			continue
		}
		g.flushToken()
	}
	g.sinceChk += len(delta)
	if g.total >= streamLoopMinSpan && g.sinceChk >= streamLoopCheckEvery {
		g.sinceChk = 0
		if g.exactLoop() {
			return true
		}
	}
	if g.total >= streamLoopSemanticMinBytes && g.ringLen == streamLoopWindowWords {
		if float64(len(g.counts))/streamLoopWindowWords <= streamLoopMaxDistinctRatio {
			return true
		}
	}
	return false
}

// flushToken commits the pending word token to the sliding window. An
// all-digit token is dropped, not counted: numeric cells are advancing
// content (table rows, counters), and counting them - collapsed or not -
// makes legitimate structured output look like repetition. A numbered
// loop still trips the window on its repeated words.
func (g *streamLoopGuard) flushToken() {
	if len(g.token) == 0 {
		return
	}
	word := string(g.token)
	g.token = g.token[:0]
	long := g.tokenLong
	g.tokenLong = false
	if !long && isAllDigits(word) {
		return
	}
	if g.counts == nil {
		g.counts = make(map[string]int)
	}
	if g.ringLen == streamLoopWindowWords {
		old := g.ring[g.ringAt]
		if g.counts[old]--; g.counts[old] == 0 {
			delete(g.counts, old)
		}
	} else {
		g.ringLen++
	}
	g.ring[g.ringAt] = word
	g.counts[word]++
	g.ringAt = (g.ringAt + 1) % streamLoopWindowWords
}

func isAllDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return len(s) > 0
}

// exactLoop reports whether the tail ends in a short unit repeated at
// least streamLoopMinRepeats times over at least streamLoopMinSpan
// bytes. The candidate period comes from the previous occurrence of the
// tail's last 64 bytes, then the whole span is verified periodic on the
// raw bytes: digit runs are not normalized here, because structured
// text whose rows differ only in numbers (a table, CSV, JSON lines) is
// legitimate output, not a cycle. Numbered loops are left to the
// semantic window, where digit tokens collapse to one marker.
func (g *streamLoopGuard) exactLoop() bool {
	tail := g.tail
	const probe = 64
	if len(tail) < probe+streamLoopMinSpan {
		return false
	}
	idx := bytes.LastIndex(tail[:len(tail)-probe], tail[len(tail)-probe:])
	if idx < 0 {
		return false
	}
	period := len(tail) - probe - idx
	if period <= 0 || period > streamLoopMaxPeriod {
		return false
	}
	span := max(streamLoopMinRepeats*period, streamLoopMinSpan)
	if span > len(tail) {
		span = len(tail)
	}
	if span < streamLoopMinSpan || span/period < streamLoopMinRepeats {
		return false
	}
	suffix := tail[len(tail)-span:]
	for i := period; i < len(suffix); i++ {
		if suffix[i] != suffix[i-period] {
			return false
		}
	}
	return true
}
