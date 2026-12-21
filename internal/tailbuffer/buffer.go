package tailbuffer

import "strings"

type Buffer struct {
	data     []byte
	limit    int
	start    int
	exceeded bool
}

func NewLimited(maxBytes int) Buffer {
	return Buffer{limit: max(0, maxBytes)}
}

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

func (b *Buffer) Bytes() []byte {
	if b.start != 0 {
		var scratch [4096]byte
		tail := append(scratch[:0], b.data[:b.start]...)
		copy(b.data, b.data[b.start:])
		copy(b.data[len(b.data)-b.start:], tail)
		b.start = 0
	}
	return b.data
}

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

func (b *Buffer) Exceeded() bool { return b.exceeded }
