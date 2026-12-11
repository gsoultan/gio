package s3api_test

import (
	"context"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/gsoultan/gio/s3api"
)

func TestPullThroughCache(t *testing.T) {
	up, cache := newEnv(t), newEnv(t)
	ctx := context.Background()
	up.mkBucket("origin")
	cache.mkBucket("mirror")
	cache.h.Targets = &s3api.Targets{
		Replication: []s3api.ReplicationTarget{{ID: "origin", Endpoint: up.srv.URL, AccessKey: testAK, SecretKey: testSK, PathStyle: true}},
		Cache:       []s3api.CacheBucket{{Bucket: "mirror", Target: "origin", RemoteBucket: "origin", RemotePrefix: "pub/"}},
	}
	_, err := up.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String("origin"), Key: aws.String("pub/a.txt"), Body: strings.NewReader("hello from upstream"),
		ContentType: aws.String("text/plain"), Metadata: map[string]string{"color": "blue"},
	})
	if err != nil {
		t.Fatal(err)
	}
	up.put("origin", "private.txt", "outside the prefix")

	// A miss is fetched, stored and served with the upstream headers.
	out, err := cache.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("mirror"), Key: aws.String("a.txt")})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(out.Body)
	out.Body.Close()
	if string(body) != "hello from upstream" || aws.ToString(out.ContentType) != "text/plain" || out.Metadata["color"] != "blue" {
		t.Fatalf("got %q %q %v", body, aws.ToString(out.ContentType), out.Metadata)
	}
	// The copy is local now: it survives the upstream object going away.
	if _, err := up.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String("origin"), Key: aws.String("pub/a.txt")}); err != nil {
		t.Fatal(err)
	}
	if got := cache.get("mirror", "a.txt"); got != "hello from upstream" {
		t.Fatalf("cached copy: %q", got)
	}
	list, err := cache.client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String("mirror")})
	if err != nil || len(list.Contents) != 1 {
		t.Fatalf("list: %v %v", list, err)
	}

	// Keys missing upstream, or outside the prefix, stay missing.
	for _, key := range []string{"nope.txt", "../private.txt"} {
		_, err = cache.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("mirror"), Key: aws.String(key)})
		if errCode(err) != "NoSuchKey" {
			t.Errorf("%s: %v", key, err)
		}
	}

	// HEAD fills too, and ranges work on the filled copy.
	up.put("origin", "pub/b.bin", "0123456789")
	head, err := cache.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("mirror"), Key: aws.String("b.bin")})
	if err != nil || aws.ToInt64(head.ContentLength) != 10 {
		t.Fatalf("head: %v %v", head, err)
	}
	r, err := cache.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("mirror"), Key: aws.String("b.bin"), Range: aws.String("bytes=2-4")})
	if err != nil {
		t.Fatal(err)
	}
	rb, _ := io.ReadAll(r.Body)
	r.Body.Close()
	if string(rb) != "234" {
		t.Fatalf("range: %q", rb)
	}

	// A local delete is honored: a delete marker is not refilled.
	cache.enableVersioning("mirror", types.BucketVersioningStatusEnabled)
	up.put("origin", "pub/c.txt", "c")
	cache.get("mirror", "c.txt")
	if _, err := cache.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String("mirror"), Key: aws.String("c.txt")}); err != nil {
		t.Fatal(err)
	}
	_, err = cache.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("mirror"), Key: aws.String("c.txt")})
	if errCode(err) != "NoSuchKey" {
		t.Fatalf("after local delete: %v", err)
	}

	// Concurrent misses share one fill and all get the object.
	up.put("origin", "pub/d.txt", strings.Repeat("d", 1<<20))
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			o, err := cache.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("mirror"), Key: aws.String("d.txt")})
			if err != nil {
				errs <- err
				return
			}
			n, _ := io.Copy(io.Discard, o.Body)
			o.Body.Close()
			if n != 1<<20 {
				errs <- io.ErrShortBuffer
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	vers, err := cache.client.ListObjectVersions(ctx, &s3.ListObjectVersionsInput{Bucket: aws.String("mirror"), Prefix: aws.String("d.txt")})
	if err != nil || len(vers.Versions) != 1 {
		t.Fatalf("one fill expected, got %d versions (%v)", len(vers.Versions), err)
	}

	// An unreachable upstream is a retryable error, not a missing key.
	up.srv.Close()
	_, err = cache.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("mirror"), Key: aws.String("e.txt")})
	if errCode(err) != "ServiceUnavailable" {
		t.Fatalf("upstream down: %v", err)
	}
}
