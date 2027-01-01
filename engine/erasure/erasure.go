package erasure

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sort"
	"sync"

	"github.com/gsoultan/gio/engine"
	"github.com/gsoultan/gio/internal/cutoff"
	"github.com/klauspost/reedsolomon"
)

// Transport moves shards to and from nodes. The cluster package implements
// it over HTTP, with a shortcut for the local node.
type Transport interface {
	// PutShard stores a complete shard file read from r. The node keeps it
	// only if the body is complete and ends with a valid footer.
	PutShard(ctx context.Context, node string, id engine.BlobID, idx int, r io.Reader) error
	// GetShard reads n bytes of a shard file from off; n < 0 reads to the
	// end. off < 0 reads the last -off bytes.
	GetShard(ctx context.Context, node string, id engine.BlobID, idx, off, n int64) (io.ReadCloser, error)
	// Shards lists the shard indexes a node holds for a blob.
	Shards(ctx context.Context, node string, id engine.BlobID) ([]int, error)
	// DeleteShard removes one shard; idx < 0 removes every shard of the blob.
	DeleteShard(ctx context.Context, node string, id engine.BlobID, idx int) error
}

// Placement lists the cluster's nodes.
type Placement interface {
	// Active returns the nodes new and rebalanced shards go to.
	Active() []string
	// All returns every node that may still hold shards, active or draining.
	All() []string
}

// LayoutSource is implemented by a Placement whose data and parity counts
// can change while the cluster runs. A zero data count means the Engine's
// own Data and Parity apply.
type LayoutSource interface {
	ErasureLayout() (data, parity int)
}

// ErrNotEnoughShards means too many shards of a blob are unreachable.
var ErrNotEnoughShards = errors.New("erasure: not enough shards available")

// Engine implements engine.Engine across a cluster.
type Engine struct {
	T Transport
	P Placement
	// Data and Parity are the shard counts for large blobs. With fewer
	// nodes than Data+Parity the stripe shrinks to fit.
	Data, Parity int
	// BlockSize defaults to DefaultBlockSize.
	BlockSize int64
	// SmallSize is the largest blob that is mirrored instead of erasure
	// coded. Defaults to 128 KiB.
	SmallSize int64
	// Copies is the number of copies of a small blob. Defaults to 3.
	Copies int
}

var _ engine.Engine = (*Engine)(nil)

func (e *Engine) blockSize() int64 {
	if e.BlockSize > 0 {
		return e.BlockSize
	}
	return DefaultBlockSize
}

func (e *Engine) smallSize() int64 {
	if e.SmallSize > 0 {
		return e.SmallSize
	}
	return 128 << 10
}

// Layout returns the data and parity shard counts for a blob on n nodes.
func (e *Engine) Layout(n int, small bool) (k, m int) {
	if n <= 1 {
		return 1, 0
	}
	if small {
		copies := e.Copies
		if copies <= 0 {
			copies = 3
		}
		return 1, min(copies, n) - 1
	}
	data, parity := e.Data, e.Parity
	if ls, ok := e.P.(LayoutSource); ok {
		if d, p := ls.ErasureLayout(); d > 0 {
			data, parity = d, p
		}
	}
	total := min(max(data, 1)+parity, n)
	m = min(parity, total/2)
	return total - m, m
}

// Relayout stores a blob once more, under a new id, if its layout is not the
// one that a new blob of its size gets now, after the data and parity counts
// or the number of nodes changed. It says whether it was. Reads work either
// way, since each blob's footer records its own layout.
func (e *Engine) Relayout(ctx context.Context, id engine.BlobID) (to engine.BlobID, moved bool, err error) {
	f, _, err := e.plan(ctx, id)
	if err != nil {
		return to, false, err
	}
	k, m := e.Layout(len(e.P.Active()), f.Size <= e.smallSize())
	if f.Data == k && f.Parity == m {
		return to, false, nil
	}
	rc, err := e.Get(ctx, id, 0, -1)
	if err != nil {
		return to, false, err
	}
	defer rc.Close()
	to = engine.NewBlobID()
	info, err := e.Put(ctx, to, rc)
	if err == nil && (info.Size != f.Size || info.MD5 != f.MD5) {
		e.Delete(context.WithoutCancel(ctx), to)
		err = errors.New("erasure: the copy does not match the original")
	}
	return to, err == nil, err
}

