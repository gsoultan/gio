package cluster

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gsoultan/gio/engine"
	"github.com/gsoultan/gio/engine/erasure"
)

// ShardStore keeps this node's shard files on local disk:
//
//	<root>/shards/<id[0:2]>/<id>.<index>.<total>
//	<root>/tmp/      in-flight writes
//	<root>/corrupt/  shards the scrubber found damaged
//
// A shard is written to tmp, checked against its footer, fsynced and
// renamed into place, so a crash or a cut connection never leaves a
// partial shard under a real name.
type ShardStore struct {
	root   string
	NoSync bool
}

// OpenShardStore creates the directories under root.
func OpenShardStore(root string) (*ShardStore, error) {
	for _, d := range []string{"shards", "tmp", "corrupt"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			return nil, err
		}
	}
	// Leftovers from a crash.
	tmps, _ := os.ReadDir(filepath.Join(root, "tmp"))
	for _, t := range tmps {
		os.Remove(filepath.Join(root, "tmp", t.Name()))
	}
	return &ShardStore{root: root}, nil
}

func (s *ShardStore) dir(id engine.BlobID) string {
	return filepath.Join(s.root, "shards", id.String()[:2])
}

// find returns the path of shard idx, or "".
func (s *ShardStore) find(id engine.BlobID, idx int) string {
	matches, _ := filepath.Glob(filepath.Join(s.dir(id), fmt.Sprintf("%s.%d.*", id, idx)))
	if len(matches) == 0 {
		return ""
	}
	return matches[0]
}

