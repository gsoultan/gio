package remote_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gsoultan/gio/engine"
	"github.com/gsoultan/gio/engine/enginetest"
	"github.com/gsoultan/gio/engine/remote"
	"github.com/gsoultan/gio/internal/nodeauth"
)

const (
	contracts = "../../testdata/engine"
	secret    = "a-secret-of-at-least-32-characters"
)

// serve puts the blob API in front of e and returns a client for it.
func serve(t testing.TB, e engine.Engine) (*remote.Client, *httptest.Server) {
	srv := httptest.NewServer(&remote.Handler{Engine: e, Secret: secret})
	t.Cleanup(srv.Close)
	return client(t, srv.URL), srv
}

func client(t testing.TB, addr string) *remote.Client {
	c, err := remote.New(addr, secret)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestContract(t *testing.T) {
	enginetest.RunEngine(t, contracts, func(t testing.TB) engine.Engine {
		c, _ := serve(t, engine.NewMem())
		return c
	})
}

func TestErasureContract(t *testing.T) {
	enginetest.RunErasure(t, contracts, func(t testing.TB, e engine.Engine) engine.Engine {
		c, _ := serve(t, e)
		return c
	})
}

func TestUnixSocketContract(t *testing.T) {
	enginetest.RunEngine(t, contracts, func(t testing.TB) engine.Engine {
		// Not t.TempDir: its paths can be too long for a socket.
		dir, err := os.MkdirTemp("", "gio")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(dir) })
		path := filepath.Join(dir, "engine.sock")
		ln, err := net.Listen("unix", path)
		if err != nil {
			t.Fatal(err)
		}
		hs := &http.Server{Handler: &remote.Handler{Engine: engine.NewMem(), Secret: secret}}
		go hs.Serve(ln)
		t.Cleanup(func() { hs.Close() })
		return client(t, "unix:"+path)
	})
}

// TestExternalContract runs the contract against an engine that is already
// running, in any language: GIO_CONTRACT_ENGINE is its address and
// GIO_ENGINE_SECRET its secret.
func TestExternalContract(t *testing.T) {
	addr := os.Getenv("GIO_CONTRACT_ENGINE")
	if addr == "" {
		t.Skip("GIO_CONTRACT_ENGINE is not set")
	}
	enginetest.RunEngine(t, contracts, func(t testing.TB) engine.Engine {
		c, err := remote.New(addr, os.Getenv("GIO_ENGINE_SECRET"))
		if err != nil {
			t.Fatal(err)
		}
		return c
	})
}

func request(t *testing.T, url, method, path, rng string, sign func(*http.Request)) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, url+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rng != "" {
		req.Header.Set("Range", rng)
	}
	sign(req)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func TestRefusesBadSignatures(t *testing.T) {
	mem := engine.NewMem()
	c, srv := serve(t, mem)
	id := engine.NewBlobID()
	if _, err := c.Put(context.Background(), id, strings.NewReader("kept")); err != nil {
		t.Fatal(err)
	}
	path := remote.Prefix + id.String()
	at := func(secret, method, path string, ago time.Duration) func(*http.Request) {
		return func(r *http.Request) {
			r.Header.Set(nodeauth.Header, nodeauth.Sign(secret, method, path, time.Now().Add(-ago)))
		}
	}
	for name, sign := range map[string]func(*http.Request){
		"missing":         func(*http.Request) {},
		"garbage":         func(r *http.Request) { r.Header.Set(nodeauth.Header, "now:00") },
		"other secret":    at(strings.Repeat("x", 32), "", path, 0),
		"other method":    at(secret, "PATCH", path, 0),
		"other path":      at(secret, "", path+"0", 0),
		"expired":         at(secret, "", path, nodeauth.Skew+time.Minute),
		"from the future": at(secret, "", path, -nodeauth.Skew-time.Minute),
	} {
		for _, method := range []string{"PUT", "GET", "HEAD", "DELETE"} {
			resp := request(t, srv.URL, method, path, "", func(r *http.Request) {
				sign(r)
				// Cases that are wrong in another way still sign the
				// right method.
				if name == "other secret" {
					at(strings.Repeat("x", 32), method, path, 0)(r)
				}
				if name == "other path" {
					at(secret, method, path+"0", 0)(r)
				}
				if name == "expired" {
					at(secret, method, path, nodeauth.Skew+time.Minute)(r)
				}
				if name == "from the future" {
					at(secret, method, path, -nodeauth.Skew-time.Minute)(r)
				}
			})
			if resp.StatusCode != http.StatusForbidden {
				t.Errorf("%s with %s signature: %s", method, name, resp.Status)
			}
		}
	}
	if mem.Len() != 1 {
		t.Error("an unsigned request changed the engine")
	}
	// A server without a secret must not accept requests signed with "".
	open := httptest.NewServer(&remote.Handler{Engine: mem})
	defer open.Close()
	if resp := request(t, open.URL, "GET", path, "", at("", "GET", path, 0)); resp.StatusCode != http.StatusForbidden {
		t.Errorf("server without a secret answered %s", resp.Status)
	}
}

