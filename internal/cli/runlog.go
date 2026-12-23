package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"hash"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/openclaw/crabbox/internal/tailbuffer"
)

const (
	maxRunLogBytes              = 8 * 1024 * 1024
	coordinatorRunLogChunkBytes = 64 * 1024

	runLogFallbackPreviewBytes = 64 * 1024
)

type runLogBuffer struct {
	mu       sync.Mutex
	tail     tailbuffer.Buffer
	digest   hash.Hash
	original hash.Hash
	omitted  bool
}

type runLogSnapshot struct {
	Log        string
	Truncated  bool
	FullSHA256 string
}

type originalRunLogWriter struct{ buffer *runLogBuffer }

func (w originalRunLogWriter) Write(p []byte) (int, error) {
	b := w.buffer
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.original == nil {
		b.original = sha256.New()
	}
	return b.original.Write(p)
}

func (b *runLogBuffer) Write(p []byte) (int, error) {
	return b.write(p, true)
}

// Captured streams still belong to the raw digest, but not the retained log.
type capturedRunLogWriter struct{ buffer *runLogBuffer }

func (w capturedRunLogWriter) Write(p []byte) (int, error) {
	return w.buffer.write(p, false)
}

func (b *runLogBuffer) write(p []byte, retain bool) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.digest == nil {
		b.digest = sha256.New()
		// Keep up to three bytes before the cut to recognize a spanning rune.
		b.tail = tailbuffer.NewLimited(maxRunLogBytes + utf8.UTFMax - 1)
	}
	_, _ = b.digest.Write(p)
	if !retain {
		b.omitted = b.omitted || len(p) > 0
		return len(p), nil
	}
	return b.tail.Write(p)
}

func (b *runLogBuffer) Snapshot() runLogSnapshot {
	b.mu.Lock()
	defer b.mu.Unlock()
	// Cut the raw bytes before replacing malformed input. A later write can
	// still complete a trailing rune, so leave the buffered bytes untouched.
	raw := b.tail.String()
	truncated := b.omitted || len(raw) > maxRunLogBytes
	for len(raw) > maxRunLogBytes {
		_, size := utf8.DecodeRuneInString(raw)
		raw = raw[size:]
	}
	log, changed := retainedRunLogText(raw, maxRunLogBytes)
	fullDigest := sha256Digest(nil)
	if b.digest != nil {
		fullDigest = "sha256:" + hex.EncodeToString(b.digest.Sum(nil))
	}
	if b.original != nil {
		originalDigest := "sha256:" + hex.EncodeToString(b.original.Sum(nil))
		changed = changed || fullDigest != originalDigest
		fullDigest = originalDigest
	}
	return runLogSnapshot{Log: log, Truncated: truncated || changed, FullSHA256: fullDigest}
}

func (b *runLogBuffer) String() string {
	return b.Snapshot().Log
}

// retainedRunLogText replaces each malformed byte with U+FFFD, then keeps a
// whole-codepoint tail. A changed representation is not a byte-complete log.
func retainedRunLogText(log string, maxBytes int) (string, bool) {
	changed := !utf8.ValidString(log)
	if changed {
		log = strings.Map(func(r rune) rune { return r }, log)
	}
	if len(log) <= maxBytes {
		return log, changed
	}
	start := len(log) - maxBytes
	for start < len(log) && !utf8.RuneStart(log[start]) {
		start++
	}
	return log[start:], true
}

func splitRunLogChunks(log string) []string {
	log, _ = retainedRunLogText(log, maxRunLogBytes)
	if len(log) == 0 {
		return nil
	}
	chunks := make([]string, 0, (len(log)+coordinatorRunLogChunkBytes-1)/coordinatorRunLogChunkBytes)
	for len(log) > coordinatorRunLogChunkBytes {
		end := coordinatorRunLogChunkBytes
		for !utf8.RuneStart(log[end]) {
			end--
		}
		chunks = append(chunks, log[:end])
		log = log[end:]
	}
	return append(chunks, log)
}

func runLogFallbackPreview(log string) string {
	preview, _ := retainedRunLogText(log, runLogFallbackPreviewBytes)
	return preview
}
