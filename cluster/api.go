package cluster

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gsoultan/gio/engine"
	"github.com/gsoultan/gio/engine/erasure"
	"github.com/gsoultan/gio/meta"
)

// InternalPrefix is the path prefix of the internal API. S3 bucket names
// cannot start with "_", so it never collides with a bucket.
const InternalPrefix = "/_gio/"

func (n *Node) apiHandler() http.Handler {
	mux := http.NewServeMux()
	shard := func(w http.ResponseWriter, r *http.Request) (engine.BlobID, int, bool) {
		id, err := engine.ParseBlobID(r.PathValue("id"))
		if err != nil {
			http.Error(w, "bad blob id", http.StatusBadRequest)
			return id, 0, false
		}
		idx := -1
		if s := r.PathValue("idx"); s != "" {
			if idx, err = strconv.Atoi(s); err != nil || idx < 0 || idx > 255 {
				http.Error(w, "bad shard index", http.StatusBadRequest)
				return id, 0, false
			}
		}
		return id, idx, true
	}
	mux.HandleFunc("PUT /_gio/v1/shard/{id}/{idx}", func(w http.ResponseWriter, r *http.Request) {
		id, idx, ok := shard(w, r)
		if !ok {
			return
		}
		if err := n.shards.Put(id, idx, r.Body); err != nil {
			code := http.StatusInternalServerError
			if errors.Is(err, erasure.ErrCorrupt) {
				code = http.StatusBadRequest
			}
			http.Error(w, err.Error(), code)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /_gio/v1/shard/{id}/{idx}", func(w http.ResponseWriter, r *http.Request) {
		id, idx, ok := shard(w, r)
		if !ok {
			return
		}
		f, err := n.shards.Open(id, idx)
		if err != nil {
			code := http.StatusInternalServerError
			if errors.Is(err, engine.ErrNotFound) {
				code = http.StatusNotFound
			}
			http.Error(w, err.Error(), code)
			return
		}
		defer f.Close()
		r.Header.Del("If-Modified-Since")
		r.Header.Del("If-None-Match")
		http.ServeContent(w, r, "", time.Time{}, f)
	})
	mux.HandleFunc("GET /_gio/v1/shard/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, _, ok := shard(w, r)
		if !ok {
			return
		}
		idx := n.shards.Indexes(id)
		if idx == nil {
			idx = []int{}
		}
		writeJSON(w, idx)
	})
	del := func(w http.ResponseWriter, r *http.Request) {
		id, idx, ok := shard(w, r)
		if !ok {
			return
		}
		if err := n.shards.Delete(id, idx); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
	mux.HandleFunc("DELETE /_gio/v1/shard/{id}/{idx}", del)
	mux.HandleFunc("DELETE /_gio/v1/shard/{id}", del)
	mux.HandleFunc("GET /_gio/v1/shards", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		n.shards.WriteListing(w)
	})
	mux.HandleFunc("GET /_gio/v1/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, n.Status())
	})
	mux.HandleFunc("POST /_gio/v1/members", n.leaderOnly(func(w http.ResponseWriter, r *http.Request) {
		var s NodeSpec
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&s); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := n.AddMember(s); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, n.Members())
	}))
	mux.HandleFunc("DELETE /_gio/v1/members/{id}", n.leaderOnly(func(w http.ResponseWriter, r *http.Request) {
		if err := n.RemoveMember(r.PathValue("id")); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, n.Members())
	}))
	mux.HandleFunc("POST /_gio/v1/layout", n.leaderOnly(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Data   int `json:"data"`
			Parity int `json:"parity"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&in); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := n.SetLayout(in.Data, in.Parity); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, n.Members())
	}))
	mux.HandleFunc("POST /_gio/v1/heal", n.leaderOnly(func(w http.ResponseWriter, r *http.Request) {
		n.TriggerHeal()
		w.WriteHeader(http.StatusAccepted)
	}))
	shards := http.Handler(mux)
	if n.shardURL != "" {
		shards = n.shardProxy()
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !verify(n.cfg.Secret, r) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if strings.HasPrefix(r.URL.Path, shardPrefix) {
			shards.ServeHTTP(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// leaderOnly sends an admin request to the leader if this node is not it.
func (n *Node) leaderOnly(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if n.IsLeader() {
			h(w, r)
			return
		}
		leader, ok := n.Leader()
		if !ok || r.Header.Get(forwardedHeader) != "" {
			http.Error(w, "no cluster leader", http.StatusServiceUnavailable)
			return
		}
		target, _ := url.Parse(leader.URL)
		p := &httputil.ReverseProxy{
			Rewrite: func(pr *httputil.ProxyRequest) {
				pr.SetURL(target)
				pr.Out.Host = target.Host
				pr.Out.Header.Set(forwardedHeader, "1")
				signRequest(n.cfg.Secret, pr.Out)
			},
			Transport: n.client.Transport,
		}
		p.ServeHTTP(w, r)
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

// Headers on requests a follower forwards to the leader.
const (
	forwardedHeader = "X-Gio-Forwarded"
	clientIPHeader  = "X-Gio-Client-Ip"
	clientTLSHeader = "X-Gio-Client-Tls"
)

// Handler serves the internal API and forwards every other request to the
// leader unless this node is the leader. kind is "s3" or "console" and
// picks which of the leader's endpoints to forward to.
func (n *Node) Handler(kind string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if kind == "s3" && strings.HasPrefix(r.URL.Path, InternalPrefix) {
			n.api.ServeHTTP(w, r)
			return
		}
		forwarded := r.Header.Get(forwardedHeader) != ""
		if forwarded {
			// Only trust forwarding headers another node signed.
			if !verify(n.cfg.Secret, r) {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			if ip := r.Header.Get(clientIPHeader); ip != "" {
				r.RemoteAddr = net.JoinHostPort(ip, "0")
			}
			if r.Header.Get(clientTLSHeader) == "1" && r.TLS == nil {
				r.TLS = &tls.ConnectionState{HandshakeComplete: true}
			}
			for _, h := range []string{forwardedHeader, clientIPHeader, clientTLSHeader, authHeader} {
				r.Header.Del(h)
			}
		}
		if n.IsLeader() {
			next.ServeHTTP(w, r)
			return
		}
		leader, ok := n.Leader()
		target := leader.URL
		if kind == "console" {
			target = leader.Console
		}
		if !ok || target == "" || forwarded {
			unavailable(w, kind)
			return
		}
		u, err := url.Parse(target)
		if err != nil {
			unavailable(w, kind)
			return
		}
		clientIP, _, _ := net.SplitHostPort(r.RemoteAddr)
		p := &httputil.ReverseProxy{
			Rewrite: func(pr *httputil.ProxyRequest) {
				pr.SetURL(u)
				// Keep the client's Host: SigV4 signs it, and
				// virtual-hosted-style requests are routed by it.
				pr.Out.Host = pr.In.Host
				pr.Out.URL.Path, pr.Out.URL.RawPath = pr.In.URL.Path, pr.In.URL.RawPath
				for _, h := range []string{clientIPHeader, clientTLSHeader, authHeader} {
					pr.Out.Header.Del(h)
				}
				pr.Out.Header.Set(forwardedHeader, n.self)
				pr.Out.Header.Set(clientIPHeader, clientIP)
				if r.TLS != nil {
					pr.Out.Header.Set(clientTLSHeader, "1")
				}
				signRequest(n.cfg.Secret, pr.Out)
			},
			Transport:     n.client.Transport,
			FlushInterval: -1,
			ModifyResponse: func(res *http.Response) error {
				metaNames(w.Header(), res.Header)
				return nil
			},
			ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
				n.log.Warn("forwarding to leader", "leader", leader.ID, "err", err)
				unavailable(w, kind)
			},
		}
		p.ServeHTTP(w, r)
	})
}

// metaNames moves user metadata from one set of headers to the other, with the
// lower case names the leader sent. Go makes "X-Amz-Meta-Foo" of every header it
// receives or copies, and clients take "Foo" for the name.
func metaNames(to, from http.Header) {
	const prefix = "X-Amz-Meta-"
	for k, v := range from {
		if name, ok := strings.CutPrefix(k, prefix); ok {
			delete(from, k)
			to[prefix+strings.ToLower(name)] = v
		}
	}
}

func unavailable(w http.ResponseWriter, kind string) {
	w.Header().Set("Retry-After", "1")
	if kind == "console" {
		http.Error(w, "the cluster has no leader right now; try again shortly", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusServiceUnavailable)
	fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?>`+"\n"+
		`<Error><Code>ServiceUnavailable</Code><Message>The cluster is electing a leader. Please retry.</Message></Error>`)
}

// IsNotLeader reports whether err means a write reached a node that lost
// leadership.
func IsNotLeader(err error) bool { return errors.Is(err, meta.ErrNotLeader) }