func TestRequests(t *testing.T) {
	c, srv := serve(t, engine.NewMem())
	id := engine.NewBlobID()
	if _, err := c.Put(context.Background(), id, strings.NewReader("0123456789")); err != nil {
		t.Fatal(err)
	}
	path := remote.Prefix + id.String()
	none := remote.Prefix + engine.NewBlobID().String()
	for _, tc := range []struct {
		method, path, rng string
		status            int
		contentRange      string
		body              string
	}{
		{"GET", path, "", 200, "", "0123456789"},
		{"GET", path, "bytes=2-4", 206, "bytes 2-4/10", "234"},
		{"GET", path, "bytes=8-99", 206, "bytes 8-9/10", "89"},
		{"GET", path, "bytes=8-", 206, "bytes 8-9/10", "89"},
		{"GET", path, "bytes=10-", 416, "bytes */10", ""},
		{"GET", path, "bytes=-3", 400, "", ""},
		{"GET", path, "bytes=4-2", 400, "", ""},
		{"GET", path, "bytes=0-1,3-4", 400, "", ""},
		{"GET", path, "bytes=+1-2", 400, "", ""},
		{"GET", path, "bytes=99999999999999999999-", 400, "", ""},
		{"GET", path, "lines=1-2", 400, "", ""},
		{"GET", none, "", 404, "", ""},
		{"HEAD", none, "", 404, "", ""},
		{"HEAD", path, "", 200, "", ""},
		{"DELETE", none, "", 204, "", ""},
		{"POST", path, "", 405, "", ""},
		{"GET", remote.Prefix + "zz", "", 400, "", ""},
		{"GET", path + "/0", "", 400, "", ""},
		{"GET", "/elsewhere", "", 404, "", ""},
	} {
		resp := request(t, srv.URL, tc.method, tc.path, tc.rng, func(r *http.Request) { nodeauth.SignRequest(secret, r) })
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != tc.status || resp.Header.Get("Content-Range") != tc.contentRange {
			t.Errorf("%s %s %q: %s, range %q", tc.method, tc.path, tc.rng, resp.Status, resp.Header.Get("Content-Range"))
		}
		if tc.body != "" && string(body) != tc.body {
			t.Errorf("%s %s %q: body %q", tc.method, tc.path, tc.rng, body)
		}
		if missing := resp.Header.Get("X-Gio-Error") == "blob-not-found"; missing != (tc.status == 404 && tc.path == none) {
			t.Errorf("%s %s: X-Gio-Error %q", tc.method, tc.path, resp.Header.Get("X-Gio-Error"))
		}
	}
}

// failing breaks every read half way.
type failing struct{ *engine.Mem }

func (f failing) Get(ctx context.Context, id engine.BlobID, off, n int64) (io.ReadCloser, error) {
	rc, err := f.Mem.Get(ctx, id, off, n/2)
	if err != nil {
		return nil, err
	}
	return struct {
		io.Reader
		io.Closer
	}{io.MultiReader(rc, brokenReader{}), rc}, nil
}

type brokenReader struct{}

func (brokenReader) Read([]byte) (int, error) { return 0, errors.New("disk gone") }

