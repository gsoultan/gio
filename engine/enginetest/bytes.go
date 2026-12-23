// Package enginetest holds what gio's engines are tested with: reproducible
// data, an in-memory cluster, and a runner for the contract in
// testdata/engine, which the Rust engine is tested against too.
package enginetest

import "encoding/binary"

// Bytes returns n pseudo-random bytes made from seed: the little-endian
// outputs of SplitMix64, the last one cut short. Every language that reads
// the test data makes the same bytes.
func Bytes(seed uint64, n int) []byte {
	b := make([]byte, 0, n+8)
	for len(b) < n {
		seed += 0x9E3779B97F4A7C15
		z := seed
		z = (z ^ z>>30) * 0xBF58476D1CE4E5B9
		z = (z ^ z>>27) * 0x94D049BB133111EB
		b = binary.LittleEndian.AppendUint64(b, z^z>>31)
	}
	return b[:n]
}
