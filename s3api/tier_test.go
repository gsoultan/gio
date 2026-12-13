package s3api_test

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/gsoultan/gio/s3api"
)

func TestLifecycleTransitions(t *testing.T) {
	cold, e := newEnv(t), newEnv(t)
	ctx := context.Background()
	cold.mkBucket("archive")
	e.h.Targets = &s3api.Targets{
		Replication: []s3api.ReplicationTarget{{ID: "cold", Endpoint: cold.srv.URL, AccessKey: testAK, SecretKey: testSK, PathStyle: true}},
		Tiers:       []s3api.Tier{{StorageClass: "COLD", Target: "cold", Bucket: "archive", Prefix: "gio/"}},
	}
	e.h.MinPartSize = 1
	e.mkBucket("data")
	e.enableVersioning("data", types.BucketVersioningStatusEnabled)
	big := randomBytes(300 << 10)
	e.put("data", "logs/plain", string(big))
	if _, err := e.client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("data"), Key: aws.String("logs/enc"),
		Body: bytes.NewReader(big), ServerSideEncryption: types.ServerSideEncryptionAes256}); err != nil {
		t.Fatal(err)
	}
	old := e.put("data", "logs/versioned", "old version")
	cur := e.put("data", "logs/versioned", "new version")
	e.put("data", "keep/x", "stays")
	// A multipart object, encrypted, moves as one remote object.
	mp, err := e.client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String("data"), Key: aws.String("logs/mp"),
		ServerSideEncryption: types.ServerSideEncryptionAes256})
	if err != nil {
		t.Fatal(err)
	}
	var parts []types.CompletedPart
	for i, chunk := range [][]byte{big[:100000], big[100000:250000], big[250000:]} {
		up, err := e.client.UploadPart(ctx, &s3.UploadPartInput{Bucket: aws.String("data"), Key: aws.String("logs/mp"), UploadId: mp.UploadId,
			PartNumber: aws.Int32(int32(i + 1)), Body: bytes.NewReader(chunk)})
		if err != nil {
			t.Fatal(err)
		}
		parts = append(parts, types.CompletedPart{ETag: up.ETag, PartNumber: aws.Int32(int32(i + 1))})
	}
	if _, err := e.client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{Bucket: aws.String("data"), Key: aws.String("logs/mp"),
		UploadId: mp.UploadId, MultipartUpload: &types.CompletedMultipartUpload{Parts: parts}}); err != nil {
		t.Fatal(err)
	}

	_, err = e.client.PutBucketLifecycleConfiguration(ctx, &s3.PutBucketLifecycleConfigurationInput{Bucket: aws.String("data"),
		LifecycleConfiguration: &types.BucketLifecycleConfiguration{Rules: []types.LifecycleRule{{
			ID: aws.String("cold-logs"), Status: types.ExpirationStatusEnabled, Filter: &types.LifecycleRuleFilter{Prefix: aws.String("logs/")},
			Transitions:                  []types.Transition{{Days: aws.Int32(30), StorageClass: "COLD"}},
			NoncurrentVersionTransitions: []types.NoncurrentVersionTransition{{NoncurrentDays: aws.Int32(1), StorageClass: types.TransitionStorageClassGlacier}},
		}, {
			ID: aws.String("ia"), Status: types.ExpirationStatusEnabled, Filter: &types.LifecycleRuleFilter{Prefix: aws.String("keep/")},
			Transitions: []types.Transition{{Days: aws.Int32(10), StorageClass: types.TransitionStorageClassStandardIa}},
		}}}})
	if err != nil {
		t.Fatal(err)
	}
	usedBefore := e.eng.Len()
	if st, err := e.h.RunLifecycle(ctx); err != nil || st.Transitioned != 0 {
		t.Fatalf("nothing is due yet: %+v %v", st, err)
	}
	e.h.Now = func() time.Time { return time.Now().Add(40 * 24 * time.Hour) }
	st, err := e.h.RunLifecycle(ctx)
	if err != nil || st.Transitioned != 6 {
		t.Fatalf("transitions: %+v %v", st, err)
	}
	if e.eng.Len() >= usedBefore-3 {
		t.Fatalf("local blobs not freed: %d -> %d", usedBefore, e.eng.Len())
	}
	// The tier holds ciphertext only.
	listing, err := cold.client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String("archive")})
	if err != nil || len(listing.Contents) != 4 {
		t.Fatalf("tier objects: %v %v", listing, err)
	}
	for _, blob := range cold.eng.All() {
		if bytes.Contains(blob, big[260000:262000]) && len(blob) != len(big) {
			t.Fatal("encrypted data reached the tier in the clear")
		}
	}
	// Moved versions read back transparently, whole and in ranges.
	for _, key := range []string{"logs/plain", "logs/enc", "logs/mp"} {
		if got := e.get("data", key); got != string(big) {
			t.Fatalf("%s: read from tier differs", key)
		}
		out, err := e.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("data"), Key: aws.String(key), Range: aws.String("bytes=99000-260000")})
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(out.Body)
		out.Body.Close()
		if !bytes.Equal(b, big[99000:260001]) || out.StorageClass != "COLD" {
			t.Fatalf("%s: ranged read from tier (%s)", key, out.StorageClass)
		}
	}
	head, err := e.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("data"), Key: aws.String("keep/x")})
	if err != nil || head.StorageClass != types.StorageClassStandardIa {
		t.Fatalf("label-only transition: %+v %v", head, err)
	}
	if e.get("data", "keep/x") != "stays" {
		t.Fatal("keep/x")
	}
	vers, err := e.client.ListObjectVersions(ctx, &s3.ListObjectVersionsInput{Bucket: aws.String("data"), Prefix: aws.String("logs/versioned")})
	if err != nil {
		t.Fatal(err)
	}
	classes := map[string]string{}
	for _, v := range vers.Versions {
		classes[aws.ToString(v.VersionId)] = string(v.StorageClass)
	}
	// The noncurrent rule names GLACIER, which has no tier here, so only
	// the label changes.
	if classes[aws.ToString(old.VersionId)] != "GLACIER" || classes[aws.ToString(cur.VersionId)] != "COLD" {
		t.Fatalf("version classes: %v", classes)
	}
	if _, body := e.getVersion("data", "logs/versioned", aws.ToString(old.VersionId)); body.StorageClass != types.StorageClassGlacier {
		t.Fatalf("GLACIER version: %v", body.StorageClass)
	}
	// Deleting a moved version deletes its tier copy.
	if _, err := e.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String("data"), Key: aws.String("logs/versioned"), VersionId: cur.VersionId}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		listing, err = cold.client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String("archive")})
		if err == nil && len(listing.Contents) == 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("tier copy not deleted: %v %v", len(listing.Contents), err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Copies of moved objects are new local objects.
	if _, err := e.client.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String("data"), Key: aws.String("back"), CopySource: aws.String("data/logs/enc")}); err != nil {
		t.Fatal(err)
	}
	if e.get("data", "back") != string(big) {
		t.Fatal("copy of a moved object")
	}
	_ = strings.NewReader
}
