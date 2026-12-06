package meta

import (
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/gsoultan/gio/engine"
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
		if _, err := s.PutObject(Object{Bucket: "b", Key: k}, nil); err != nil {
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
	if _, err := s.DeleteObject("b", "x", nil); err != nil {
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
	_, err := s.PutObject(Object{Bucket: "b", Key: "k", ETag: "new"}, func(cur *Object) error {
		if cur != nil {
			return errExists
		}
		return nil
	})
	if !errors.Is(err, errExists) {
		t.Fatalf("got %v", err)
	}
	o, _ := s.GetObject("b", "k")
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
	if _, _, err := s.CompleteUpload("b", "big", "u1", []Part{p1, p2}, Object{Bucket: "b", Key: "big"}, nil); !errors.Is(err, ErrPartMismatch) {
		t.Fatalf("stale part: %v", err)
	}
	ups, err := s.ListUploads("b", UploadListOptions{MaxUploads: 10})
	if err != nil || len(ups.Uploads) != 1 {
		t.Fatalf("list uploads: %+v %v", ups, err)
	}
	_, unused, err := s.CompleteUpload("b", "big", "u1", []Part{p1, p2b}, Object{Bucket: "b", Key: "big", Size: 9}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(unused) != 1 || unused[0].Number != 3 {
		t.Fatalf("unused = %+v", unused)
	}
	if _, err := s.GetUpload("b", "big", "u1"); !errors.Is(err, ErrUploadNotFound) {
		t.Fatalf("upload still there: %v", err)
	}
	if o, err := s.GetObject("b", "big"); err != nil || o.Size != 9 {
		t.Fatalf("object: %+v %v", o, err)
	}
}