// Quorum returns how many shards a write must land: a majority of the
// stripe, and never fewer than the data shards.
func Quorum(k, m int) int {
	if m == 0 {
		return k
	}
	return max(k, (k+m)/2+1)
}

// Rank orders nodes for a blob by rendezvous hashing: shard i goes to
// Rank()[i % len]. Adding or removing a node moves only the shards whose
// ranking it changes.
func Rank(id engine.BlobID, nodes []string) []string {
	type scored struct {
		node  string
		score uint64
	}
	s := make([]scored, len(nodes))
	for i, n := range nodes {
		h := sha256.New()
		h.Write(id[:])
		h.Write([]byte(n))
		s[i] = scored{n, binary.BigEndian.Uint64(h.Sum(nil))}
	}
	sort.Slice(s, func(i, j int) bool {
		if s[i].score != s[j].score {
			return s[i].score > s[j].score
		}
		return s[i].node < s[j].node
	})
	out := make([]string, len(s))
	for i, v := range s {
		out[i] = v.node
	}
	return out
}

// Target returns the node shard idx of blob id belongs on.
func (e *Engine) Target(id engine.BlobID, idx int) string {
	rank := Rank(id, e.P.Active())
	if len(rank) == 0 {
		return ""
	}
	return rank[idx%len(rank)]
}

type coder struct {
	k, m int
	rs   reedsolomon.Encoder
}

func newCoder(k, m int) (*coder, error) {
	c := &coder{k: k, m: m}
	if k > 1 && m > 0 {
		rs, err := reedsolomon.New(k, m)
		if err != nil {
			return nil, err
		}
		c.rs = rs
	}
	return c, nil
}

// encode fills shards[k:] from shards[:k].
func (c *coder) encode(shards [][]byte) error {
	if c.m == 0 {
		return nil
	}
	if c.k == 1 {
		for i := 1; i < len(shards); i++ {
			copy(shards[i], shards[0])
		}
		return nil
	}
	return c.rs.Encode(shards)
}

// reconstruct fills nil shards. data only rebuilds the data shards.
func (c *coder) reconstruct(shards [][]byte, data bool) error {
	if c.k == 1 {
		var src []byte
		for _, s := range shards {
			if s != nil {
				src = s
				break
			}
		}
		if src == nil {
			return ErrNotEnoughShards
		}
		for i := range shards {
			if shards[i] == nil {
				shards[i] = append([]byte(nil), src...)
			}
		}
		return nil
	}
	if c.m == 0 {
		for _, s := range shards {
			if s == nil {
				return ErrNotEnoughShards
			}
		}
		return nil
	}
	var err error
	if data {
		err = c.rs.ReconstructData(shards)
	} else {
		err = c.rs.Reconstruct(shards)
	}
	if err != nil {
		return ErrNotEnoughShards
	}
	return nil
}

// split cuts a block into k zero-padded data shards plus room for parity.
func split(block []byte, k, m int, shardLen int64) [][]byte {
	shards := make([][]byte, k+m)
	for i := range shards {
		shards[i] = make([]byte, shardLen)
		if i < k {
			lo := min(int64(i)*shardLen, int64(len(block)))
			hi := min(lo+shardLen, int64(len(block)))
			copy(shards[i], block[lo:hi])
		}
	}
	return shards
}

