package meta

import (
	"encoding/binary"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/gsoultan/gio/engine"
	bolt "go.etcd.io/bbolt"
)

// Event names, as S3 event notifications spell them without the "s3:"
// prefix.
const (
	EventPut                   = "ObjectCreated:Put"
	EventPost                  = "ObjectCreated:Post"
	EventCopy                  = "ObjectCreated:Copy"
	EventCompleteMultipart     = "ObjectCreated:CompleteMultipartUpload"
	EventDelete                = "ObjectRemoved:Delete"
	EventDeleteMarker          = "ObjectRemoved:DeleteMarkerCreated"
	EventLifecycleDelete       = "LifecycleExpiration:Delete"
	EventLifecycleDeleteMarker = "LifecycleExpiration:DeleteMarkerCreated"
	CauseLifecycle             = "lifecycle"
	changeRecordVersion        = 1
	maxChangesPerRead          = 10000
)

// Change is one entry of the change log: an object version or delete
// marker was created, or a version was removed. The log is written in the
// same transaction as the change itself, so consumers such as event
// notifications and bucket replication never miss one.
type Change struct {
	Seq          uint64    `json:"-"`
	V            int       `json:"v"`
	Time         time.Time `json:"time"`
	Event        string    `json:"event"`
	Bucket       string    `json:"bucket"`
	Key          string    `json:"key"`
	VersionID    string    `json:"vid,omitempty"`
	Size         int64     `json:"size,omitempty"`
	ETag         string    `json:"etag,omitempty"`
	DeleteMarker bool      `json:"dm,omitempty"`
	// Replica marks a change written by bucket replication from another
	// site; it is not replicated again.
	Replica bool `json:"replica,omitempty"`
}

var (
	bkChanges = []byte("changes")
	bkConfig  = []byte("config")
)

func seqKey(n uint64) []byte {
	var k [8]byte
	binary.BigEndian.PutUint64(k[:], n)
	return k[:]
}

// logChange appends c to the change log inside tx.
var keyChangeSeq = []byte("changeSeq")

func logChange(tx *Tx, c Change) error {
	// The sequence lives in sys, not in the last key, so it keeps
	// growing after the log is trimmed empty: consumer cursors stay valid.
	b, sys := tx.Bucket(bkChanges), tx.Bucket(bkSys)
	var next uint64 = 1
	if v := sys.Get(keyChangeSeq); len(v) == 8 {
		next = binary.BigEndian.Uint64(v) + 1
	}
	if k, _ := b.Cursor().Last(); k != nil {
		next = max(next, binary.BigEndian.Uint64(k)+1)
	}
	if err := sys.Put(keyChangeSeq, seqKey(next)); err != nil {
		return err
	}
	c.V = changeRecordVersion
	return put(b, seqKey(next), c)
}

func changeFor(o *Object, event string, now time.Time) Change {
	return Change{Time: now, Event: event, Bucket: o.Bucket, Key: o.Key, VersionID: o.VersionID,
		Size: o.Size, ETag: o.ETag, DeleteMarker: o.DeleteMarker, Replica: o.Replication == ReplicationReplica}
}

// Changes returns up to limit change log entries with Seq > after.
func (s *Bolt) Changes(after uint64, limit int) ([]Change, error) {
	if limit <= 0 || limit > maxChangesPerRead {
		limit = maxChangesPerRead
	}
	var out []Change
	err := s.view(func(tx *Tx) error {
		c := tx.Bucket(bkChanges).Cursor()
		for k, v := c.Seek(seqKey(after + 1)); k != nil && len(out) < limit; k, v = c.Next() {
			var ch Change
			if err := json.Unmarshal(v, &ch); err != nil {
				return err
			}
			ch.Seq = binary.BigEndian.Uint64(k)
			out = append(out, ch)
		}
		return nil
	})
	return out, err
}

// LastChange returns the newest change log sequence, or 0.
func (s *Bolt) LastChange() (uint64, error) {
	var n uint64
	err := s.view(func(tx *Tx) error {
		if k, _ := tx.Bucket(bkChanges).Cursor().Last(); k != nil {
			n = binary.BigEndian.Uint64(k)
		}
		return nil
	})
	return n, err
}

// TrimChanges drops change log entries with Seq <= upTo. It removes at
// most a few thousand per call to keep transactions small.
func (s *Bolt) TrimChanges(upTo uint64) (int, error) {
	n := 0
	err := s.update(func(tx *Tx) error {
		n = 0
		b := tx.Bucket(bkChanges)
		var keys [][]byte
		c := b.Cursor()
		for k, _ := c.First(); k != nil && binary.BigEndian.Uint64(k) <= upTo && len(keys) < 5000; k, _ = c.Next() {
			keys = append(keys, clone(k))
		}
		for _, k := range keys {
			if err := b.Delete(k); err != nil {
				return err
			}
		}
		n = len(keys)
		return nil
	})
	return n, err
}

