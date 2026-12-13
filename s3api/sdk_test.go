package s3api_test

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/feature/s3/manager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"github.com/gsoultan/gio/auth"
	"github.com/gsoultan/gio/engine"
	"github.com/gsoultan/gio/kms"
	"github.com/gsoultan/gio/meta"
	"github.com/gsoultan/gio/s3api"
)

const (
	testAK = "GIOTESTACCESSKEY"
	testSK = "gio-test-secret-key-0123456789"
)

type env struct {
	t      *testing.T
	h      *s3api.Server
	store  *meta.Bolt
	srv    *httptest.Server
	client *s3.Client
	eng    *engine.Mem
}

func newEnv(t *testing.T) *env { return newEnvWith(t, false) }

func newEnvWith(t *testing.T, useTLS bool) *env {
	t.Helper()
	store, err := meta.OpenBolt(filepath.Join(t.TempDir(), "meta.db"), true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	eng := engine.NewMem()
	var logger *slog.Logger
	if os.Getenv("GIO_TEST_LOG") != "" {
		logger = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	h := &s3api.Server{
		Logger: logger,
		Engine: eng,
		Meta:   store,
		Verifier: &auth.Verifier{Creds: auth.Static{
			testAK:  {AccessKey: testAK, SecretKey: testSK, Owner: "root"},
			"OTHER": {AccessKey: "OTHER", SecretKey: "other-secret-key", Owner: "other"},
		}},
		MasterKey: bytes.Repeat([]byte{7}, 32),
	}
	h.KMSKeys = &kms.Manager{Meta: store, MasterKey: h.MasterKey}
	h.KMS = &kms.Handler{Keys: h.KMSKeys, Verifier: &auth.Verifier{Creds: h.Verifier.Creds, Service: "kms"}}
	var srv *httptest.Server
	if useTLS {
		srv = httptest.NewTLSServer(h)
	} else {
		srv = httptest.NewServer(h)
	}
	t.Cleanup(srv.Close)
	client := clientFor(srv.URL, testAK, testSK)
	if useTLS {
		client = s3.New(client.Options(), func(o *s3.Options) { o.HTTPClient = srv.Client() })
	}
	return &env{t: t, h: h, store: store, srv: srv, client: client, eng: eng}
}

func clientFor(url, ak, sk string) *s3.Client {
	return s3.New(s3.Options{
		BaseEndpoint: aws.String(url),
		UsePathStyle: true,
		Region:       "us-east-1",
		Credentials:  credentials.NewStaticCredentialsProvider(ak, sk, ""),
		Retryer:      aws.NopRetryer{},
	})
}

func errCode(err error) string {
	var ae smithy.APIError
	if errors.As(err, &ae) {
		return ae.ErrorCode()
	}
	return ""
}

func (e *env) mkBucket(name string) {
	e.t.Helper()
	if _, err := e.client.CreateBucket(context.Background(), &s3.CreateBucketInput{Bucket: aws.String(name)}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) put(bucket, key, body string) *s3.PutObjectOutput {
	e.t.Helper()
	out, err := e.client.PutObject(context.Background(), &s3.PutObjectInput{
		Bucket: aws.String(bucket), Key: aws.String(key), Body: strings.NewReader(body),
	})
	if err != nil {
		e.t.Fatalf("put %s: %v", key, err)
	}
	return out
}

func (e *env) get(bucket, key string) string {
	e.t.Helper()
	out, err := e.client.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	if err != nil {
		e.t.Fatalf("get %s: %v", key, err)
	}
	defer out.Body.Close()
	b, _ := io.ReadAll(out.Body)
	return string(b)
}

func TestBuckets(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.mkBucket("alpha")
	e.mkBucket("beta")

	_, err := e.client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("alpha")})
	if errCode(err) != "BucketAlreadyOwnedByYou" {
		t.Fatalf("dup bucket: %v", err)
	}
	_, err = e.client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("Bad_Name")})
	if errCode(err) != "InvalidBucketName" {
		t.Fatalf("bad name: %v", err)
	}

	lb, err := e.client.ListBuckets(ctx, &s3.ListBucketsInput{})
	if err != nil {
		t.Fatal(err)
	}
	if len(lb.Buckets) != 2 || *lb.Buckets[0].Name != "alpha" {
		t.Fatalf("buckets: %+v", lb.Buckets)
	}
	if _, err := e.client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String("alpha")}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String("nope")}); err == nil {
		t.Fatal("head missing bucket succeeded")
	}
	loc, err := e.client.GetBucketLocation(ctx, &s3.GetBucketLocationInput{Bucket: aws.String("alpha")})
	if err != nil || loc.LocationConstraint != "" {
		t.Fatalf("location: %+v %v", loc, err)
	}

	e.put("alpha", "x", "1")
	_, err = e.client.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: aws.String("alpha")})
	if errCode(err) != "BucketNotEmpty" {
		t.Fatalf("delete non-empty: %v", err)
	}
	if _, err := e.client.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: aws.String("beta")}); err != nil {
		t.Fatal(err)
	}

	// Another account cannot see or touch these buckets.
	other := clientFor(e.srv.URL, "OTHER", "other-secret-key")
	lb, err = other.ListBuckets(ctx, &s3.ListBucketsInput{})
	if err != nil || len(lb.Buckets) != 0 {
		t.Fatalf("other account sees buckets: %+v %v", lb, err)
	}
	_, err = other.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("alpha"), Key: aws.String("x")})
	if errCode(err) != "AccessDenied" {
		t.Fatalf("cross-account read: %v", err)
	}
}