// Put implements engine.Engine.
func (e *Engine) Put(ctx context.Context, id engine.BlobID, r io.Reader) (engine.BlobInfo, error) {
	var info engine.BlobInfo
	active := e.P.Active()
	if len(active) == 0 {
		return info, errors.New("erasure: no active nodes")
	}
	// A cut upload must fail, not pass for a short last block.
	r = cutoff.Reader(r)
	bs := e.blockSize()
	// Read ahead to choose between mirroring and erasure coding.
	head := make([]byte, max(bs, e.smallSize())+1)
	n, err := io.ReadFull(r, head)
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return info, err
	}
	head = head[:n]
	small := int64(n) <= e.smallSize()
	k, m := e.Layout(len(active), small)
	c, err := newCoder(k, m)
	if err != nil {
		return info, err
	}
	rank := Rank(id, active)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	type sink struct {
		pw   *io.PipeWriter
		err  error
		done chan struct{}
	}
	sinks := make([]*sink, k+m)
	for i := range sinks {
		pr, pw := io.Pipe()
		s := &sink{pw: pw, done: make(chan struct{})}
		sinks[i] = s
		node := rank[i%len(rank)]
		go func(i int) {
			defer close(s.done)
			s.err = e.T.PutShard(ctx, node, id, i, pr)
			pr.CloseWithError(errors.Join(s.err, io.ErrClosedPipe))
		}(i)
	}
	alive := func() int {
		a := 0
		for _, s := range sinks {
			if s.pw != nil {
				a++
			}
		}
		return a
	}
	quorum := Quorum(k, m)
	abort := func(cause error) (engine.BlobInfo, error) {
		for _, s := range sinks {
			if s.pw != nil {
				s.pw.CloseWithError(cause)
			}
		}
		for _, s := range sinks {
			<-s.done
		}
		e.deleteEverywhere(context.WithoutCancel(ctx), id)
		return engine.BlobInfo{}, cause
	}
	write := func(data [][]byte) {
		var wg sync.WaitGroup
		for i, s := range sinks {
			if s.pw == nil {
				continue
			}
			wg.Add(1)
			go func(i int, s *sink) {
				defer wg.Done()
				if _, err := s.pw.Write(data[i]); err != nil {
					s.pw.CloseWithError(err)
					s.pw = nil
				}
			}(i, s)
		}
		wg.Wait()
	}

	sum := md5.New()
	var size int64
	src := io.MultiReader(bytes.NewReader(head), r)
	block := make([]byte, bs)
	for {
		n, err := io.ReadFull(src, block)
		if n > 0 {
			sum.Write(block[:n])
			size += int64(n)
			shardLen := (int64(n) + int64(k) - 1) / int64(k)
			shards := split(block[:n], k, m, shardLen)
			if err := c.encode(shards); err != nil {
				return abort(err)
			}
			chunks := make([][]byte, len(shards))
			for i, s := range shards {
				chunks[i] = chunk(s)
			}
			write(chunks)
			if alive() < quorum {
				return abort(fmt.Errorf("erasure: lost write quorum (%d of %d shards)", alive(), quorum))
			}
		}
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			break
		}
		if err != nil {
			return abort(err)
		}
	}
	f := Footer{Data: k, Parity: m, BlockSize: bs, Size: size}
	copy(f.MD5[:], sum.Sum(nil))
	footers := make([][]byte, k+m)
	for i := range footers {
		f.Index = i
		footers[i] = f.Marshal()
	}
	write(footers)
	for _, s := range sinks {
		if s.pw != nil {
			s.pw.Close()
		}
	}
	ok := 0
	for _, s := range sinks {
		<-s.done
		if s.err == nil {
			ok++
		}
	}
	if ok < quorum {
		e.deleteEverywhere(context.WithoutCancel(ctx), id)
		return info, fmt.Errorf("erasure: only %d of %d shards stored, need %d", ok, k+m, quorum)
	}
	return engine.BlobInfo{Size: size, MD5: f.MD5}, nil
}

func (e *Engine) deleteEverywhere(ctx context.Context, id engine.BlobID) {
	var wg sync.WaitGroup
	for _, node := range e.P.All() {
		wg.Add(1)
		go func(node string) {
			defer wg.Done()
			e.T.DeleteShard(ctx, node, id, -1)
		}(node)
	}
	wg.Wait()
}

