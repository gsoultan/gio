package engine

import (
	"bytes"
	"context"
	"crypto/md5"
	"io"
	"sync"
)

// Mem is an in-memory Engine for tests.
type Mem struct {
	mu    sync.RWMutex
	blobs map[BlobID][]byte
}

// NewMem returns an empty in-memory engine.
func NewMem() *Mem { return &Mem{blobs: map[BlobID][]byte{}} }

// Put implements Engine.
func (m *Mem) Put(ctx context.Context, id BlobID, r io.Reader) (BlobInfo, error) {
	b, err := io.ReadAll(ctxReader{ctx, r})
	if err != nil {
		return BlobInfo{}, err
	}
	m.mu.Lock()
	m.blobs[id] = b
	m.mu.Unlock()
	return BlobInfo{Size: int64(len(b)), MD5: md5.Sum(b)}, nil
}

// Get implements Engine.
func (m *Mem) Get(_ context.Context, id BlobID, off, n int64) (io.ReadCloser, error) {
	m.mu.RLock()
	b, ok := m.blobs[id]
	m.mu.RUnlock()
	if !ok {
		return nil, ErrNotFound
	}
	if off > int64(len(b)) {
		off = int64(len(b))
	}
	b = b[off:]
	if n >= 0 && n < int64(len(b)) {
		b = b[:n]
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

// Delete implements Engine.
func (m *Mem) Delete(_ context.Context, id BlobID) error {
	m.mu.Lock()
	delete(m.blobs, id)
	m.mu.Unlock()
	return nil
}

// Stat implements Engine.
func (m *Mem) Stat(_ context.Context, id BlobID) (BlobInfo, error) {
	m.mu.RLock()
	b, ok := m.blobs[id]
	m.mu.RUnlock()
	if !ok {
		return BlobInfo{}, ErrNotFound
	}
	return BlobInfo{Size: int64(len(b)), MD5: md5.Sum(b)}, nil
}

// Size implements Sizer.
func (m *Mem) Size(_ context.Context, id BlobID) (int64, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	b, ok := m.blobs[id]
	if !ok {
		return 0, ErrNotFound
	}
	return int64(len(b)), nil
}

// Len reports how many blobs are stored. Tests use it to check for leaks.
func (m *Mem) Len() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.blobs)
}

// All returns a copy of every stored blob, for tests that inspect what
// reached the engine.
func (m *Mem) All() [][]byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([][]byte, 0, len(m.blobs))
	for _, b := range m.blobs {
		out = append(out, append([]byte(nil), b...))
	}
	return out
}
