package meta

import (
	"bytes"
	"encoding/binary"
	"encoding/gob"
	"errors"
	"fmt"

	bolt "go.etcd.io/bbolt"
)

// Tx wraps a bbolt transaction. In a replicated store every write made
// through it is also recorded, so the leader can ship the exact writes to
// the other nodes instead of the logic that produced them.
type Tx struct {
	tx  *bolt.Tx
	rec *[]Op
}

// Bkt wraps a bbolt bucket, recording writes like Tx.
type Bkt struct {
	b    *bolt.Bucket
	path [][]byte
	rec  *[]Op
}

// Op kinds.
const (
	OpPut byte = iota + 1
	OpDelete
	OpCreateBucket
	OpDeleteBucket
)

// Op is one recorded write. Path names the bucket the write happens in,
// from the top level down; Key is the record key or the nested bucket name.
type Op struct {
	Kind  byte
	Path  [][]byte
	Key   []byte
	Value []byte
}

func clone(b []byte) []byte { return append([]byte(nil), b...) }

func (t *Tx) record(op Op) {
	if t.rec != nil {
		*t.rec = append(*t.rec, op)
	}
}

// Bucket returns a top-level bucket, or nil.
func (t *Tx) Bucket(name []byte) *Bkt {
	b := t.tx.Bucket(name)
	if b == nil {
		return nil
	}
	return &Bkt{b: b, path: [][]byte{clone(name)}, rec: t.rec}
}

func (b *Bkt) record(op Op) {
	if b.rec != nil {
		op.Path = b.path
		*b.rec = append(*b.rec, op)
	}
}

// Get returns the value for k, or nil.
func (b *Bkt) Get(k []byte) []byte { return b.b.Get(k) }

// Cursor returns a read cursor over the bucket.
func (b *Bkt) Cursor() *bolt.Cursor { return b.b.Cursor() }

// ForEach calls fn for every key in the bucket.
func (b *Bkt) ForEach(fn func(k, v []byte) error) error { return b.b.ForEach(fn) }

// Put writes a record.
func (b *Bkt) Put(k, v []byte) error {
	if err := b.b.Put(k, v); err != nil {
		return err
	}
	b.record(Op{Kind: OpPut, Key: clone(k), Value: clone(v)})
	return nil
}

// Delete removes a record.
func (b *Bkt) Delete(k []byte) error {
	if err := b.b.Delete(k); err != nil {
		return err
	}
	b.record(Op{Kind: OpDelete, Key: clone(k)})
	return nil
}

func (b *Bkt) child(name []byte, nb *bolt.Bucket) *Bkt {
	path := append(append([][]byte{}, b.path...), clone(name))
	return &Bkt{b: nb, path: path, rec: b.rec}
}

// Bucket returns a nested bucket, or nil.
func (b *Bkt) Bucket(name []byte) *Bkt {
	nb := b.b.Bucket(name)
	if nb == nil {
		return nil
	}
	return b.child(name, nb)
}

// CreateBucket creates a nested bucket.
func (b *Bkt) CreateBucket(name []byte) (*Bkt, error) {
	nb, err := b.b.CreateBucket(name)
	if err != nil {
		return nil, err
	}
	b.record(Op{Kind: OpCreateBucket, Key: clone(name)})
	return b.child(name, nb), nil
}

// CreateBucketIfNotExists creates a nested bucket unless it exists.
func (b *Bkt) CreateBucketIfNotExists(name []byte) (*Bkt, error) {
	if nb := b.b.Bucket(name); nb != nil {
		return b.child(name, nb), nil
	}
	return b.CreateBucket(name)
}

// DeleteBucket removes a nested bucket and everything in it.
func (b *Bkt) DeleteBucket(name []byte) error {
	if err := b.b.DeleteBucket(name); err != nil {
		return err
	}
	b.record(Op{Kind: OpDeleteBucket, Key: clone(name)})
	return nil
}

// Replicator ships recorded writes to every node. Apply returns once the
// writes are committed and applied to this node's store through ApplyOps.
type Replicator interface {
	Apply(ops []byte) error
}

