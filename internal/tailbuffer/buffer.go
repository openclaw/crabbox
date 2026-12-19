// Package tailbuffer retains raw output tails without imposing caller error,
// presentation or synchronization policy.
package tailbuffer

import "strings"

// Buffer acknowledges all input while retaining the last limited bytes. Its
// zero value discards all input. Do not copy it after use or use it concurrently.
// Limits bound retained bytes, not allocation capacity or process memory.
type Buffer struct {
	data     []byte
	limit    int
	start    int
	exceeded bool
}

// NewLimited retains at most maxBytes; nonpositive limits discard all input.
func NewLimited(maxBytes int) Buffer {
	return Buffer{limit: max(0, maxBytes)}
}

// Write returns the full input length and nil, including when bytes are evicted.
func (b *Buffer) Write(p []byte) (int, error) {
	n := len(p)
	if b.limit == 0 {
		b.exceeded = b.exceeded || n > 0
		return n, nil
	}
	if n >= b.limit {
		b.exceeded = b.exceeded || len(b.data) > 0 || n > b.limit
		b.data = append(b.data[:0], p[n-b.limit:]...)
		b.start = 0
		return n, nil
	}
	fill := min(n, b.limit-len(b.data))
	b.data = append(b.data, p[:fill]...)
	p = p[fill:]
	if len(p) > 0 {
		b.exceeded = true
		written := copy(b.data[b.start:], p)
		b.start += written
		if b.start == b.limit {
			b.start = copy(b.data, p[written:])
		}
	}
	return n, nil
}

// Bytes returns a borrowed view of the retained raw tail. Treat it as read-only;
// it is valid only until the next Write.
func (b *Buffer) Bytes() []byte {
	if b.start != 0 {
		// Linearize only when a caller needs a contiguous borrowed view.
		var scratch [4096]byte
		tail := append(scratch[:0], b.data[:b.start]...)
		copy(b.data, b.data[b.start:])
		copy(b.data[len(b.data)-b.start:], tail)
		b.start = 0
	}
	return b.data
}

// String returns the raw retained bytes without text normalization or a marker.
func (b *Buffer) String() string {
	if b.start == 0 {
		return string(b.data)
	}
	var tail strings.Builder
	tail.Grow(len(b.data))
	tail.Write(b.data[b.start:])
	tail.Write(b.data[:b.start])
	return tail.String()
}

// Exceeded reports whether any input bytes have been discarded, including bytes
// evicted by a later Write. Exact fill alone does not exceed the limit.
func (b *Buffer) Exceeded() bool { return b.exceeded }
