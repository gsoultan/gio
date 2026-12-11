package meta

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	bolt "go.etcd.io/bbolt"
)

// Bolt is a single-node Store backed by bbolt, an embedded ordered B+tree.
//
// Layout:
//
//	buckets/<name>                   -> Bucket
//	objects/<bucket>/<key>           -> Object, the latest version unless it is a delete marker
//	versions/<bucket>/<key>\x00<seq> -> Object, every version and delete marker
//	uploads/<bucket>/<key>\x00<id>   -> Upload
//	parts/<uploadID>/<uint16 part>   -> Part
//	users/<access key>               -> User
//	changes/<uint64 seq>             -> Change, the change log
//	config/<name>                    -> server-wide settings
//	sys/schema                       -> schema version
//
// Keys are sorted bytewise, which is the order S3 lists keys in. A version's
// seq sorts newest first, so the first entry for a key is its latest version.
type Bolt struct {
	db *bolt.DB

	// Now is the clock for delete markers. Defaults to time.Now.
	Now func() time.Time

	mu      sync.Mutex
	lastSeq uint64

	// repl, when set, replicates every write; wmu serializes writes then.
	repl Replicator
	wmu  sync.Mutex
}

func (s *Bolt) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

var (
	bkBuckets  = []byte("buckets")
	bkObjects  = []byte("objects")
	bkVersions = []byte("versions")
	bkUploads  = []byte("uploads")
	bkParts    = []byte("parts")
	bkUsers    = []byte("users")
	bkSys      = []byte("sys")

	keySchema = []byte("schema")
)

// schemaVersion 2 adds object versions. Version 1 databases are migrated
// on open: every object becomes its key's "null" version.
const schemaVersion = 2