// ErrNotLeader is returned by writes on a replicated store when this node
// cannot accept writes.
var ErrNotLeader = errors.New("meta: not the cluster leader")

// errDiscard rolls back the leader's trial transaction.
var errDiscard = errors.New("meta: discard")

// SetReplicator makes every write go through r. Call it before serving.
func (s *Bolt) SetReplicator(r Replicator) { s.repl = r }

// AppliedIndex returns the last replicated log index applied, or 0.
func (s *Bolt) AppliedIndex() uint64 {
	var n uint64
	s.db.View(func(tx *bolt.Tx) error {
		if raw := tx.Bucket(bkSys).Get(keyApplied); len(raw) == 8 {
			n = binary.BigEndian.Uint64(raw)
		}
		return nil
	})
	return n
}

// view runs a read-only transaction.
func (s *Bolt) view(fn func(tx *Tx) error) error {
	return s.db.View(func(btx *bolt.Tx) error { return fn(&Tx{tx: btx}) })
}

// update runs a write transaction. On a replicated store the transaction
// runs once on the leader to record its writes, is rolled back, and the
// writes are then committed through the replicator, which applies them on
// every node, this one included. Writes are serialized, so each one sees
// every write committed before it.
func (s *Bolt) update(fn func(tx *Tx) error) error {
	if s.repl == nil {
		return s.db.Update(func(btx *bolt.Tx) error { return fn(&Tx{tx: btx}) })
	}
	s.wmu.Lock()
	defer s.wmu.Unlock()
	var ops []Op
	err := s.db.Update(func(btx *bolt.Tx) error {
		if err := fn(&Tx{tx: btx, rec: &ops}); err != nil {
			return err
		}
		return errDiscard
	})
	if err != errDiscard {
		return err
	}
	if len(ops) == 0 {
		return nil
	}
	data, err := EncodeOps(ops)
	if err != nil {
		return err
	}
	return s.repl.Apply(data)
}

// EncodeOps serializes recorded writes.
func EncodeOps(ops []Op) ([]byte, error) {
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(ops); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// ApplyOps commits writes recorded on the leader. Replicas call it from
// their replicated log, in log order.
func (s *Bolt) ApplyOps(data []byte) error { return s.ApplyOpsAt(0, data) }

var keyApplied = []byte("applied")

// ApplyOpsAt applies writes from replicated log entry index, and records
// the index in the same transaction. An entry at or below the recorded
// index was applied before a restart and is skipped, so replaying the log
// over the store is safe. index 0 is never skipped or recorded.
func (s *Bolt) ApplyOpsAt(index uint64, data []byte) error {
	var ops []Op
	if err := gob.NewDecoder(bytes.NewReader(data)).Decode(&ops); err != nil {
		return fmt.Errorf("meta: decode ops: %w", err)
	}
	return s.db.Update(func(btx *bolt.Tx) error {
		if index > 0 {
			sys := btx.Bucket(bkSys)
			if raw := sys.Get(keyApplied); len(raw) == 8 && binary.BigEndian.Uint64(raw) >= index {
				return nil
			}
			var b [8]byte
			binary.BigEndian.PutUint64(b[:], index)
			if err := sys.Put(keyApplied, b[:]); err != nil {
				return err
			}
		}
		for _, op := range ops {
			if len(op.Path) == 0 {
				return errors.New("meta: op without bucket")
			}
			b := btx.Bucket(op.Path[0])
			for _, p := range op.Path[1:] {
				if b == nil {
					break
				}
				b = b.Bucket(p)
			}
			if b == nil {
				return fmt.Errorf("meta: op on missing bucket %q", bytes.Join(op.Path, []byte("/")))
			}
			var err error
			switch op.Kind {
			case OpPut:
				err = b.Put(op.Key, op.Value)
			case OpDelete:
				err = b.Delete(op.Key)
			case OpCreateBucket:
				_, err = b.CreateBucket(op.Key)
			case OpDeleteBucket:
				err = b.DeleteBucket(op.Key)
			default:
				err = fmt.Errorf("meta: unknown op %d", op.Kind)
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
}
