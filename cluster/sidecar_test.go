package cluster

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gsoultan/gio/engine"
	"github.com/gsoultan/gio/engine/erasure"
)

// fakeSidecar serves a Go shard store the way gio-node serves its own.
func fakeSidecar(t *testing.T, secret string) (*ShardStore, string) {
	store, err := OpenShardStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store.NoSync = true
	srv := httptest.NewServer((&Node{cfg: &Config{Secret: secret}, shards: store}).apiHandler())
	t.Cleanup(srv.Close)
	return store, srv.URL
}

// shardFiles returns the shard files of a blob.
func shardFiles(t *testing.T, id engine.BlobID, data []byte, dataShards, parity int) map[int][]byte {
	sink := &shardSink{files: map[int][]byte{}}
	for i := range dataShards + parity {
		sink.nodes = append(sink.nodes, fmt.Sprint("n", i))
	}
	e := &erasure.Engine{T: sink, P: sink, Data: dataShards, Parity: parity}
	if _, err := e.Put(context.Background(), id, bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	return sink.files
}

// shardSink keeps what the erasure engine writes.
type shardSink struct {
	erasure.Transport
	nodes []string
	mu    sync.Mutex
	files map[int][]byte
}

func (s *shardSink) Active() []string { return s.nodes }
func (s *shardSink) All() []string    { return s.nodes }

func (s *shardSink) PutShard(_ context.Context, _ string, _ engine.BlobID, idx int, r io.Reader) error {
	file, err := io.ReadAll(r)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.files[idx] = file
	return err
}

// StartGioNode serves the shards in dir with gio-node, the shard store in
// Rust, and returns once it answers.
func StartGioNode(t *testing.T, bin, dir, secretFile string) (string, *exec.Cmd) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	cmd := exec.Command(bin, "--data", dir, "--addr", addr, "--secret-file", secretFile, "--cores", "1", "--no-sync")
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for range 200 {
		if conn, err := net.Dial("tcp", addr); err == nil {
			conn.Close()
			return "http://" + addr, cmd
		}
		time.Sleep(50 * time.Millisecond)
	}
	cmd.Process.Kill()
	t.Fatal("gio-node did not start")
	return "", nil
}

