package s3api_test

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/feature/s3/manager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/gsoultan/gio/s3api"
)

func (e *env) getVersion(bucket, key, version string) (string, *s3.GetObjectOutput) {
	e.t.Helper()
	out, err := e.client.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key), VersionId: aws.String(version)})
	if err != nil {
		e.t.Fatalf("get %s@%s: %v", key, version, err)
	}
	defer out.Body.Close()
	b, _ := io.ReadAll(out.Body)
	return string(b), out
}

func (e *env) enableVersioning(bucket string, status types.BucketVersioningStatus) {
	e.t.Helper()
	_, err := e.client.PutBucketVersioning(context.Background(), &s3.PutBucketVersioningInput{
		Bucket:                  aws.String(bucket),
		VersioningConfiguration: &types.VersioningConfiguration{Status: status},
	})
	if err != nil {
		e.t.Fatal(err)
	}
}

func TestVersioning(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.mkBucket("ver")
	nullPut := e.put("ver", "k", "v0")
	if nullPut.VersionId != nil {
		t.Fatalf("unversioned bucket returned version id %q", *nullPut.VersionId)
	}
	e.enableVersioning("ver", types.BucketVersioningStatusEnabled)
	if v, _ := e.client.GetBucketVersioning(ctx, &s3.GetBucketVersioningInput{Bucket: aws.String("ver")}); v.Status != types.BucketVersioningStatusEnabled {
		t.Fatalf("status %q", v.Status)
	}
	v1 := aws.ToString(e.put("ver", "k", "v1").VersionId)
	v2 := aws.ToString(e.put("ver", "k", "v2").VersionId)
	if v1 == "" || v2 == "" || v1 == v2 {
		t.Fatalf("version ids %q %q", v1, v2)
	}
	if got := e.get("ver", "k"); got != "v2" {
		t.Fatalf("latest %q", got)
	}
	if got, out := e.getVersion("ver", "k", v1); got != "v1" || aws.ToString(out.VersionId) != v1 {
		t.Fatalf("v1 = %q", got)
	}
	if got, _ := e.getVersion("ver", "k", "null"); got != "v0" {
		t.Fatalf("null = %q", got)
	}

	// Simple delete leaves a marker; the key disappears from listings.
	del, err := e.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String("ver"), Key: aws.String("k")})
	if err != nil || !aws.ToBool(del.DeleteMarker) || del.VersionId == nil {
		t.Fatalf("delete: %+v %v", del, err)
	}
	if _, err := e.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("ver"), Key: aws.String("k")}); errCode(err) != "NoSuchKey" {
		t.Fatalf("get after delete: %v", err)
	}
	if _, err := e.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("ver"), Key: aws.String("k"), VersionId: del.VersionId}); err == nil {
		t.Fatal("HEAD on a delete marker version should fail")
	}
	l, _ := e.client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String("ver")})
	if len(l.Contents) != 0 {
		t.Fatalf("listed deleted key")
	}
	lv, err := e.client.ListObjectVersions(ctx, &s3.ListObjectVersionsInput{Bucket: aws.String("ver")})
	if err != nil {
		t.Fatal(err)
	}
	if len(lv.Versions) != 3 || len(lv.DeleteMarkers) != 1 || !aws.ToBool(lv.DeleteMarkers[0].IsLatest) {
		t.Fatalf("versions %d markers %d", len(lv.Versions), len(lv.DeleteMarkers))
	}
	if aws.ToString(lv.Versions[0].VersionId) != v2 || aws.ToBool(lv.Versions[0].IsLatest) {
		t.Fatalf("first version %+v", lv.Versions[0])
	}

	// Undelete by removing the marker, then copy an old version forward.
	if _, err := e.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String("ver"), Key: aws.String("k"), VersionId: del.VersionId}); err != nil {
		t.Fatal(err)
	}
	if got := e.get("ver", "k"); got != "v2" {
		t.Fatalf("after undelete %q", got)
	}
	cp, err := e.client.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String("ver"), Key: aws.String("restored"),
		CopySource: aws.String("ver/k?versionId=" + v1)})
	if err != nil || aws.ToString(cp.CopySourceVersionId) != v1 {
		t.Fatalf("copy old version: %+v %v", cp, err)
	}
	if got := e.get("ver", "restored"); got != "v1" {
		t.Fatalf("restored %q", got)
	}

	// Tags are per version.
	if _, err := e.client.PutObjectTagging(ctx, &s3.PutObjectTaggingInput{Bucket: aws.String("ver"), Key: aws.String("k"), VersionId: aws.String(v1),
		Tagging: &types.Tagging{TagSet: []types.Tag{{Key: aws.String("old"), Value: aws.String("yes")}}}}); err != nil {
		t.Fatal(err)
	}
	tg, _ := e.client.GetObjectTagging(ctx, &s3.GetObjectTaggingInput{Bucket: aws.String("ver"), Key: aws.String("k")})
	if len(tg.TagSet) != 0 {
		t.Fatalf("latest picked up v1's tags: %+v", tg.TagSet)
	}

	// Permanently delete one version; unknown ids are a NoSuchVersion.
	if _, err := e.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String("ver"), Key: aws.String("k"), VersionId: aws.String(v2)}); err != nil {
		t.Fatal(err)
	}
	if got := e.get("ver", "k"); got != "v1" {
		t.Fatalf("after removing v2 latest is %q", got)
	}
	if _, err := e.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("ver"), Key: aws.String("k"), VersionId: aws.String(v2)}); errCode(err) != "NoSuchVersion" {
		t.Fatalf("removed version: %v", err)
	}

	// Batch delete with versions empties the bucket, then it can go.
	lv, _ = e.client.ListObjectVersions(ctx, &s3.ListObjectVersionsInput{Bucket: aws.String("ver")})
	var ids []types.ObjectIdentifier
	for _, v := range lv.Versions {
		ids = append(ids, types.ObjectIdentifier{Key: v.Key, VersionId: v.VersionId})
	}
	for _, m := range lv.DeleteMarkers {
		ids = append(ids, types.ObjectIdentifier{Key: m.Key, VersionId: m.VersionId})
	}
	if _, err := e.client.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: aws.String("ver")}); errCode(err) != "BucketNotEmpty" {
		t.Fatalf("delete bucket with versions: %v", err)
	}
	dr, err := e.client.DeleteObjects(ctx, &s3.DeleteObjectsInput{Bucket: aws.String("ver"), Delete: &types.Delete{Objects: ids}})
	if err != nil || len(dr.Errors) != 0 || len(dr.Deleted) != len(ids) {
		t.Fatalf("batch delete: %+v %v", dr, err)
	}
	if _, err := e.client.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: aws.String("ver")}); err != nil {
		t.Fatal(err)
	}
}

