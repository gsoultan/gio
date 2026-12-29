package cluster

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gsoultan/gio/engine"
)

// shardPrefix is what the paths of all shard routes start with, that of the
// listing included.
const shardPrefix = "/_gio/v1/shard"

// parseShardURL reads the address of a gio-node: http://host:port, or
// unix:/path/to/socket for one on this machine. It returns the URL to use, and
// the socket if it is one.
func parseShardURL(s string) (base, socket string, err error) {
	if path, ok := strings.CutPrefix(s, "unix:"); ok {
		if path == "" {
			return "", "", errors.New("cluster: shard store: the path of the socket is missing")
		}
		return "http://gio-node", path, nil
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", "", fmt.Errorf("cluster: shard store: %w", err)
	}
	if u.Scheme != "http" || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", "", fmt.Errorf("cluster: shard store %q is neither http://host:port nor unix:/path", s)
	}
	return "http://" + u.Host, "", nil
}

// checkShardStore asks the shard store process for a blob that cannot exist,
// to report a wrong secret or address at once. It may still be starting, so
// not reaching it is no error.
func (n *Node) checkShardStore() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := n.do(ctx, n.self, http.MethodGet, shardPath(engine.BlobID{}, -1), nil, nil)
	if err != nil {
		n.log.Warn("the shard store does not answer yet", "addr", n.opts.ShardStore, "err", err)
		return nil
	}
	resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		return nil
	case http.StatusForbidden:
		return errors.New("cluster: the shard store at " + n.opts.ShardStore + " has another cluster secret")
	}
	return fmt.Errorf("cluster: no shard store at %s: %s", n.opts.ShardStore, resp.Status)
}

// shardProxy passes other nodes' shard requests on to the shard store process.
// They are signed for it already: the path and the secret are the same.
func (n *Node) shardProxy() http.Handler {
	target, _ := url.Parse(n.shardURL) // parseShardURL made it
	return &httputil.ReverseProxy{
		Rewrite:    func(pr *httputil.ProxyRequest) { pr.SetURL(target) },
		Transport:  n.shardClient().Transport,
		BufferPool: &proxyBuffers{},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if r.Context().Err() == nil {
				n.log.Warn("shard store", "method", r.Method, "path", r.URL.Path, "err", err)
			}
			http.Error(w, "the shard store does not answer", http.StatusBadGateway)
		},
	}
}

type proxyBuffers struct{ pool sync.Pool }

func (b *proxyBuffers) Get() []byte {
	if buf, ok := b.pool.Get().(*[]byte); ok {
		return *buf
	}
	return make([]byte, 64<<10)
}

func (b *proxyBuffers) Put(buf []byte) { b.pool.Put(&buf) }