// GetConfig returns a stored configuration value, or nil.
func (s *Bolt) GetConfig(name string) ([]byte, error) {
	var out []byte
	err := s.view(func(tx *Tx) error {
		out = clone(tx.Bucket(bkConfig).Get([]byte(name)))
		return nil
	})
	if len(out) == 0 {
		out = nil
	}
	return out, err
}

// PutConfig stores a configuration value; nil deletes it. Configuration
// is replicated like every other write.
func (s *Bolt) PutConfig(name string, value []byte) error {
	return s.update(func(tx *Tx) error {
		if value == nil {
			return tx.Bucket(bkConfig).Delete([]byte(name))
		}
		return tx.Bucket(bkConfig).Put([]byte(name), value)
	})
}

// UpdateConfig changes a configuration value atomically.
func (s *Bolt) UpdateConfig(name string, fn func(old []byte) ([]byte, error)) error {
	return s.update(func(tx *Tx) error {
		b := tx.Bucket(bkConfig)
		v, err := fn(clone(b.Get([]byte(name))))
		if err != nil {
			return err
		}
		if v == nil {
			return b.Delete([]byte(name))
		}
		return b.Put([]byte(name), v)
	})
}

// ForEachBlob calls fn for every blob referenced by an object version or
// an uploaded part. It reads a consistent snapshot of the store.
func (s *Bolt) ForEachBlob(fn func(id engine.BlobID) error) error {
	return s.view(func(tx *Tx) error {
		err := tx.Bucket(bkVersions).ForEach(func(name, v []byte) error {
			if v != nil {
				return nil
			}
			return tx.Bucket(bkVersions).Bucket(name).ForEach(func(_, raw []byte) error {
				var o Object
				if err := json.Unmarshal(raw, &o); err != nil {
					return err
				}
				for _, seg := range o.Segments {
					if err := fn(seg.Blob); err != nil {
						return err
					}
				}
				return nil
			})
		})
		if err != nil {
			return err
		}
		return tx.Bucket(bkParts).ForEach(func(id, v []byte) error {
			if v != nil {
				return nil
			}
			return tx.Bucket(bkParts).Bucket(id).ForEach(func(_, raw []byte) error {
				var p Part
				if err := json.Unmarshal(raw, &p); err != nil {
					return err
				}
				return fn(p.Blob)
			})
		})
	})
}

// Snapshot writes a consistent copy of the whole store to w.
func (s *Bolt) Snapshot(w io.Writer) error {
	return s.db.View(func(tx *bolt.Tx) error {
		_, err := tx.WriteTo(w)
		return err
	})
}

// Restore replaces the store's contents with a snapshot made by Snapshot.
// dir is where a temporary copy is kept while restoring.
func (s *Bolt) Restore(r io.Reader, dir string) error {
	f, err := os.CreateTemp(dir, "restore-*.db")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err := io.Copy(f, r); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	src, err := bolt.Open(filepath.Clean(tmp), 0o600, &bolt.Options{ReadOnly: true, Timeout: 2 * time.Second})
	if err != nil {
		return err
	}
	defer src.Close()
	s.wmu.Lock()
	defer s.wmu.Unlock()
	return src.View(func(stx *bolt.Tx) error {
		return s.db.Update(func(dtx *bolt.Tx) error {
			var names [][]byte
			if err := dtx.ForEach(func(name []byte, _ *bolt.Bucket) error {
				names = append(names, clone(name))
				return nil
			}); err != nil {
				return err
			}
			for _, n := range names {
				if err := dtx.DeleteBucket(n); err != nil {
					return err
				}
			}
			return stx.ForEach(func(name []byte, sb *bolt.Bucket) error {
				db, err := dtx.CreateBucket(name)
				if err != nil {
					return err
				}
				return copyBucket(db, sb)
			})
		})
	})
}

func copyBucket(dst, src *bolt.Bucket) error {
	return src.ForEach(func(k, v []byte) error {
		if v != nil {
			return dst.Put(clone(k), clone(v))
		}
		nb, err := dst.CreateBucket(clone(k))
		if err != nil {
			return err
		}
		return copyBucket(nb, src.Bucket(k))
	})
}

// PointInTime is a read-only view of the store frozen when it was taken.
type PointInTime struct{ tx *bolt.Tx }

// BeginSnapshot freezes the store's current state. Writes continue; call
// Release when done. Raft snapshots use it so the snapshot matches the
// log index it is taken at.
func (s *Bolt) BeginSnapshot() (*PointInTime, error) {
	tx, err := s.db.Begin(false)
	if err != nil {
		return nil, err
	}
	return &PointInTime{tx: tx}, nil
}

// WriteTo writes the frozen state in the format Restore reads.
func (p *PointInTime) WriteTo(w io.Writer) (int64, error) { return p.tx.WriteTo(w) }

// Release ends the snapshot.
func (p *PointInTime) Release() { p.tx.Rollback() }
