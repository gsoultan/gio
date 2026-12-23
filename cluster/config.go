// Package cluster runs gio on several nodes. Metadata is replicated with
// Raft; object bytes are erasure coded across the nodes by the
// engine/erasure package, over the internal API this package serves.
//
// Every node serves the S3 API. A node that is not the Raft leader
// forwards S3 and console requests to the leader, which runs them; object
// bytes still flow straight between the leader and the nodes holding the
// shards.
package cluster

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

// NodeSpec describes one node.
type NodeSpec struct {
	ID string `json:"id"`
	// Raft is the host:port the node's Raft transport listens on.
	Raft string `json:"raft"`
	// URL is the node's S3 endpoint, such as http://10.0.0.1:9000. The
	// internal API is served on the same listener under /_gio/.
	URL string `json:"url"`
	// Console is the node's admin console URL, if it runs one.
	Console string `json:"console,omitempty"`
}

// Config is the cluster file every node is started with.
type Config struct {
	// Secret authenticates nodes to each other. Every node must have the
	// same one, at least 32 characters.
	Secret string     `json:"secret"`
	Nodes  []NodeSpec `json:"nodes"`
	// Data and Parity are the erasure-coding shard counts for large
	// objects. With fewer nodes the stripe shrinks to fit.
	Data   int `json:"data"`
	Parity int `json:"parity"`
}

// LoadConfig reads and checks a cluster file.
func LoadConfig(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("cluster file %s: %w", path, err)
	}
	if err := c.check(); err != nil {
		return nil, fmt.Errorf("cluster file %s: %w", path, err)
	}
	return &c, nil
}

func (c *Config) check() error {
	if len(c.Secret) < 32 {
		return errors.New("secret must be at least 32 characters")
	}
	if c.Data == 0 && c.Parity == 0 {
		c.Data, c.Parity = 4, 2
	}
	if err := CheckLayout(c.Data, c.Parity); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, n := range c.Nodes {
		if err := n.check(); err != nil {
			return err
		}
		if seen[n.ID] {
			return fmt.Errorf("node %q is listed twice", n.ID)
		}
		seen[n.ID] = true
	}
	return nil
}

func (n NodeSpec) check() error {
	if n.ID == "" || strings.ContainsAny(n.ID, "/ \t") {
		return fmt.Errorf("node id %q must be non-empty without spaces or slashes", n.ID)
	}
	if n.Raft == "" {
		return fmt.Errorf("node %s: raft address missing", n.ID)
	}
	u, err := url.Parse(n.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("node %s: url must be http(s)://host:port", n.ID)
	}
	return nil
}

// Node states in the member list.
const (
	StateActive   = "active"
	StateDraining = "draining"
)

// Member is a node in the replicated member list.
type Member struct {
	NodeSpec
	State string `json:"state"`
}

// Members is the replicated member list. Placement uses the active
// members; draining members are emptied by the healer and then removed.
type Members struct {
	Epoch int      `json:"epoch"`
	Nodes []Member `json:"nodes"`
	// Data and Parity, once set with SetLayout, replace the cluster
	// file's counts for new blobs. LayoutEpoch counts layout changes, so
	// the gateway knows when to rewrite existing blobs.
	Data        int `json:"data,omitempty"`
	Parity      int `json:"parity,omitempty"`
	LayoutEpoch int `json:"layoutEpoch,omitempty"`
}

// CheckLayout validates erasure shard counts.
func CheckLayout(data, parity int) error {
	if data < 1 || parity < 0 || data+parity > 255 {
		return errors.New("data must be at least 1 and data+parity at most 255")
	}
	return nil
}

const membersKey = "cluster.members"

func (m *Members) find(id string) *Member {
	for i := range m.Nodes {
		if m.Nodes[i].ID == id {
			return &m.Nodes[i]
		}
	}
	return nil
}

func (m Members) ids(states ...string) []string {
	var out []string
	for _, n := range m.Nodes {
		for _, s := range states {
			if n.State == s {
				out = append(out, n.ID)
			}
		}
	}
	sort.Strings(out)
	return out
}

// Internal requests carry X-Gio-Auth: <unix time>:<hex HMAC-SHA256 of
// "method\npath\ntime"> keyed by the cluster secret.
const authHeader = "X-Gio-Auth"

func sign(secret, method, path string, t time.Time) string {
	ts := strconv.FormatInt(t.Unix(), 10)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(method + "\n" + path + "\n" + ts))
	return ts + ":" + hex.EncodeToString(mac.Sum(nil))
}

func signRequest(secret string, r *http.Request) {
	r.Header.Set(authHeader, sign(secret, r.Method, r.URL.EscapedPath(), time.Now()))
}

func verify(secret string, r *http.Request) bool {
	v := r.Header.Get(authHeader)
	ts, _, ok := strings.Cut(v, ":")
	if !ok {
		return false
	}
	sec, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return false
	}
	t := time.Unix(sec, 0)
	if d := time.Since(t); d > 5*time.Minute || d < -5*time.Minute {
		return false
	}
	want := sign(secret, r.Method, r.URL.EscapedPath(), t)
	return hmac.Equal([]byte(v), []byte(want))
}
