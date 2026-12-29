// Package remote runs a blob engine in another process. Client is an
// engine.Engine that calls the blob API; Handler serves any engine.Engine
// over it. The API is specified in docs/blob-api.md, and the Rust engine
// implements the same one.
package remote

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gsoultan/gio/engine"
	"github.com/gsoultan/gio/internal/nodeauth"
)

// Client is an engine.Engine served by another process.
type Client struct {
	base   string
	secret string
	http   *http.Client
}

var _ engine.Engine = (*Client)(nil)

// New returns a client for the engine at addr, which is either
// http://host:port or unix:/path/to/socket.
func New(addr, secret string) (*Client, error) {
	if len(secret) < nodeauth.MinSecret {
		return nil, fmt.Errorf("remote engine: the secret must be at least %d characters", nodeauth.MinSecret)
	}
	d := &net.Dialer{Timeout: 5 * time.Second}
	t := &http.Transport{
		DialContext:         d.DialContext,
		MaxIdleConnsPerHost: 256,
		// Shorter than the server's, so that a request never picks a
		// connection the server is closing.
		IdleConnTimeout: 30 * time.Second,
		// Runs from the end of the request, so it covers the final fsync.
		ResponseHeaderTimeout: 2 * time.Minute,
		DisableCompression:    true,
		WriteBufferSize:       64 << 10,
		ReadBufferSize:        64 << 10,
	}
	c := &Client{secret: secret, http: &http.Client{Transport: t}}
	if path, ok := strings.CutPrefix(addr, "unix:"); ok {
		if path == "" {
			return nil, errors.New("remote engine: empty socket path")
		}
		t.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return d.DialContext(ctx, "unix", path)
		}
		c.base = "http://engine"
		return c, nil
	}
	u, err := url.Parse(addr)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || strings.Trim(u.Path, "/") != "" {
		return nil, fmt.Errorf("remote engine: %q is neither http(s)://host:port nor unix:/path", addr)
	}
	c.base = u.Scheme + "://" + u.Host
	return c, nil
}

// ErrMembersUnknown means that a cluster's engine has not been told yet which
// nodes there are; see [Client.SetMembers].
var ErrMembersUnknown = errors.New("remote engine: the nodes of the cluster are not known to it")

// SetMembers tells a cluster's engine which nodes there are. Every call after
// this one uses them.
func (c *Client) SetMembers(ctx context.Context, list []byte) error {
	// The path is signed, and so is the body with its hash there.
	path := fmt.Sprintf("%s%x", MembersPrefix, sha256.Sum256(list))
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, c.base+path, bytes.NewReader(list))
	if err != nil {
		return err
	}
	nodeauth.SignRequest(c.secret, req)
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusNoContent {
		return responseError(resp)
	}
	resp.Body.Close()
	return nil
}

func (c *Client) do(ctx context.Context, method string, id engine.BlobID, body io.Reader, rng string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.base+Prefix+id.String(), body)
	if err != nil {
		return nil, err
	}
	if rng != "" {
		req.Header.Set("Range", rng)
	}
	nodeauth.SignRequest(c.secret, req)
	return c.http.Do(req)
}

// responseError consumes resp and turns it into an error.
func responseError(resp *http.Response) error {
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	resp.Body.Close()
	switch code := resp.Header.Get(errorHeader); {
	case resp.StatusCode == http.StatusNotFound && code == errNotFound:
		return engine.ErrNotFound
	case resp.StatusCode == http.StatusServiceUnavailable && code == errMembersUnknown:
		return ErrMembersUnknown
	}
	return fmt.Errorf("remote engine: %s: %s", resp.Status, strings.TrimSpace(string(msg)))
}

func blobInfo(h http.Header) (engine.BlobInfo, error) {
	var info engine.BlobInfo
	size, ok := parseOffset(h.Get(sizeHeader))
	sum, err := hex.DecodeString(h.Get(md5Header))
	if !ok || err != nil || len(sum) != len(info.MD5) {
		return info, errors.New("remote engine: response without a valid blob size and MD5")
	}
	info.Size = size
	copy(info.MD5[:], sum)
	return info, nil
}

// source is the body of a request: what r gives, until it is stopped. It counts
// what is read and keeps r's error.
type source struct {
	mu      sync.Mutex
	r       io.Reader
	n       int64
	err     error
	stopped bool
}

func (s *source) Read(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return 0, io.ErrClosedPipe
	}
	n, err := s.r.Read(p)
	s.n += int64(n)
	if err != nil && err != io.EOF {
		s.err = err
	}
	return n, err
}