func TestAuthFailures(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	bad := clientFor(e.srv.URL, testAK, "wrong-secret")
	_, err := bad.ListBuckets(ctx, &s3.ListBucketsInput{})
	if errCode(err) != "SignatureDoesNotMatch" {
		t.Fatalf("wrong secret: %v", err)
	}
	unknown := clientFor(e.srv.URL, "NOSUCHKEY", "whatever")
	_, err = unknown.ListBuckets(ctx, &s3.ListBucketsInput{})
	if errCode(err) != "InvalidAccessKeyId" {
		t.Fatalf("unknown key: %v", err)
	}
	resp, err := http.Get(e.srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("anonymous: %d", resp.StatusCode)
	}
}

func TestObjectRoundTrip(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.mkBucket("data")

	body := "hello, gio"
	out, err := e.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:       aws.String("data"),
		Key:          aws.String("dir/hello world+ünï.txt"),
		Body:         strings.NewReader(body),
		ContentType:  aws.String("text/plain"),
		CacheControl: aws.String("max-age=60"),
		Metadata:     map[string]string{"color": "blue"},
		Tagging:      aws.String("team=storage&tier=hot"),
	})
	if err != nil {
		t.Fatal(err)
	}
	sum := md5.Sum([]byte(body))
	if want := `"` + hex.EncodeToString(sum[:]) + `"`; *out.ETag != want {
		t.Fatalf("etag %s want %s", *out.ETag, want)
	}

	got, err := e.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("data"), Key: aws.String("dir/hello world+ünï.txt")})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(got.Body)
	got.Body.Close()
	if string(b) != body || *got.ContentType != "text/plain" || *got.CacheControl != "max-age=60" || got.Metadata["color"] != "blue" {
		t.Fatalf("get: %q %+v", b, got)
	}
	if got.TagCount == nil || *got.TagCount != 2 {
		t.Fatalf("tag count %v", got.TagCount)
	}

	head, err := e.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("data"), Key: aws.String("dir/hello world+ünï.txt")})
	if err != nil || *head.ContentLength != int64(len(body)) || *head.ETag != *out.ETag {
		t.Fatalf("head: %+v %v", head, err)
	}

	// Ranges.
	for rng, want := range map[string]string{"bytes=0-4": "hello", "bytes=7-": "gio", "bytes=-3": "gio", "bytes=7-100": "gio"} {
		r, err := e.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("data"), Key: aws.String("dir/hello world+ünï.txt"), Range: aws.String(rng)})
		if err != nil {
			t.Fatalf("%s: %v", rng, err)
		}
		b, _ := io.ReadAll(r.Body)
		r.Body.Close()
		if string(b) != want {
			t.Errorf("%s = %q, want %q", rng, b, want)
		}
	}
	_, err = e.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("data"), Key: aws.String("dir/hello world+ünï.txt"), Range: aws.String("bytes=100-")})
	if errCode(err) != "InvalidRange" {
		t.Fatalf("bad range: %v", err)
	}

	// Conditional reads.
	_, err = e.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("data"), Key: aws.String("dir/hello world+ünï.txt"), IfNoneMatch: out.ETag})
	if errCode(err) != "NotModified" {
		t.Fatalf("if-none-match: %v", err)
	}
	_, err = e.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("data"), Key: aws.String("dir/hello world+ünï.txt"), IfMatch: aws.String(`"nope"`)})
	if errCode(err) != "PreconditionFailed" {
		t.Fatalf("if-match: %v", err)
	}

	// Tagging.
	tg, err := e.client.GetObjectTagging(ctx, &s3.GetObjectTaggingInput{Bucket: aws.String("data"), Key: aws.String("dir/hello world+ünï.txt")})
	if err != nil || len(tg.TagSet) != 2 {
		t.Fatalf("tags: %+v %v", tg, err)
	}
	_, err = e.client.PutObjectTagging(ctx, &s3.PutObjectTaggingInput{Bucket: aws.String("data"), Key: aws.String("dir/hello world+ünï.txt"),
		Tagging: &types.Tagging{TagSet: []types.Tag{{Key: aws.String("k"), Value: aws.String("v")}}}})
	if err != nil {
		t.Fatal(err)
	}
	tg, _ = e.client.GetObjectTagging(ctx, &s3.GetObjectTaggingInput{Bucket: aws.String("data"), Key: aws.String("dir/hello world+ünï.txt")})
	if len(tg.TagSet) != 1 || *tg.TagSet[0].Key != "k" {
		t.Fatalf("tags after put: %+v", tg.TagSet)
	}

	// Overwrite frees the old blob; delete frees the new one.
	e.put("data", "dir/hello world+ünï.txt", "v2")
	if e.get("data", "dir/hello world+ünï.txt") != "v2" {
		t.Fatal("overwrite not visible")
	}
	if n := e.eng.Len(); n != 1 {
		t.Fatalf("%d blobs after overwrite, want 1", n)
	}
	if _, err := e.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String("data"), Key: aws.String("dir/hello world+ünï.txt")}); err != nil {
		t.Fatal(err)
	}
	_, err = e.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("data"), Key: aws.String("dir/hello world+ünï.txt")})
	if errCode(err) != "NoSuchKey" {
		t.Fatalf("after delete: %v", err)
	}
	if n := e.eng.Len(); n != 0 {
		t.Fatalf("%d blobs leaked", n)
	}
	// Deleting a missing key succeeds.
	if _, err := e.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String("data"), Key: aws.String("missing")}); err != nil {
		t.Fatal(err)
	}
}

