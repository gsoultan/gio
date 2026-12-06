package engine

import (
	"bytes"
	"context"
	"crypto/md5"
	"errors"
	"io"
	"testing"
)

func testEngine(t *testing.T, e Engine) {
	ctx := context.Background()
	data := []byte("hello, gio engine")
	id := NewBlobID()

	info, err := e.Put(ctx, id, bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if info.Size != int64(len(data)) || info.MD5 != md5.Sum(data) {
		t.Fatalf("bad info %+v", info)
	}

	cases := []struct {
		off, n int64
		want   string
	}{
		{0, -1, "hello, gio engine"},
		{7, 3, "gio"},
		{7, -1, "gio engine"},
		{11, 100, "engine"},
	}
	for _, c := range cases {
		rc, err := e.Get(ctx, id, c.off, c.n)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(rc)
		rc.Close()
		if string(got) != c.want {
			t.Errorf("Get(%d,%d) = %q, want %q", c.off, c.n, got, c.want)
		}
	}

	st, err := e.Stat(ctx, id)
	if err != nil || st != info {
		t.Fatalf("Stat = %+v, %v", st, err)
	}
	if err := e.Delete(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Get(ctx, id, 0, -1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get after delete: %v", err)
	}
	if err := e.Delete(ctx, id); err != nil {
		t.Fatalf("double delete: %v", err)
	}
}

func TestMem(t *testing.T) { testEngine(t, NewMem()) }

func TestFS(t *testing.T) {
	f, err := NewFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	testEngine(t, f)
}

func TestFSFailedPutLeavesNothing(t *testing.T) {
	f, err := NewFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	id := NewBlobID()
	_, err = f.Put(context.Background(), id, io.MultiReader(bytes.NewReader([]byte("abc")), errReader{}))
	if err == nil {
		t.Fatal("expected error")
	}
	if _, err := f.Get(context.Background(), id, 0, -1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("partial blob visible: %v", err)
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("boom") }
