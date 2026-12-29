package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gsoultan/gio/engine"
	"github.com/gsoultan/gio/engine/erasure"
	"github.com/gsoultan/gio/engine/remote"
	"github.com/gsoultan/gio/meta"
)

// fakeGioNode keeps the member lists it gets, and has one blob: "hello".
type fakeGioNode struct {
	lists  []memberList
	forget bool
	calls  int
}

func (f *fakeGioNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, remote.MembersPrefix) {
		var list memberList
		if err := json.NewDecoder(r.Body).Decode(&list); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.lists, f.forget = append(f.lists, list), false
		w.WriteHeader(http.StatusNoContent)
		return
	}
	f.calls++
	io.Copy(io.Discard, r.Body)
	if f.forget || len(f.lists) == 0 {
		w.Header().Set("X-Gio-Error", "members-unknown")
		http.Error(w, "unknown", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("X-Gio-Blob-Size", "5")
	w.Header().Set("X-Gio-Blob-MD5", "5d41402abc4b2a76b9719d911017c592")
	if r.Method == http.MethodGet {
		io.WriteString(w, "hello")
	}
}

func testRustEngine(t *testing.T, nodes []NodeSpec) (*Node, *fakeGioNode) {
	fake := &fakeGioNode{}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	store, err := meta.OpenBolt(filepath.Join(t.TempDir(), "meta.db"), true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	n := &Node{cfg: &Config{Secret: strings.Repeat("s", 40), Data: 2, Parity: 1, Nodes: nodes}, self: "n1",
		client: http.DefaultClient, log: slog.New(slog.DiscardHandler), store: store}
	n.opts.ShardStore = srv.URL
	n.Engine = &erasure.Engine{T: n, P: n, Data: 2, Parity: 1}
	if n.Blobs, err = newRustEngine(n); err != nil {
		t.Fatal(err)
	}
	return n, fake
}

func TestRustEngineGetsTheMembers(t *testing.T) {
	ctx, id := context.Background(), engine.NewBlobID()
	n, fake := testRustEngine(t, []NodeSpec{
		{ID: "n1", URL: "https://one"},
		{ID: "n2", URL: "http://two"},
		{ID: "n3", URL: "https://three", Shards: "http://three:9600"},
	})
	for range 3 {
		if _, err := n.Blobs.Stat(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	if len(fake.lists) != 1 {
		t.Fatalf("%d lists were sent for the same members", len(fake.lists))
	}
	list := fake.lists[0]
	want := []memberAddr{{ID: "n1", Active: true}, {ID: "n2", Active: true, URL: "http://two"}, {ID: "n3", Active: true, URL: "http://three:9600"}}
	if list.Self != "n1" || list.Data != 2 || list.Parity != 1 || len(list.Nodes) != 3 {
		t.Fatalf("got %+v", list)
	}
	for i, node := range list.Nodes {
		if node != want[i] {
			t.Errorf("got %+v, want %+v", node, want[i])
		}
	}

	// The next request after a change sends the new list first.
	if err := n.updateMembers(func(m *Members) error {
		m.Nodes[1].State = StateDraining
		m.Data, m.Parity = 1, 1
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Blobs.Put(ctx, id, strings.NewReader("hello")); err != nil {
		t.Fatal(err)
	}
	if len(fake.lists) != 2 || fake.lists[1].Nodes[1].Active || fake.lists[1].Data != 1 {
		t.Fatalf("after a change it has %+v", fake.lists)
	}

	// What can be repeated is, when gio-node has lost the list.
	fake.forget = true
	rc, err := n.Blobs.Get(ctx, id, 0, -1)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(rc)
	rc.Close()
	if err != nil || !bytes.Equal(data, []byte("hello")) {
		t.Fatalf("read %q, %v", data, err)
	}
	// An upload is not, and the next one works.
	fake.forget = true
	if _, err := n.Blobs.Put(ctx, id, strings.NewReader("hello")); !errors.Is(err, remote.ErrMembersUnknown) {
		t.Fatalf("got %v", err)
	}
	if _, err := n.Blobs.Put(ctx, id, strings.NewReader("hello")); err != nil {
		t.Fatal(err)
	}
}

// gio-node does not speak TLS, so the engine in Go takes over.
func TestRustEngineNeedsPlainHTTP(t *testing.T) {
	n, fake := testRustEngine(t, []NodeSpec{{ID: "n1", URL: "http://one"}, {ID: "n2", URL: "https://127.0.0.1:1"}})
	if _, err := n.Blobs.Put(context.Background(), engine.NewBlobID(), strings.NewReader("hello")); err == nil {
		t.Fatal("stored a blob on nodes that are down")
	}
	if fake.calls != 0 || len(fake.lists) != 0 {
		t.Fatal("gio-node was used")
	}
}