func TestEmptyObject(t *testing.T) {
	e := newEnv(t)
	e.mkBucket("data")
	e.put("data", "empty", "")
	if got := e.get("data", "empty"); got != "" {
		t.Fatalf("got %q", got)
	}
}

func TestConditionalWrites(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.mkBucket("locks")
	_, err := e.client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("locks"), Key: aws.String("lease"),
		Body: strings.NewReader("owner-a"), IfNoneMatch: aws.String("*")})
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("locks"), Key: aws.String("lease"),
		Body: strings.NewReader("owner-b"), IfNoneMatch: aws.String("*")})
	if errCode(err) != "PreconditionFailed" {
		t.Fatalf("second create: %v", err)
	}
	if got := e.get("locks", "lease"); got != "owner-a" {
		t.Fatalf("lease = %q", got)
	}
	head, _ := e.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("locks"), Key: aws.String("lease")})
	_, err = e.client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("locks"), Key: aws.String("lease"),
		Body: strings.NewReader("owner-a-renewed"), IfMatch: head.ETag})
	if err != nil {
		t.Fatalf("compare-and-swap: %v", err)
	}
	_, err = e.client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("locks"), Key: aws.String("lease"),
		Body: strings.NewReader("owner-c"), IfMatch: head.ETag})
	if errCode(err) != "PreconditionFailed" {
		t.Fatalf("stale CAS: %v", err)
	}
	if n := e.eng.Len(); n != 1 {
		t.Fatalf("%d blobs, want 1 (failed writes must not leak)", n)
	}
}

