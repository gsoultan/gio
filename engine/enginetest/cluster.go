package enginetest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"sync"

	"github.com/gsoultan/gio/engine"
	"github.com/gsoultan/gio/engine/erasure"
)

type shardKey struct {
	id  engine.BlobID
	idx int
}

// Cluster is an in-memory cluster of nodes n1, n2, ... holding shard files.
// It implements erasure.Transport and erasure.Placement.
type Cluster struct {
	mu    sync.Mutex
	nodes []string
	files map[string]map[shardKey][]byte
	down  map[string]bool
}

var (
	_ erasure.Transport = (*Cluster)(nil)
	_ erasure.Placement = (*Cluster)(nil)
)

var errDown = errors.New("node down")

// NewCluster returns a cluster of n nodes.
func NewCluster(n int) *Cluster {
	c := &Cluster{files: map[string]map[shardKey][]byte{}, down: map[string]bool{}}
	c.Add(n)
	return c
}

// Add adds n nodes.
func (c *Cluster) Add(n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for range n {
		name := fmt.Sprintf("n%d", len(c.nodes)+1)
		c.nodes = append(c.nodes[:len(c.nodes):len(c.nodes)], name)
		c.files[name] = map[shardKey][]byte{}
	}
}

// SetDown makes a node unreachable, or reachable again.
func (c *Cluster) SetDown(node string, down bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.down[node] = down
}

// Wipe empties a node, as if its disk was replaced.
func (c *Cluster) Wipe(node string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.files[node] = map[shardKey][]byte{}
}

// Shard returns the stored bytes of a shard on a node, or nil. Changing
// them changes the shard.
func (c *Cluster) Shard(node string, id engine.BlobID, idx int) []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.files[node][shardKey{id, idx}]
}

// Count returns how many shard files of a blob the cluster holds.
func (c *Cluster) Count(id engine.BlobID) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, files := range c.files {
		for k := range files {
			if k.id == id {
				n++
			}
		}
	}
	return n
}

// Active implements erasure.Placement.
func (c *Cluster) Active() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.nodes
}

// All implements erasure.Placement.
func (c *Cluster) All() []string { return c.Active() }

// PutShard implements erasure.Transport.
func (c *Cluster) PutShard(_ context.Context, node string, id engine.BlobID, idx int, r io.Reader) error {
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.down[node] {
		return errDown
	}
	c.files[node][shardKey{id, idx}] = b
	return nil
}

// GetShard implements erasure.Transport.
func (c *Cluster) GetShard(_ context.Context, node string, id engine.BlobID, idx, off, n int64) (io.ReadCloser, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.down[node] {
		return nil, errDown
	}
	b, ok := c.files[node][shardKey{id, int(idx)}]
	if !ok {
		return nil, engine.ErrNotFound
	}
	size := int64(len(b))
	if off < 0 {
		off = max(0, size+off)
	}
	off = min(off, size)
	end := size
	if n >= 0 {
		end = min(end, off+n)
	}
	return io.NopCloser(bytes.NewReader(b[off:end])), nil
}

// Shards implements erasure.Transport.
func (c *Cluster) Shards(_ context.Context, node string, id engine.BlobID) ([]int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.down[node] {
		return nil, errDown
	}
	var out []int
	for k := range c.files[node] {
		if k.id == id {
			out = append(out, k.idx)
		}
	}
	sort.Ints(out)
	return out, nil
}

// DeleteShard implements erasure.Transport.
func (c *Cluster) DeleteShard(_ context.Context, node string, id engine.BlobID, idx int) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.down[node] {
		return errDown
	}
	for k := range c.files[node] {
		if k.id == id && (idx < 0 || k.idx == idx) {
			delete(c.files[node], k)
		}
	}
	return nil
}
