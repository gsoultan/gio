package s3api_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awskms "github.com/aws/aws-sdk-go-v2/service/kms"
	kmstypes "github.com/aws/aws-sdk-go-v2/service/kms/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

func kmsClient(url, ak, sk string) *awskms.Client {
	return awskms.New(awskms.Options{
		BaseEndpoint: aws.String(url), Region: "us-east-1",
		Credentials: credentials.NewStaticCredentialsProvider(ak, sk, ""),
		Retryer:     aws.NopRetryer{},
	})
}

func TestSSEKMS(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	kc := kmsClient(e.srv.URL, testAK, testSK)
	e.mkBucket("vault")

	created, err := kc.CreateKey(ctx, &awskms.CreateKeyInput{Description: aws.String("app data")})
	if err != nil {
		t.Fatal(err)
	}
	keyID := aws.ToString(created.KeyMetadata.KeyId)
	keyARN := aws.ToString(created.KeyMetadata.Arn)
	if !strings.HasSuffix(keyARN, ":root:key/"+keyID) || created.KeyMetadata.KeyState != kmstypes.KeyStateEnabled {
		t.Fatalf("create key: %+v", created.KeyMetadata)
	}
	if _, err := kc.CreateAlias(ctx, &awskms.CreateAliasInput{AliasName: aws.String("alias/app"), TargetKeyId: aws.String(keyID)}); err != nil {
		t.Fatal(err)
	}
	list, err := kc.ListKeys(ctx, &awskms.ListKeysInput{})
	if err != nil || len(list.Keys) != 1 {
		t.Fatalf("list keys: %+v %v", list, err)
	}

	body := randomBytes(150 << 10)
	ectx := base64.StdEncoding.EncodeToString([]byte(`{"team":"data"}`))
	out, err := e.client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("vault"), Key: aws.String("a"), Body: bytes.NewReader(body),
		ServerSideEncryption: types.ServerSideEncryptionAwsKms, SSEKMSKeyId: aws.String("alias/app"), SSEKMSEncryptionContext: aws.String(ectx)})
	if err != nil || out.ServerSideEncryption != types.ServerSideEncryptionAwsKms || aws.ToString(out.SSEKMSKeyId) != keyARN {
		t.Fatalf("put: %+v %v", out, err)
	}
	for _, blob := range e.eng.All() {
		if bytes.Contains(blob, body[:1024]) {
			t.Fatal("plaintext found in the engine")
		}
	}
	g, err := e.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("vault"), Key: aws.String("a"), Range: aws.String("bytes=1000-99999")})
	if err != nil || g.ServerSideEncryption != types.ServerSideEncryptionAwsKms || aws.ToString(g.SSEKMSKeyId) != keyARN {
		t.Fatalf("get: %+v %v", g, err)
	}
	got, _ := io.ReadAll(g.Body)
	g.Body.Close()
	if !bytes.Equal(got, body[1000:100000]) {
		t.Fatal("ranged read returned the wrong bytes")
	}

	// The default key is created on first use.
	out, err = e.client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("vault"), Key: aws.String("b"), Body: strings.NewReader("bee"),
		ServerSideEncryption: types.ServerSideEncryptionAwsKms})
	if err != nil || out.SSEKMSKeyId == nil || aws.ToString(out.SSEKMSKeyId) == keyARN {
		t.Fatalf("default key: %+v %v", out, err)
	}
	if d, err := kc.DescribeKey(ctx, &awskms.DescribeKeyInput{KeyId: aws.String("alias/aws/s3")}); err != nil || d.KeyMetadata.KeyManager != kmstypes.KeyManagerTypeAws {
		t.Fatalf("describe default key: %v", err)
	}

	// Bucket default encryption with a key; multipart and copies use it.
	_, err = e.client.PutBucketEncryption(ctx, &s3.PutBucketEncryptionInput{Bucket: aws.String("vault"),
		ServerSideEncryptionConfiguration: &types.ServerSideEncryptionConfiguration{Rules: []types.ServerSideEncryptionRule{{
			ApplyServerSideEncryptionByDefault: &types.ServerSideEncryptionByDefault{SSEAlgorithm: types.ServerSideEncryptionAwsKms, KMSMasterKeyID: aws.String(keyID)},
			BucketKeyEnabled:                   aws.Bool(true),
		}}}})
	if err != nil {
		t.Fatal(err)
	}
	enc, err := e.client.GetBucketEncryption(ctx, &s3.GetBucketEncryptionInput{Bucket: aws.String("vault")})
	if err != nil || aws.ToString(enc.ServerSideEncryptionConfiguration.Rules[0].ApplyServerSideEncryptionByDefault.KMSMasterKeyID) != keyID {
		t.Fatalf("get encryption: %v", err)
	}
	e.put("vault", "c", "sea")
	h, err := e.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("vault"), Key: aws.String("c")})
	if err != nil || h.ServerSideEncryption != types.ServerSideEncryptionAwsKms || aws.ToString(h.SSEKMSKeyId) != keyARN || !aws.ToBool(h.BucketKeyEnabled) {
		t.Fatalf("head default-encrypted: %+v %v", h, err)
	}
	if _, err := e.client.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String("vault"), Key: aws.String("a2"), CopySource: aws.String("vault/a")}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal([]byte(e.get("vault", "a2")), body) {
		t.Fatal("copy of a KMS object")
	}

	// Another account cannot use our key.
	other := clientFor(e.srv.URL, "OTHER", "other-secret-key")
	if _, err := other.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("theirs")}); err != nil {
		t.Fatal(err)
	}
	_, err = other.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("theirs"), Key: aws.String("x"), Body: strings.NewReader("x"),
		ServerSideEncryption: types.ServerSideEncryptionAwsKms, SSEKMSKeyId: aws.String(keyARN)})
	if errCode(err) != "InvalidArgument" {
		t.Fatalf("foreign key: %v", err)
	}

	// Disabling the key makes its objects unreadable until it is enabled.
	if _, err := kc.DisableKey(ctx, &awskms.DisableKeyInput{KeyId: aws.String(keyID)}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("vault"), Key: aws.String("a")}); errCode(err) != "KMS.DisabledException" {
		t.Fatalf("read with disabled key: %v", err)
	}
	if _, err := kc.EnableKey(ctx, &awskms.EnableKeyInput{KeyId: aws.String(keyID)}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal([]byte(e.get("vault", "a")), body) {
		t.Fatal("read after enabling the key")
	}
	sched, err := kc.ScheduleKeyDeletion(ctx, &awskms.ScheduleKeyDeletionInput{KeyId: aws.String(keyID), PendingWindowInDays: aws.Int32(7)})
	if err != nil || sched.KeyState != kmstypes.KeyStatePendingDeletion {
		t.Fatalf("schedule deletion: %+v %v", sched, err)
	}
	if _, err := e.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("vault"), Key: aws.String("a")}); errCode(err) != "KMS.KMSInvalidStateException" {
		t.Fatalf("read with key pending deletion: %v", err)
	}
	if _, err := kc.CancelKeyDeletion(ctx, &awskms.CancelKeyDeletionInput{KeyId: aws.String(keyID)}); err != nil {
		t.Fatal(err)
	}
	if _, err := kc.EnableKey(ctx, &awskms.EnableKeyInput{KeyId: aws.String(keyID)}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("vault"), Key: aws.String("d"), Body: strings.NewReader("d"),
		ServerSideEncryption: "aws:kms:dsse"}); errCode(err) != "NotImplemented" {
		t.Fatalf("dsse: %v", err)
	}
	// Unknown keys are rejected.
	if _, err := e.client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("vault"), Key: aws.String("d"), Body: strings.NewReader("d"),
		ServerSideEncryption: types.ServerSideEncryptionAwsKms, SSEKMSKeyId: aws.String("no-such-key")}); errCode(err) != "InvalidArgument" {
		t.Fatalf("unknown key: %v", err)
	}
	if _, err := kc.DescribeKey(ctx, &awskms.DescribeKeyInput{KeyId: aws.String("no-such-key")}); errCode(err) != "NotFoundException" {
		t.Fatalf("describe unknown: %v", err)
	}
}
