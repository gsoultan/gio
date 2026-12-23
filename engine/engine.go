// Package engine defines the byte store that gio's S3 gateway is built on.
//
// The engine knows nothing about buckets, keys, versions or ETags. It stores
// opaque blobs addressed by a BlobID that the caller assigns, and serves
// ranged reads from them. Everything S3-specific lives in the metadata store
// and the gateway above it.
package engine

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
)

// ErrNotFound is returned when a blob does not exist.
var ErrNotFound = errors.New("engine: blob not found")

// BlobID identifies a blob. The gateway assigns it before writing.
type BlobID [16]byte

// NewBlobID returns a random BlobID.
func NewBlobID() BlobID {
	var id BlobID
	if _, err := rand.Read(id[:]); err != nil {
		panic(err) // crypto/rand never fails on supported platforms
	}
	return id
}

// String returns the hex form of the id.
func (id BlobID) String() string { return hex.EncodeToString(id[:]) }

// ParseBlobID parses the hex form produced by String.
func ParseBlobID(s string) (BlobID, error) {
	var id BlobID
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != len(id) {
		return id, errors.New("engine: invalid blob id")
	}
	copy(id[:], b)
	return id, nil
}

// MarshalText implements encoding.TextMarshaler.
func (id BlobID) MarshalText() ([]byte, error) { return []byte(id.String()), nil }

// UnmarshalText implements encoding.TextUnmarshaler.
func (id *BlobID) UnmarshalText(b []byte) error {
	v, err := ParseBlobID(string(b))
	if err != nil {
		return err
	}
	*id = v
	return nil
}

// BlobInfo describes a stored blob. Checksums are computed while writing.
type BlobInfo struct {
	Size int64
	MD5  [16]byte
}

// Engine is the contract the S3 gateway needs from gio.
type Engine interface {
	// Put stores everything read from r under id. It returns only after the
	// bytes are durable. If r returns an error, nothing is stored.
	Put(ctx context.Context, id BlobID, r io.Reader) (BlobInfo, error)
	// Get returns a reader for n bytes starting at off. n < 0 reads to the end.
	Get(ctx context.Context, id BlobID, off, n int64) (io.ReadCloser, error)
	// Delete removes the blob. Deleting a missing blob is not an error.
	Delete(ctx context.Context, id BlobID) error
	// Stat returns the blob's size and checksum.
	Stat(ctx context.Context, id BlobID) (BlobInfo, error)
}

// Sizer is implemented by engines that can report a blob's size without
// reading the blob, which Stat may have to do to compute its checksum.
type Sizer interface {
	Size(ctx context.Context, id BlobID) (int64, error)
}