// Put stores a complete shard file.
func (s *ShardStore) Put(id engine.BlobID, idx int, r io.Reader) error {
	tmp, err := os.CreateTemp(filepath.Join(s.root, "tmp"), id.String()+".*")
	if err != nil {
		return err
	}
	done := false
	defer func() {
		if !done {
			tmp.Close()
			os.Remove(tmp.Name())
		}
	}()
	n, err := io.Copy(tmp, r)
	if err != nil {
		return err
	}
	if n < erasure.FooterSize {
		return erasure.ErrCorrupt
	}
	fb := make([]byte, erasure.FooterSize)
	if _, err := tmp.ReadAt(fb, n-erasure.FooterSize); err != nil {
		return err
	}
	f, err := erasure.ParseFooter(fb)
	if err != nil {
		return err
	}
	if f.Index != idx || f.FileSize() != n {
		return fmt.Errorf("%w: shard %d of %s is incomplete", erasure.ErrCorrupt, idx, id)
	}
	if !s.NoSync {
		if err := tmp.Sync(); err != nil {
			return err
		}
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	dir := s.dir(id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if old := s.find(id, idx); old != "" {
		os.Remove(old)
	}
	dst := filepath.Join(dir, fmt.Sprintf("%s.%d.%d", id, idx, f.Shards()))
	if err := os.Rename(tmp.Name(), dst); err != nil {
		return err
	}
	done = true
	if !s.NoSync {
		if d, err := os.Open(dir); err == nil {
			d.Sync()
			d.Close()
		}
	}
	return nil
}

// Open opens shard idx for reading.
func (s *ShardStore) Open(id engine.BlobID, idx int) (*os.File, error) {
	p := s.find(id, idx)
	if p == "" {
		return nil, engine.ErrNotFound
	}
	f, err := os.Open(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, engine.ErrNotFound
	}
	return f, err
}

// Indexes lists the shards held for a blob.
func (s *ShardStore) Indexes(id engine.BlobID) []int {
	matches, _ := filepath.Glob(filepath.Join(s.dir(id), id.String()+".*"))
	var out []int
	for _, m := range matches {
		if e, ok := parseShardName(filepath.Base(m)); ok {
			out = append(out, e.Index)
		}
	}
	return out
}

// Delete removes shard idx, or every shard of the blob if idx < 0.
func (s *ShardStore) Delete(id engine.BlobID, idx int) error {
	pattern := fmt.Sprintf("%s.%d.*", id, idx)
	if idx < 0 {
		pattern = id.String() + ".*"
	}
	matches, _ := filepath.Glob(filepath.Join(s.dir(id), pattern))
	for _, m := range matches {
		if err := os.Remove(m); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// ShardEntry is one shard in a node's listing.
type ShardEntry struct {
	Blob     engine.BlobID
	Index    int
	Total    int
	Size     int64
	Modified time.Time
}

func parseShardName(name string) (ShardEntry, bool) {
	var e ShardEntry
	parts := strings.Split(name, ".")
	if len(parts) != 3 {
		return e, false
	}
	id, err := engine.ParseBlobID(parts[0])
	if err != nil {
		return e, false
	}
	idx, err1 := strconv.Atoi(parts[1])
	total, err2 := strconv.Atoi(parts[2])
	if err1 != nil || err2 != nil {
		return e, false
	}
	e.Blob, e.Index, e.Total = id, idx, total
	return e, true
}

// Walk calls fn for every shard on this node.
func (s *ShardStore) Walk(fn func(ShardEntry) error) error {
	return filepath.WalkDir(filepath.Join(s.root, "shards"), func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		e, ok := parseShardName(d.Name())
		if !ok {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		e.Size, e.Modified = info.Size(), info.ModTime()
		return fn(e)
	})
}

// WriteListing writes every shard as a line: "<blob> <index> <total> <size> <unix mtime>".
func (s *ShardStore) WriteListing(w io.Writer) error {
	bw := bufio.NewWriter(w)
	err := s.Walk(func(e ShardEntry) error {
		_, err := fmt.Fprintf(bw, "%s %d %d %d %d\n", e.Blob, e.Index, e.Total, e.Size, e.Modified.Unix())
		return err
	})
	if err != nil {
		return err
	}
	return bw.Flush()
}

// ReadListing parses WriteListing output.
func ReadListing(r io.Reader, fn func(ShardEntry) error) error {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) != 5 {
			return fmt.Errorf("cluster: bad listing line %q", sc.Text())
		}
		id, err := engine.ParseBlobID(f[0])
		if err != nil {
			return err
		}
		var e ShardEntry
		e.Blob = id
		e.Index, _ = strconv.Atoi(f[1])
		e.Total, _ = strconv.Atoi(f[2])
		e.Size, _ = strconv.ParseInt(f[3], 10, 64)
		mt, _ := strconv.ParseInt(f[4], 10, 64)
		e.Modified = time.Unix(mt, 0)
		if err := fn(e); err != nil {
			return err
		}
	}
	return sc.Err()
}

// ScrubResult counts what a scrub found.
type ScrubResult struct {
	Checked, Corrupt int
}

// Scrub verifies every chunk of every local shard and moves damaged ones
// aside; the healer then rebuilds them from the other nodes.
func (s *ShardStore) Scrub(stop <-chan struct{}) (ScrubResult, error) {
	var res ScrubResult
	var bad []string
	err := filepath.WalkDir(filepath.Join(s.root, "shards"), func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		select {
		case <-stop:
			return errStop
		default:
		}
		f, err := os.Open(path)
		if err != nil {
			return nil
		}
		info, _ := f.Stat()
		_, verr := erasure.VerifyShard(f, info.Size())
		f.Close()
		res.Checked++
		if errors.Is(verr, erasure.ErrCorrupt) || errors.Is(verr, io.ErrUnexpectedEOF) || errors.Is(verr, io.EOF) {
			bad = append(bad, path)
		}
		return nil
	})
	for _, p := range bad {
		if os.Rename(p, filepath.Join(s.root, "corrupt", filepath.Base(p))) == nil {
			res.Corrupt++
		}
	}
	if errors.Is(err, errStop) {
		err = nil
	}
	return res, err
}

var errStop = errors.New("stopped")
