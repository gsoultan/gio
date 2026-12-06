package meta

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"
)

// Bolt is a single-node Store backed by bbolt, an embedded ordered B+tree.
//
// Layout:
//
//	buckets/<name>                  -> Bucket
//	objects/<bucket>/<key>          -> Object
//	uploads/<bucket>/<key>\x00<id>  -> Upload
//	parts/<uploadID>/<uint16 part>  -> Part
//
// Keys are sorted bytewise, which is the order S3 lists keys in.
type Bolt struct {
	db *bolt.DB
}

var (
	bkBuckets = []byte("buckets")
	bkObjects = []byte("objects")
	bkUploads = []byte("uploads")
	bkParts   = []byte("parts")
)

// OpenBolt opens or creates the metadata database at path.
func OpenBolt(path string, noSync bool) (*Bolt, error) {
	db, err := bolt.Open(path, 0o600, &bolt.Options{Timeout: 2 * time.Second, NoSync: noSync})
	if err != nil {
		return nil, err
	}
	err = db.Update(func(tx *bolt.Tx) error {
		for _, b := range [][]byte{bkBuckets, bkObjects, bkUploads, bkParts} {
			if _, err := tx.CreateBucketIfNotExists(b); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		db.Close()
		return nil, err
	}
	return &Bolt{db: db}, nil
}

// Close implements Store.
func (s *Bolt) Close() error { return s.db.Close() }

func put(b *bolt.Bucket, k []byte, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return b.Put(k, data)
}

func get[T any](b *bolt.Bucket, k []byte) (*T, error) {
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
func objBucket(tx *bolt.Tx, bucket string) (*bolt.Bucket, error) {
	b := tx.Bucket(bkObjects).Bucket([]byte(bucket))
	if b == nil {
		return nil, ErrBucketNotFound
	}
	return b, nil
}

func uploadBucket(tx *bolt.Tx, bucket string) (*bolt.Bucket, error) {
	b := tx.Bucket(bkUploads).Bucket([]byte(bucket))
	if b == nil {
		return nil, ErrBucketNotFound
	}
	return b, nil
}

func uploadKey(key, id string) []byte { return []byte(key + "\x00" + id) }

func partKey(n int) []byte {
	var k [2]byte
	binary.BigEndian.PutUint16(k[:], uint16(n))
	return k[:]
}

// CreateBucket implements Store.
func (s *Bolt) CreateBucket(bk Bucket) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		bb := tx.Bucket(bkBuckets)
		if bb.Get([]byte(bk.Name)) != nil {
			return ErrBucketExists
		}
		if _, err := tx.Bucket(bkObjects).CreateBucket([]byte(bk.Name)); err != nil {
			return err
		}
		if _, err := tx.Bucket(bkUploads).CreateBucket([]byte(bk.Name)); err != nil {
			return err
		}
		return put(bb, []byte(bk.Name), bk)
	})
}

// GetBucket implements Store.
func (s *Bolt) GetBucket(name string) (Bucket, error) {
	var out Bucket
	err := s.db.View(func(tx *bolt.Tx) error {
		b, err := get[Bucket](tx.Bucket(bkBuckets), []byte(name))
		if err != nil {
			return err
		}
		if b == nil {
			return ErrBucketNotFound
		}
		out = *b
		return nil
	})
	return out, err
}

