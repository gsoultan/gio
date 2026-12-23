// Command gio-golden writes the shard files and test vectors that the Rust
// engine is checked against. testdata/engine/README.md describes them.
//
//	go run ./cmd/gio-golden            # rewrites testdata/engine
//
// The output depends only on the code, so any change to it is a change of
// format.
package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha256"
	"flag"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gsoultan/gio/engine"
	"github.com/gsoultan/gio/engine/enginetest"
	"github.com/gsoultan/gio/engine/erasure"
	"github.com/gsoultan/gio/internal/nodeauth"
)

func main() {
	out := flag.String("out", "testdata/engine", "directory to write to")
	flag.Parse()
	if err := run(*out); err != nil {
		fmt.Fprintln(os.Stderr, "gio-golden:", err)
		os.Exit(1)
	}
}

func run(out string) error {
	golden, vectors := filepath.Join(out, "golden"), filepath.Join(out, "vectors")
	for _, d := range []string{golden, vectors} {
		// Files of blobs that are no longer listed must not stay behind.
		if err := os.RemoveAll(d); err != nil {
			return err
		}
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	if err := writeGolden(golden); err != nil {
		return err
	}
	for name, lines := range map[string]string{
		"hashes.txt": hashes(), "layout.txt": layouts(), "rank.txt": ranks(), "footer.txt": footers(), "auth.txt": auths(),
	} {
		if err := os.WriteFile(filepath.Join(vectors, name), []byte(lines), 0o644); err != nil {
			return err
		}
	}
	return nil
}

func blobID(seed uint64) engine.BlobID { return engine.BlobID(enginetest.Bytes(seed, 16)) }

func writeGolden(dir string) error {
	var index strings.Builder
	index.WriteString("# Written by cmd/gio-golden. ../README.md explains the format.\n")
	seed := uint64(100)
	add := func(data, parity int, block, small int64, size int, keep bool) error {
		seed++
		c := enginetest.NewCluster(data + parity)
		e := &erasure.Engine{T: c, P: c, Data: data, Parity: parity, BlockSize: block, SmallSize: small}
		id, content := blobID(seed), enginetest.Bytes(seed, size)
		info, err := e.Put(context.Background(), id, bytes.NewReader(content))
		if err != nil {
			return err
		}
		var all []byte
		var shards strings.Builder
		var f erasure.Footer
		rank := erasure.Rank(id, c.Active())
		for i := 0; i == 0 || i < f.Shards(); i++ {
			b := c.Shard(rank[i], id, i)
			if f, err = erasure.VerifyShard(bytes.NewReader(b), int64(len(b))); err != nil {
				return fmt.Errorf("shard %d of %d+%d, %d bytes: %w", i, data, parity, size, err)
			}
			fmt.Fprintf(&shards, "shard %d size=%d sha256=%x\n", i, len(b), sha256.Sum256(b))
			all = append(all, b...)
		}
		name := fmt.Sprintf("%d+%d-block%d-size%d", f.Data, f.Parity, block, size)
		file := "-"
		if keep {
			file = name + ".shards"
			if err := os.WriteFile(filepath.Join(dir, file), all, 0o644); err != nil {
				return err
			}
		}
		fmt.Fprintf(&index, "\nblob %s data=%d parity=%d block=%d seed=%d len=%d md5=%x file=%s\n%s",
			name, f.Data, f.Parity, block, seed, size, info.MD5, file, shards.String())
		return nil
	}
	for _, l := range []struct {
		data, parity int
		block        int64
	}{{1, 0, 4096}, {2, 1, 4096}, {4, 2, 4096}, {8, 4, 4096}, {3, 2, 1000}} {
		for _, size := range []int{2, 3, int(l.block) - 1, int(l.block), int(l.block) + 1, 2*int(l.block) + 1815} {
			// One byte is the smallest limit, so these are never mirrored.
			if err := add(l.data, l.parity, l.block, 1, size, true); err != nil {
				return err
			}
		}
	}
	// Small blobs are mirrored: every shard is a copy.
	for _, size := range []int{0, 1, 1000} {
		if err := add(2, 1, 4096, 1024, size, true); err != nil {
			return err
		}
	}
	// The sizes used in production.
	for _, size := range []int{128 << 10, 128<<10 + 1, 1 << 20, 3<<20 + 12345} {
		if err := add(4, 2, erasure.DefaultBlockSize, 0, size, false); err != nil {
			return err
		}
	}
	return os.WriteFile(filepath.Join(dir, "index.txt"), []byte(index.String()), 0o644)
}

func hashes() string {
	var b strings.Builder
	b.WriteString("# The HMAC key is the first key-len bytes made from seed+1.\n# seed len key-len crc32c md5 sha256 hmac-sha256\n")
	castagnoli := crc32.MakeTable(crc32.Castagnoli)
	line := func(seed uint64, n, keyLen int) {
		data := enginetest.Bytes(seed, n)
		mac := hmac.New(sha256.New, enginetest.Bytes(seed+1, keyLen))
		mac.Write(data)
		fmt.Fprintf(&b, "%d %d %d %08x %x %x %x\n", seed, n, keyLen,
			crc32.Checksum(data, castagnoli), md5.Sum(data), sha256.Sum256(data), mac.Sum(nil))
	}
	// Every length around the padding and block edges of both hashes.
	for n := 0; n <= 200; n++ {
		line(uint64(1000+n), n, n%150)
	}
	for _, n := range []int{1000, 4096, 65537, 1<<20 + 7} {
		line(uint64(1000+n), n, 32)
	}
	return b.String()
}

func layouts() string {
	var b strings.Builder
	b.WriteString("# want-data want-parity nodes small data parity quorum\n")
	for _, want := range [][2]int{{1, 0}, {2, 1}, {4, 2}, {8, 4}, {3, 2}, {1, 2}, {10, 4}} {
		e := &erasure.Engine{Data: want[0], Parity: want[1]}
		for n := 1; n <= 16; n++ {
			for _, small := range []bool{false, true} {
				k, m := e.Layout(n, small)
				fmt.Fprintf(&b, "%d %d %d %t %d %d %d\n", want[0], want[1], n, small, k, m, erasure.Quorum(k, m))
			}
		}
	}
	return b.String()
}

func ranks() string {
	var b strings.Builder
	b.WriteString("# blob-id nodes ranked-nodes\n")
	for i := range uint64(40) {
		id := blobID(2000 + i)
		var nodes []string
		for n := uint64(0); n <= i%12; n++ {
			nodes = append(nodes, fmt.Sprintf("n%d", n+1))
		}
		fmt.Fprintf(&b, "%s %s %s\n", id, strings.Join(nodes, ","), strings.Join(erasure.Rank(id, nodes), ","))
	}
	return b.String()
}

func footers() string {
	var b strings.Builder
	b.WriteString("# data parity index block size md5 file-size footer\n")
	for i, f := range []erasure.Footer{
		{Data: 1, Parity: 0, BlockSize: 1 << 20},
		{Data: 2, Parity: 1, Index: 2, BlockSize: 1 << 20, Size: 1},
		{Data: 4, Parity: 2, Index: 5, BlockSize: 1 << 20, Size: 1 << 20},
		{Data: 8, Parity: 4, Index: 11, BlockSize: 1000, Size: 123456789},
		{Data: 3, Parity: 2, Index: 1, BlockSize: 1 << 20, Size: 5 << 40},
		{Data: 200, Parity: 55, Index: 254, BlockSize: 7, Size: 1000},
	} {
		f.MD5 = md5.Sum(enginetest.Bytes(uint64(3000+i), 10))
		fmt.Fprintf(&b, "%d %d %d %d %d %x %d %x\n", f.Data, f.Parity, f.Index, f.BlockSize, f.Size, f.MD5, f.FileSize(), f.Marshal())
	}
	return b.String()
}

func auths() string {
	var b strings.Builder
	b.WriteString("# secret method path time header\n")
	for i, method := range []string{"PUT", "GET", "HEAD", "DELETE"} {
		secret := fmt.Sprintf("%x", enginetest.Bytes(uint64(4000+i), 16+16*i))
		path := "/_gio/v1/blob/" + blobID(uint64(4100+i)).String()
		at := time.Unix(1_700_000_000+int64(i), 0)
		fmt.Fprintf(&b, "%s %s %s %d %s\n", secret, method, path, at.Unix(), nodeauth.Sign(secret, method, path, at))
	}
	return b.String()
}
