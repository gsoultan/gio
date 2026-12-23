// Package sse encrypts object data at rest.
//
// Every object gets its own random 256-bit data key. The data key is sealed
// with the server's master key (SSE-S3) or with the key the client sends
// (SSE-C) and stored in the object's metadata; the master key itself never
// touches the disk the data is on, unless the operator puts it there.
//
// Object bytes are split into 64 KiB chunks, each sealed with AES-256-GCM.
// A chunk's nonce is a random per-blob prefix plus the chunk index, with
// the top bit set on the last chunk, so chunks cannot be reordered, dropped
// or truncated without failing authentication. Fixed-size chunks let a
// ranged read decrypt only the chunks it needs.
package sse

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/gsoultan/gio/internal/cutoff"
)

const (
	// ChunkSize is the plaintext size of every chunk but the last.
	ChunkSize = 64 << 10
	// TagSize is the GCM authentication tag added to every chunk.
	TagSize = 16
	// KeySize is the size of master, data and customer keys.
	KeySize = 32
	// PrefixSize is the size of the per-blob nonce prefix.
	PrefixSize = 8

	cipherChunk = ChunkSize + TagSize
	finalFlag   = 1 << 31
)

// ErrAuth is returned when sealed data does not authenticate: the wrong
// key was used or the data was changed.
var ErrAuth = errors.New("sse: message authentication failed")