func TestBrokenReadIsNotTheEnd(t *testing.T) {
	c, _ := serve(t, failing{engine.NewMem()})
	ctx := context.Background()
	for _, size := range []int{10, 1 << 20} {
		id := engine.NewBlobID()
		if _, err := c.Put(ctx, id, bytes.NewReader(enginetest.Bytes(1, size))); err != nil {
			t.Fatal(err)
		}
		rc, err := c.Get(ctx, id, 0, -1)
		if err != nil {
			continue // cut before the headers left: also an error
		}
		if _, err := io.ReadAll(rc); err == nil {
			t.Errorf("a read of %d bytes that broke half way looked complete", size)
		}
		rc.Close()
	}
}

func TestCancelledPutStoresNothing(t *testing.T) {
	mem := engine.NewMem()
	c, srv := serve(t, mem)
	ctx, cancel := context.WithCancel(context.Background())
	pr, pw := io.Pipe()
	go func() {
		pw.Write(enginetest.Bytes(1, 100000))
		cancel()
		pw.CloseWithError(context.Canceled)
	}()
	if _, err := c.Put(ctx, engine.NewBlobID(), pr); err == nil {
		t.Fatal("a cancelled put succeeded")
	}
	srv.Close() // waits for the handler
	if mem.Len() != 0 {
		t.Fatal("a cancelled put stored a blob")
	}
}

func TestNew(t *testing.T) {
	for _, addr := range []string{"", "localhost:9", "ftp://host", "http://", "unix:", "http://host/path"} {
		if _, err := remote.New(addr, secret); err == nil {
			t.Errorf("New(%q) succeeded", addr)
		}
	}
	if _, err := remote.New("http://host:1", "short"); err == nil {
		t.Error("a short secret was accepted")
	}
}

func TestHeal(t *testing.T) {
	ids := []engine.BlobID{{1}, {2}, {3}}
	used := func(fn func(engine.BlobID) error) error {
		for _, id := range ids {
			if err := fn(id); err != nil {
				return err
			}
		}
		return nil
	}
	before := time.Unix(1_800_000_000, 0)
	answer := `{"blob":"` + ids[1].String() + `","lost":true}
{"blob":"` + ids[2].String() + `","error":"why"}
{"blobs":3,"copied":1,"nodes":[{"id":"n1","down":false,"blobs":2},{"id":"n2","down":true,"blobs":0}],"done":false}
`
	got := make(chan []byte, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || !nodeauth.Verify(secret, r) || r.URL.Path != "/_gio/v1/heal/1800000000" {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		got <- body
		io.WriteString(w, answer)
	}))
	t.Cleanup(srv.Close)
	c := client(t, srv.URL)
	failed := map[engine.BlobID]error{}
	var last remote.HealReport
	heal := func(used func(func(engine.BlobID) error) error) error {
		return c.Heal(context.Background(), before, used, func(r remote.HealReport) { last = r },
			func(id engine.BlobID, err error) { failed[id] = err })
	}
	if err := heal(used); err == nil {
		t.Fatal("a pass that broke off passed for done")
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(append([]byte("/_gio/v1/heal/1800000000\n"), bytes.Join([][]byte{ids[0][:], ids[1][:], ids[2][:]}, nil)...))
	if body := <-got; len(body) != 80 || !bytes.Equal(body[48:], mac.Sum(nil)) {
		t.Fatalf("sent %x", body)
	}
	if len(failed) != 2 || !errors.Is(failed[ids[1]], engine.ErrNotFound) || failed[ids[2]].Error() != "why" {
		t.Fatalf("failed: %v", failed)
	}
	if last.Blobs != 3 || last.Copied != 1 || len(last.Nodes) != 2 || !last.Nodes[1].Down || last.Nodes[0].Blobs != 2 {
		t.Fatalf("got %+v", last)
	}
	answer += `{"blobs":3,"done":true}`
	if err := heal(used); err != nil || !last.Done {
		t.Fatal(err, last)
	}
	// With half a list, the blobs of the other half would be deleted.
	broken := errors.New("broken")
	<-got
	if err := heal(func(fn func(engine.BlobID) error) error { return errors.Join(fn(ids[0]), broken) }); !errors.Is(err, broken) {
		t.Fatalf("got %v", err)
	}
	if len(got) != 0 {
		t.Fatal("half a list passed for all")
	}
}
