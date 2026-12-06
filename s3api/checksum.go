package s3api

import (
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"hash"
	"hash/crc32"
	"hash/crc64"
	"io"
	"net/http"
	"strings"

	"github.com/gsoultan/gio/s3err"
)

// crc64NVME uses the CRC-64/NVME polynomial in Go's reflected form.
var crc64NVME = crc64.MakeTable(0x9a6c9329ac4bc9b5)

var checksumAlgos = map[string]func() hash.Hash{
	"x-amz-checksum-crc32":     func() hash.Hash { return crc32.NewIEEE() },
	"x-amz-checksum-crc32c":    func() hash.Hash { return crc32.New(crc32.MakeTable(crc32.Castagnoli)) },
	"x-amz-checksum-crc64nvme": func() hash.Hash { return crc64.New(crc64NVME) },
	"x-amz-checksum-sha1":      sha1.New,
	"x-amz-checksum-sha256":    sha256.New,
}

type check struct {
	h        hash.Hash
	header   string // canonical lower-case header name
	expected func() string
	isMD5    bool
}

// verifyingReader computes the checksums a client asked for while the
// body is read, and fails at EOF with BadDigest if any does not match.
type verifyingReader struct {
	r      io.Reader
	checks []check
	n      int64
	want   int64 // expected byte count, -1 if unknown
}

func (v *verifyingReader) Read(p []byte) (int, error) {
	n, err := v.r.Read(p)
	v.n += int64(n)
	for _, c := range v.checks {
		c.h.Write(p[:n])
	}
	if err == io.EOF {
		if v.want >= 0 && v.n != v.want {
			return n, s3err.IncompleteBody
		}
		for _, c := range v.checks {
			exp := c.expected()
			if exp == "" {
				return n, s3err.InvalidRequest.WithMessage("Missing value for trailing checksum " + c.header)
			}
			if base64.StdEncoding.EncodeToString(c.h.Sum(nil)) != exp {
				if c.isMD5 {
					return n, s3err.BadDigest
				}
				return n, s3err.BadDigest.WithMessage("The " + strings.TrimPrefix(c.header, "x-amz-checksum-") + " you specified did not match the calculated checksum.")
			}
		}
	}
	return n, err
}

// bodyReader wraps the request body with length and checksum checks.
// Content-MD5, x-amz-checksum-* headers and aws-chunked trailers are
// all honoured.
func bodyReader(req *request, length int64) (io.Reader, error) {
	v := &verifyingReader{r: req.Body, want: length}
	if length >= 0 {
		// Read one byte past the declared length so an oversized body is
		// caught by the length check instead of silently truncated.
		v.r = io.LimitReader(req.Body, length+1)
	}
	if m := req.Header.Get("Content-Md5"); m != "" {
		raw, err := base64.StdEncoding.DecodeString(m)
		if err != nil || len(raw) != md5.Size {
			return nil, s3err.InvalidDigest
		}
		v.checks = append(v.checks, check{h: md5.New(), header: "content-md5", expected: func() string { return m }, isMD5: true})
	}
	for name, newHash := range checksumAlgos {
		if val := req.Header.Get(name); val != "" {
			v.checks = append(v.checks, check{h: newHash(), header: name, expected: func() string { return val }})
		}
	}
	for _, t := range strings.Split(req.Header.Get("X-Amz-Trailer"), ",") {
		t = strings.ToLower(strings.TrimSpace(t))
		if t == "" {
			continue
		}
		newHash, ok := checksumAlgos[t]
		if !ok {
			return nil, s3err.InvalidRequest.WithMessage("Unsupported trailing header " + t)
		}
		trailer := req.auth.Trailer
		if trailer == nil {
			return nil, s3err.InvalidRequest.WithMessage("x-amz-trailer requires an aws-chunked body")
		}
		name := t
		v.checks = append(v.checks, check{h: newHash(), header: name, expected: func() string {
			if h := trailer(); h != nil {
				return h.Get(name)
			}
			return ""
		}})
	}
	return v, nil
}

// contentLength returns the decoded body length, or -1 for a body sent
// with Transfer-Encoding: chunked and no length. Bodies of unknown length
// are capped at MaxPutSize while they are read.
func contentLength(req *request) (int64, error) {
	n := req.auth.ContentLength
	if n < 0 && len(req.TransferEncoding) == 0 {
		return 0, s3err.MissingContentLength
	}
	if n < 0 {
		req.Body = &maxBytesBody{r: req.Body, left: MaxPutSize}
	}
	return n, nil
}

// maxBytesBody fails with EntityTooLarge past its limit.
type maxBytesBody struct {
	r    io.ReadCloser
	left int64
}

func (m *maxBytesBody) Read(p []byte) (int, error) {
	if m.left <= 0 {
		var one [1]byte
		if n, _ := m.r.Read(one[:]); n > 0 {
			return 0, s3err.EntityTooLarge
		}
		return m.r.Read(p)
	}
	if int64(len(p)) > m.left {
		p = p[:m.left]
	}
	n, err := m.r.Read(p)
	m.left -= int64(n)
	return n, err
}

func (m *maxBytesBody) Close() error { return m.r.Close() }

// checksumHeaders copies client-supplied checksums to the response.
func checksumHeaders(w http.ResponseWriter, req *request) {
	for name := range checksumAlgos {
		if v := req.Header.Get(name); v != "" {
			w.Header().Set(name, v)
		} else if req.auth.Trailer != nil {
			if t := req.auth.Trailer(); t != nil && t.Get(name) != "" {
				w.Header().Set(name, t.Get(name))
			}
		}
	}
}
