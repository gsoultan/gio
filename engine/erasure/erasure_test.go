package erasure

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"sort"
	"sync"
	"testing"

	"github.com/gsoultan/gio/engine"
)

// memNodes is an in-memory cluster: node -> "blob/idx" -> shard file.
type memNodes struct {
	mu    sync.Mutex
	files map[string]map[string][]byte
	down  map[string]bool
	nodes []string
}

func newMem(n int) *memNodes {
	m := &memNodes{files: map[string]map[string][]byte{}, down: map[string]bool{}}
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("n%d", i+1)
		m.nodes = append(m.nodes, name)
		m.files[name] = map[string][]byte{}
	}
	return m
}

func (m *memNodes) Active() []string { return m.nodes }
func (m *memNodes) All() []string    { return m.nodes }

var errDown = errors.New("node down")

func fkey(id engine.BlobID, idx int64) string { return fmt.Sprintf("%s/%d", id, idx) }

func (m *memNodes) PutShard(ctx context.Context, node string, id engine.BlobID, idx int, r io.Reader) error {
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.down[node] {
		return errDown
	}
	m.files[node][fkey(id, int64(idx))] = b
	return nil
}

func (m *memNodes) GetShard(ctx context.Context, node string, id engine.BlobID, idx, off, n int64) (io.ReadCloser, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.down[node] {
		return nil, errDown
	}
	b, ok := m.files[node][fkey(id, idx)]
	if !ok {
		return nil, engine.ErrNotFound
	}
	if off < 0 {
		off = int64(len(b)) + off
	}
	end := int64(len(b))
	if n >= 0 && off+n < end {
		end = off + n
	}
	return io.NopCloser(bytes.NewReader(b[off:end])), nil
}

func (m *memNodes) Shards(ctx context.Context, node string, id engine.BlobID) ([]int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.down[node] {
		return nil, errDown
	}
	var out []int
	for i := 0; i < 256; i++ {
		if _, ok := m.files[node][fkey(id, int64(i))]; ok {
			out = append(out, i)
		}
	}
	return out, nil
}

func (m *memNodes) DeleteShard(ctx context.Context, node string, id engine.BlobID, idx int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.down[node] {
		return errDown
	}
	for i := 0; i < 256; i++ {
		if idx < 0 || i == idx {
			delete(m.files[node], fkey(id, int64(i)))
		}
	}
	return nil
}

func (m *memNodes) count(id engine.BlobID) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, files := range m.files {
		for k := range files {
			if len(k) > 32 && k[:32] == id.String() {
				n++
			}
		}
	}
	return n
}

func randBytes(n int) []byte {
	b := make([]byte, n)
	rand.Read(b)
	return b
}