// Delete implements engine.Engine. Shards on unreachable nodes are left
// for the cluster's garbage collector.
func (e *Engine) Delete(ctx context.Context, id engine.BlobID) error {
	e.deleteEverywhere(ctx, id)
	return nil
}

// Locations maps shard indexes to the nodes holding them.
type Locations map[int][]string

// Locate asks every node which shards of id it holds.
func (e *Engine) Locate(ctx context.Context, id engine.BlobID) Locations {
	loc := Locations{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, node := range e.P.All() {
		wg.Add(1)
		go func(node string) {
			defer wg.Done()
			idx, err := e.T.Shards(ctx, node, id)
			if err != nil {
				return
			}
			mu.Lock()
			for _, i := range idx {
				loc[i] = append(loc[i], node)
			}
			mu.Unlock()
		}(node)
	}
	wg.Wait()
	for i := range loc {
		sort.Strings(loc[i])
	}
	return loc
}

func (e *Engine) readFooter(ctx context.Context, node string, id engine.BlobID, idx int) (Footer, error) {
	rc, err := e.T.GetShard(ctx, node, id, int64(idx), -FooterSize, -1)
	if err != nil {
		return Footer{}, err
	}
	defer rc.Close()
	b, err := io.ReadAll(io.LimitReader(rc, FooterSize+1))
	if err != nil {
		return Footer{}, err
	}
	f, err := ParseFooter(b)
	if err == nil && f.Index != idx {
		err = ErrCorrupt
	}
	return f, err
}

// source is where one shard of a blob can be read.
type source struct {
	idx   int
	nodes []string
}

// plan finds a blob's footer and where each of its shards lives. It tries
// the expected placement first and asks every node only if that fails.
func (e *Engine) plan(ctx context.Context, id engine.BlobID) (Footer, []source, error) {
	rank := Rank(id, e.P.Active())
	for i := 0; i < len(rank) && i < 256; i++ {
		f, err := e.readFooter(ctx, rank[i], id, i)
		if err != nil {
			continue
		}
		srcs := make([]source, f.Shards())
		for j := range srcs {
			srcs[j] = source{idx: j, nodes: []string{rank[j%len(rank)]}}
		}
		return f, srcs, nil
	}
	return e.planFrom(ctx, id, e.Locate(ctx, id))
}

// planFrom builds a plan from known locations.
func (e *Engine) planFrom(ctx context.Context, id engine.BlobID, loc Locations) (Footer, []source, error) {
	idxs := make([]int, 0, len(loc))
	for i := range loc {
		idxs = append(idxs, i)
	}
	sort.Ints(idxs)
	for _, i := range idxs {
		for _, node := range loc[i] {
			f, err := e.readFooter(ctx, node, id, i)
			if err != nil {
				continue
			}
			srcs := make([]source, f.Shards())
			for j := range srcs {
				srcs[j] = source{idx: j, nodes: loc[j]}
			}
			return f, srcs, nil
		}
	}
	return Footer{}, nil, engine.ErrNotFound
}

// Stat implements engine.Engine.
func (e *Engine) Stat(ctx context.Context, id engine.BlobID) (engine.BlobInfo, error) {
	f, _, err := e.plan(ctx, id)
	if err != nil {
		return engine.BlobInfo{}, err
	}
	return engine.BlobInfo{Size: f.Size, MD5: f.MD5}, nil
}

// Get implements engine.Engine.
func (e *Engine) Get(ctx context.Context, id engine.BlobID, off, n int64) (io.ReadCloser, error) {
	f, srcs, err := e.plan(ctx, id)
	if err != nil {
		return nil, err
	}
	if off < 0 || off > f.Size {
		return nil, fmt.Errorf("erasure: offset %d outside blob of %d bytes", off, f.Size)
	}
	if n < 0 || off+n > f.Size {
		n = f.Size - off
	}
	if n == 0 {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}
	return e.newReader(ctx, id, f, srcs, off, n, false)
}

// blockReader decodes a run of blocks, falling back to other shards when
// one is missing, unreachable or corrupt.
type blockReader struct {
	e      *Engine
	ctx    context.Context
	cancel context.CancelFunc
	id     engine.BlobID
	f      Footer
	c      *coder
	srcs   []source
	// open holds a reader per shard index being read; failed marks shards
	// that cannot be used.
	open   map[int]io.ReadCloser
	failed map[int]bool
	// all decodes every shard, for rebuilding one; otherwise only data.
	all bool

	b, last int64 // next block, last block
	skip    int64 // bytes to drop from the next block
	left    int64 // bytes still to return
	buf     []byte
	shards  [][]byte // last decoded block, when all is set
}

func (e *Engine) newReader(ctx context.Context, id engine.BlobID, f Footer, srcs []source, off, n int64, all bool) (*blockReader, error) {
	c, err := newCoder(f.Data, f.Parity)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	r := &blockReader{e: e, ctx: ctx, cancel: cancel, id: id, f: f, c: c, srcs: srcs,
		open: map[int]io.ReadCloser{}, failed: map[int]bool{}, all: all,
		b: off / f.BlockSize, last: (off + n - 1) / f.BlockSize, skip: off % f.BlockSize, left: n}
	return r, nil
}

// openShard starts reading shard idx at the current block.
func (r *blockReader) openShard(idx int) bool {
	start := r.f.ChunkOffset(r.b)
	end := r.f.ChunkOffset(r.last) + crcSize + r.f.ShardLen(r.last)
	for _, node := range r.srcs[idx].nodes {
		rc, err := r.e.T.GetShard(r.ctx, node, r.id, int64(idx), start, end-start)
		if err == nil {
			r.open[idx] = rc
			return true
		}
	}
	return false
}

func (r *blockReader) fail(idx int) {
	if rc := r.open[idx]; rc != nil {
		rc.Close()
	}
	delete(r.open, idx)
	r.failed[idx] = true
}

// next decodes the next block.
func (r *blockReader) next() ([]byte, error) {
	shardLen := r.f.ShardLen(r.b)
	shards := make([][]byte, r.f.Shards())
	got := 0
	// Prefer data shards: with all of them no decoding is needed.
	for idx := 0; idx < r.f.Shards() && got < r.f.Data; idx++ {
		if r.failed[idx] {
			continue
		}
		if r.open[idx] == nil && !r.openShard(idx) {
			r.failed[idx] = true
			continue
		}
		c := make([]byte, crcSize+shardLen)
		if _, err := io.ReadFull(r.open[idx], c); err != nil {
			r.fail(idx)
			continue
		}
		s, err := checkChunk(c)
		if err != nil {
			r.fail(idx)
			continue
		}
		shards[idx] = s
		got++
	}
	if got < r.f.Data {
		return nil, fmt.Errorf("%w: block %d of blob %s", ErrNotEnoughShards, r.b, r.id)
	}
	// Shards opened but not needed this block must still advance.
	for idx, rc := range r.open {
		if shards[idx] == nil {
			if _, err := io.CopyN(io.Discard, rc, crcSize+shardLen); err != nil {
				r.fail(idx)
			}
		}
	}
	if err := r.c.reconstruct(shards, !r.all); err != nil {
		return nil, err
	}
	if r.all {
		r.shards = shards
	}
	block := make([]byte, 0, r.f.BlockLen(r.b))
	for i := 0; i < r.f.Data; i++ {
		block = append(block, shards[i]...)
	}
	block = block[:r.f.BlockLen(r.b)]
	r.b++
	return block, nil
}

func (r *blockReader) Read(p []byte) (int, error) {
	for len(r.buf) == 0 {
		if r.left <= 0 {
			return 0, io.EOF
		}
		block, err := r.next()
		if err != nil {
			return 0, err
		}
		block = block[min(r.skip, int64(len(block))):]
		r.skip = 0
		if int64(len(block)) > r.left {
			block = block[:r.left]
		}
		r.buf = block
	}
	n := copy(p, r.buf)
	r.buf = r.buf[n:]
	r.left -= int64(n)
	return n, nil
}

func (r *blockReader) Close() error {
	for idx := range r.open {
		r.open[idx].Close()
	}
	r.open = map[int]io.ReadCloser{}
	r.cancel()
	return nil
}

// Rebuild returns the complete shard file for shard idx, decoded from the
// other shards.
func (e *Engine) Rebuild(ctx context.Context, id engine.BlobID, f Footer, loc Locations, idx int) io.ReadCloser {
	srcs := make([]source, f.Shards())
	for j := range srcs {
		if j != idx {
			srcs[j] = source{idx: j, nodes: loc[j]}
		}
	}
	pr, pw := io.Pipe()
	go func() {
		var err error
		if f.Size > 0 {
			var r *blockReader
			r, err = e.newReader(ctx, id, f, srcs, 0, f.Size, true)
			if err == nil {
				r.failed[idx] = true
				for b := int64(0); b < f.Blocks() && err == nil; b++ {
					if _, err = r.next(); err == nil {
						_, err = pw.Write(chunk(r.shards[idx]))
					}
				}
				r.Close()
			}
		}
		if err == nil {
			ff := f
			ff.Index = idx
			_, err = pw.Write(ff.Marshal())
		}
		pw.CloseWithError(err)
	}()
	return pr
}

// HealResult reports what Heal did to one blob.
type HealResult struct {
	Copied, Rebuilt, Removed int
}

// Heal makes sure every shard of blob id is on the node the current
// placement puts it on, copying a misplaced shard or rebuilding a lost one
// from the others, and then removes copies from nodes that should not
// hold them. loc is where the shards are now, from Locate or from the
// nodes' shard lists. Nodes in down are skipped as targets.
func (e *Engine) Heal(ctx context.Context, id engine.BlobID, loc Locations, down map[string]bool) (HealResult, error) {
	var res HealResult
	f, _, err := e.planFrom(ctx, id, loc)
	if err != nil {
		return res, err
	}
	rank := Rank(id, e.P.Active())
	if len(rank) == 0 {
		return res, errors.New("erasure: no active nodes")
	}
	placed := map[int]bool{}
	for idx := 0; idx < f.Shards(); idx++ {
		target := rank[idx%len(rank)]
		if down[target] {
			continue
		}
		have := false
		for _, n := range loc[idx] {
			if n == target {
				have = true
			}
		}
		if have {
			placed[idx] = true
			continue
		}
		var body io.ReadCloser
		copied := false
		for _, n := range loc[idx] {
			if down[n] {
				continue
			}
			if rc, err := e.T.GetShard(ctx, n, id, int64(idx), 0, -1); err == nil {
				body, copied = rc, true
				break
			}
		}
		if body == nil {
			body = e.Rebuild(ctx, id, f, loc, idx)
		}
		err := e.T.PutShard(ctx, target, id, idx, body)
		body.Close()
		if err != nil {
			if copied {
				// The copy may be bad; rebuild from the others instead.
				body = e.Rebuild(ctx, id, f, loc, idx)
				err = e.T.PutShard(ctx, target, id, idx, body)
				body.Close()
				copied = false
			}
			if err != nil {
				return res, fmt.Errorf("erasure: heal shard %d of %s on %s: %w", idx, id, target, err)
			}
		}
		if copied {
			res.Copied++
		} else {
			res.Rebuilt++
		}
		placed[idx] = true
		loc[idx] = append(loc[idx], target)
	}
	// Drop copies that are not where placement wants them, but only once
	// every shard is in place, so a failed heal never loses redundancy.
	if len(placed) < f.Shards() {
		return res, nil
	}
	for idx, nodes := range loc {
		target := rank[idx%len(rank)]
		for _, n := range nodes {
			if n == target || down[n] {
				continue
			}
			if idx >= f.Shards() || n != target {
				if err := e.T.DeleteShard(ctx, n, id, idx); err == nil {
					res.Removed++
				}
			}
		}
	}
	return res, nil
}