// TestGoAndRustReadEachOther stores shards with one shard store and reads them
// with the other, byte for byte.
func TestGoAndRustReadEachOther(t *testing.T) {
	bin := os.Getenv("GIO_NODE")
	if bin == "" {
		t.Skip("GIO_NODE does not name the gio-node binary")
	}
	ctx := context.Background()
	dir, secret := t.TempDir(), strings.Repeat("s", 40)
	secretFile := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secretFile, []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	rust := &Node{cfg: &Config{Secret: secret}, self: "n1", client: &http.Client{Transport: &http.Transport{}}, log: slog.Default()}
	var cmd *exec.Cmd
	start := func() { rust.shardURL, cmd = StartGioNode(t, bin, dir, secretFile) }
	stop := func() { cmd.Process.Kill(); cmd.Wait() }
	start()
	defer func() { stop() }()

	byRust, byGo := map[engine.BlobID]map[int][]byte{}, map[engine.BlobID]map[int][]byte{}
	for _, layout := range [][2]int{{1, 0}, {1, 2}, {2, 1}, {4, 2}, {8, 4}} {
		for _, size := range []int{0, 1, 4095, 100_000, 1 << 20, 5<<20 + 7} {
			data := make([]byte, size)
			rand.Read(data)
			for _, blobs := range []map[engine.BlobID]map[int][]byte{byRust, byGo} {
				id := engine.NewBlobID()
				blobs[id] = shardFiles(t, id, data, layout[0], layout[1])
			}
		}
	}
	for id, files := range byRust {
		for idx, file := range files {
			if err := rust.PutShard(ctx, "n1", id, idx, bytes.NewReader(file)); err != nil {
				t.Fatal(err)
			}
		}
	}
	stop()
	store, err := OpenShardStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	store.NoSync = true
	for id, files := range byGo {
		for idx, file := range files {
			if err := store.Put(id, idx, bytes.NewReader(file)); err != nil {
				t.Fatal(err)
			}
		}
	}
	start()

	for writer, blobs := range map[string]map[engine.BlobID]map[int][]byte{"rust": byRust, "go": byGo} {
		for id, files := range blobs {
			for idx, file := range files {
				f, err := store.Open(id, idx)
				if err != nil {
					t.Fatalf("go cannot open what %s wrote: %v", writer, err)
				}
				if _, err := erasure.VerifyShard(f, int64(len(file))); err != nil {
					t.Errorf("go finds damage in what %s wrote: %v", writer, err)
				}
				inGo, err := io.ReadAll(f)
				f.Close()
				if err != nil || !bytes.Equal(inGo, file) {
					t.Errorf("go reads something else than %s wrote: %v", writer, err)
				}
				rc, err := rust.GetShard(ctx, "n1", id, int64(idx), 0, -1)
				if err != nil {
					t.Fatalf("rust cannot open what %s wrote: %v", writer, err)
				}
				inRust, err := io.ReadAll(rc)
				rc.Close()
				if err != nil || !bytes.Equal(inRust, file) {
					t.Errorf("rust reads something else than %s wrote: %v", writer, err)
				}
			}
		}
	}
	list := func(walk func(func(ShardEntry) error) error) map[string]bool {
		found := map[string]bool{}
		if err := walk(func(e ShardEntry) error {
			found[fmt.Sprint(e.Blob, e.Index, e.Total, e.Size, e.Modified.Unix())] = true
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return found
	}
	inGo := list(store.Walk)
	inRust := list(func(fn func(ShardEntry) error) error { return rust.listShards(ctx, "n1", fn) })
	if len(inGo) == 0 || !maps.Equal(inGo, inRust) {
		t.Errorf("go lists %d shards, rust %d, or not the same", len(inGo), len(inRust))
	}
}

func TestShardsInAnotherProcess(t *testing.T) {
	ctx := context.Background()
	secret := strings.Repeat("s", 40)
	store, url := fakeSidecar(t, secret)
	spec := NodeSpec{ID: "n1"}
	log := slog.New(slog.DiscardHandler)
	cfg := &Config{Secret: secret, Nodes: []NodeSpec{spec}}
	n := &Node{cfg: cfg, self: "n1", shardURL: url, client: &http.Client{Transport: &http.Transport{}}, log: log}
	if err := n.checkShardStore(); err != nil {
		t.Fatal(err)
	}
	// Another node reaches the same shards through this one.
	front := httptest.NewServer(n.apiHandler())
	defer front.Close()
	peer := &Node{cfg: cfg, self: "n1", shardURL: front.URL, client: n.client, log: log}

	id := engine.NewBlobID()
	file := shardFiles(t, id, bytes.Repeat([]byte("gio"), 100_000), 1, 0)[0]
	for name, via := range map[string]*Node{"own": n, "peer": peer} {
		t.Run(name, func(t *testing.T) {
			if _, err := via.GetShard(ctx, "n1", id, 0, 0, -1); !errors.Is(err, engine.ErrNotFound) {
				t.Fatalf("missing shard: %v", err)
			}
			if err := via.PutShard(ctx, "n1", id, 0, bytes.NewReader(file[:100])); err == nil {
				t.Fatal("half a shard was stored")
			}
			if err := via.PutShard(ctx, "n1", id, 0, bytes.NewReader(file)); err != nil {
				t.Fatal(err)
			}
			if got := store.Indexes(id); !slices.Equal(got, []int{0}) {
				t.Fatalf("the store holds %v", got)
			}
			for _, r := range []struct{ off, length, from, to int64 }{
				{0, -1, 0, int64(len(file))},
				{-64, 0, int64(len(file)) - 64, int64(len(file))},
				{10, 20, 10, 30},
				{5000, -1, 5000, int64(len(file))},
			} {
				rc, err := via.GetShard(ctx, "n1", id, 0, r.off, r.length)
				if err != nil {
					t.Fatal(err)
				}
				got, err := io.ReadAll(rc)
				rc.Close()
				if err != nil || !bytes.Equal(got, file[r.from:r.to]) {
					t.Fatalf("read %d+%d: %d bytes, %v", r.off, r.length, len(got), err)
				}
			}
			if got, err := via.Shards(ctx, "n1", id); err != nil || !slices.Equal(got, []int{0}) {
				t.Fatalf("shards %v, %v", got, err)
			}
			var listed []ShardEntry
			err := via.listShards(ctx, "n1", func(e ShardEntry) error { listed = append(listed, e); return nil })
			if err != nil || len(listed) != 1 || listed[0].Blob != id || listed[0].Size != int64(len(file)) {
				t.Fatalf("listing %v, %v", listed, err)
			}
			if err := via.DeleteShard(ctx, "n1", id, 0); err != nil {
				t.Fatal(err)
			}
			if got := store.Indexes(id); got != nil {
				t.Fatalf("still there: %v", got)
			}
		})
	}
	if n.metrics.shardBytesIn.Load() != 0 {
		t.Error("the node's own shards count as received from other nodes")
	}
}

func TestShardStoreMistakes(t *testing.T) {
	_, url := fakeSidecar(t, strings.Repeat("s", 40))
	n := &Node{cfg: &Config{Secret: strings.Repeat("x", 40)}, self: "n1", shardURL: url,
		client: http.DefaultClient, log: slog.New(slog.DiscardHandler)}
	if err := n.checkShardStore(); err == nil || !strings.Contains(err.Error(), "secret") {
		t.Errorf("another secret: %v", err)
	}
	// It may start later, but other nodes must not take its shards for gone.
	n.shardURL = "http://127.0.0.1:1"
	if err := n.checkShardStore(); err != nil {
		t.Errorf("one that is not up yet: %v", err)
	}
	r := httptest.NewRequest(http.MethodGet, shardPath(engine.NewBlobID(), 0), nil)
	signRequest(n.cfg.Secret, r)
	w := httptest.NewRecorder()
	n.apiHandler().ServeHTTP(w, r)
	if w.Code != http.StatusBadGateway {
		t.Errorf("status %d, want 502", w.Code)
	}
	for _, bad := range []string{"", "127.0.0.1:9600", "https://h:1", "http://", "http://h:1/x", "http://u@h:1", "http://h:1?q", "unix:"} {
		if got, _, err := parseShardURL(bad); err == nil {
			t.Errorf("%q was taken as %q", bad, got)
		}
	}
	if got, socket, err := parseShardURL("http://127.0.0.1:9600/"); err != nil || got != "http://127.0.0.1:9600" || socket != "" {
		t.Errorf("%q, %q, %v", got, socket, err)
	}
	if _, socket, err := parseShardURL("unix:/run/gio-node.sock"); err != nil || socket != "/run/gio-node.sock" {
		t.Errorf("%q, %v", socket, err)
	}
}