func newGCM(key []byte) (cipher.AEAD, error) {
	if len(key) != KeySize {
		return nil, fmt.Errorf("sse: key must be %d bytes", KeySize)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// Seal encrypts a small value such as a data key with key. The result
// holds a random nonce followed by the ciphertext.
func Seal(key, plain, aad []byte) ([]byte, error) {
	g, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, g.NonceSize(), g.NonceSize()+len(plain)+g.Overhead())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return g.Seal(nonce, nonce, plain, aad), nil
}

// Open reverses Seal.
func Open(key, sealed, aad []byte) ([]byte, error) {
	g, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	if len(sealed) < g.NonceSize() {
		return nil, ErrAuth
	}
	out, err := g.Open(nil, sealed[:g.NonceSize()], sealed[g.NonceSize():], aad)
	if err != nil {
		return nil, ErrAuth
	}
	return out, nil
}

// NewKey returns a random 256-bit key.
func NewKey() []byte {
	k := make([]byte, KeySize)
	if _, err := rand.Read(k); err != nil {
		panic(err)
	}
	return k
}

// NewPrefix returns a random nonce prefix for one blob.
func NewPrefix() []byte {
	p := make([]byte, PrefixSize)
	if _, err := rand.Read(p); err != nil {
		panic(err)
	}
	return p
}

// EncryptedSize returns the stored size of plain bytes of plaintext.
func EncryptedSize(plain int64) int64 {
	return plain + chunks(plain)*TagSize
}

// chunks returns the number of chunks for plain bytes. An empty plaintext
// still has one (empty, authenticated) chunk.
func chunks(plain int64) int64 {
	if plain == 0 {
		return 1
	}
	return (plain + ChunkSize - 1) / ChunkSize
}

func nonce(prefix []byte, i int64, final bool) []byte {
	n := make([]byte, 12)
	copy(n, prefix)
	c := uint32(i)
	if final {
		c |= finalFlag
	}
	binary.BigEndian.PutUint32(n[8:], c)
	return n
}

type encryptReader struct {
	g       cipher.AEAD
	prefix  []byte
	src     io.Reader
	idx     int64
	cur     []byte // plaintext of the chunk being held back
	next    []byte
	out     bytes.Buffer
	done    bool
	started bool
}

// NewEncryptReader returns a reader of the encrypted form of src.
func NewEncryptReader(src io.Reader, dataKey, prefix []byte) (io.Reader, error) {
	g, err := newGCM(dataKey)
	if err != nil {
		return nil, err
	}
	if len(prefix) != PrefixSize {
		return nil, errors.New("sse: bad nonce prefix")
	}
	// A cut source must fail, not be sealed as a complete object.
	return &encryptReader{g: g, prefix: prefix, src: cutoff.Reader(src),
		cur: make([]byte, 0, ChunkSize), next: make([]byte, ChunkSize)}, nil
}

// fill reads one full chunk (or less at EOF) into buf.
func (e *encryptReader) fill(buf []byte) (int, error) {
	n, err := io.ReadFull(e.src, buf)
	if err == io.ErrUnexpectedEOF || err == io.EOF {
		return n, io.EOF
	}
	return n, err
}

func (e *encryptReader) Read(p []byte) (int, error) {
	for e.out.Len() == 0 {
		if e.done {
			return 0, io.EOF
		}
		if !e.started {
			e.started = true
			n, err := e.fill(e.cur[:ChunkSize])
			if err != nil && err != io.EOF {
				return 0, err
			}
			e.cur = e.cur[:n]
			if err == io.EOF {
				e.seal(true)
				continue
			}
		}
		// Read the following chunk to learn whether cur is the last one.
		n, err := e.fill(e.next)
		if err != nil && err != io.EOF {
			return 0, err
		}
		if n == 0 {
			e.seal(true)
			continue
		}
		e.seal(false)
		e.cur, e.next = e.next[:n], e.cur[:ChunkSize]
		if err == io.EOF {
			e.seal(true)
		}
	}
	return e.out.Read(p)
}

func (e *encryptReader) seal(final bool) {
	e.out.Write(e.g.Seal(nil, nonce(e.prefix, e.idx, final), e.cur, nil))
	e.idx++
	if final {
		e.done = true
	}
}

// Fetch reads n stored bytes of a blob starting at off.
type Fetch func(off, n int64) (io.ReadCloser, error)

// NewDecryptReader returns plaintext bytes [start, end] of a blob holding
// plainSize bytes of plaintext. It reads only the chunks that overlap.
func NewDecryptReader(fetch Fetch, dataKey, prefix []byte, plainSize, start, end int64) (io.ReadCloser, error) {
	g, err := newGCM(dataKey)
	if err != nil {
		return nil, err
	}
	if start < 0 || end >= plainSize || start > end {
		return nil, errors.New("sse: range out of bounds")
	}
	first, last := start/ChunkSize, end/ChunkSize
	off := first * cipherChunk
	n := EncryptedSize(plainSize) - off
	if lastLen := (last - first + 1) * cipherChunk; lastLen < n {
		n = lastLen
	}
	rc, err := fetch(off, n)
	if err != nil {
		return nil, err
	}
	return &decryptReader{g: g, prefix: prefix, src: rc, idx: first, total: chunks(plainSize),
		skip: start - first*ChunkSize, left: end - start + 1, buf: make([]byte, cipherChunk)}, nil
}

type decryptReader struct {
	g      cipher.AEAD
	prefix []byte
	src    io.ReadCloser
	idx    int64
	total  int64
	skip   int64
	left   int64
	buf    []byte
	plain  []byte
}

func (d *decryptReader) Read(p []byte) (int, error) {
	for len(d.plain) == 0 {
		if d.left <= 0 {
			return 0, io.EOF
		}
		n, err := io.ReadFull(d.src, d.buf)
		if err == io.ErrUnexpectedEOF || err == io.EOF {
			err = nil
		}
		if err != nil {
			return 0, err
		}
		if n < TagSize {
			return 0, io.ErrUnexpectedEOF
		}
		final := d.idx == d.total-1
		plain, err := d.g.Open(d.buf[:0], nonce(d.prefix, d.idx, final), d.buf[:n], nil)
		if err != nil {
			return 0, ErrAuth
		}
		d.idx++
		if d.skip > 0 {
			plain = plain[min(d.skip, int64(len(plain))):]
			d.skip = 0
		}
		if int64(len(plain)) > d.left {
			plain = plain[:d.left]
		}
		d.plain = plain
	}
	n := copy(p, d.plain)
	d.plain = d.plain[n:]
	d.left -= int64(n)
	return n, nil
}

func (d *decryptReader) Close() error { return d.src.Close() }
