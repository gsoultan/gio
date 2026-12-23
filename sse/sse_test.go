package sse

import (
	"bytes"
	"crypto/rand"
	"errors"
	"io"
	"testing"
	"testing/iotest"
)

func TestRoundTripAndRanges(t *testing.T) {
	key, prefix := NewKey(), NewPrefix()
	for _, size := range []int64{0, 1, ChunkSize - 1, ChunkSize, ChunkSize + 1, 3*ChunkSize + 17} {
		plain := make([]byte, size)
		rand.Read(plain)
		r, err := NewEncryptReader(bytes.NewReader(plain), key, prefix)
		if err != nil {
			t.Fatal(err)
		}
		// Read in odd-sized pieces to exercise buffering.
		var stored bytes.Buffer
		if _, err := io.CopyBuffer(&stored, struct{ io.Reader }{r}, make([]byte, 1000)); err != nil {
			t.Fatal(err)
		}
		if int64(stored.Len()) != EncryptedSize(size) {
			t.Fatalf("size %d: stored %d want %d", size, stored.Len(), EncryptedSize(size))
		}
		fetch := func(off, n int64) (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(stored.Bytes()[off : off+n])), nil
		}
		if size == 0 {
			continue
		}
		for _, rg := range [][2]int64{{0, size - 1}, {size / 2, size - 1}, {0, 0}, {size - 1, size - 1}, {size / 3, 2 * size / 3}} {
			d, err := NewDecryptReader(fetch, key, prefix, size, rg[0], rg[1])
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(d)
			if err != nil {
				t.Fatalf("size %d range %v: %v", size, rg, err)
			}
			if !bytes.Equal(got, plain[rg[0]:rg[1]+1]) {
				t.Fatalf("size %d range %v: wrong plaintext", size, rg)
			}
		}
	}
}

func TestTamperAndTruncate(t *testing.T) {
	key, prefix := NewKey(), NewPrefix()
	plain := make([]byte, 2*ChunkSize+5)
	r, _ := NewEncryptReader(bytes.NewReader(plain), key, prefix)
	stored, _ := io.ReadAll(r)
	read := func(b []byte, size int64) error {
		d, err := NewDecryptReader(func(off, n int64) (io.ReadCloser, error) {
			end := min(off+n, int64(len(b)))
			return io.NopCloser(bytes.NewReader(b[off:end])), nil
		}, key, prefix, size, 0, size-1)
		if err != nil {
			return err
		}
		_, err = io.ReadAll(d)
		return err
	}
	bad := append([]byte(nil), stored...)
	bad[10] ^= 1
	if err := read(bad, int64(len(plain))); !errors.Is(err, ErrAuth) {
		t.Fatalf("tampered: %v", err)
	}
	// Dropping the last chunk and claiming a shorter object must fail:
	// chunk 1 was not sealed as final.
	if err := read(stored[:2*cipherChunk], 2*ChunkSize); !errors.Is(err, ErrAuth) {
		t.Fatalf("truncated: %v", err)
	}
	if err := read(stored, int64(len(plain))); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(NewKey(), mustSeal(t, key), nil); !errors.Is(err, ErrAuth) {
		t.Fatalf("wrong key: %v", err)
	}
}

func mustSeal(t *testing.T, key []byte) []byte {
	b, err := Seal(key, []byte("data key"), nil)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A source that is cut off reports io.ErrUnexpectedEOF, which must not be
// taken for the end of the object.
func TestCutSourceIsAnError(t *testing.T) {
	for _, n := range []int{0, 1, 500, ChunkSize, ChunkSize + 1} {
		src := io.MultiReader(bytes.NewReader(make([]byte, n)), iotest.ErrReader(io.ErrUnexpectedEOF))
		enc, err := NewEncryptReader(src, NewKey(), NewPrefix())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadAll(enc); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("cut after %d bytes: %v", n, err)
		}
	}
}
