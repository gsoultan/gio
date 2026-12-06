package auth

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gsoultan/gio/s3err"
)

const (
	exampleAK     = "AKIAIOSFODNN7EXAMPLE"
	exampleSecret = "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"
)

func exampleVerifier() *Verifier {
	return &Verifier{
		Creds: Static{exampleAK: {AccessKey: exampleAK, SecretKey: exampleSecret}},
		Now:   func() time.Time { return time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC) },
	}
}

// From the Amazon S3 docs: "Signature Calculations for the Authorization
// Header: Transferring Payload in Multiple Chunks", PUT Object example.
func TestStreamingSignedExample(t *testing.T) {
	sigs := []string{
		"ad80c730a21e5b8d04586a2213dd63b9a0e99e0e2307b0ade35a65485a288648",
		"0055627c9e194cb4542bae2aa5492e3c1575bbb81b612b7d234b86a503ef5497",
		"b6c6ea8a5354eaf15b3cb7646744f4275b71ea724fed81ceb9323e279d449df9",
	}
	var body bytes.Buffer
	fmt.Fprintf(&body, "10000;chunk-signature=%s\r\n", sigs[0])
	body.Write(bytes.Repeat([]byte("a"), 65536))
	fmt.Fprintf(&body, "\r\n400;chunk-signature=%s\r\n", sigs[1])
	body.Write(bytes.Repeat([]byte("a"), 1024))
	fmt.Fprintf(&body, "\r\n0;chunk-signature=%s\r\n\r\n", sigs[2])

	newReq := func(b []byte) *http.Request {
		r := httptest.NewRequest("PUT", "http://s3.amazonaws.com/examplebucket/chunkObject.txt", bytes.NewReader(b))
		r.Host = "s3.amazonaws.com"
		r.Header.Set("X-Amz-Date", "20130524T000000Z")
		r.Header.Set("X-Amz-Storage-Class", "REDUCED_REDUNDANCY")
		r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request,SignedHeaders=content-encoding;content-length;host;x-amz-content-sha256;x-amz-date;x-amz-decoded-content-length;x-amz-storage-class,Signature=4f232c4386841ef735655705268965c44a0e4690baa4adea153f7db9fa80a0a9")
		r.Header.Set("X-Amz-Content-Sha256", StreamingSigned)
		r.Header.Set("Content-Encoding", "aws-chunked")
		r.Header.Set("X-Amz-Decoded-Content-Length", "66560")
		r.Header.Set("Content-Length", "66824")
		return r
	}

	if body.Len() != 66824 {
		t.Fatalf("body length %d", body.Len())
	}
	res, err := exampleVerifier().Verify(newReq(body.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 66560 || strings.Trim(string(got), "a") != "" {
		t.Fatalf("decoded %d bytes", len(got))
	}

	// Flip one data byte: the chunk signature must fail.
	bad := bytes.Clone(body.Bytes())
	bad[200] = 'b'
	res, err = exampleVerifier().Verify(newReq(bad))
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.ReadAll(res.Body)
	var se *s3err.Error
	if !errors.As(err, &se) || se.Code != "SignatureDoesNotMatch" {
		t.Fatalf("tampered chunk: %v", err)
	}
}

// From the Amazon S3 docs: "Authenticating Requests: Using Query
// Parameters", GET Object example.
func TestPresignedExample(t *testing.T) {
	url := "https://examplebucket.s3.amazonaws.com/test.txt?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKIAIOSFODNN7EXAMPLE%2F20130524%2Fus-east-1%2Fs3%2Faws4_request&X-Amz-Date=20130524T000000Z&X-Amz-Expires=86400&X-Amz-SignedHeaders=host&X-Amz-Signature=aeeed9bbccd4d02ee5c0109b86d86835f995330da4c265957d157751f604d404"
	r := httptest.NewRequest("GET", url, nil)
	r.Host = "examplebucket.s3.amazonaws.com"
	if _, err := exampleVerifier().Verify(r); err != nil {
		t.Fatal(err)
	}

	late := exampleVerifier()
	late.Now = func() time.Time { return time.Date(2013, 5, 25, 0, 0, 1, 0, time.UTC) }
	if _, err := late.Verify(r); err == nil {
		t.Fatal("expired URL accepted")
	}
}

// From the Amazon S3 docs: GET Object with a Range header.
func TestHeaderExample(t *testing.T) {
	r := httptest.NewRequest("GET", "https://examplebucket.s3.amazonaws.com/test.txt", nil)
	r.Host = "examplebucket.s3.amazonaws.com"
	r.Header.Set("Range", "bytes=0-9")
	r.Header.Set("X-Amz-Content-Sha256", emptySHA256)
	r.Header.Set("X-Amz-Date", "20130524T000000Z")
	r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request,SignedHeaders=host;range;x-amz-content-sha256;x-amz-date,Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41")
	if _, err := exampleVerifier().Verify(r); err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Range", "bytes=0-10")
	if _, err := exampleVerifier().Verify(r); err == nil {
		t.Fatal("modified signed header accepted")
	}
}

// Signed chunks plus a signed trailer, as SDKs send for checksummed uploads
// over plain HTTP. Signatures are built with this package's own primitives,
// so this checks framing and chaining rather than independent vectors.
func TestStreamingSignedTrailer(t *testing.T) {
	const amzDate = "20130524T000000Z"
	scope := "20130524/us-east-1/s3/aws4_request"
	key := signingKey(exampleSecret, "20130524", "us-east-1", "s3")
	data := bytes.Repeat([]byte("z"), 3000)

	r := httptest.NewRequest("PUT", "http://s3.amazonaws.com/b/k", nil)
	r.Host = "s3.amazonaws.com"
	r.Header.Set("X-Amz-Date", amzDate)
	r.Header.Set("X-Amz-Content-Sha256", StreamingSignedTrailer)
	r.Header.Set("X-Amz-Decoded-Content-Length", "3000")
	r.Header.Set("X-Amz-Trailer", "x-amz-checksum-crc32")
	signed := []string{"host", "x-amz-content-sha256", "x-amz-date", "x-amz-decoded-content-length", "x-amz-trailer"}
	seed := hex.EncodeToString(hmacSHA256(key, stringToSign(amzDate, scope, canonicalRequest(r, r.URL.Query(), signed, StreamingSignedTrailer))))
	r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/"+scope+",SignedHeaders="+strings.Join(signed, ";")+",Signature="+seed)

	chunkSig := func(prev string, d []byte) string {
		h := sha256.Sum256(d)
		sts := "AWS4-HMAC-SHA256-PAYLOAD\n" + amzDate + "\n" + scope + "\n" + prev + "\n" + emptySHA256 + "\n" + hex.EncodeToString(h[:])
		return hex.EncodeToString(hmacSHA256(key, sts))
	}
	var body bytes.Buffer
	prev := seed
	for _, c := range [][]byte{data[:2048], data[2048:], nil} {
		prev = chunkSig(prev, c)
		fmt.Fprintf(&body, "%x;chunk-signature=%s\r\n", len(c), prev)
		if len(c) > 0 {
			body.Write(c)
			body.WriteString("\r\n")
		}
	}
	trailer := "x-amz-checksum-crc32:AAAAAA==\n"
	th := sha256.Sum256([]byte(trailer))
	tsig := hex.EncodeToString(hmacSHA256(key, "AWS4-HMAC-SHA256-TRAILER\n"+amzDate+"\n"+scope+"\n"+prev+"\n"+hex.EncodeToString(th[:])))
	fmt.Fprintf(&body, "x-amz-checksum-crc32:AAAAAA==\r\nx-amz-trailer-signature:%s\r\n\r\n", tsig)

	r.Body = io.NopCloser(bytes.NewReader(body.Bytes()))
	res, err := exampleVerifier().Verify(r)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("decoded %d bytes", len(got))
	}
	if v := res.Trailer().Get("X-Amz-Checksum-Crc32"); v != "AAAAAA==" {
		t.Fatalf("trailer = %q", v)
	}

	// A forged trailer value must fail the trailer signature.
	forged := bytes.Replace(body.Bytes(), []byte("AAAAAA=="), []byte("BBBBBB=="), 1)
	r.Body = io.NopCloser(bytes.NewReader(forged))
	res, _ = exampleVerifier().Verify(r)
	if _, err := io.ReadAll(res.Body); err == nil {
		t.Fatal("forged trailer accepted")
	}
}
