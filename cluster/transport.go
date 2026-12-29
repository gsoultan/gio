package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/gsoultan/gio/engine"
)

// shardPath is the internal API path for a blob's shards.
func shardPath(id engine.BlobID, idx int) string {
	if idx < 0 {
		return "/_gio/v1/shard/" + id.String()
	}
	return "/_gio/v1/shard/" + id.String() + "/" + strconv.Itoa(idx)
}

// do sends a signed internal request to a node. This node's own shards may be
// in another process.
func (n *Node) do(ctx context.Context, node, method, path string, body io.Reader, hdr http.Header) (*http.Response, error) {
	base, client := n.nodeURL(node), n.client
	if strings.HasPrefix(path, shardPrefix) {
		if direct := n.shardsURL(node); direct != "" {
			base = direct
		}
	}
	if node == n.self && n.shardURL != "" {
		base, client = n.shardURL, n.shardClient()
	}
	if base == "" {
		return nil, fmt.Errorf("cluster: unknown node %q", node)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, body)
	if err != nil {
		return nil, err
	}
	for k, v := range hdr {
		req.Header[k] = v
	}
	signRequest(n.cfg.Secret, req)
	return client.Do(req)
}

func statusError(resp *http.Response) error {
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return engine.ErrNotFound
	}
	return fmt.Errorf("cluster: %s: %s", resp.Status, msg)
}

// PutShard implements erasure.Transport.
func (n *Node) PutShard(ctx context.Context, node string, id engine.BlobID, idx int, r io.Reader) error {
	if node == n.self && n.shards != nil {
		return n.shards.Put(id, idx, r)
	}
	resp, err := n.do(ctx, node, http.MethodPut, shardPath(id, idx), io.NopCloser(r), nil)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return statusError(resp)
	}
	resp.Body.Close()
	return nil
}

type sectionCloser struct {
	io.Reader
	f *os.File
}

func (s sectionCloser) Close() error { return s.f.Close() }

// GetShard implements erasure.Transport.
func (n *Node) GetShard(ctx context.Context, node string, id engine.BlobID, idx, off, length int64) (io.ReadCloser, error) {
	if node == n.self && n.shards != nil {
		f, err := n.shards.Open(id, int(idx))
		if err != nil {
			return nil, err
		}
		info, err := f.Stat()
		if err != nil {
			f.Close()
			return nil, err
		}
		start, end := rangeBounds(info.Size(), off, length)
		return sectionCloser{io.NewSectionReader(f, start, end-start), f}, nil
	}
	hdr := http.Header{}
	switch {
	case off < 0:
		hdr.Set("Range", fmt.Sprintf("bytes=%d", off))
	case length >= 0:
		hdr.Set("Range", fmt.Sprintf("bytes=%d-%d", off, off+length-1))
	case off > 0:
		hdr.Set("Range", fmt.Sprintf("bytes=%d-", off))
	}
	resp, err := n.do(ctx, node, http.MethodGet, shardPath(id, int(idx)), nil, hdr)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return nil, statusError(resp)
	}
	if node != n.self && resp.ContentLength > 0 {
		n.metrics.shardBytesIn.Add(resp.ContentLength)
	}
	return resp.Body, nil
}

// rangeBounds turns GetShard's off/length into [start, end) within size.
func rangeBounds(size, off, length int64) (int64, int64) {
	if off < 0 {
		return max(0, size+off), size
	}
	start := min(off, size)
	end := size
	if length >= 0 && start+length < end {
		end = start + length
	}
	return start, end
}

// Shards implements erasure.Transport.
func (n *Node) Shards(ctx context.Context, node string, id engine.BlobID) ([]int, error) {
	if node == n.self && n.shards != nil {
		return n.shards.Indexes(id), nil
	}
	resp, err := n.do(ctx, node, http.MethodGet, shardPath(id, -1), nil, nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, statusError(resp)
	}
	defer resp.Body.Close()
	var out []int
	return out, json.NewDecoder(resp.Body).Decode(&out)
}

// DeleteShard implements erasure.Transport.
func (n *Node) DeleteShard(ctx context.Context, node string, id engine.BlobID, idx int) error {
	if node == n.self && n.shards != nil {
		return n.shards.Delete(id, idx)
	}
	resp, err := n.do(ctx, node, http.MethodDelete, shardPath(id, idx), nil, nil)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		return statusError(resp)
	}
	resp.Body.Close()
	return nil
}

// listShards streams a node's shard listing.
func (n *Node) listShards(ctx context.Context, node string, fn func(ShardEntry) error) error {
	if node == n.self && n.shards != nil {
		return n.shards.Walk(fn)
	}
	resp, err := n.do(ctx, node, http.MethodGet, "/_gio/v1/shards", nil, nil)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return statusError(resp)
	}
	defer resp.Body.Close()
	return ReadListing(resp.Body, fn)
}