func read(t *testing.T, e *Engine, id engine.BlobID, off, n int64) []byte {
	t.Helper()
	rc, err := e.Get(context.Background(), id, off, n)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestLayout(t *testing.T) {
	e := &Engine{Data: 4, Parity: 2}
	for _, c := range []struct {
		n     int
		small bool
		k, m  int
	}{{1, false, 1, 0}, {2, false, 1, 1}, {3, false, 2, 1}, {4, false, 2, 2}, {6, false, 4, 2}, {12, false, 4, 2},
		{1, true, 1, 0}, {2, true, 1, 1}, {5, true, 1, 2}} {
		k, m := e.Layout(c.n, c.small)
		if k != c.k || m != c.m {
			t.Errorf("Layout(%d, %v) = %d+%d, want %d+%d", c.n, c.small, k, m, c.k, c.m)
		}
	}
	if Quorum(2, 1) != 2 || Quorum(4, 2) != 4 || Quorum(2, 2) != 3 || Quorum(1, 2) != 2 || Quorum(1, 0) != 1 {
		t.Error("quorum")
	}
}

func TestRoundTripAndDegradedReads(t *testing.T) {
	mem := newMem(5)
	e := &Engine{T: mem, P: mem, Data: 3, Parity: 2, BlockSize: 64 << 10, SmallSize: 1 << 10}
	ctx := context.Background()
	for _, size := range []int{0, 1, 1000, 1 << 10, 64<<10 - 1, 64 << 10, 200<<10 + 7} {
		data := randBytes(size)
		id := engine.NewBlobID()
		info, err := e.Put(ctx, id, bytes.NewReader(data))
		if err != nil {
			t.Fatal(size, err)
		}
		if info.Size != int64(size) || info.MD5 != md5.Sum(data) {
			t.Fatalf("size %d: info %+v", size, info)
		}
		if got := read(t, e, id, 0, -1); !bytes.Equal(got, data) {
			t.Fatalf("size %d: round trip mismatch", size)
		}
		if size > 100 {
			off, n := int64(size/3), int64(size/2)
			if got := read(t, e, id, off, n); !bytes.Equal(got, data[off:off+n]) {
				t.Fatalf("size %d: range mismatch", size)
			}
		}
		st, err := e.Stat(ctx, id)
		if err != nil || st.Size != int64(size) {
			t.Fatalf("stat %v %+v", err, st)
		}
	}

	// Two nodes down: a 3+2 blob still reads, a mirrored blob too.
	big, small := randBytes(300<<10), randBytes(500)
	bigID, smallID := engine.NewBlobID(), engine.NewBlobID()
	if _, err := e.Put(ctx, bigID, bytes.NewReader(big)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Put(ctx, smallID, bytes.NewReader(small)); err != nil {
		t.Fatal(err)
	}
	if n := mem.count(smallID); n != 3 {
		t.Fatalf("small blob has %d copies, want 3", n)
	}
	rank := Rank(bigID, mem.nodes)
	mem.down[rank[0]], mem.down[rank[1]] = true, true
	if got := read(t, e, bigID, 0, -1); !bytes.Equal(got, big) {
		t.Fatal("degraded read mismatch")
	}
	if got := read(t, e, bigID, 100<<10, 5); !bytes.Equal(got, big[100<<10:100<<10+5]) {
		t.Fatal("degraded range mismatch")
	}
	if got := read(t, e, smallID, 0, -1); !bytes.Equal(got, small) {
		t.Fatal("degraded small read mismatch")
	}
	mem.down = map[string]bool{}

	// Bitrot in a data shard is caught by its CRC and repaired on read.
	mem.mu.Lock()
	f := mem.files[rank[0]][fkey(bigID, 0)]
	f[10] ^= 0xff
	mem.mu.Unlock()
	if got := read(t, e, bigID, 0, -1); !bytes.Equal(got, big) {
		t.Fatal("bitrot not repaired")
	}
	if _, err := VerifyShard(bytes.NewReader(f), int64(len(f))); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("scrub missed corruption: %v", err)
	}

	// Three nodes down is too many for 3+2.
	mem.down[rank[1]], mem.down[rank[2]], mem.down[rank[3]] = true, true, true
	if rc, err := e.Get(ctx, bigID, 0, -1); err == nil {
		if _, err := io.ReadAll(rc); !errors.Is(err, ErrNotEnoughShards) {
			t.Fatalf("read with 3 of 5 shards gone: %v", err)
		}
	}
	mem.down = map[string]bool{}

	if err := e.Delete(ctx, bigID); err != nil || mem.count(bigID) != 0 {
		t.Fatal("delete left shards")
	}
}

func TestWriteQuorum(t *testing.T) {
	mem := newMem(3)
	e := &Engine{T: mem, P: mem, Data: 2, Parity: 1, SmallSize: 10}
	ctx := context.Background()
	mem.down["n1"] = true
	id := engine.NewBlobID()
	data := randBytes(5000)
	if _, err := e.Put(ctx, id, bytes.NewReader(data)); err != nil {
		t.Fatalf("2+1 should accept a write with one node down: %v", err)
	}
	mem.down["n2"] = true
	if _, err := e.Put(ctx, engine.NewBlobID(), bytes.NewReader(data)); err == nil {
		t.Fatal("write with two of three nodes down should fail")
	}
	mem.down = map[string]bool{}
	if got := read(t, e, id, 0, -1); !bytes.Equal(got, data) {
		t.Fatal("read back")
	}
}

func TestHealAndRebalance(t *testing.T) {
	mem := newMem(4)
	e := &Engine{T: mem, P: mem, Data: 2, Parity: 2, BlockSize: 4096, SmallSize: 10}
	ctx := context.Background()
	data := randBytes(50000)
	id := engine.NewBlobID()
	if _, err := e.Put(ctx, id, bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	// Wipe one node, as if its disk was replaced.
	rank := Rank(id, mem.nodes)
	mem.mu.Lock()
	mem.files[rank[0]] = map[string][]byte{}
	mem.mu.Unlock()
	res, err := e.Heal(ctx, id, e.Locate(ctx, id), nil)
	if err != nil || res.Rebuilt != 1 {
		t.Fatalf("heal %+v %v", res, err)
	}
	if got := e.Locate(ctx, id); len(got[0]) != 1 || got[0][0] != rank[0] {
		t.Fatalf("shard 0 not back on %s: %v", rank[0], got)
	}
	// Add two nodes: shards move to the new placement, old copies go away.
	mem.nodes = append(mem.nodes, "n5", "n6")
	mem.files["n5"], mem.files["n6"] = map[string][]byte{}, map[string][]byte{}
	if _, err := e.Heal(ctx, id, e.Locate(ctx, id), nil); err != nil {
		t.Fatal(err)
	}
	loc := e.Locate(ctx, id)
	newRank := Rank(id, mem.nodes)
	var where []string
	for i := 0; i < 4; i++ {
		if len(loc[i]) != 1 || loc[i][0] != newRank[i] {
			t.Fatalf("shard %d at %v, want %s", i, loc[i], newRank[i])
		}
		where = append(where, loc[i][0])
	}
	sort.Strings(where)
	if got := read(t, e, id, 0, -1); !bytes.Equal(got, data) {
		t.Fatal("read after rebalance")
	}
}
