package meta

import (
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/gsoultan/gio/engine"
	bolt "go.etcd.io/bbolt"
)

func openTest(t *testing.T) *Bolt {
	t.Helper()
	s, err := OpenBolt(filepath.Join(t.TempDir(), "meta.db"), true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if err := s.CreateBucket(Bucket{Name: "b", Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	return s
}

func putKeys(t *testing.T, s *Bolt, keys ...string) {
	t.Helper()
	for _, k := range keys {
		if _, err := s.PutObject(&Object{Bucket: "b", Key: k}, nil); err != nil {
			t.Fatal(err)
		}
	}
}

func keysOf(r ListResult) []string {
	var out []string
	for _, o := range r.Objects {
		out = append(out, o.Key)
	}
	return out
}

func TestBucketLifecycle(t *testing.T) {
	s := openTest(t)
	if err := s.CreateBucket(Bucket{Name: "b"}); !errors.Is(err, ErrBucketExists) {
		t.Fatalf("dup create: %v", err)
	}
	putKeys(t, s, "x")
	if _, err := s.DeleteBucket("b"); !errors.Is(err, ErrBucketNotEmpty) {
		t.Fatalf("delete non-empty: %v", err)
	}
	if _, err := s.DeleteObject("b", "x", "", nil, DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateUpload(Upload{Bucket: "b", Key: "pending", ID: "u9"}); err != nil {
		t.Fatal(err)
	}
	s.PutPart("b", "pending", "u9", Part{Number: 1, Blob: engine.NewBlobID()})
	abandoned, err := s.DeleteBucket("b")
	if err != nil || len(abandoned) != 1 {
		t.Fatalf("delete with pending upload: %v %v", abandoned, err)
	}
	if _, err := s.GetBucket("b"); !errors.Is(err, ErrBucketNotFound) {
		t.Fatalf("get deleted: %v", err)
	}
}

func TestListDelimiterAndPaging(t *testing.T) {
	s := openTest(t)
	putKeys(t, s, "a.txt", "dir/1", "dir/2", "dir/sub/3", "e.txt", "photos/2024/a.jpg", "photos/2025/b.jpg")

	r, err := s.ListObjects("b", ListOptions{Delimiter: "/", MaxKeys: 1000})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := keysOf(r), []string{"a.txt", "e.txt"}; !reflect.DeepEqual(got, want) {
		t.Errorf("keys %v want %v", got, want)
	}
	if want := []string{"dir/", "photos/"}; !reflect.DeepEqual(r.CommonPrefixes, want) {
		t.Errorf("prefixes %v want %v", r.CommonPrefixes, want)
	}

	r, _ = s.ListObjects("b", ListOptions{Prefix: "dir/", Delimiter: "/", MaxKeys: 1000})
	if got := keysOf(r); !reflect.DeepEqual(got, []string{"dir/1", "dir/2"}) || !reflect.DeepEqual(r.CommonPrefixes, []string{"dir/sub/"}) {
		t.Errorf("dir/ listing: %v %v", got, r.CommonPrefixes)
	}

	// Page through everything two entries at a time with a delimiter.
	var seen []string
	after := ""
	for i := 0; i < 10; i++ {
		r, err := s.ListObjects("b", ListOptions{Delimiter: "/", After: after, MaxKeys: 2})
		if err != nil {
			t.Fatal(err)
		}
		seen = append(seen, keysOf(r)...)
		seen = append(seen, r.CommonPrefixes...)
		if !r.Truncated {
			break
		}
		after = r.Last
	}
	want := []string{"a.txt", "dir/", "e.txt", "photos/"}
	got := map[string]bool{}
	for _, k := range seen {
		if got[k] {
			t.Fatalf("duplicate %q in pages %v", k, seen)
		}
		got[k] = true
	}
	for _, k := range want {
		if !got[k] {
			t.Fatalf("missing %q in pages %v", k, seen)
		}
	}
	if len(seen) != len(want) {
		t.Fatalf("pages %v want %v", seen, want)
	}
}

func TestPreconditionAborts(t *testing.T) {
	s := openTest(t)
	putKeys(t, s, "k")
	errExists := errors.New("exists")
	_, err := s.PutObject(&Object{Bucket: "b", Key: "k", ETag: "new"}, func(cur *Object) error {
		if cur != nil {
			return errExists
		}
		return nil
	})
	if !errors.Is(err, errExists) {
		t.Fatalf("got %v", err)
	}
	o, _ := s.GetObject("b", "k", "")
	if o.ETag == "new" {
		t.Fatal("write went through despite failed precondition")
	}
}

func TestMultipartComplete(t *testing.T) {
	s := openTest(t)
	u := Upload{Bucket: "b", Key: "big", ID: "u1"}
	if err := s.CreateUpload(u); err != nil {
		t.Fatal(err)
	}
	p1 := Part{Number: 1, Blob: engine.NewBlobID(), Size: 5}
	p2 := Part{Number: 2, Blob: engine.NewBlobID(), Size: 3}
	p3 := Part{Number: 3, Blob: engine.NewBlobID(), Size: 1}
	for _, p := range []Part{p1, p2, p3} {
		if _, err := s.PutPart("b", "big", "u1", p); err != nil {
			t.Fatal(err)
		}
	}
	// Replace part 2; the old blob is returned for cleanup.
	p2b := Part{Number: 2, Blob: engine.NewBlobID(), Size: 4}
	old, err := s.PutPart("b", "big", "u1", p2b)
	if err != nil || old == nil || old.Blob != p2.Blob {
		t.Fatalf("replace part: %v %v", old, err)
	}
	// Completing with the stale part 2 must fail.
	if _, _, err := s.CompleteUpload("b", "big", "u1", []Part{p1, p2}, &Object{Bucket: "b", Key: "big"}, nil); !errors.Is(err, ErrPartMismatch) {
		t.Fatalf("stale part: %v", err)
	}
	ups, err := s.ListUploads("b", UploadListOptions{MaxUploads: 10})
	if err != nil || len(ups.Uploads) != 1 {
		t.Fatalf("list uploads: %+v %v", ups, err)
	}
	_, unused, err := s.CompleteUpload("b", "big", "u1", []Part{p1, p2b}, &Object{Bucket: "b", Key: "big", Size: 9}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(unused) != 1 || unused[0].Number != 3 {
		t.Fatalf("unused = %+v", unused)
	}
	if _, err := s.GetUpload("b", "big", "u1"); !errors.Is(err, ErrUploadNotFound) {
		t.Fatalf("upload still there: %v", err)
	}
	if o, err := s.GetObject("b", "big", ""); err != nil || o.Size != 9 {
		t.Fatalf("object: %+v %v", o, err)
	}
}

func versionIDs(r VersionListResult) []string {
	var out []string
	for _, o := range r.Versions {
		tag := o.Key + "@" + o.VersionID
		if o.DeleteMarker {
			tag += "(dm)"
		}
		if o.IsLatest {
			tag += "*"
		}
		out = append(out, tag)
	}
	return out
}

func TestVersioning(t *testing.T) {
	s := openTest(t)
	// Unversioned: overwrite replaces the null version.
	put := func(key, etag string) *Object {
		t.Helper()
		o := &Object{Bucket: "b", Key: key, ETag: etag, Segments: []Segment{{Blob: engine.NewBlobID()}}}
		if _, err := s.PutObject(o, nil); err != nil {
			t.Fatal(err)
		}
		return o
	}
	first := put("k", "1")
	if first.VersionID != NullVersion {
		t.Fatalf("unversioned version id %q", first.VersionID)
	}
	if replaced, _ := s.PutObject(&Object{Bucket: "b", Key: "k", ETag: "2"}, nil); replaced == nil || replaced.ETag != "1" {
		t.Fatalf("overwrite should replace null version, got %+v", replaced)
	}

	if err := s.UpdateBucket("b", func(b *Bucket) error { b.Versioning = VersioningEnabled; return nil }); err != nil {
		t.Fatal(err)
	}
	v3 := put("k", "3")
	v4 := put("k", "4")
	if v3.VersionID == NullVersion || v3.VersionID == v4.VersionID || v4.VersionID >= v3.VersionID {
		t.Fatalf("version ids %q %q", v3.VersionID, v4.VersionID)
	}
	if o, _ := s.GetObject("b", "k", ""); o.ETag != "4" {
		t.Fatalf("latest = %q", o.ETag)
	}
	if o, err := s.GetObject("b", "k", v3.VersionID); err != nil || o.ETag != "3" || o.IsLatest {
		t.Fatalf("get v3: %+v %v", o, err)
	}
	if o, err := s.GetObject("b", "k", NullVersion); err != nil || o.ETag != "2" {
		t.Fatalf("get null: %+v %v", o, err)
	}

	// Delete without a version adds a marker and hides the key.
	res, err := s.DeleteObject("b", "k", "", nil, DeleteOptions{})
	if err != nil || res.Marker == nil || res.Removed != nil {
		t.Fatalf("delete: %+v %v", res, err)
	}
	var dm *DeleteMarkerError
	if _, err := s.GetObject("b", "k", ""); !errors.As(err, &dm) || !errors.Is(err, ErrObjectNotFound) {
		t.Fatalf("get after delete: %v", err)
	}
	if l, _ := s.ListObjects("b", ListOptions{MaxKeys: 10}); len(l.Objects) != 0 {
		t.Fatalf("listed hidden key: %v", keysOf(l))
	}
	vl, err := s.ListVersions("b", VersionListOptions{MaxKeys: 10})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"k@" + res.Marker.VersionID + "(dm)*", "k@" + v4.VersionID, "k@" + v3.VersionID, "k@null"}
	if got := versionIDs(vl); !reflect.DeepEqual(got, want) {
		t.Fatalf("versions %v want %v", got, want)
	}

	// Removing the marker brings v4 back.
	if res2, err := s.DeleteObject("b", "k", res.Marker.VersionID, nil, DeleteOptions{}); err != nil || !res2.Removed.DeleteMarker {
		t.Fatalf("remove marker: %+v %v", res2, err)
	}
	if o, _ := s.GetObject("b", "k", ""); o.ETag != "4" {
		t.Fatalf("after marker removal latest = %q", o.ETag)
	}
	// Removing the latest version promotes the next one.
	if _, err := s.DeleteObject("b", "k", v4.VersionID, nil, DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if o, _ := s.GetObject("b", "k", ""); o.ETag != "3" {
		t.Fatalf("after v4 removal latest = %q", o.ETag)
	}

	// Paging one version at a time visits each exactly once.
	put("j", "j1")
	var seen []string
	opts := VersionListOptions{MaxKeys: 1}
	for i := 0; i < 10; i++ {
		r, err := s.ListVersions("b", opts)
		if err != nil {
			t.Fatal(err)
		}
		seen = append(seen, versionIDs(r)...)
		if !r.Truncated {
			break
		}
		opts.KeyMarker, opts.VersionIDMarker = r.NextKeyMarker, r.NextVersionIDMarker
	}
	if len(seen) != 3 {
		t.Fatalf("paged versions %v", seen)
	}

	// Suspended: writes replace the null version and deletes add a null marker.
	s.UpdateBucket("b", func(b *Bucket) error { b.Versioning = VersioningSuspended; return nil })
	if replaced, _ := s.PutObject(&Object{Bucket: "b", Key: "k", ETag: "5"}, nil); replaced == nil || replaced.ETag != "2" {
		t.Fatalf("suspended put should replace old null version, got %+v", replaced)
	}
	res, _ = s.DeleteObject("b", "k", "", nil, DeleteOptions{})
	if res.Marker == nil || res.Marker.VersionID != NullVersion || res.Removed == nil || res.Removed.ETag != "5" {
		t.Fatalf("suspended delete: %+v", res)
	}
	if _, err := s.DeleteBucket("b"); !errors.Is(err, ErrBucketNotEmpty) {
		t.Fatalf("delete bucket with versions: %v", err)
	}
	if _, err := s.GetObject("b", "k", "zz"); !errors.Is(err, ErrInvalidVersion) {
		t.Fatalf("bad version id: %v", err)
	}
}

func TestMigrateSchema1(t *testing.T) {
	path := filepath.Join(t.TempDir(), "meta.db")
	s, err := OpenBolt(path, true)
	if err != nil {
		t.Fatal(err)
	}
	s.CreateBucket(Bucket{Name: "b"})
	s.PutObject(&Object{Bucket: "b", Key: "old", ETag: "e"}, nil)
	// Rewind to the phase 1 layout: no versions bucket, no schema record.
	s.db.Update(func(tx *bolt.Tx) error {
		tx.DeleteBucket(bkVersions)
		tx.CreateBucket(bkVersions)
		return tx.Bucket(bkSys).Delete(keySchema)
	})
	s.Close()

	s, err = OpenBolt(path, true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	o, err := s.GetObject("b", "old", NullVersion)
	if err != nil || o.ETag != "e" {
		t.Fatalf("migrated object: %+v %v", o, err)
	}
	if _, err := s.DeleteObject("b", "old", "", nil, DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeleteBucket("b"); err != nil {
		t.Fatalf("delete migrated bucket: %v", err)
	}
}