// ListBuckets implements Store.
func (s *Bolt) ListBuckets() ([]Bucket, error) {
	var out []Bucket
	err := s.db.View(func(tx *bolt.Tx) error {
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

// DeleteBucket implements Store.
func (s *Bolt) DeleteBucket(name string) ([]Part, error) {
	var abandoned []Part
	err := s.db.Update(func(tx *bolt.Tx) error {
		if tx.Bucket(bkBuckets).Get([]byte(name)) == nil {
			return ErrBucketNotFound
		}
		ob, err := objBucket(tx, name)
		if err != nil {
			return err
		}
		ub, err := uploadBucket(tx, name)
		if err != nil {
			return err
		}
		if k, _ := ob.Cursor().First(); k != nil {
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
		if err := tx.Bucket(bkObjects).DeleteBucket([]byte(name)); err != nil {
			return err
		}
		if err := tx.Bucket(bkUploads).DeleteBucket([]byte(name)); err != nil {
			return err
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

// GetObject implements Store.
func (s *Bolt) GetObject(bucket, key string) (Object, error) {
	var out Object
	err := s.db.View(func(tx *bolt.Tx) error {
		ob, err := objBucket(tx, bucket)
		if err != nil {
			return err
		}
		v := ob.Get([]byte(key))
		if v == nil {
			return ErrObjectNotFound
		}
		out, err = decodeObject(bucket, []byte(key), v)
		return err
	})
	return out, err
}

func currentObject(ob *bolt.Bucket, bucket, key string) (*Object, error) {
	v := ob.Get([]byte(key))
	if v == nil {
		return nil, nil
	}
	o, err := decodeObject(bucket, []byte(key), v)
	if err != nil {
		return nil, err
	}
	return &o, nil
}

func putObjectTx(tx *bolt.Tx, obj Object, cond Precondition) (*Object, error) {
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
	return cur, put(ob, []byte(obj.Key), obj)
}

// PutObject implements Store.
func (s *Bolt) PutObject(obj Object, cond Precondition) (*Object, error) {
	var replaced *Object
	err := s.db.Update(func(tx *bolt.Tx) error {
		var err error
		replaced, err = putObjectTx(tx, obj, cond)
		return err
	})
	return replaced, err
}

// DeleteObject implements Store.
func (s *Bolt) DeleteObject(bucket, key string, cond Precondition) (*Object, error) {
	var deleted *Object
	err := s.db.Update(func(tx *bolt.Tx) error {
		ob, err := objBucket(tx, bucket)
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
		if cur == nil {
			return nil
		}
		deleted = cur
		return ob.Delete([]byte(key))
	})
	return deleted, err
}

// UpdateObject implements Store.
func (s *Bolt) UpdateObject(bucket, key string, fn func(o *Object) error) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		ob, err := objBucket(tx, bucket)
		if err != nil {
			return err
		}
		cur, err := currentObject(ob, bucket, key)
		if err != nil {
			return err
		}
		if cur == nil {
			return ErrObjectNotFound
		}
		if err := fn(cur); err != nil {
			return err
		}
		return put(ob, []byte(key), cur)
	})
}

// afterPrefix returns the smallest key greater than every key that starts
// with p. S3 keys are UTF-8, so they never contain 0xff.
func afterPrefix(p string) []byte { return []byte(p + "\xff") }

// ListObjects implements Store.
func (s *Bolt) ListObjects(bucket string, opts ListOptions) (ListResult, error) {
	var res ListResult
	if opts.MaxKeys <= 0 {
		return res, s.db.View(func(tx *bolt.Tx) error { _, err := objBucket(tx, bucket); return err })
	}
	err := s.db.View(func(tx *bolt.Tx) error {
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

// CreateUpload implements Store.
func (s *Bolt) CreateUpload(u Upload) error {
	return s.db.Update(func(tx *bolt.Tx) error {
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

func getUploadTx(tx *bolt.Tx, bucket, key, id string) (*Upload, error) {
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
	err := s.db.View(func(tx *bolt.Tx) error {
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
	err := s.db.Update(func(tx *bolt.Tx) error {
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

func allParts(pb *bolt.Bucket) ([]Part, error) {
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
	err := s.db.View(func(tx *bolt.Tx) error {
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

func dropUploadTx(tx *bolt.Tx, bucket, key, id string) ([]Part, error) {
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
func (s *Bolt) CompleteUpload(bucket, key, id string, used []Part, obj Object, cond Precondition) (*Object, []Part, error) {
	var replaced *Object
	var unused []Part
	err := s.db.Update(func(tx *bolt.Tx) error {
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
		if replaced, err = putObjectTx(tx, obj, cond); err != nil {
			return err
		}
		all, err := dropUploadTx(tx, bucket, key, id)
		if err != nil {
			return err
		}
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
	err := s.db.Update(func(tx *bolt.Tx) error {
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
	err := s.db.View(func(tx *bolt.Tx) error {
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
