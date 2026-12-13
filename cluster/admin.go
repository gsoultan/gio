package cluster

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Admin sends cluster administration requests to any node, signed with
// the cluster secret. Requests that need the leader are forwarded to it.
type Admin struct {
	Config *Config
	// URL is a node's S3 endpoint.
	URL    string
	Client *http.Client
}

func (a *Admin) call(method, path string, body any, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, strings.TrimRight(a.URL, "/")+path, rd)
	if err != nil {
		return err
	}
	signRequest(a.Config.Secret, req)
	c := a.Client
	if c == nil {
		c = &http.Client{Timeout: time.Minute}
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(msg)))
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

// Status returns the node's view of the cluster.
func (a *Admin) Status() (Status, error) {
	var s Status
	return s, a.call(http.MethodGet, "/_gio/v1/status", nil, &s)
}

// Add adds a node. Start the node first, with the same cluster file and
// its own raft address and URL.
func (a *Admin) Add(s NodeSpec) (Members, error) {
	var m Members
	return m, a.call(http.MethodPost, "/_gio/v1/members", s, &m)
}

// Remove drains a node and then drops it from the cluster.
func (a *Admin) Remove(id string) (Members, error) {
	var m Members
	return m, a.call(http.MethodDelete, "/_gio/v1/members/"+id, nil, &m)
}

// SetLayout changes the cluster's data and parity shard counts. New
// objects use them at once; the leader rewrites existing ones in the
// background.
func (a *Admin) SetLayout(data, parity int) (Members, error) {
	var m Members
	return m, a.call(http.MethodPost, "/_gio/v1/layout", map[string]int{"data": data, "parity": parity}, &m)
}

// Heal starts a healer pass on the leader.
func (a *Admin) Heal() error { return a.call(http.MethodPost, "/_gio/v1/heal", nil, nil) }