func TestListObjects(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.mkBucket("list")
	keys := []string{"a.txt", "b/1", "b/2", "b/c/3", "d.txt", "e f/g"}
	for _, k := range keys {
		e.put("list", k, k)
	}

	out, err := e.client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String("list"), Delimiter: aws.String("/")})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, o := range out.Contents {
		got = append(got, *o.Key)
	}
	var cps []string
	for _, p := range out.CommonPrefixes {
		cps = append(cps, *p.Prefix)
	}
	if fmt.Sprint(got) != "[a.txt d.txt]" || fmt.Sprint(cps) != "[b/ e f/]" {
		t.Fatalf("delimiter listing: %v %v", got, cps)
	}

	// Paginate with max-keys=2 and check every key appears once, in order.
	p := s3.NewListObjectsV2Paginator(e.client, &s3.ListObjectsV2Input{Bucket: aws.String("list"), MaxKeys: aws.Int32(2)})
	got = nil
	pages := 0
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			t.Fatal(err)
		}
		pages++
		for _, o := range page.Contents {
			got = append(got, *o.Key)
		}
	}
	sorted := append([]string(nil), keys...)
	sort.Strings(sorted)
	if fmt.Sprint(got) != fmt.Sprint(sorted) || pages != 3 {
		t.Fatalf("paged: %v in %d pages", got, pages)
	}

	// Prefix + StartAfter.
	out, err = e.client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String("list"), Prefix: aws.String("b/"), StartAfter: aws.String("b/1")})
	if err != nil || len(out.Contents) != 2 || *out.Contents[0].Key != "b/2" {
		t.Fatalf("start-after: %+v %v", out.Contents, err)
	}

	// V1 with marker.
	v1, err := e.client.ListObjects(ctx, &s3.ListObjectsInput{Bucket: aws.String("list"), Marker: aws.String("b/c/3")})
	if err != nil || len(v1.Contents) != 2 || *v1.Contents[0].Key != "d.txt" {
		t.Fatalf("v1: %+v %v", v1.Contents, err)
	}
}

