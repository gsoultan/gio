package console_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gsoultan/gio/auth"
	"github.com/gsoultan/gio/console"
	"github.com/gsoultan/gio/engine"
	"github.com/gsoultan/gio/meta"
	"github.com/gsoultan/gio/s3api"
	"github.com/gsoultan/gio/users"
)

type client struct {
	t   *testing.T
	url string
	c   *http.Client
}

func (c *client) do(method, path, body string, hdr map[string]string) (*http.Response, string) {
	c.t.Helper()
	req, _ := http.NewRequest(method, c.url+path, strings.NewReader(body))
	req.Header.Set("X-Gio-Console", "1")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := c.c.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func setup(t *testing.T) (*client, *users.Store) {
	store, err := meta.OpenBolt(filepath.Join(t.TempDir(), "meta.db"), true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	keys := &users.Store{
		Root:      auth.Credentials{AccessKey: "ROOTKEY", SecretKey: "root-secret-key", Owner: "root"},
		Meta:      store,
		MasterKey: bytes.Repeat([]byte{1}, 32),
	}
	s3 := &s3api.Server{Engine: engine.NewMem(), Meta: store, Verifier: &auth.Verifier{Creds: keys}, MasterKey: keys.MasterKey}
	srv := httptest.NewServer(&console.Handler{S3: s3, Users: keys, Meta: store, Region: "us-east-1"})
	t.Cleanup(srv.Close)
	jar, _ := cookiejar.New(nil)
	return &client{t: t, url: srv.URL, c: &http.Client{Jar: jar}}, keys
}

func (c *client) login(ak, sk string) int {
	body, _ := json.Marshal(map[string]string{"accessKey": ak, "secretKey": sk})
	resp, _ := c.do("POST", "/api/login", string(body), map[string]string{"Content-Type": "application/json"})
	return resp.StatusCode
}

func TestConsoleFlow(t *testing.T) {
	c, keys := setup(t)
	if resp, body := c.do("GET", "/", "", nil); resp.StatusCode != 200 || !strings.Contains(body, "app.js") {
		t.Fatalf("index: %d", resp.StatusCode)
	}
	if resp, _ := c.do("GET", "/api/overview", "", nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("overview before login: %d", resp.StatusCode)
	}
	if code := c.login("ROOTKEY", "wrong"); code != http.StatusUnauthorized {
		t.Fatalf("bad login: %d", code)
	}
	if code := c.login("ROOTKEY", "root-secret-key"); code != 200 {
		t.Fatalf("login: %d", code)
	}

	// Bucket and object actions go through the S3 handler.
	if resp, body := c.do("PUT", "/api/s3/photos", "", nil); resp.StatusCode != 200 {
		t.Fatalf("create bucket: %d %s", resp.StatusCode, body)
	}
	if resp, body := c.do("PUT", "/api/s3/photos/cats/tom%20cat.txt", "meow", map[string]string{"Content-Type": "text/plain"}); resp.StatusCode != 200 {
		t.Fatalf("upload: %d %s", resp.StatusCode, body)
	}
	if resp, body := c.do("GET", "/api/s3/photos/cats/tom%20cat.txt?response-content-disposition=attachment", "", nil); resp.StatusCode != 200 || body != "meow" || resp.Header.Get("Content-Disposition") != "attachment" {
		t.Fatalf("download: %d %q", resp.StatusCode, body)
	}
	if _, body := c.do("GET", "/api/s3/photos?list-type=2&delimiter=%2F", "", nil); !strings.Contains(body, "<Prefix>cats/</Prefix>") {
		t.Fatalf("listing: %s", body)
	}
	var ov struct {
		Buckets []struct {
			Name    string
			Objects int
			Bytes   int64
		}
		AllBuckets int
	}
	_, body := c.do("GET", "/api/overview", "", nil)
	json.Unmarshal([]byte(body), &ov)
	if len(ov.Buckets) != 1 || ov.Buckets[0].Objects != 1 || ov.Buckets[0].Bytes != 4 || ov.AllBuckets != 1 {
		t.Fatalf("overview: %s", body)
	}

	// Admins create keys; the new key works for S3 at once.
	resp, body := c.do("POST", "/api/users", `{"owner": "", "admin": false}`, map[string]string{"Content-Type": "application/json"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create key: %d %s", resp.StatusCode, body)
	}
	var created struct{ AccessKey, SecretKey string }
	json.Unmarshal([]byte(body), &created)
	if got, ok := keys.Lookup(created.AccessKey); !ok || got.SecretKey != created.SecretKey {
		t.Fatal("created key does not resolve")
	}
	_, body = c.do("GET", "/api/users", "", nil)
	if !strings.Contains(body, created.AccessKey) || strings.Contains(body, created.SecretKey) {
		t.Fatalf("user list leaks or misses keys: %s", body)
	}

	// The new key signs in, sees none of root's buckets and cannot manage keys.
	c2, _ := &client{t: t, url: c.url, c: &http.Client{}}, keys
	jar, _ := cookiejar.New(nil)
	c2.c.Jar = jar
	if code := c2.login(created.AccessKey, created.SecretKey); code != 200 {
		t.Fatalf("new key login: %d", code)
	}
	if resp, _ := c2.do("GET", "/api/s3/photos/cats/tom%20cat.txt", "", nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("other account read root's object: %d", resp.StatusCode)
	}
	if resp, _ := c2.do("GET", "/api/users", "", nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("non-admin listed keys: %d", resp.StatusCode)
	}

	// Deleting the key ends its session.
	if resp, _ := c.do("DELETE", "/api/users/"+created.AccessKey, "", nil); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete key: %d", resp.StatusCode)
	}
	if resp, _ := c2.do("GET", "/api/session", "", nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("deleted key still signed in: %d", resp.StatusCode)
	}
	if resp, _ := c.do("DELETE", "/api/users/ROOTKEY", "", nil); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("deleting own key: %d", resp.StatusCode)
	}
}

func TestConsoleCSRF(t *testing.T) {
	c, _ := setup(t)
	c.login("ROOTKEY", "root-secret-key")
	req, _ := http.NewRequest("PUT", c.url+"/api/s3/sneaky", nil)
	resp, err := c.c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("write without the console header: %d", resp.StatusCode)
	}
}