// copyBuffers has the memory that bodies are sent through. The more goes in one
// piece, the less often the kernel is asked.
var copyBuffers = sync.Pool{New: func() any { return new([256 << 10]byte) }}

// WriteTo implements io.WriterTo, for the transport to use instead of a smaller
// buffer of its own.
func (s *source) WriteTo(w io.Writer) (int64, error) {
	buf := copyBuffers.Get().(*[256 << 10]byte)
	defer copyBuffers.Put(buf)
	var sent int64
	for {
		n, err := s.Read(buf[:])
		if n > 0 {
			m, werr := w.Write(buf[:n])
			sent += int64(m)
			if werr != nil {
				return sent, werr
			}
		}
		if err == io.EOF {
			return sent, nil
		}
		if err != nil {
			return sent, err
		}
	}
}

// Close implements io.Closer. The transport calls it at any time.
func (s *source) Close() error { return nil }

// stop has nothing more read from r, once a read in progress has ended.
func (s *source) stop() {
	s.mu.Lock()
	s.stopped = true
	s.mu.Unlock()
}

// Put implements engine.Engine.
func (c *Client) Put(ctx context.Context, id engine.BlobID, r io.Reader) (engine.BlobInfo, error) {
	src := &source{r: r}
	resp, err := c.do(ctx, http.MethodPut, id, src, "")
	// The transport may still be reading src when Do returns early, and r is
	// the caller's again after this.
	src.stop()
	if src.err != nil {
		// The caller's own error matters more than what it did to the
		// connection.
		if err == nil {
			resp.Body.Close()
		}
		return engine.BlobInfo{}, src.err
	}
	if err != nil {
		return engine.BlobInfo{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return engine.BlobInfo{}, responseError(resp)
	}
	resp.Body.Close()
	info, err := blobInfo(resp.Header)
	if err != nil {
		return engine.BlobInfo{}, err
	}
	if info.Size != src.n {
		return engine.BlobInfo{}, fmt.Errorf("remote engine: sent %d bytes but it stored %d", src.n, info.Size)
	}
	return info, nil
}

// Get implements engine.Engine.
func (c *Client) Get(ctx context.Context, id engine.BlobID, off, n int64) (io.ReadCloser, error) {
	if off < 0 {
		return nil, fmt.Errorf("remote engine: negative offset %d", off)
	}
	var rng string
	switch {
	case n == 0:
		// HTTP has no empty range: ask for a byte and drop it.
		rng = fmt.Sprintf("bytes=%d-%d", off, off)
	case n > 0 && off <= maxOffset-n:
		rng = fmt.Sprintf("bytes=%d-%d", off, off+n-1)
	case off > 0 || n > 0:
		rng = fmt.Sprintf("bytes=%d-", off)
	}
	resp, err := c.do(ctx, http.MethodGet, id, nil, rng)
	if err != nil {
		return nil, err
	}
	want := http.StatusOK
	if rng != "" {
		want = http.StatusPartialContent
	}
	switch resp.StatusCode {
	case want:
	case http.StatusRequestedRangeNotSatisfiable:
		resp.Body.Close()
		size, ok := parseOffset(strings.TrimPrefix(resp.Header.Get("Content-Range"), "bytes */"))
		if !ok {
			return nil, errors.New("remote engine: 416 response without the blob's size")
		}
		if off > size {
			return nil, fmt.Errorf("remote engine: offset %d outside blob of %d bytes", off, size)
		}
		return http.NoBody, nil
	default:
		return nil, responseError(resp)
	}
	if n == 0 {
		resp.Body.Close()
		return http.NoBody, nil
	}
	return resp.Body, nil
}

const maxOffset = 1<<63 - 1

// Delete implements engine.Engine.
func (c *Client) Delete(ctx context.Context, id engine.BlobID) error {
	resp, err := c.do(ctx, http.MethodDelete, id, nil, "")
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusNoContent {
		return responseError(resp)
	}
	resp.Body.Close()
	return nil
}

// Stat implements engine.Engine.
func (c *Client) Stat(ctx context.Context, id engine.BlobID) (engine.BlobInfo, error) {
	resp, err := c.do(ctx, http.MethodHead, id, nil, "")
	if err != nil {
		return engine.BlobInfo{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return engine.BlobInfo{}, responseError(resp)
	}
	resp.Body.Close()
	return blobInfo(resp.Header)
}