func TestCopyAndBatchDelete(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.mkBucket("src")
	e.mkBucket("dst")
	e.client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("src"), Key: aws.String("a b"),
		Body: strings.NewReader("copy me"), Metadata: map[string]string{"m": "1"}})

	cp, err := e.client.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String("dst"), Key: aws.String("copied"), CopySource: aws.String("src/a%20b")})
	if err != nil {
		t.Fatal(err)
	}
	if cp.CopyObjectResult == nil || cp.CopyObjectResult.ETag == nil {
		t.Fatalf("copy result %+v", cp)
	}
	got, err := e.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("dst"), Key: aws.String("copied")})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(got.Body)
	got.Body.Close()
	if string(b) != "copy me" || got.Metadata["m"] != "1" {
		t.Fatalf("copied: %q %v", b, got.Metadata)
	}

	// Copy onto itself requires REPLACE.
	_, err = e.client.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String("src"), Key: aws.String("a b"), CopySource: aws.String("src/a%20b")})
	if errCode(err) != "InvalidRequest" {
		t.Fatalf("self copy: %v", err)
	}
	_, err = e.client.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String("src"), Key: aws.String("a b"), CopySource: aws.String("src/a%20b"),
		MetadataDirective: types.MetadataDirectiveReplace, Metadata: map[string]string{"m": "2"}})
	if err != nil {
		t.Fatal(err)
	}
	h, _ := e.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("src"), Key: aws.String("a b")})
	if h.Metadata["m"] != "2" {
		t.Fatalf("replace metadata: %v", h.Metadata)
	}

	for i := 0; i < 5; i++ {
		e.put("dst", fmt.Sprintf("k%d", i), "x")
	}
	del, err := e.client.DeleteObjects(ctx, &s3.DeleteObjectsInput{Bucket: aws.String("dst"), Delete: &types.Delete{Objects: []types.ObjectIdentifier{
		{Key: aws.String("k0")}, {Key: aws.String("k1")}, {Key: aws.String("never-existed")},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(del.Deleted) != 3 || len(del.Errors) != 0 {
		t.Fatalf("delete objects: %+v", del)
	}
	lo, _ := e.client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String("dst")})
	if *lo.KeyCount != 4 {
		t.Fatalf("%d keys left, want 4", *lo.KeyCount)
	}
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	rand.Read(b)
	return b
}

func TestMultipart(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.mkBucket("mpu")

	cr, err := e.client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String("mpu"), Key: aws.String("big"),
		ContentType: aws.String("application/x-test"), Metadata: map[string]string{"x": "y"}})
	if err != nil {
		t.Fatal(err)
	}
	part1 := randomBytes(5 << 20)
	part2 := randomBytes(1234)
	var completed []types.CompletedPart
	for i, data := range [][]byte{part1, part2} {
		up, err := e.client.UploadPart(ctx, &s3.UploadPartInput{Bucket: aws.String("mpu"), Key: aws.String("big"),
			UploadId: cr.UploadId, PartNumber: aws.Int32(int32(i + 1)), Body: bytes.NewReader(data)})
		if err != nil {
			t.Fatal(err)
		}
		completed = append(completed, types.CompletedPart{ETag: up.ETag, PartNumber: aws.Int32(int32(i + 1))})
	}
	// An extra part that the completion leaves out must be freed.
	if _, err := e.client.UploadPart(ctx, &s3.UploadPartInput{Bucket: aws.String("mpu"), Key: aws.String("big"),
		UploadId: cr.UploadId, PartNumber: aws.Int32(3), Body: bytes.NewReader([]byte("unused"))}); err != nil {
		t.Fatal(err)
	}

	lp, err := e.client.ListParts(ctx, &s3.ListPartsInput{Bucket: aws.String("mpu"), Key: aws.String("big"), UploadId: cr.UploadId})
	if err != nil || len(lp.Parts) != 3 {
		t.Fatalf("list parts: %+v %v", lp, err)
	}
	lu, err := e.client.ListMultipartUploads(ctx, &s3.ListMultipartUploadsInput{Bucket: aws.String("mpu")})
	if err != nil || len(lu.Uploads) != 1 || *lu.Uploads[0].UploadId != *cr.UploadId {
		t.Fatalf("list uploads: %+v %v", lu, err)
	}

	// Out-of-order and too-small parts are rejected.
	_, err = e.client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{Bucket: aws.String("mpu"), Key: aws.String("big"), UploadId: cr.UploadId,
		MultipartUpload: &types.CompletedMultipartUpload{Parts: []types.CompletedPart{completed[1], completed[0]}}})
	if errCode(err) != "InvalidPartOrder" {
		t.Fatalf("order: %v", err)
	}

	done, err := e.client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{Bucket: aws.String("mpu"), Key: aws.String("big"), UploadId: cr.UploadId,
		MultipartUpload: &types.CompletedMultipartUpload{Parts: completed}})
	if err != nil {
		t.Fatal(err)
	}
	m1, m2 := md5.Sum(part1), md5.Sum(part2)
	both := md5.Sum(append(m1[:], m2[:]...))
	if want := fmt.Sprintf(`"%s-2"`, hex.EncodeToString(both[:])); *done.ETag != want {
		t.Fatalf("multipart etag %s want %s", *done.ETag, want)
	}

	full := append(append([]byte{}, part1...), part2...)
	got := e.get("mpu", "big")
	if got != string(full) {
		t.Fatalf("content mismatch: got %d bytes want %d", len(got), len(full))
	}
	// A range spanning the part boundary.
	r, err := e.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("mpu"), Key: aws.String("big"),
		Range: aws.String(fmt.Sprintf("bytes=%d-%d", len(part1)-10, len(part1)+9))})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(r.Body)
	r.Body.Close()
	if !bytes.Equal(b, full[len(part1)-10:len(part1)+10]) {
		t.Fatal("cross-part range mismatch")
	}
	// GET by part number.
	r, err = e.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("mpu"), Key: aws.String("big"), PartNumber: aws.Int32(2)})
	if err != nil {
		t.Fatal(err)
	}
	b, _ = io.ReadAll(r.Body)
	r.Body.Close()
	if !bytes.Equal(b, part2) || r.PartsCount == nil || *r.PartsCount != 2 {
		t.Fatalf("part 2: %d bytes, parts count %v", len(b), r.PartsCount)
	}
	h, _ := e.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("mpu"), Key: aws.String("big")})
	if *h.ContentType != "application/x-test" || h.Metadata["x"] != "y" {
		t.Fatalf("upload headers lost: %+v", h)
	}
	if n := e.eng.Len(); n != 2 {
		t.Fatalf("%d blobs, want 2 (unused part must be freed)", n)
	}

	// The upload is gone.
	_, err = e.client.ListParts(ctx, &s3.ListPartsInput{Bucket: aws.String("mpu"), Key: aws.String("big"), UploadId: cr.UploadId})
	if errCode(err) != "NoSuchUpload" {
		t.Fatalf("after complete: %v", err)
	}
}

