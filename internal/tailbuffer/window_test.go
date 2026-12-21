package tailbuffer

import (
	"bytes"
	"math"
	"math/rand/v2"
	"testing"
)

func TestTailAcrossWrapsAndReads(t *testing.T) {
	rng := rand.New(rand.NewPCG(10, 20))
	for _, limit := range []int{0, 1, 2, 7, 32, 257, math.MaxInt} {
		b := NewLimited(limit)
		var stream []byte
		for i := range 500 {
			chunk := make([]byte, rng.IntN(10))
			if i%71 == 0 {
				chunk = make([]byte, 260)
			}
			for j := range chunk {
				chunk[j] = byte(rng.Uint32())
			}
			n, err := b.Write(chunk)
			if err != nil || n != len(chunk) {
				t.Fatalf("write %d: %d, %v", i, n, err)
			}
			stream = append(stream, chunk...)
			want := stream[max(0, len(stream)-limit):]
			if b.Exceeded() != (len(stream) > limit) {
				t.Fatalf("limit %d write %d exceeded=%v", limit, i, b.Exceeded())
			}
			if i%3 == 0 && b.String() != string(want) {
				t.Fatalf("limit %d write %d string mismatch", limit, i)
			}
			if i%23 == 0 || i == 499 {
				view := b.Bytes()
				if !bytes.Equal(view, want) || b.String() != string(want) || !bytes.Equal(b.Bytes(), want) || !bytes.Equal(view, want) {
					t.Fatalf("limit %d write %d view mismatch", limit, i)
				}
			}
		}
	}
}

func TestWrappedStringSurvivesOverwrite(t *testing.T) {
	b := NewLimited(6)
	_, _ = b.Write([]byte("abcdef"))
	_, _ = b.Write([]byte("gh"))
	snapshot := b.String()
	_, _ = b.Write([]byte("ijklmn"))
	if snapshot != "cdefgh" || b.String() != "ijklmn" {
		t.Fatalf("snapshot=%q current=%q", snapshot, b.String())
	}
}

func BenchmarkTailWindow(b *testing.B) {
	for _, tc := range []struct {
		name                 string
		limit, chunk, writes int
	}{
		{"ProofSmall", 1 << 20, 512, 4097},
		{"ProofPipe", 1 << 20, 32 << 10, 129},
		{"Diagnostics", 16 << 10, 256, 257},
		{"Snapshot", 1 << 20, 512, 1},
	} {
		b.Run(tc.name, func(b *testing.B) {
			buf := NewLimited(tc.limit)
			_, _ = buf.Write(make([]byte, tc.limit))
			chunk := bytes.Repeat([]byte{'x'}, tc.chunk)
			b.SetBytes(int64(tc.chunk * tc.writes))
			b.ReportAllocs()
			for b.Loop() {
				for range tc.writes {
					_, _ = buf.Write(chunk)
				}
				if got := buf.Bytes(); len(got) != tc.limit || got[len(got)-1] != 'x' {
					b.Fatal("wrong tail")
				}
			}
		})
	}
}

func TestTailDelayedSnapshot(t *testing.T) {
	const limit = 16 << 10
	b := NewLimited(limit)
	var input []byte
	for i, n := range []int{limit - 2, 8195, 10000, 12000} {
		chunk := bytes.Repeat([]byte{byte(i)}, n)
		input = append(input, chunk...)
		_, _ = b.Write(chunk)
		start := b.start
		if b.String() != string(input[max(0, len(input)-limit):]) {
			t.Fatalf("string after chunk %d", i)
		}
		if b.start != start {
			t.Fatalf("String moved the start of the tail after chunk %d", i)
		}
	}
	want := input[len(input)-limit:]
	view := b.Bytes()
	if !bytes.Equal(view, want) {
		t.Fatal("wrapped snapshot changed the order of bytes")
	}
	if len(b.data) != len(view) || &view[0] != &b.data[0] {
		t.Fatal("Bytes did not borrow the retained tail")
	}
	_, _ = b.Write([]byte("next"))
	if got := b.Bytes(); !bytes.Equal(got, append(want[4:], "next"...)) {
		t.Fatal("write after a wrapped snapshot changed the tail")
	}
}