func TestVersioningSuspended(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.mkBucket("susp")
	e.enableVersioning("susp", types.BucketVersioningStatusEnabled)
	v1 := aws.ToString(e.put("susp", "k", "kept").VersionId)
	e.enableVersioning("susp", types.BucketVersioningStatusSuspended)
	if id := aws.ToString(e.put("susp", "k", "null-1").VersionId); id != "" {
		t.Fatalf("suspended put should not return a version id, got %q", id)
	}
	e.put("susp", "k", "null-2")
	lv, _ := e.client.ListObjectVersions(ctx, &s3.ListObjectVersionsInput{Bucket: aws.String("susp")})
	if len(lv.Versions) != 2 {
		t.Fatalf("want the enabled-era version plus one null version, got %d", len(lv.Versions))
	}
	if got, _ := e.getVersion("susp", "k", v1); got != "kept" {
		t.Fatalf("old version %q", got)
	}
	if got := e.get("susp", "k"); got != "null-2" {
		t.Fatalf("latest %q", got)
	}
}

func TestVersionListingPagination(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.mkBucket("pages")
	e.enableVersioning("pages", types.BucketVersioningStatusEnabled)
	want := 0
	for _, k := range []string{"a", "b/1", "b/2", "c"} {
		for i := 0; i < 3; i++ {
			e.put("pages", k, fmt.Sprint(i))
			want++
		}
	}
	p := s3.NewListObjectVersionsPaginator(e.client, &s3.ListObjectVersionsInput{Bucket: aws.String("pages"), MaxKeys: aws.Int32(2)})
	seen := map[string]bool{}
	for p.HasMorePages() {
		out, err := p.NextPage(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range out.Versions {
			id := aws.ToString(v.Key) + "@" + aws.ToString(v.VersionId)
			if seen[id] {
				t.Fatalf("duplicate %s", id)
			}
			seen[id] = true
		}
	}
	if len(seen) != want {
		t.Fatalf("saw %d versions, want %d", len(seen), want)
	}
}

func anonGet(t *testing.T, url string) (int, string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestBucketPolicy(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.mkBucket("site")
	e.put("site", "public/index.html", "<h1>hi</h1>")
	e.put("site", "private/secret.txt", "secret")

	if code, _ := anonGet(t, e.srv.URL+"/site/public/index.html"); code != http.StatusForbidden {
		t.Fatalf("anonymous read before policy: %d", code)
	}
	if _, err := e.client.GetBucketPolicy(ctx, &s3.GetBucketPolicyInput{Bucket: aws.String("site")}); errCode(err) != "NoSuchBucketPolicy" {
		t.Fatalf("no policy yet: %v", err)
	}
	doc := `{
	  "Version": "2012-10-17",
	  "Statement": [
	    {"Sid": "PublicRead", "Effect": "Allow", "Principal": "*", "Action": "s3:GetObject", "Resource": "arn:aws:s3:::site/public/*"},
	    {"Sid": "OtherCanList", "Effect": "Allow", "Principal": {"AWS": ["other"]}, "Action": "s3:ListBucket", "Resource": "arn:aws:s3:::site",
	     "Condition": {"StringLike": {"s3:prefix": "public/*"}}},
	    {"Sid": "NoDeletes", "Effect": "Deny", "Principal": "*", "Action": "s3:DeleteObject", "Resource": "arn:aws:s3:::site/public/*"}
	  ]
	}`
	if _, err := e.client.PutBucketPolicy(ctx, &s3.PutBucketPolicyInput{Bucket: aws.String("site"), Policy: aws.String(doc)}); err != nil {
		t.Fatal(err)
	}
	got, err := e.client.GetBucketPolicy(ctx, &s3.GetBucketPolicyInput{Bucket: aws.String("site")})
	if err != nil || !strings.Contains(aws.ToString(got.Policy), "PublicRead") {
		t.Fatalf("get policy: %v", err)
	}
	st, err := e.client.GetBucketPolicyStatus(ctx, &s3.GetBucketPolicyStatusInput{Bucket: aws.String("site")})
	if err != nil || !aws.ToBool(st.PolicyStatus.IsPublic) {
		t.Fatalf("policy status: %+v %v", st, err)
	}

	if code, body := anonGet(t, e.srv.URL+"/site/public/index.html"); code != http.StatusOK || body != "<h1>hi</h1>" {
		t.Fatalf("anonymous public read: %d %q", code, body)
	}
	if code, _ := anonGet(t, e.srv.URL+"/site/private/secret.txt"); code != http.StatusForbidden {
		t.Fatalf("anonymous private read: %d", code)
	}
	if code, _ := anonGet(t, e.srv.URL+"/site"); code != http.StatusForbidden {
		t.Fatalf("anonymous list: %d", code)
	}

	other := clientFor(e.srv.URL, "OTHER", "other-secret-key")
	if _, err := other.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String("site"), Prefix: aws.String("public/")}); err != nil {
		t.Fatalf("other user list public/: %v", err)
	}
	if _, err := other.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String("site"), Prefix: aws.String("private/")}); errCode(err) != "AccessDenied" {
		t.Fatalf("other user list private/: %v", err)
	}
	if _, err := other.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("site"), Key: aws.String("x"), Body: strings.NewReader("x")}); errCode(err) != "AccessDenied" {
		t.Fatalf("other user write: %v", err)
	}
	// The explicit Deny binds the owner too.
	if _, err := e.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String("site"), Key: aws.String("public/index.html")}); errCode(err) != "AccessDenied" {
		t.Fatalf("owner delete under deny: %v", err)
	}
	// ...but never locks the owner out of the policy itself.
	if _, err := e.client.DeleteBucketPolicy(ctx, &s3.DeleteBucketPolicyInput{Bucket: aws.String("site")}); err != nil {
		t.Fatal(err)
	}
	if code, _ := anonGet(t, e.srv.URL+"/site/public/index.html"); code != http.StatusForbidden {
		t.Fatalf("anonymous read after policy removal: %d", code)
	}

	for _, bad := range []string{
		`not json`,
		`{"Statement": [{"Effect": "Allow", "Principal": "*", "Action": "s3:GetObject", "Resource": "arn:aws:s3:::elsewhere/*"}]}`,
		`{"Statement": [{"Effect": "Maybe", "Principal": "*", "Action": "s3:GetObject", "Resource": "arn:aws:s3:::site/*"}]}`,
		`{"Statement": [{"Effect": "Allow", "Principal": "*", "Action": "s3:GetObject", "Resource": "arn:aws:s3:::site/*", "Condition": {"Bogus": {"a": "b"}}}]}`,
	} {
		if _, err := e.client.PutBucketPolicy(ctx, &s3.PutBucketPolicyInput{Bucket: aws.String("site"), Policy: aws.String(bad)}); errCode(err) != "MalformedPolicy" {
			t.Errorf("bad policy %q: %v", bad, err)
		}
	}
}

