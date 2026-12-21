package prefixbuffer

import "bytes"

type Buffer struct {
	buffer    bytes.Buffer
	limit     int
	unlimited bool
	exceeded  bool
}

func NewLimited(maxBytes int) Buffer {
	if maxBytes < 0 {
		maxBytes = 0
	}
	return Buffer{limit: maxBytes}
}

func NewUnlimited() Buffer {
	return Buffer{unlimited: true}
}

func (b *Buffer) Write(p []byte) (int, error) {
	if b.unlimited {
		return b.buffer.Write(p)
	}
	original := len(p)
	remaining := b.limit - b.buffer.Len()
	if len(p) > remaining {
		b.exceeded = true
		p = p[:remaining]
	}
	_, _ = b.buffer.Write(p)
	return original, nil
}

func (b *Buffer) Bytes() []byte { return b.buffer.Bytes() }

func (b *Buffer) String() string { return b.buffer.String() }

func (b *Buffer) Exceeded() bool { return b.exceeded }
