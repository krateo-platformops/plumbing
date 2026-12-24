package getter

import (
	"bytes"
	"errors"
	"io"
	"runtime"
	"testing"
	"testing/iotest"
)

func TestReadLimited(t *testing.T) {
	const limit = 1000
	for _, tc := range []struct {
		name    string
		size    int
		stated  int64
		tooMuch bool
	}{
		{"empty", 0, 0, false},
		{"no stated length", 700, -1, false},
		{"exactly the limit", limit, limit, false},
		{"exactly the limit, no stated length", limit, -1, false},
		{"one byte above the limit, no stated length", limit + 1, -1, true},
		{"one byte above the limit, stated as less", limit + 1, 10, true},
		{"stated above the limit, whatever arrives", 10, limit + 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := bytes.Repeat([]byte("c"), tc.size)
			got, err := readLimited(iotest.OneByteReader(bytes.NewReader(want)), tc.stated, limit)
			if tc.tooMuch {
				if !errors.Is(err, ErrResponseTooLarge) || got != nil {
					t.Fatalf("got %d bytes and error %v, want none and ErrResponseTooLarge", len(got), err)
				}
				return
			}
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("got %d bytes and error %v, want %d bytes", len(got), err, len(want))
			}
		})
	}

	t.Run("a read error is not a size error", func(t *testing.T) {
		_, err := readLimited(io.MultiReader(bytes.NewReader([]byte("part")), iotest.ErrReader(io.ErrUnexpectedEOF)), 100, limit)
		if !errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, ErrResponseTooLarge) {
			t.Fatalf("error = %v, want unexpected EOF", err)
		}
	})
}

// A stated length costs no memory before the bytes arrive.
func TestReadLimitedDoesNotAllocateForAStatedLength(t *testing.T) {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if _, err := readLimited(bytes.NewReader([]byte("x")), MaxResponseSize, MaxResponseSize); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	if got := after.TotalAlloc - before.TotalAlloc; got > 4*maxInitialBuffer {
		t.Fatalf("allocated %d bytes for a body of one byte, want at most %d", got, 4*maxInitialBuffer)
	}
}