func TestSSES3(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.mkBucket("enc")
	body := randomBytes(200 << 10)
	out, err := e.client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("enc"), Key: aws.String("k"),
		Body: bytes.NewReader(body), ServerSideEncryption: types.ServerSideEncryptionAes256})
	if err != nil || out.ServerSideEncryption != types.ServerSideEncryptionAes256 {
		t.Fatalf("put: %+v %v", out, err)
	}
	sum := md5.Sum(body)
	if aws.ToString(out.ETag) != fmt.Sprintf(`"%x"`, sum) {
		t.Fatalf("etag %s is not the plaintext md5", aws.ToString(out.ETag))
	}
	// The stored bytes are not the plaintext.
	for _, blob := range e.eng.All() {
		if bytes.Contains(blob, body[:1024]) {
			t.Fatal("plaintext found in the engine")
		}
	}
	g, err := e.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("enc"), Key: aws.String("k"), Range: aws.String("bytes=70000-140000")})
	if err != nil || g.ServerSideEncryption != types.ServerSideEncryptionAes256 {
		t.Fatalf("ranged get: %v", err)
	}
	part, _ := io.ReadAll(g.Body)
	if !bytes.Equal(part, body[70000:140001]) {
		t.Fatal("ranged read of an encrypted object returned the wrong bytes")
	}

	// Bucket default encryption applies to plain PUTs, copies and
	// multipart uploads.
	if _, err := e.client.GetBucketEncryption(ctx, &s3.GetBucketEncryptionInput{Bucket: aws.String("enc")}); errCode(err) != "ServerSideEncryptionConfigurationNotFoundError" {
		t.Fatalf("no default yet: %v", err)
	}
	if _, err := e.client.PutBucketEncryption(ctx, &s3.PutBucketEncryptionInput{Bucket: aws.String("enc"),
		ServerSideEncryptionConfiguration: &types.ServerSideEncryptionConfiguration{Rules: []types.ServerSideEncryptionRule{{
			ApplyServerSideEncryptionByDefault: &types.ServerSideEncryptionByDefault{SSEAlgorithm: types.ServerSideEncryptionAes256},
		}}}}); err != nil {
		t.Fatal(err)
	}
	ge, err := e.client.GetBucketEncryption(ctx, &s3.GetBucketEncryptionInput{Bucket: aws.String("enc")})
	if err != nil || ge.ServerSideEncryptionConfiguration.Rules[0].ApplyServerSideEncryptionByDefault.SSEAlgorithm != types.ServerSideEncryptionAes256 {
		t.Fatalf("get bucket encryption: %v", err)
	}
	if out := e.put("enc", "default", "plain put"); out.ServerSideEncryption != types.ServerSideEncryptionAes256 {
		t.Fatal("bucket default not applied")
	}
	h, _ := e.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("enc"), Key: aws.String("default")})
	if h.ServerSideEncryption != types.ServerSideEncryptionAes256 {
		t.Fatal("HEAD does not report encryption")
	}
	big := randomBytes(12 << 20)
	up := manager.NewUploader(e.client, func(u *manager.Uploader) { u.PartSize = 5 << 20 })
	if _, err := up.Upload(ctx, &s3.PutObjectInput{Bucket: aws.String("enc"), Key: aws.String("big"), Body: bytes.NewReader(big)}); err != nil {
		t.Fatal(err)
	}
	gb, err := e.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("enc"), Key: aws.String("big"), Range: aws.String("bytes=5242870-5242890")})
	if err != nil {
		t.Fatal(err)
	}
	across, _ := io.ReadAll(gb.Body)
	if !bytes.Equal(across, big[5242870:5242891]) || gb.ServerSideEncryption != types.ServerSideEncryptionAes256 {
		t.Fatal("range across encrypted parts is wrong")
	}
	if _, err := e.client.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String("enc"), Key: aws.String("copy"), CopySource: aws.String("enc/k")}); err != nil {
		t.Fatal(err)
	}
	if got := e.get("enc", "copy"); got != string(body) {
		t.Fatal("copy of encrypted object differs")
	}
	e.h.KMSKeys = nil
	if _, err := e.client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("enc"), Key: aws.String("kms"), Body: strings.NewReader("x"),
		ServerSideEncryption: types.ServerSideEncryptionAwsKms}); errCode(err) != "NotImplemented" {
		t.Fatalf("kms without a key service: %v", err)
	}
}

