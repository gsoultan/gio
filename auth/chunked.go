package auth

import (
	"bufio"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"hash"
	"io"
	"net/http"
	"net/textproto"
	"strconv"
	"strings"

	"github.com/gsoultan/gio/s3err"
)

const maxChunkHeader = 4096

func newLineReader(r io.Reader) *bufio.Reader { return bufio.NewReaderSize(r, 64<<10) }

// chunkedReader decodes an aws-chunked body:
//
//	<hex size>[;chunk-signature=<sig>]\r\n<data>\r\n ... 0[;chunk-signature=<sig>]\r\n[trailers]\r\n
//
// When signed, each chunk's signature chains from the previous one, seeded
// by the request signature. With trailers, a final x-amz-trailer-signature
// covers the trailing headers.
type chunkedReader struct {
	r       *bufio.Reader
	closer  io.Closer
	signed  bool
	trailer bool
	key     []byte
	amzDate string
	scope   string
	prevSig string

	remaining int64 // decoded bytes still expected
	left      int64 // bytes left in the current chunk
	chunkSig  string
	h         hash.Hash
	trailers  http.Header
	err       error
}

var errMalformedChunk = s3err.IncompleteBody.WithMessage("Malformed aws-chunked body.")

func (c *chunkedReader) Read(p []byte) (int, error) {
	if c.err != nil {
		return 0, c.err
	}
	for c.left == 0 {
		if err := c.nextChunk(); err != nil {
			c.err = err
			return 0, err
		}
	}
	if int64(len(p)) > c.left {
		p = p[:c.left]
	}
	n, err := io.ReadFull(c.r, p)
	if c.h != nil {
		c.h.Write(p[:n])
	}
	c.left -= int64(n)
	if err != nil {
		c.err = s3err.IncompleteBody
		return n, c.err
	}
	if c.left == 0 {
		if err := c.endChunk(); err != nil {
			c.err = err
			return n, err
		}
	}
	return n, nil
}

func (c *chunkedReader) readLine() (string, error) {
	line, err := c.r.ReadSlice('\n')
	if err != nil {
		if errors.Is(err, bufio.ErrBufferFull) || len(line) > maxChunkHeader {
			return "", errMalformedChunk
		}
		return "", s3err.IncompleteBody
	}
	return strings.TrimRight(string(line), "\r\n"), nil
}

// nextChunk reads a chunk header. A zero-size chunk ends the stream.
func (c *chunkedReader) nextChunk() error {
	line, err := c.readLine()
	if err != nil {
		return err
	}
	sizeStr, ext, _ := strings.Cut(line, ";")
	size, err := strconv.ParseInt(strings.TrimSpace(sizeStr), 16, 64)
	if err != nil || size < 0 {
		return errMalformedChunk
	}
	c.chunkSig = ""
	if c.signed {
		k, v, ok := strings.Cut(ext, "=")
		if !ok || k != "chunk-signature" || v == "" {
			return s3err.SignatureDoesNotMatch.WithMessage("Missing chunk signature.")
		}
		c.chunkSig = v
		c.h = sha256.New()
	}
	if size > c.remaining {
		return s3err.IncompleteBody.WithMessage("aws-chunked body is longer than x-amz-decoded-content-length.")
	}
	if size == 0 {
		return c.finish()
	}
	c.left = size
	c.remaining -= size
	return nil
}

func (c *chunkedReader) verifyChunk(dataHash []byte) error {
	sts := "AWS4-HMAC-SHA256-PAYLOAD\n" + c.amzDate + "\n" + c.scope + "\n" + c.prevSig + "\n" + emptySHA256 + "\n" + hex.EncodeToString(dataHash)
	want := hex.EncodeToString(hmacSHA256(c.key, sts))
	if !hmac.Equal([]byte(want), []byte(c.chunkSig)) {
		return s3err.SignatureDoesNotMatch
	}
	c.prevSig = c.chunkSig
	return nil
}

func (c *chunkedReader) endChunk() error {
	if c.signed {
		if err := c.verifyChunk(c.h.Sum(nil)); err != nil {
			return err
		}
	}
	line, err := c.readLine()
	if err != nil || line != "" {
		return errMalformedChunk
	}
	return nil
}

// finish handles the final zero-length chunk and any trailers.
func (c *chunkedReader) finish() error {
	if c.remaining != 0 {
		return s3err.IncompleteBody
	}
	if c.signed {
		empty := sha256.Sum256(nil)
		if err := c.verifyChunk(empty[:]); err != nil {
			return err
		}
	}
	c.trailers = http.Header{}
	var canon strings.Builder
	trailerSig := ""
	for {
		line, err := c.readLine()
		if err != nil {
			// Some clients end the body right after the last chunk.
			if !c.trailer && errors.Is(err, s3err.IncompleteBody) {
				break
			}
			return err
		}
		if line == "" {
			break
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			return errMalformedChunk
		}
		k = strings.ToLower(strings.TrimSpace(k))
		v = strings.TrimSpace(v)
		if k == "x-amz-trailer-signature" {
			trailerSig = v
			continue
		}
		c.trailers.Add(textproto.CanonicalMIMEHeaderKey(k), v)
		canon.WriteString(k + ":" + v + "\n")
	}
	if c.signed && c.trailer {
		h := sha256.Sum256([]byte(canon.String()))
		sts := "AWS4-HMAC-SHA256-TRAILER\n" + c.amzDate + "\n" + c.scope + "\n" + c.prevSig + "\n" + hex.EncodeToString(h[:])
		want := hex.EncodeToString(hmacSHA256(c.key, sts))
		if !hmac.Equal([]byte(want), []byte(trailerSig)) {
			return s3err.SignatureDoesNotMatch.WithMessage("Trailer signature does not match.")
		}
	}
	return io.EOF
}

// Trailer returns the trailing headers after the body has been read.
func (c *chunkedReader) Trailer() http.Header { return c.trailers }

func (c *chunkedReader) Close() error { return c.closer.Close() }