func TestMultipartAbortAndPartCopy(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.mkBucket("mpu")
	src := randomBytes(6 << 20)
	e.client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("mpu"), Key: aws.String("src"), Body: bytes.NewReader(src)})

	cr, _ := e.client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String("mpu"), Key: aws.String("dst")})
	pc1, err := e.client.UploadPartCopy(ctx, &s3.UploadPartCopyInput{Bucket: aws.String("mpu"), Key: aws.String("dst"), UploadId: cr.UploadId,
		PartNumber: aws.Int32(1), CopySource: aws.String("mpu/src"), CopySourceRange: aws.String(fmt.Sprintf("bytes=0-%d", 5<<20-1))})
	if err != nil {
		t.Fatal(err)
	}
	pc2, err := e.client.UploadPartCopy(ctx, &s3.UploadPartCopyInput{Bucket: aws.String("mpu"), Key: aws.String("dst"), UploadId: cr.UploadId,
		PartNumber: aws.Int32(2), CopySource: aws.String("mpu/src"), CopySourceRange: aws.String(fmt.Sprintf("bytes=%d-%d", 5<<20, len(src)-1))})
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{Bucket: aws.String("mpu"), Key: aws.String("dst"), UploadId: cr.UploadId,
		MultipartUpload: &types.CompletedMultipartUpload{Parts: []types.CompletedPart{
			{ETag: pc1.CopyPartResult.ETag, PartNumber: aws.Int32(1)},
			{ETag: pc2.CopyPartResult.ETag, PartNumber: aws.Int32(2)},
		}}})
	if err != nil {
		t.Fatal(err)
	}
	if e.get("mpu", "dst") != string(src) {
		t.Fatal("part copy content mismatch")
	}

	ab, _ := e.client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String("mpu"), Key: aws.String("aborted")})
	e.client.UploadPart(ctx, &s3.UploadPartInput{Bucket: aws.String("mpu"), Key: aws.String("aborted"), UploadId: ab.UploadId,
		PartNumber: aws.Int32(1), Body: bytes.NewReader([]byte("x"))})
	before := e.eng.Len()
	if _, err := e.client.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{Bucket: aws.String("mpu"), Key: aws.String("aborted"), UploadId: ab.UploadId}); err != nil {
		t.Fatal(err)
	}
	if e.eng.Len() != before-1 {
		t.Fatal("abort did not free part blobs")
	}
	_, err = e.client.UploadPart(ctx, &s3.UploadPartInput{Bucket: aws.String("mpu"), Key: aws.String("aborted"), UploadId: ab.UploadId,
		PartNumber: aws.Int32(1), Body: bytes.NewReader([]byte("x"))})
	if errCode(err) != "NoSuchUpload" {
		t.Fatalf("upload after abort: %v", err)
	}
}