func TestSSEC(t *testing.T) {
	e := newEnvWith(t, true)
	ctx := context.Background()
	e.mkBucket("ssec")
	key := bytes.Repeat([]byte("k"), 32)
	sum := md5.Sum(key)
	k64, sum64 := base64.StdEncoding.EncodeToString(key), base64.StdEncoding.EncodeToString(sum[:])
	body := randomBytes(100 << 10)
	_, err := e.client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("ssec"), Key: aws.String("k"), Body: bytes.NewReader(body),
		SSECustomerAlgorithm: aws.String("AES256"), SSECustomerKey: aws.String(k64), SSECustomerKeyMD5: aws.String(sum64)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("ssec"), Key: aws.String("k")}); errCode(err) != "InvalidRequest" {
		t.Fatalf("get without key: %v", err)
	}
	wrong := bytes.Repeat([]byte("x"), 32)
	wsum := md5.Sum(wrong)
	if _, err := e.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("ssec"), Key: aws.String("k"), SSECustomerAlgorithm: aws.String("AES256"),
		SSECustomerKey: aws.String(base64.StdEncoding.EncodeToString(wrong)), SSECustomerKeyMD5: aws.String(base64.StdEncoding.EncodeToString(wsum[:]))}); errCode(err) != "AccessDenied" {
		t.Fatalf("get with wrong key: %v", err)
	}
	g, err := e.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("ssec"), Key: aws.String("k"),
		SSECustomerAlgorithm: aws.String("AES256"), SSECustomerKey: aws.String(k64), SSECustomerKeyMD5: aws.String(sum64)})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(g.Body)
	if !bytes.Equal(got, body) || aws.ToString(g.SSECustomerKeyMD5) != sum64 {
		t.Fatal("SSE-C round trip failed")
	}
	// Copy out of SSE-C into a plaintext object.
	if _, err := e.client.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String("ssec"), Key: aws.String("plain"), CopySource: aws.String("ssec/k"),
		CopySourceSSECustomerAlgorithm: aws.String("AES256"), CopySourceSSECustomerKey: aws.String(k64), CopySourceSSECustomerKeyMD5: aws.String(sum64)}); err != nil {
		t.Fatal(err)
	}
	if e.get("ssec", "plain") != string(body) {
		t.Fatal("copy from SSE-C differs")
	}

	// SSE-C over plain HTTP is refused, as in S3.
	plain := newEnv(t)
	plain.mkBucket("ssec")
	if _, err := plain.client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("ssec"), Key: aws.String("k"), Body: strings.NewReader("x"),
		SSECustomerAlgorithm: aws.String("AES256"), SSECustomerKey: aws.String(k64), SSECustomerKeyMD5: aws.String(sum64)}); errCode(err) != "InvalidRequest" {
		t.Fatalf("SSE-C over http: %v", err)
	}
}

