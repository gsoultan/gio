package enginetest

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/gsoultan/gio/engine"
	"github.com/gsoultan/gio/engine/erasure"
)

// The contract's files. README.md beside them explains the format.
const (
	EngineContract  = "engine.contract"
	ErasureContract = "erasure.contract"
)

type step struct {
	line string // file:line, for failures
	op   string
	args []string
	opts map[string]string
	fail bool
}

type contractCase struct {
	name  string
	steps []step
}

func parseContract(path string) ([]contractCase, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var out []contractCase
	for i, line := range strings.Split(string(raw), "\n") {
		words := strings.Fields(line)
		if len(words) == 0 || words[0][0] == '#' {
			continue
		}
		if words[0] == "case" {
			out = append(out, contractCase{name: strings.Join(words[1:], " ")})
			continue
		}
		if len(out) == 0 {
			return nil, fmt.Errorf("%s:%d: step before the first case", path, i+1)
		}
		s := step{line: fmt.Sprintf("%s:%d", path, i+1), opts: map[string]string{}}
		if words[0] == "fails" {
			s.fail = true
			words = words[1:]
		}
		for _, w := range words {
			if k, v, ok := strings.Cut(w, "="); ok {
				s.opts[k] = v
			} else {
				s.args = append(s.args, w)
			}
		}
		if len(s.args) == 0 {
			return nil, fmt.Errorf("%s: no operation", s.line)
		}
		s.op, s.args = s.args[0], s.args[1:]
		c := &out[len(out)-1]
		c.steps = append(c.steps, s)
	}
	return out, nil
}

type blob struct {
	id   engine.BlobID
	data []byte
}

type runner struct {
	e     engine.Engine
	c     *Cluster
	er    *erasure.Engine
	wrap  func(testing.TB, engine.Engine) engine.Engine
	blobs map[string]*blob
}

// RunEngine runs the contract every engine meets. dir is testdata/engine.
func RunEngine(t *testing.T, dir string, open func(testing.TB) engine.Engine) {
	run(t, dir+"/"+EngineContract, func(t testing.TB) *runner { return &runner{e: open(t)} })
}

// RunErasure runs the contract of the erasure-coding engine on an in-memory
// cluster. wrap, if not nil, may put another engine in front of it.
func RunErasure(t *testing.T, dir string, wrap func(testing.TB, engine.Engine) engine.Engine) {
	run(t, dir+"/"+ErasureContract, func(testing.TB) *runner { return &runner{wrap: wrap} })
}

func run(t *testing.T, path string, open func(testing.TB) *runner) {
	cases, err := parseContract(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cases) == 0 {
		t.Fatalf("%s holds no cases", path)
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := open(t)
			r.blobs = map[string]*blob{}
			for _, s := range c.steps {
				err := r.step(t, s)
				var bad *badStep
				switch {
				case errors.As(err, &bad):
					t.Fatalf("%s: %v", s.line, err)
				case s.fail && err == nil:
					t.Fatalf("%s: %s succeeded, want a failure", s.line, s.op)
				case !s.fail && err != nil:
					t.Fatalf("%s: %s: %v", s.line, s.op, err)
				}
			}
		})
	}
}

// badStep is a wrong result, or a mistake in the contract file. Unlike an
// error from the engine, "fails" does not accept it.
type badStep struct{ msg string }

func (b *badStep) Error() string { return b.msg }

func bad(format string, args ...any) error { return &badStep{fmt.Sprintf(format, args...)} }

func (s step) int(key string, def int64) int64 {
	v, ok := s.opts[key]
	if !ok {
		return def
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		panic(fmt.Sprintf("%s: %s is not a number", s.line, key))
	}
	return n
}

var errBroken = errors.New("the source broke")

type failingReader struct{ err error }

func (f failingReader) Read([]byte) (int, error) { return 0, f.err }

