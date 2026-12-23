package engine

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// FS is an Engine that stores each blob as a file on local disk.
//
// Layout: <root>/blobs/<id[0:2]>/<id[2:4]>/<id>. Writes go to a temp file,
// are fsynced, then renamed into place, so a crash never leaves a partial
// blob under a real id.
type FS struct {
	root string
	// NoSync skips fsync. Only for tests and benchmarks.
	NoSync bool
}

// NewFS creates the directory layout under root if needed.
func NewFS(root string) (*FS, error) {
	for _, d := range []string{"blobs", "tmp"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			return nil, err
		}
	}
	return &FS{root: root}, nil
}

func (f *FS) path(id BlobID) string {
	s := id.String()
	return filepath.Join(f.root, "blobs", s[0:2], s[2:4], s)
}

// Put implements Engine.
func (f *FS) Put(ctx context.Context, id BlobID, r io.Reader) (BlobInfo, error) {
	tmp, err := os.CreateTemp(filepath.Join(f.root, "tmp"), id.String()+".*")
	if err != nil {
		return BlobInfo{}, err
	}
	committed := false
	defer func() {
		if !committed {
			tmp.Close()
			os.Remove(tmp.Name())
		}
	}()

	h := md5.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), ctxReader{ctx, r})
	if err != nil {
		return BlobInfo{}, err
	}
	if !f.NoSync {
		if err := tmp.Sync(); err != nil {
			return BlobInfo{}, err
		}
	}
	if err := tmp.Close(); err != nil {
		return BlobInfo{}, err
	}
	dst := f.path(id)
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return BlobInfo{}, err
	}
	if err := os.Rename(tmp.Name(), dst); err != nil {
		return BlobInfo{}, err
	}
	committed = true
	if !f.NoSync {
		if err := syncDir(dir); err != nil {
			return BlobInfo{}, err
		}
	}
	var info BlobInfo
	info.Size = n
	copy(info.MD5[:], h.Sum(nil))
	return info, nil
}

// Get implements Engine.
func (f *FS) Get(_ context.Context, id BlobID, off, n int64) (io.ReadCloser, error) {
	file, err := os.Open(f.path(id))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if off > 0 {
		if _, err := file.Seek(off, io.SeekStart); err != nil {
			file.Close()
			return nil, err
		}
	}
	if n < 0 {
		return file, nil
	}
	return readCloser{io.LimitReader(file, n), file}, nil
}

// Delete implements Engine.
func (f *FS) Delete(_ context.Context, id BlobID) error {
	err := os.Remove(f.path(id))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// Stat implements Engine. It re-reads the blob to compute its MD5.
func (f *FS) Stat(_ context.Context, id BlobID) (BlobInfo, error) {
	file, err := os.Open(f.path(id))
	if errors.Is(err, fs.ErrNotExist) {
		return BlobInfo{}, ErrNotFound
	}
	if err != nil {
		return BlobInfo{}, err
	}
	defer file.Close()
	h := md5.New()
	n, err := io.Copy(h, file)
	if err != nil {
		return BlobInfo{}, err
	}
	var info BlobInfo
	info.Size = n
	copy(info.MD5[:], h.Sum(nil))
	return info, nil
}

// Size implements Sizer.
func (f *FS) Size(_ context.Context, id BlobID) (int64, error) {
	st, err := os.Stat(f.path(id))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, err
	}
	return st.Size(), nil
}

func (f *FS) String() string { return fmt.Sprintf("fs(%s)", f.root) }

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

type readCloser struct {
	io.Reader
	io.Closer
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// MD5Hex is a helper for callers that format ETags.
func MD5Hex(sum [16]byte) string { return hex.EncodeToString(sum[:]) }