func TestLifecycle(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	now := t0
	clock := func() time.Time { return now }
	e.h.Now, e.store.Now = clock, clock
	e.h.LifecycleDay = time.Hour // one "day" per hour keeps the test fast
	e.mkBucket("lifecycle")
	e.enableVersioning("lifecycle", types.BucketVersioningStatusEnabled)

	if _, err := e.client.GetBucketLifecycleConfiguration(ctx, &s3.GetBucketLifecycleConfigurationInput{Bucket: aws.String("lifecycle")}); errCode(err) != "NoSuchLifecycleConfiguration" {
		t.Fatalf("no config yet: %v", err)
	}
	_, err := e.client.PutBucketLifecycleConfiguration(ctx, &s3.PutBucketLifecycleConfigurationInput{Bucket: aws.String("lifecycle"),
		LifecycleConfiguration: &types.BucketLifecycleConfiguration{Rules: []types.LifecycleRule{
			{ID: aws.String("tmp"), Status: types.ExpirationStatusEnabled, Filter: &types.LifecycleRuleFilter{Prefix: aws.String("tmp/")},
				Expiration: &types.LifecycleExpiration{Days: aws.Int32(1)}},
			{ID: aws.String("old-versions"), Status: types.ExpirationStatusEnabled, Filter: &types.LifecycleRuleFilter{Prefix: aws.String("")},
				NoncurrentVersionExpiration:    &types.NoncurrentVersionExpiration{NoncurrentDays: aws.Int32(2)},
				AbortIncompleteMultipartUpload: &types.AbortIncompleteMultipartUpload{DaysAfterInitiation: aws.Int32(1)}},
			{ID: aws.String("disabled"), Status: types.ExpirationStatusDisabled, Filter: &types.LifecycleRuleFilter{Prefix: aws.String("keep/")},
				Expiration: &types.LifecycleExpiration{Days: aws.Int32(1)}},
		}}})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := e.client.GetBucketLifecycleConfiguration(ctx, &s3.GetBucketLifecycleConfigurationInput{Bucket: aws.String("lifecycle")})
	if err != nil || len(cfg.Rules) != 3 {
		t.Fatalf("get config: %+v %v", cfg, err)
	}

	e.put("lifecycle", "tmp/a", "scratch")
	e.put("lifecycle", "keep/b", "v1")
	now = t0.Add(30 * time.Minute)
	e.put("lifecycle", "keep/b", "v2")
	if _, err := e.client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String("lifecycle"), Key: aws.String("pending")}); err != nil {
		t.Fatal(err)
	}
	h, _ := e.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("lifecycle"), Key: aws.String("tmp/a")})
	if !strings.Contains(aws.ToString(h.Expiration), `rule-id="tmp"`) {
		t.Fatalf("x-amz-expiration = %q", aws.ToString(h.Expiration))
	}

	run := func(at time.Duration) s3api.LifecycleStats {
		t.Helper()
		now = t0.Add(at)
		st, err := e.h.RunLifecycle(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	versions := func() []string {
		lv, err := e.client.ListObjectVersions(ctx, &s3.ListObjectVersionsInput{Bucket: aws.String("lifecycle")})
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, v := range lv.Versions {
			out = append(out, aws.ToString(v.Key))
		}
		for _, m := range lv.DeleteMarkers {
			out = append(out, aws.ToString(m.Key)+"(dm)")
		}
		return out
	}

	if st := run(40 * time.Minute); st.Expired+st.NoncurrentGone+st.UploadsAborted != 0 {
		t.Fatalf("acted too early: %+v", st)
	}
	st := run(61 * time.Minute)
	if st.Expired != 1 || st.UploadsAborted != 0 || st.NoncurrentGone != 0 {
		t.Fatalf("after one day: %+v", st)
	}
	if _, err := e.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("lifecycle"), Key: aws.String("tmp/a")}); errCode(err) != "NoSuchKey" {
		t.Fatalf("expired object still readable: %v", err)
	}
	// The upload started at 30m, so it is aborted after 90m.
	if st := run(151 * time.Minute); st.NoncurrentGone != 1 || st.UploadsAborted != 1 {
		t.Fatalf("after 2.5 days: %+v (versions %v)", st, versions())
	}
	// tmp/a's old version went noncurrent at 61m, so it goes at 181m, and
	// its delete marker, now alone, goes with it.
	if st := run(182 * time.Minute); st.NoncurrentGone != 1 || st.MarkersRemoved != 1 {
		t.Fatalf("after 3 days: %+v (versions %v)", st, versions())
	}
	if got := versions(); len(got) != 1 || got[0] != "keep/b" {
		t.Fatalf("left over: %v", got)
	}
	if e.get("lifecycle", "keep/b") != "v2" {
		t.Fatal("current version of keep/b lost")
	}

	bad := `<LifecycleConfiguration><Rule><ID>t</ID><Status>Enabled</Status><Filter><Prefix></Prefix></Filter><Transition><Days>30</Days><StorageClass>COLD</StorageClass></Transition></Rule></LifecycleConfiguration>`
	req, _ := http.NewRequest(http.MethodPut, e.srv.URL+"/lifecycle?lifecycle", strings.NewReader(bad))
	signRequest(t, req, []byte(bad))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("transition to an unknown tier: %d", resp.StatusCode)
	}
	if _, err := e.client.DeleteBucketLifecycle(ctx, &s3.DeleteBucketLifecycleInput{Bucket: aws.String("lifecycle")}); err != nil {
		t.Fatal(err)
	}
}

func TestACLReportsOwner(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.mkBucket("acl")
	e.put("acl", "k", "x")
	a, err := e.client.GetBucketAcl(ctx, &s3.GetBucketAclInput{Bucket: aws.String("acl")})
	if err != nil || len(a.Grants) != 1 || a.Grants[0].Permission != types.PermissionFullControl {
		t.Fatalf("bucket acl: %+v %v", a, err)
	}
	if _, err := e.client.GetObjectAcl(ctx, &s3.GetObjectAclInput{Bucket: aws.String("acl"), Key: aws.String("k")}); err != nil {
		t.Fatal(err)
	}
}

// signRequest signs a raw request with the test credentials.
func signRequest(t *testing.T, req *http.Request, body []byte) {
	t.Helper()
	sum := sha256.Sum256(body)
	h := hex.EncodeToString(sum[:])
	req.Header.Set("X-Amz-Content-Sha256", h)
	err := v4.NewSigner().SignHTTP(context.Background(), aws.Credentials{AccessKeyID: testAK, SecretAccessKey: testSK},
		req, h, "s3", "us-east-1", time.Now())
	if err != nil {
		t.Fatal(err)
	}
}