func (r *runner) step(t testing.TB, s step) error {
	ctx := context.Background()
	if s.op == "cluster" {
		r.c = NewCluster(int(s.int("nodes", 1)))
		r.er = &erasure.Engine{T: r.c, P: r.c, Data: int(s.int("data", 1)), Parity: int(s.int("parity", 0)),
			BlockSize: s.int("block", 0), SmallSize: s.int("small", 0)}
		r.e = r.er
		if r.wrap != nil {
			r.e = r.wrap(t, r.er)
		}
		return nil
	}
	if r.e == nil {
		return bad("no engine: the case needs a cluster step first")
	}
	if s.op == "add-nodes" {
		r.c.Add(int(s.int("count", 1)))
		return nil
	}
	if s.op == "up" {
		for _, n := range r.c.Active() {
			r.c.SetDown(n, false)
		}
		return nil
	}
	if s.op == "down" && s.opts["node"] != "" {
		r.c.SetDown(s.opts["node"], true)
		return nil
	}
	if len(s.args) != 1 {
		return bad("%s needs a blob name", s.op)
	}
	name := s.args[0]
	b := r.blobs[name]
	if b == nil {
		b = &blob{id: engine.NewBlobID()}
		r.blobs[name] = b
	}
	target := func(key string) string {
		rank := erasure.Rank(b.id, r.c.Active())
		return rank[int(s.int(key, 0))%len(rank)]
	}
	switch s.op {
	case "put":
		data := Bytes(uint64(s.int("seed", 0)), int(s.int("len", 0)))
		for opt, cause := range map[string]error{"break-at": errBroken, "cut-at": io.ErrUnexpectedEOF} {
			if at := s.int(opt, -1); at >= 0 {
				_, err := r.e.Put(ctx, b.id, io.MultiReader(bytes.NewReader(data[:at]), failingReader{cause}))
				if err != nil && !errors.Is(err, cause) {
					return bad("put hid the source's error behind %v", err)
				}
				return err
			}
		}
		info, err := r.e.Put(ctx, b.id, bytes.NewReader(data))
		if err != nil {
			return err
		}
		b.data = data
		return s.checkInfo(info)
	case "stat":
		info, err := r.e.Stat(ctx, b.id)
		if err != nil {
			return err
		}
		return s.checkInfo(info)
	case "get":
		off, n := s.int("off", 0), s.int("n", -1)
		rc, err := r.e.Get(ctx, b.id, off, n)
		if err != nil {
			return err
		}
		defer rc.Close()
		got, err := io.ReadAll(rc)
		if err != nil {
			return err
		}
		want := b.data[off:]
		if n >= 0 && n < int64(len(want)) {
			want = want[:n]
		}
		if !bytes.Equal(got, want) {
			return bad("read %d bytes that are not the %d expected", len(got), len(want))
		}
		return nil
	case "missing":
		if rc, err := r.e.Get(ctx, b.id, 0, -1); !errors.Is(err, engine.ErrNotFound) {
			if err == nil {
				rc.Close()
			}
			return bad("get returned %v, want not found", err)
		}
		if _, err := r.e.Stat(ctx, b.id); !errors.Is(err, engine.ErrNotFound) {
			return bad("stat returned %v, want not found", err)
		}
		return nil
	case "delete":
		return r.e.Delete(ctx, b.id)
	case "down":
		r.c.SetDown(target("rank"), true)
		return nil
	case "wipe":
		r.c.Wipe(target("rank"))
		return nil
	case "corrupt":
		idx := int(s.int("shard", 0))
		f := r.c.Shard(target("shard"), b.id, idx)
		at := s.int("at", 0)
		if at >= int64(len(f)) {
			return bad("shard %d has %d bytes", idx, len(f))
		}
		f[at] ^= 0xff
		return nil
	case "scrub":
		f := r.c.Shard(target("shard"), b.id, int(s.int("shard", 0)))
		_, err := erasure.VerifyShard(bytes.NewReader(f), int64(len(f)))
		return err
	case "shards":
		if got := r.c.Count(b.id); int64(got) != s.int("count", 0) {
			return bad("the cluster holds %d shards", got)
		}
		return nil
	case "placed":
		loc := r.er.Locate(ctx, b.id)
		for idx, nodes := range loc {
			rank := erasure.Rank(b.id, r.c.Active())
			if want := rank[idx%len(rank)]; len(nodes) != 1 || nodes[0] != want {
				return bad("shard %d is on %v, want only %s", idx, nodes, want)
			}
		}
		if int64(len(loc)) != s.int("count", 0) {
			return bad("found %d shards", len(loc))
		}
		return nil
	case "heal":
		res, err := r.er.Heal(ctx, b.id, r.er.Locate(ctx, b.id), nil)
		if err != nil {
			return err
		}
		if want := s.int("rebuilt", -1); want >= 0 && int64(res.Rebuilt) != want {
			return bad("heal rebuilt %d shards", res.Rebuilt)
		}
		return nil
	}
	return bad("unknown operation %q", s.op)
}

func (s step) checkInfo(info engine.BlobInfo) error {
	if want := s.int("len", info.Size); info.Size != want {
		return bad("size is %d, want %d", info.Size, want)
	}
	if want, ok := s.opts["md5"]; ok && hex.EncodeToString(info.MD5[:]) != want {
		return bad("MD5 is %x, want %s", info.MD5, want)
	}
	return nil
}