// OpenBolt opens or creates the metadata database at path.
func OpenBolt(path string, noSync bool) (*Bolt, error) {
	db, err := bolt.Open(path, 0o600, &bolt.Options{Timeout: 2 * time.Second, NoSync: noSync})
	if err != nil {
		return nil, err
	}
	s := &Bolt{db: db}
	err = db.Update(func(tx *bolt.Tx) error {
		for _, b := range [][]byte{bkBuckets, bkObjects, bkVersions, bkUploads, bkParts, bkUsers, bkSys, bkChanges, bkConfig} {
			if _, err := tx.CreateBucketIfNotExists(b); err != nil {
				return err
			}
		}
		return s.migrate(tx)
	})
	if err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// migrate upgrades an older database layout inside tx.
func (s *Bolt) migrate(tx *bolt.Tx) error {
	sys := tx.Bucket(bkSys)
	v := 1
	if raw := sys.Get(keySchema); len(raw) == 8 {
		v = int(binary.BigEndian.Uint64(raw))
	} else if tx.Bucket(bkBuckets).Stats().KeyN == 0 {
		v = schemaVersion // fresh database
	}
	if v > schemaVersion {
		return fmt.Errorf("meta: database schema %d is newer than this server (%d)", v, schemaVersion)
	}
	if v < 2 {
		err := tx.Bucket(bkBuckets).ForEach(func(name, _ []byte) error {
			ob := tx.Bucket(bkObjects).Bucket(name)
			vb, err := tx.Bucket(bkVersions).CreateBucketIfNotExists(name)
			if err != nil || ob == nil {
				return err
			}
			return ob.ForEach(func(k, raw []byte) error {
				o, err := decodeObject(string(name), k, raw)
				if err != nil {
					return err
				}
				o.VersionID, o.Seq = NullVersion, s.newSeq(o.Modified)
				if err := put(ob, k, o); err != nil {
					return err
				}
				return put(vb, versionKey(o.Key, o.Seq), o)
			})
		})
		if err != nil {
			return fmt.Errorf("meta: migrate to schema 2: %w", err)
		}
	}
	var raw [8]byte
	binary.BigEndian.PutUint64(raw[:], schemaVersion)
	return sys.Put(keySchema, raw[:])
}

// Close implements Store.
func (s *Bolt) Close() error { return s.db.Close() }

// newSeq returns a version sequence that sorts before every earlier one.
// It is 16 hex digits of the inverted timestamp plus 8 random hex digits.
func (s *Bolt) newSeq(t time.Time) string {
	s.mu.Lock()
	n := uint64(t.UnixNano())
	if n <= s.lastSeq {
		n = s.lastSeq + 1
	}
	s.lastSeq = n
	s.mu.Unlock()
	var b [12]byte
	binary.BigEndian.PutUint64(b[:8], ^n)
	rand.Read(b[8:])
	return hex.EncodeToString(b[:])
}

// validVersionID reports whether id could have been made by newSeq.
func validVersionID(id string) bool {
	if id == NullVersion {
		return true
	}
	if len(id) != 24 {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

func put(b interface{ Put(k, v []byte) error }, k []byte, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return b.Put(k, data)
}

func get[T any](b interface{ Get(k []byte) []byte }, k []byte) (*T, error) {
	data := b.Get(k)
	if data == nil {
		return nil, nil
	}
	var v T
	if err := json.Unmarshal(data, &v); err != nil {
		return nil, fmt.Errorf("meta: corrupt record %q: %w", k, err)
	}
	return &v, nil
}

// objBucket returns objects/<bucket>, or ErrBucketNotFound.
func objBucket(tx *Tx, bucket string) (*Bkt, error) {
	b := tx.Bucket(bkObjects).Bucket([]byte(bucket))
	if b == nil {
		return nil, ErrBucketNotFound
	}
	return b, nil
}

// verBucket returns versions/<bucket>, or ErrBucketNotFound.
func verBucket(tx *Tx, bucket string) (*Bkt, error) {
	b := tx.Bucket(bkVersions).Bucket([]byte(bucket))
	if b == nil {
		return nil, ErrBucketNotFound
	}
	return b, nil
}

func uploadBucket(tx *Tx, bucket string) (*Bkt, error) {
	b := tx.Bucket(bkUploads).Bucket([]byte(bucket))
	if b == nil {
		return nil, ErrBucketNotFound
	}
	return b, nil
}

func uploadKey(key, id string) []byte { return []byte(key + "\x00" + id) }

func versionKey(key, seq string) []byte { return []byte(key + "\x00" + seq) }

// splitVersionKey splits a versions/ key into object key and seq.
func splitVersionKey(k []byte) (key, seq string) {
	i := bytes.LastIndexByte(k, 0)
	if i < 0 {
		return string(k), ""
	}
	return string(k[:i]), string(k[i+1:])
}

func partKey(n int) []byte {
	var k [2]byte
	binary.BigEndian.PutUint16(k[:], uint16(n))
	return k[:]
}

// CreateBucket implements Store.
func (s *Bolt) CreateBucket(bk Bucket) error {
	return s.update(func(tx *Tx) error {
		bb := tx.Bucket(bkBuckets)
		if bb.Get([]byte(bk.Name)) != nil {
			return ErrBucketExists
		}
		for _, parent := range [][]byte{bkObjects, bkVersions, bkUploads} {
			if _, err := tx.Bucket(parent).CreateBucket([]byte(bk.Name)); err != nil {
				return err
			}
		}
		return put(bb, []byte(bk.Name), bk)
	})
}

func getBucketTx(tx *Tx, name string) (*Bucket, error) {
	b, err := get[Bucket](tx.Bucket(bkBuckets), []byte(name))
	if err != nil {
		return nil, err
	}
	if b == nil {
		return nil, ErrBucketNotFound
	}
	return b, nil
}

// GetBucket implements Store.
func (s *Bolt) GetBucket(name string) (Bucket, error) {
	var out Bucket
	err := s.view(func(tx *Tx) error {
		b, err := getBucketTx(tx, name)
		if err != nil {
			return err
		}
		out = *b
		return nil
	})
	return out, err
}

// ListBuckets implements Store.
func (s *Bolt) ListBuckets() ([]Bucket, error) {
	var out []Bucket
	err := s.view(func(tx *Tx) error {
		return tx.Bucket(bkBuckets).ForEach(func(k, v []byte) error {
			var b Bucket
			if err := json.Unmarshal(v, &b); err != nil {
				return err
			}
			out = append(out, b)
			return nil
		})
	})
	return out, err
}

// UpdateBucket implements Store.
func (s *Bolt) UpdateBucket(name string, fn func(b *Bucket) error) error {
	return s.update(func(tx *Tx) error {
		b, err := getBucketTx(tx, name)
		if err != nil {
			return err
		}
		orig := *b
		if err := fn(b); err != nil {
			return err
		}
		b.Name, b.Owner, b.Created = orig.Name, orig.Owner, orig.Created
		return put(tx.Bucket(bkBuckets), []byte(name), b)
	})
}

// DeleteBucket implements Store.
func (s *Bolt) DeleteBucket(name string) ([]Part, error) {
	var abandoned []Part
	err := s.update(func(tx *Tx) error {
		if _, err := getBucketTx(tx, name); err != nil {
			return err
		}
		vb, err := verBucket(tx, name)
		if err != nil {
			return err
		}
		ub, err := uploadBucket(tx, name)
		if err != nil {
			return err
		}
		if k, _ := vb.Cursor().First(); k != nil {
			return ErrBucketNotEmpty
		}
		var ids []string
		if err := ub.ForEach(func(_, v []byte) error {
			var u Upload
			if err := json.Unmarshal(v, &u); err != nil {
				return err
			}
			ids = append(ids, u.ID)
			return nil
		}); err != nil {
			return err
		}
		for _, id := range ids {
			if pb := tx.Bucket(bkParts).Bucket([]byte(id)); pb != nil {
				parts, err := allParts(pb)
				if err != nil {
					return err
				}
				abandoned = append(abandoned, parts...)
				if err := tx.Bucket(bkParts).DeleteBucket([]byte(id)); err != nil {
					return err
				}
			}
		}
		for _, parent := range [][]byte{bkObjects, bkVersions, bkUploads} {
			if err := tx.Bucket(parent).DeleteBucket([]byte(name)); err != nil {
				return err
			}
		}
		return tx.Bucket(bkBuckets).Delete([]byte(name))
	})
	if err != nil {
		return nil, err
	}
	return abandoned, nil
}

func decodeObject(bucket string, k, v []byte) (Object, error) {
	var o Object
	if err := json.Unmarshal(v, &o); err != nil {
		return o, fmt.Errorf("meta: corrupt object %q: %w", k, err)
	}
	o.Bucket = bucket
	o.Key = string(k)
	return o, nil
}

func decodeVersion(bucket string, k, v []byte) (Object, error) {
	key, _ := splitVersionKey(k)
	return decodeObject(bucket, []byte(key), v)
}

// latestVersion returns the newest version of key, or nil.
func latestVersion(vb *Bkt, bucket, key string) (*Object, error) {
	prefix := []byte(key + "\x00")
	k, v := vb.Cursor().Seek(prefix)
	if k == nil || !bytes.HasPrefix(k, prefix) {
		return nil, nil
	}
	o, err := decodeVersion(bucket, k, v)
	if err != nil {
		return nil, err
	}
	return &o, nil
}

// findVersion returns the version of key with the given id, or nil.
func findVersion(vb *Bkt, bucket, key, versionID string) (*Object, error) {
	if versionID != NullVersion {
		v := vb.Get(versionKey(key, versionID))
		if v == nil {
			return nil, nil
		}
		o, err := decodeVersion(bucket, versionKey(key, versionID), v)
		if err != nil {
			return nil, err
		}
		return &o, nil
	}
	prefix := []byte(key + "\x00")
	c := vb.Cursor()
	for k, v := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, v = c.Next() {
		o, err := decodeVersion(bucket, k, v)
		if err != nil {
			return nil, err
		}
		if o.VersionID == NullVersion {
			return &o, nil
		}
	}
	return nil, nil
}

func currentObject(ob *Bkt, bucket, key string) (*Object, error) {
	v := ob.Get([]byte(key))
	if v == nil {
		return nil, nil
	}
	o, err := decodeObject(bucket, []byte(key), v)
	if err != nil {
		return nil, err
	}
	o.IsLatest = true
	return &o, nil
}

// GetObject implements Store.
func (s *Bolt) GetObject(bucket, key, versionID string) (Object, error) {
	var out Object
	err := s.view(func(tx *Tx) error {
		ob, err := objBucket(tx, bucket)
		if err != nil {
			return err
		}
		vb, err := verBucket(tx, bucket)
		if err != nil {
			return err
		}
		if versionID == "" {
			cur, err := currentObject(ob, bucket, key)
			if err != nil {
				return err
			}
			if cur != nil {
				out = *cur
				return nil
			}
			latest, err := latestVersion(vb, bucket, key)
			if err != nil {
				return err
			}
			if latest != nil && latest.DeleteMarker {
				return &DeleteMarkerError{VersionID: latest.VersionID}
			}
			return ErrObjectNotFound
		}
		if !validVersionID(versionID) {
			return ErrInvalidVersion
		}
		o, err := findVersion(vb, bucket, key, versionID)
		if err != nil {
			return err
		}
		if o == nil {
			return ErrObjectNotFound
		}
		latest, err := latestVersion(vb, bucket, key)
		if err != nil {
			return err
		}
		o.IsLatest = latest != nil && latest.Seq == o.Seq
		if o.DeleteMarker {
			return &DeleteMarkerError{VersionID: o.VersionID, Explicit: true}
		}
		out = *o
		return nil
	})
	return out, err
}

// writeVersionTx adds obj (an object or a delete marker) as the newest
// version of its key. In a bucket without versioning enabled it becomes the
// "null" version, replacing the previous null version, which is returned
// unless it was a delete marker.
func (s *Bolt) writeVersionTx(tx *Tx, bk *Bucket, obj *Object, event string) (*Object, error) {
	ob, err := objBucket(tx, obj.Bucket)
	if err != nil {
		return nil, err
	}
	vb, err := verBucket(tx, obj.Bucket)
	if err != nil {
		return nil, err
	}
	var replaced *Object
	obj.Seq = s.newSeq(obj.Modified)
	if bk.Versioning == VersioningEnabled {
		obj.VersionID = obj.Seq
	} else {
		obj.VersionID = NullVersion
		old, err := findVersion(vb, obj.Bucket, obj.Key, NullVersion)
		if err != nil {
			return nil, err
		}
		if old != nil {
			if err := vb.Delete(versionKey(old.Key, old.Seq)); err != nil {
				return nil, err
			}
			if !old.DeleteMarker {
				replaced = old
			}
		}
	}
	if err := put(vb, versionKey(obj.Key, obj.Seq), obj); err != nil {
		return nil, err
	}
	obj.IsLatest = true
	if err := logChange(tx, changeFor(obj, event, s.now())); err != nil {
		return nil, err
	}
	if obj.DeleteMarker {
		return replaced, ob.Delete([]byte(obj.Key))
	}
	return replaced, put(ob, []byte(obj.Key), obj)
}

func (s *Bolt) putObjectTx(tx *Tx, obj *Object, cond Precondition) (*Object, error) {
	bk, err := getBucketTx(tx, obj.Bucket)
	if err != nil {
		return nil, err
	}
	ob, err := objBucket(tx, obj.Bucket)
	if err != nil {
		return nil, err
	}
	cur, err := currentObject(ob, obj.Bucket, obj.Key)
	if err != nil {
		return nil, err
	}
	if cond != nil {
		if err := cond(cur); err != nil {
			return nil, err
		}
	}
	obj.DeleteMarker = false
	event := obj.Event
	if event == "" {
		event = EventPut
	}
	return s.writeVersionTx(tx, bk, obj, event)
}

// PutObject implements Store.
func (s *Bolt) PutObject(obj *Object, cond Precondition) (*Object, error) {
	var replaced *Object
	err := s.update(func(tx *Tx) error {
		var err error
		replaced, err = s.putObjectTx(tx, obj, cond)
		return err
	})
	return replaced, err
}

// DeleteObject implements Store.
func (s *Bolt) DeleteObject(bucket, key, versionID string, cond Precondition, opts DeleteOptions) (DeleteResult, error) {
	delEvent, markerEvent := EventDelete, EventDeleteMarker
	if opts.Cause == CauseLifecycle {
		delEvent, markerEvent = EventLifecycleDelete, EventLifecycleDeleteMarker
	}
	var res DeleteResult
	if versionID != "" && !validVersionID(versionID) {
		return res, ErrInvalidVersion
	}
	err := s.update(func(tx *Tx) error {
		res = DeleteResult{}
		bk, err := getBucketTx(tx, bucket)
		if err != nil {
			return err
		}
		ob, err := objBucket(tx, bucket)
		if err != nil {
			return err
		}
		vb, err := verBucket(tx, bucket)
		if err != nil {
			return err
		}
		cur, err := currentObject(ob, bucket, key)
		if err != nil {
			return err
		}
		if cond != nil {
			if err := cond(cur); err != nil {
				return err
			}
		}
		if versionID == "" {
			if bk.Versioning == "" {
				// Never versioned: the null version is the only one.
				if cur == nil {
					return nil
				}
				if opts.Guard != nil {
					if err := opts.Guard(cur); err != nil {
						return err
					}
				}
				res.Removed = cur
				if err := vb.Delete(versionKey(key, cur.Seq)); err != nil {
					return err
				}
				if err := logChange(tx, changeFor(cur, delEvent, s.now())); err != nil {
					return err
				}
				return ob.Delete([]byte(key))
			}
			marker := &Object{Bucket: bucket, Key: key, DeleteMarker: true, Modified: s.now(), Owner: bk.Owner}
			replaced, err := s.writeVersionTx(tx, bk, marker, markerEvent)
			if err != nil {
				return err
			}
			res.Marker, res.Removed = marker, replaced
			return nil
		}

		target, err := findVersion(vb, bucket, key, versionID)
		if err != nil || target == nil {
			return err
		}
		if opts.Guard != nil {
			if err := opts.Guard(target); err != nil {
				return err
			}
		}
		latest, err := latestVersion(vb, bucket, key)
		if err != nil {
			return err
		}
		if err := vb.Delete(versionKey(key, target.Seq)); err != nil {
			return err
		}
		res.Removed = target
		if latest.Seq != target.Seq {
			return nil
		}
		// The latest version went away: promote the next one.
		next, err := latestVersion(vb, bucket, key)
		if err != nil {
			return err
		}
		if next == nil || next.DeleteMarker {
			return ob.Delete([]byte(key))
		}
		return put(ob, []byte(key), next)
	})
	return res, err
}

// UpdateObject implements Store.
func (s *Bolt) UpdateObject(bucket, key, versionID string, fn func(o *Object) error) error {
	if versionID != "" && !validVersionID(versionID) {
		return ErrInvalidVersion
	}
	return s.update(func(tx *Tx) error {
		ob, err := objBucket(tx, bucket)
		if err != nil {
			return err
		}
		vb, err := verBucket(tx, bucket)
		if err != nil {
			return err
		}
		latest, err := latestVersion(vb, bucket, key)
		if err != nil {
			return err
		}
		var target *Object
		if versionID == "" {
			target = latest
			if target != nil && target.DeleteMarker {
				return &DeleteMarkerError{VersionID: target.VersionID}
			}
		} else if target, err = findVersion(vb, bucket, key, versionID); err != nil {
			return err
		}
		if target == nil {
			return ErrObjectNotFound
		}
		if target.DeleteMarker {
			return &DeleteMarkerError{VersionID: target.VersionID, Explicit: true}
		}
		if err := fn(target); err != nil {
			return err
		}
		if err := put(vb, versionKey(key, target.Seq), target); err != nil {
			return err
		}
		if latest.Seq == target.Seq {
			return put(ob, []byte(key), target)
		}
		return nil
	})
}

// afterPrefix returns the smallest key greater than every key that starts
// with p. S3 keys are UTF-8, so they never contain 0xff.
func afterPrefix(p string) []byte { return []byte(p + "\xff") }

// ListObjects implements Store.
func (s *Bolt) ListObjects(bucket string, opts ListOptions) (ListResult, error) {
	var res ListResult
	if opts.MaxKeys <= 0 {
		return res, s.view(func(tx *Tx) error { _, err := objBucket(tx, bucket); return err })
	}
	err := s.view(func(tx *Tx) error {
		ob, err := objBucket(tx, bucket)
		if err != nil {
			return err
		}
		c := ob.Cursor()
		start := []byte(opts.Prefix)
		if opts.After != "" && opts.After >= opts.Prefix {
			start = []byte(opts.After)
		}
		count := 0
		for k, v := c.Seek(start); k != nil; {
			ks := string(k)
			if !strings.HasPrefix(ks, opts.Prefix) {
				break
			}
			if opts.After != "" && ks <= opts.After {
				k, v = c.Next()
				continue
			}
			if opts.Delimiter != "" {
				rest := ks[len(opts.Prefix):]
				if i := strings.Index(rest, opts.Delimiter); i >= 0 {
					cp := opts.Prefix + rest[:i+len(opts.Delimiter)]
					if opts.After != "" && cp <= opts.After {
						k, v = c.Seek(afterPrefix(cp))
						continue
					}
					if count == opts.MaxKeys {
						res.Truncated = true
						break
					}
					res.CommonPrefixes = append(res.CommonPrefixes, cp)
					res.Last = cp
					count++
					k, v = c.Seek(afterPrefix(cp))
					continue
				}
			}
			if count == opts.MaxKeys {
				res.Truncated = true
				break
			}
			o, err := decodeObject(bucket, k, v)
			if err != nil {
				return err
			}
			res.Objects = append(res.Objects, o)
			res.Last = ks
			count++
			k, v = c.Next()
		}
		return nil
	})
	return res, err
}

// ListVersions implements Store.
func (s *Bolt) ListVersions(bucket string, opts VersionListOptions) (VersionListResult, error) {
	var res VersionListResult
	err := s.view(func(tx *Tx) error {
		vb, err := verBucket(tx, bucket)
		if err != nil {
			return err
		}
		if opts.MaxKeys <= 0 {
			return nil
		}
		c := vb.Cursor()
		start := []byte(opts.Prefix)
		// skipKey drops the remaining versions of a key that the markers
		// say were already returned.
		skipKey := ""
		afterSeq := ""
		if opts.KeyMarker != "" && opts.KeyMarker >= opts.Prefix {
			switch opts.VersionIDMarker {
			case "":
				start = afterPrefix(opts.KeyMarker + "\x00")
			case NullVersion:
				nv, err := findVersion(vb, bucket, opts.KeyMarker, NullVersion)
				if err != nil {
					return err
				}
				if nv == nil {
					start = afterPrefix(opts.KeyMarker + "\x00")
				} else {
					start, afterSeq, skipKey = versionKey(opts.KeyMarker, nv.Seq), nv.Seq, opts.KeyMarker
				}
			default:
				start, afterSeq, skipKey = versionKey(opts.KeyMarker, opts.VersionIDMarker), opts.VersionIDMarker, opts.KeyMarker
			}
		}
		count := 0
		lastKey, latestSeq := "", ""
		for k, v := c.Seek(start); k != nil; {
			key, seq := splitVersionKey(k)
			if !strings.HasPrefix(key, opts.Prefix) {
				break
			}
			if opts.KeyMarker != "" && (key < opts.KeyMarker || (key == opts.KeyMarker && (skipKey == "" || seq <= afterSeq))) {
				k, v = c.Next()
				continue
			}
			if opts.Delimiter != "" {
				rest := key[len(opts.Prefix):]
				if i := strings.Index(rest, opts.Delimiter); i >= 0 {
					cp := opts.Prefix + rest[:i+len(opts.Delimiter)]
					if opts.KeyMarker != "" && cp <= opts.KeyMarker {
						k, v = c.Seek(afterPrefix(cp))
						continue
					}
					if count == opts.MaxKeys {
						res.Truncated = true
						break
					}
					res.CommonPrefixes = append(res.CommonPrefixes, cp)
					res.NextKeyMarker, res.NextVersionIDMarker = cp, ""
					count++
					k, v = c.Seek(afterPrefix(cp))
					continue
				}
			}
			if count == opts.MaxKeys {
				res.Truncated = true
				break
			}
			if key != lastKey {
				lastKey = key
				l, err := latestVersion(vb, bucket, key)
				if err != nil {
					return err
				}
				latestSeq = l.Seq
			}
			o, err := decodeVersion(bucket, k, v)
			if err != nil {
				return err
			}
			o.IsLatest = seq == latestSeq
			res.Versions = append(res.Versions, o)
			res.NextKeyMarker, res.NextVersionIDMarker = key, o.VersionID
			count++
			k, v = c.Next()
		}
		if !res.Truncated {
			res.NextKeyMarker, res.NextVersionIDMarker = "", ""
		}
		return nil
	})
	return res, err
}

// CreateUpload implements Store.
func (s *Bolt) CreateUpload(u Upload) error {
	return s.update(func(tx *Tx) error {
		ub, err := uploadBucket(tx, u.Bucket)
		if err != nil {
			return err
		}
		if _, err := tx.Bucket(bkParts).CreateBucket([]byte(u.ID)); err != nil {
			return err
		}
		return put(ub, uploadKey(u.Key, u.ID), u)
	})
}

func getUploadTx(tx *Tx, bucket, key, id string) (*Upload, error) {
	ub, err := uploadBucket(tx, bucket)
	if err != nil {
		return nil, err
	}
	u, err := get[Upload](ub, uploadKey(key, id))
	if err != nil {
		return nil, err
	}
	if u == nil {
		return nil, ErrUploadNotFound
	}
	return u, nil
}

// GetUpload implements Store.
func (s *Bolt) GetUpload(bucket, key, id string) (Upload, error) {
	var out Upload
	err := s.view(func(tx *Tx) error {
		u, err := getUploadTx(tx, bucket, key, id)
		if err != nil {
			return err
		}
		out = *u
		return nil
	})
	return out, err
}

// PutPart implements Store.
func (s *Bolt) PutPart(bucket, key, id string, p Part) (*Part, error) {
	var replaced *Part
	err := s.update(func(tx *Tx) error {
		if _, err := getUploadTx(tx, bucket, key, id); err != nil {
			return err
		}
		pb := tx.Bucket(bkParts).Bucket([]byte(id))
		if pb == nil {
			return ErrUploadNotFound
		}
		old, err := get[Part](pb, partKey(p.Number))
		if err != nil {
			return err
		}
		replaced = old
		return put(pb, partKey(p.Number), p)
	})
	return replaced, err
}

func allParts(pb *Bkt) ([]Part, error) {
	var out []Part
	err := pb.ForEach(func(_, v []byte) error {
		var p Part
		if err := json.Unmarshal(v, &p); err != nil {
			return err
		}
		out = append(out, p)
		return nil
	})
	return out, err
}

// ListParts implements Store.
func (s *Bolt) ListParts(bucket, key, id string, after, max int) ([]Part, bool, error) {
	var out []Part
	truncated := false
	err := s.view(func(tx *Tx) error {
		if _, err := getUploadTx(tx, bucket, key, id); err != nil {
			return err
		}
		pb := tx.Bucket(bkParts).Bucket([]byte(id))
		if pb == nil {
			return ErrUploadNotFound
		}
		c := pb.Cursor()
		for k, v := c.Seek(partKey(after + 1)); k != nil; k, v = c.Next() {
			if len(out) == max {
				truncated = true
				break
			}
			var p Part
			if err := json.Unmarshal(v, &p); err != nil {
				return err
			}
			out = append(out, p)
		}
		return nil
	})
	return out, truncated, err
}

func dropUploadTx(tx *Tx, bucket, key, id string) ([]Part, error) {
	ub, err := uploadBucket(tx, bucket)
	if err != nil {
		return nil, err
	}
	var parts []Part
	if pb := tx.Bucket(bkParts).Bucket([]byte(id)); pb != nil {
		if parts, err = allParts(pb); err != nil {
			return nil, err
		}
		if err := tx.Bucket(bkParts).DeleteBucket([]byte(id)); err != nil {
			return nil, err
		}
	}
	return parts, ub.Delete(uploadKey(key, id))
}

// CompleteUpload implements Store.
func (s *Bolt) CompleteUpload(bucket, key, id string, used []Part, obj *Object, cond Precondition) (*Object, []Part, error) {
	var replaced *Object
	var unused []Part
	err := s.update(func(tx *Tx) error {
		if _, err := getUploadTx(tx, bucket, key, id); err != nil {
			return err
		}
		pb := tx.Bucket(bkParts).Bucket([]byte(id))
		if pb == nil {
			return ErrUploadNotFound
		}
		inUse := map[int]bool{}
		for _, p := range used {
			cur, err := get[Part](pb, partKey(p.Number))
			if err != nil {
				return err
			}
			if cur == nil || cur.Blob != p.Blob {
				return ErrPartMismatch
			}
			inUse[p.Number] = true
		}
		var err error
		if replaced, err = s.putObjectTx(tx, obj, cond); err != nil {
			return err
		}
		all, err := dropUploadTx(tx, bucket, key, id)
		if err != nil {
			return err
		}
		unused = nil
		for _, p := range all {
			if !inUse[p.Number] {
				unused = append(unused, p)
			}
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return replaced, unused, nil
}

// AbortUpload implements Store.
func (s *Bolt) AbortUpload(bucket, key, id string) ([]Part, error) {
	var parts []Part
	err := s.update(func(tx *Tx) error {
		if _, err := getUploadTx(tx, bucket, key, id); err != nil {
			return err
		}
		var err error
		parts, err = dropUploadTx(tx, bucket, key, id)
		return err
	})
	return parts, err
}

// ListUploads implements Store.
func (s *Bolt) ListUploads(bucket string, opts UploadListOptions) (UploadListResult, error) {
	var res UploadListResult
	err := s.view(func(tx *Tx) error {
		ub, err := uploadBucket(tx, bucket)
		if err != nil {
			return err
		}
		if opts.MaxUploads <= 0 {
			return nil
		}
		c := ub.Cursor()
		start := []byte(opts.Prefix)
		if opts.KeyMarker != "" && opts.KeyMarker >= opts.Prefix {
			if opts.UploadIDMarker != "" {
				start = uploadKey(opts.KeyMarker, opts.UploadIDMarker)
			} else {
				start = []byte(opts.KeyMarker + "\x01")
			}
		}
		count := 0
		lastCP := ""
		for k, v := c.Seek(start); k != nil; k, v = c.Next() {
			i := bytes.IndexByte(k, 0)
			if i < 0 {
				continue
			}
			key, uid := string(k[:i]), string(k[i+1:])
			if !strings.HasPrefix(key, opts.Prefix) {
				break
			}
			if opts.KeyMarker != "" {
				if key < opts.KeyMarker || (key == opts.KeyMarker && (opts.UploadIDMarker == "" || uid <= opts.UploadIDMarker)) {
					continue
				}
			}
			if opts.Delimiter != "" {
				rest := key[len(opts.Prefix):]
				if j := strings.Index(rest, opts.Delimiter); j >= 0 {
					cp := opts.Prefix + rest[:j+len(opts.Delimiter)]
					if cp == lastCP || (opts.KeyMarker != "" && cp <= opts.KeyMarker) {
						continue
					}
					if count == opts.MaxUploads {
						res.Truncated = true
						break
					}
					res.CommonPrefixes = append(res.CommonPrefixes, cp)
					lastCP = cp
					res.NextKeyMarker, res.NextIDMarker = cp, ""
					count++
					continue
				}
			}
			if count == opts.MaxUploads {
				res.Truncated = true
				break
			}
			var u Upload
			if err := json.Unmarshal(v, &u); err != nil {
				return err
			}
			res.Uploads = append(res.Uploads, u)
			res.NextKeyMarker, res.NextIDMarker = key, uid
			count++
		}
		return nil
	})
	return res, err
}

// CreateUser implements Store.
func (s *Bolt) CreateUser(u User) error {
	return s.update(func(tx *Tx) error {
		ub := tx.Bucket(bkUsers)
		if ub.Get([]byte(u.AccessKey)) != nil {
			return ErrUserExists
		}
		return put(ub, []byte(u.AccessKey), u)
	})
}

// GetUser implements Store.
func (s *Bolt) GetUser(ak string) (User, error) {
	var out User
	err := s.view(func(tx *Tx) error {
		u, err := get[User](tx.Bucket(bkUsers), []byte(ak))
		if err != nil {
			return err
		}
		if u == nil {
			return ErrUserNotFound
		}
		out = *u
		return nil
	})
	return out, err
}

// ListUsers implements Store.
func (s *Bolt) ListUsers() ([]User, error) {
	var out []User
	err := s.view(func(tx *Tx) error {
		return tx.Bucket(bkUsers).ForEach(func(_, v []byte) error {
			var u User
			if err := json.Unmarshal(v, &u); err != nil {
				return err
			}
			out = append(out, u)
			return nil
		})
	})
	return out, err
}

// DeleteUser implements Store.
func (s *Bolt) DeleteUser(ak string) error {
	return s.update(func(tx *Tx) error {
		ub := tx.Bucket(bkUsers)
		if ub.Get([]byte(ak)) == nil {
			return ErrUserNotFound
		}
		return ub.Delete([]byte(ak))
	})
}
