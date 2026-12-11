// Package erasure is a gio engine that spreads every blob over the nodes of
// a cluster with Reed-Solomon erasure coding, so a blob survives the loss
// of as many nodes as it has parity shards.
//
// A blob is cut into blocks (1 MiB by default). Each block is split into k
// data shards and m parity shards are computed from them; shard i of every
// block goes to the same node, appended to that node's shard file for the
// blob. Every shard chunk carries a CRC-32C, so silent corruption (bitrot)
// is detected on read and repaired from the other shards. Small blobs are
// mirrored instead: k = 1, and every parity shard is a full copy.
//
// A shard file is:
//
//	chunk 0 | chunk 1 | ... | footer
//	chunk = crc32c(4 bytes, big endian) | shard bytes
//
// Every chunk but the last holds ceil(BlockSize/k) shard bytes. The
// 64-byte footer records the layout, the blob size and its MD5, so any one
// shard describes the whole blob.
package erasure

import (
	"encoding/binary"
	"errors"
	"hash/crc32"
)

const (
	// FooterSize is the size of the footer at the end of a shard file.
	FooterSize = 64
	// DefaultBlockSize is the size of the blocks a blob is coded in.
	DefaultBlockSize = 1 << 20
	crcSize          = 4
	formatVersion    = 1
	magic            = "GIOS"
)

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// ErrCorrupt is returned for a shard whose bytes or footer do not check out.
var ErrCorrupt = errors.New("erasure: shard is corrupt")

// Footer describes a blob's layout. Every shard file ends with one.
type Footer struct {
	Data, Parity int
	BlockSize    int64
	Size         int64
	MD5          [16]byte
	// Index is the shard this footer belongs to.
	Index int
}

// Shards returns k+m.
func (f Footer) Shards() int { return f.Data + f.Parity }

// Blocks returns the number of blocks in the blob.
func (f Footer) Blocks() int64 {
	if f.Size == 0 {
		return 0
	}
	return (f.Size + f.BlockSize - 1) / f.BlockSize
}

// BlockLen returns the plaintext length of block b.
func (f Footer) BlockLen(b int64) int64 {
	return min(f.BlockSize, f.Size-b*f.BlockSize)
}

// ShardLen returns the length of each shard of block b.
func (f Footer) ShardLen(b int64) int64 {
	return (f.BlockLen(b) + int64(f.Data) - 1) / int64(f.Data)
}

// ChunkOffset returns where block b's chunk starts in a shard file.
func (f Footer) ChunkOffset(b int64) int64 {
	full := (f.BlockSize + int64(f.Data) - 1) / int64(f.Data)
	return b * (crcSize + full)
}

// FileSize returns the size of a complete shard file.
func (f Footer) FileSize() int64 {
	n := f.Blocks()
	if n == 0 {
		return FooterSize
	}
	return f.ChunkOffset(n-1) + crcSize + f.ShardLen(n-1) + FooterSize
}

// Marshal encodes the footer.
func (f Footer) Marshal() []byte {
	b := make([]byte, FooterSize)
	copy(b, magic)
	b[4] = formatVersion
	b[5] = byte(f.Data)
	b[6] = byte(f.Parity)
	b[7] = byte(f.Index)
	binary.BigEndian.PutUint64(b[8:], uint64(f.BlockSize))
	binary.BigEndian.PutUint64(b[16:], uint64(f.Size))
	copy(b[24:40], f.MD5[:])
	binary.BigEndian.PutUint32(b[FooterSize-4:], crc32.Checksum(b[:FooterSize-4], castagnoli))
	return b
}

// ParseFooter decodes and checks a footer.
func ParseFooter(b []byte) (Footer, error) {
	var f Footer
	if len(b) != FooterSize || string(b[:4]) != magic || b[4] != formatVersion {
		return f, ErrCorrupt
	}
	if crc32.Checksum(b[:FooterSize-4], castagnoli) != binary.BigEndian.Uint32(b[FooterSize-4:]) {
		return f, ErrCorrupt
	}
	f.Data, f.Parity, f.Index = int(b[5]), int(b[6]), int(b[7])
	f.BlockSize = int64(binary.BigEndian.Uint64(b[8:]))
	f.Size = int64(binary.BigEndian.Uint64(b[16:]))
	copy(f.MD5[:], b[24:40])
	if f.Data < 1 || f.Index >= f.Shards() || f.BlockSize <= 0 || f.Size < 0 {
		return f, ErrCorrupt
	}
	return f, nil
}

// chunk prefixes shard bytes with their CRC.
func chunk(shard []byte) []byte {
	out := make([]byte, crcSize+len(shard))
	binary.BigEndian.PutUint32(out, crc32.Checksum(shard, castagnoli))
	copy(out[crcSize:], shard)
	return out
}

// checkChunk verifies a chunk and returns its shard bytes.
func checkChunk(c []byte) ([]byte, error) {
	if len(c) < crcSize {
		return nil, ErrCorrupt
	}
	if crc32.Checksum(c[crcSize:], castagnoli) != binary.BigEndian.Uint32(c) {
		return nil, ErrCorrupt
	}
	return c[crcSize:], nil
}

// VerifyShard checks every chunk of a complete shard file read from r,
// whose size is size. It is what a node's scrubber runs.
func VerifyShard(r interface {
	ReadAt(p []byte, off int64) (int, error)
}, size int64) (Footer, error) {
	if size < FooterSize {
		return Footer{}, ErrCorrupt
	}
	fb := make([]byte, FooterSize)
	if _, err := r.ReadAt(fb, size-FooterSize); err != nil {
		return Footer{}, err
	}
	f, err := ParseFooter(fb)
	if err != nil {
		return f, err
	}
	if f.FileSize() != size {
		return f, ErrCorrupt
	}
	for b := int64(0); b < f.Blocks(); b++ {
		c := make([]byte, crcSize+f.ShardLen(b))
		if _, err := r.ReadAt(c, f.ChunkOffset(b)); err != nil {
			return f, err
		}
		if _, err := checkChunk(c); err != nil {
			return f, err
		}
	}
	return f, nil
}
