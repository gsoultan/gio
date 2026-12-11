package meta

import (
	"bytes"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/gsoultan/gio/engine"
)

// fanout applies every write to the leader and its followers in order, as
// a replicated log would.
type fanout struct{ stores []*Bolt }

func (f *fanout) Apply(ops []byte) error {
	for _, s := range f.stores {
		if err := s.ApplyOps(ops); err != nil {
			return err
		}
	}
	return nil
}

func dump(t *testing.T, s *Bolt) []byte {
	t.Helper()
	var out bytes.Buffer
	for _, name := range []string{"b"} {
		objs, err := s.ListVersions(name, VersionListOptions{MaxKeys: 1000})
		if err != nil {
			t.Fatal(err)
		}
		for _, o := range objs.Versions {
			out.WriteString(o.Key + "/" + o.VersionID + "/" + o.ETag + "\n")
		}
	}
	ch, err := s.Changes(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range ch {
		out.WriteString(c.Event + " " + c.Key + " " + c.VersionID + "\n")
	}
	return out.Bytes()
}

func TestReplicatedWrites(t *testing.T) {
	dir := t.TempDir()
	leader, err := OpenBolt(filepath.Join(dir, "a.db"), true)
	if err != nil {
		t.Fatal(err)
	}
	defer leader.Close()
	follower, err := OpenBolt(filepath.Join(dir, "b.db"), true)
	if err != nil {
		t.Fatal(err)
	}
	defer follower.Close()
	leader.SetReplicator(&fanout{stores: []*Bolt{leader, follower}})

	if err := leader.CreateBucket(Bucket{Name: "b", Owner: "o", Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := leader.UpdateBucket("b", func(b *Bucket) error { b.Versioning = VersioningEnabled; return nil }); err != nil {
		t.Fatal(err)
	}
	for i, k := range []string{"x", "y", "x"} {
		o := &Object{Bucket: "b", Key: k, ETag: string(rune('a' + i)), Modified: time.Now(),
			Segments: []Segment{{Blob: engine.NewBlobID(), Size: 1}}}
		if _, err := leader.PutObject(o, nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := leader.DeleteObject("b", "y", "", nil, DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := leader.CreateUpload(Upload{Bucket: "b", Key: "m", ID: "u1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := leader.PutPart("b", "m", "u1", Part{Number: 1, Blob: engine.NewBlobID()}); err != nil {
		t.Fatal(err)
	}
	if _, err := leader.AbortUpload("b", "m", "u1"); err != nil {
		t.Fatal(err)
	}
	// A failed write must not reach the follower.
	if _, err := leader.PutObject(&Object{Bucket: "b", Key: "x"}, func(*Object) error { return errors.New("no") }); err == nil {
		t.Fatal("precondition ignored")
	}
	if a, b := dump(t, leader), dump(t, follower); !bytes.Equal(a, b) || len(a) == 0 {
		t.Fatalf("stores differ:\n%s\n---\n%s", a, b)
	}
	ch, _ := follower.Changes(0, 0)
	if len(ch) != 4 || ch[3].Event != EventDeleteMarker {
		t.Fatalf("change log %+v", ch)
	}
	if n, err := leader.TrimChanges(ch[1].Seq); err != nil || n != 2 {
		t.Fatalf("trim %d %v", n, err)
	}
	if rest, _ := follower.Changes(0, 0); len(rest) != 2 || rest[0].Seq != ch[2].Seq {
		t.Fatalf("after trim %+v", rest)
	}

	// A new node catches up from a snapshot.
	var snap bytes.Buffer
	if err := leader.Snapshot(&snap); err != nil {
		t.Fatal(err)
	}
	fresh, err := OpenBolt(filepath.Join(dir, "c.db"), true)
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	if err := fresh.Restore(&snap, dir); err != nil {
		t.Fatal(err)
	}
	if a, b := dump(t, leader), dump(t, fresh); !bytes.Equal(a, b) {
		t.Fatalf("restored store differs:\n%s\n---\n%s", a, b)
	}
	blobs := 0
	if err := fresh.ForEachBlob(func(engine.BlobID) error { blobs++; return nil }); err != nil || blobs != 3 {
		t.Fatalf("blobs %d %v", blobs, err)
	}
}