// TestUploadManager drives the SDK's concurrent multipart uploader and
// downloader, which is what most applications use for large files.
func TestUploadManager(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.mkBucket("tmgr")
	data := randomBytes(17 << 20)
	up := manager.NewUploader(e.client, func(u *manager.Uploader) { u.PartSize = 5 << 20; u.Concurrency = 4 })
	if _, err := up.Upload(ctx, &s3.PutObjectInput{Bucket: aws.String("tmgr"), Key: aws.String("file.bin"), Body: bytes.NewReader(data)}); err != nil {
		t.Fatal(err)
	}
	down := manager.NewDownloader(e.client, func(d *manager.Downloader) { d.PartSize = 5 << 20; d.Concurrency = 4 })
	buf := manager.NewWriteAtBuffer(nil)
	if _, err := down.Download(ctx, buf, &s3.GetObjectInput{Bucket: aws.String("tmgr"), Key: aws.String("file.bin")}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf.Bytes(), data) {
		t.Fatal("download mismatch")
	}
}

func TestPresignedURLs(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.mkBucket("share")
	ps := s3.NewPresignClient(e.client)

	putReq, err := ps.PresignPutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("share"), Key: aws.String("up.txt")}, s3.WithPresignExpires(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodPut, putReq.URL, strings.NewReader("via presigned put"))
	for k, vs := range putReq.SignedHeader {
		if k != "Host" {
			req.Header[k] = vs
		}
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("presigned put: %d", resp.StatusCode)
	}

	getReq, err := ps.PresignGetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("share"), Key: aws.String("up.txt")}, s3.WithPresignExpires(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	resp, err = http.Get(getReq.URL)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(b) != "via presigned put" {
		t.Fatalf("presigned get: %d %q", resp.StatusCode, b)
	}

	// Tampering with the URL breaks the signature.
	resp, err = http.Get(strings.Replace(getReq.URL, "up.txt", "other.txt", 1))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("tampered URL: %d", resp.StatusCode)
	}
}

// Over plain HTTP the SDK signs each chunk; over HTTPS it sends unsigned
// chunks with a trailing checksum. Both paths must work.
func TestChecksums(t *testing.T) {
	t.Run("http", func(t *testing.T) { testChecksums(t, newEnv(t)) })
	t.Run("https", func(t *testing.T) { testChecksums(t, newEnvWith(t, true)) })
}

func testChecksums(t *testing.T, e *env) {
	ctx := context.Background()
	e.mkBucket("cksum")
	for _, algo := range []types.ChecksumAlgorithm{types.ChecksumAlgorithmCrc32, types.ChecksumAlgorithmCrc32c, types.ChecksumAlgorithmSha1, types.ChecksumAlgorithmSha256, types.ChecksumAlgorithmCrc64nvme} {
		_, err := e.client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("cksum"), Key: aws.String(string(algo)),
			Body: bytes.NewReader([]byte("checksummed body")), ChecksumAlgorithm: algo})
		if err != nil {
			t.Fatalf("%s: %v", algo, err)
		}
	}
	// A wrong Content-MD5 is rejected and stores nothing.
	before := e.eng.Len()
	_, err := e.client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("cksum"), Key: aws.String("bad"),
		Body: strings.NewReader("abc"), ContentMD5: aws.String("1B2M2Y8AsgTpgAmY7PhCfg==")})
	if errCode(err) != "BadDigest" {
		t.Fatalf("bad md5: %v", err)
	}
	if e.eng.Len() != before {
		t.Fatal("rejected upload leaked a blob")
	}
}

func TestUnsupportedFeatures(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.mkBucket("nimpl")
	_, err := e.client.GetBucketAccelerateConfiguration(ctx, &s3.GetBucketAccelerateConfigurationInput{Bucket: aws.String("nimpl")})
	if errCode(err) != "NotImplemented" {
		t.Fatalf("accelerate: %v", err)
	}
	v, err := e.client.GetBucketVersioning(ctx, &s3.GetBucketVersioningInput{Bucket: aws.String("nimpl")})
	if err != nil || v.Status != "" {
		t.Fatalf("versioning: %+v %v", v, err)
	}
}
