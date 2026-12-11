package s3api_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

func TestObjectLock(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	now := time.Now().UTC()
	e.h.Now = func() time.Time { return now }

	// Lock headers on a bucket without Object Lock are refused.
	e.mkBucket("plain-bucket")
	_, err := e.client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("plain-bucket"), Key: aws.String("k"),
		Body: strings.NewReader("x"), ObjectLockLegalHoldStatus: types.ObjectLockLegalHoldStatusOn})
	if errCode(err) != "InvalidRequest" {
		t.Fatalf("lock header on a plain bucket: %v", err)
	}
	if _, err := e.client.GetObjectLockConfiguration(ctx, &s3.GetObjectLockConfigurationInput{Bucket: aws.String("plain-bucket")}); errCode(err) != "ObjectLockConfigurationNotFoundError" {
		t.Fatalf("lock config of a plain bucket: %v", err)
	}
	// Enabling it needs versioning.
	enable := &types.ObjectLockConfiguration{ObjectLockEnabled: types.ObjectLockEnabledEnabled}
	if _, err := e.client.PutObjectLockConfiguration(ctx, &s3.PutObjectLockConfigurationInput{Bucket: aws.String("plain-bucket"),
		ObjectLockConfiguration: enable}); errCode(err) != "InvalidBucketState" {
		t.Fatalf("lock on an unversioned bucket: %v", err)
	}

	if _, err := e.client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("worm"), ObjectLockEnabledForBucket: aws.Bool(true)}); err != nil {
		t.Fatal(err)
	}
	v, err := e.client.GetBucketVersioning(ctx, &s3.GetBucketVersioningInput{Bucket: aws.String("worm")})
	if err != nil || v.Status != types.BucketVersioningStatusEnabled {
		t.Fatalf("versioning on a lock bucket: %v %q", err, v.Status)
	}
	if _, err := e.client.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{Bucket: aws.String("worm"),
		VersioningConfiguration: &types.VersioningConfiguration{Status: types.BucketVersioningStatusSuspended}}); errCode(err) != "InvalidBucketState" {
		t.Fatalf("suspending versioning on a lock bucket: %v", err)
	}

	// Explicit compliance retention.
	until := now.Add(48 * time.Hour).Truncate(time.Second)
	put, err := e.client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("worm"), Key: aws.String("ledger"),
		Body: strings.NewReader("v1"), ObjectLockMode: types.ObjectLockModeCompliance, ObjectLockRetainUntilDate: aws.Time(until)})
	if err != nil {
		t.Fatal(err)
	}
	head, err := e.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("worm"), Key: aws.String("ledger")})
	if err != nil || head.ObjectLockMode != types.ObjectLockModeCompliance || !aws.ToTime(head.ObjectLockRetainUntilDate).Equal(until) {
		t.Fatalf("head: %v %q %v", err, head.ObjectLockMode, head.ObjectLockRetainUntilDate)
	}
	del := func(vid string, bypass bool) error {
		_, err := e.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String("worm"), Key: aws.String("ledger"),
			VersionId: aws.String(vid), BypassGovernanceRetention: aws.Bool(bypass)})
		return err
	}
	if err := del(*put.VersionId, true); errCode(err) != "AccessDenied" {
		t.Fatalf("deleting a compliance-locked version: %v", err)
	}
	// Shortening compliance retention fails, extending works.
	setRet := func(vid string, mode types.ObjectLockRetentionMode, until time.Time, bypass bool) error {
		r := &types.ObjectLockRetention{}
		if mode != "" {
			r.Mode, r.RetainUntilDate = mode, aws.Time(until)
		}
		_, err := e.client.PutObjectRetention(ctx, &s3.PutObjectRetentionInput{Bucket: aws.String("worm"), Key: aws.String("ledger"),
			VersionId: aws.String(vid), Retention: r, BypassGovernanceRetention: aws.Bool(bypass)})
		return err
	}
	if err := setRet(*put.VersionId, types.ObjectLockRetentionModeCompliance, until.Add(-time.Hour), true); errCode(err) != "AccessDenied" {
		t.Fatalf("shortening compliance: %v", err)
	}
	if err := setRet(*put.VersionId, types.ObjectLockRetentionModeGovernance, until.Add(time.Hour), true); errCode(err) != "AccessDenied" {
		t.Fatalf("compliance to governance: %v", err)
	}
	if err := setRet(*put.VersionId, types.ObjectLockRetentionModeCompliance, until.Add(time.Hour), false); err != nil {
		t.Fatalf("extending compliance: %v", err)
	}
	ret, err := e.client.GetObjectRetention(ctx, &s3.GetObjectRetentionInput{Bucket: aws.String("worm"), Key: aws.String("ledger"), VersionId: put.VersionId})
	if err != nil || !aws.ToTime(ret.Retention.RetainUntilDate).Equal(until.Add(time.Hour)) {
		t.Fatalf("get retention: %v %+v", err, ret)
	}
	// A plain delete adds a marker, which is allowed; the version stays.
	if err := del("", false); err != nil {
		t.Fatalf("delete marker on a locked key: %v", err)
	}
	if got, _ := e.getVersion("worm", "ledger", *put.VersionId); got != "v1" {
		t.Fatalf("locked version reads %q", got)
	}
	// After the retention date it can go.
	now = until.Add(2 * time.Hour)
	if err := del(*put.VersionId, false); err != nil {
		t.Fatalf("deleting after retention expired: %v", err)
	}

	// Default governance retention from the bucket, bypassed by the owner.
	now = time.Now().UTC()
	if _, err := e.client.PutObjectLockConfiguration(ctx, &s3.PutObjectLockConfigurationInput{Bucket: aws.String("worm"),
		ObjectLockConfiguration: &types.ObjectLockConfiguration{ObjectLockEnabled: types.ObjectLockEnabledEnabled,
			Rule: &types.ObjectLockRule{DefaultRetention: &types.DefaultRetention{Mode: types.ObjectLockRetentionModeGovernance, Days: aws.Int32(1)}}}}); err != nil {
		t.Fatal(err)
	}
	cfg, err := e.client.GetObjectLockConfiguration(ctx, &s3.GetObjectLockConfigurationInput{Bucket: aws.String("worm")})
	if err != nil || cfg.ObjectLockConfiguration.Rule.DefaultRetention.Mode != types.ObjectLockRetentionModeGovernance ||
		aws.ToInt32(cfg.ObjectLockConfiguration.Rule.DefaultRetention.Days) != 1 {
		t.Fatalf("get lock config: %v", err)
	}
	g, err := e.client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("worm"), Key: aws.String("ledger"), Body: strings.NewReader("v2")})
	if err != nil {
		t.Fatal(err)
	}
	if err := del(*g.VersionId, false); errCode(err) != "AccessDenied" {
		t.Fatalf("deleting a governance-locked version without bypass: %v", err)
	}
	if err := setRet(*g.VersionId, "", time.Time{}, false); errCode(err) != "AccessDenied" {
		t.Fatalf("removing governance retention without bypass: %v", err)
	}
	// Another user with only s3:DeleteObjectVersion cannot bypass.
	other := clientFor(e.srv.URL, "OTHER", "other-secret-key")
	if _, err := e.client.PutBucketPolicy(ctx, &s3.PutBucketPolicyInput{Bucket: aws.String("worm"), Policy: aws.String(`{"Version":"2012-10-17","Statement":[
		{"Effect":"Allow","Principal":{"AWS":"other"},"Action":["s3:DeleteObjectVersion"],"Resource":"arn:aws:s3:::worm/*"}]}`)}); err != nil {
		t.Fatal(err)
	}
	if _, err := other.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String("worm"), Key: aws.String("ledger"),
		VersionId: g.VersionId, BypassGovernanceRetention: aws.Bool(true)}); errCode(err) != "AccessDenied" {
		t.Fatalf("bypass without s3:BypassGovernanceRetention: %v", err)
	}
	if err := del(*g.VersionId, true); err != nil {
		t.Fatalf("owner bypassing governance: %v", err)
	}

	// Legal hold blocks deletes even with bypass, until released.
	h, err := e.client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("worm"), Key: aws.String("ledger"), Body: strings.NewReader("v3"),
		ObjectLockLegalHoldStatus: types.ObjectLockLegalHoldStatusOn})
	if err != nil {
		t.Fatal(err)
	}
	now = now.AddDate(0, 0, 3) // past the default retention
	if err := del(*h.VersionId, true); errCode(err) != "AccessDenied" {
		t.Fatalf("deleting under legal hold: %v", err)
	}
	lh, err := e.client.GetObjectLegalHold(ctx, &s3.GetObjectLegalHoldInput{Bucket: aws.String("worm"), Key: aws.String("ledger"), VersionId: h.VersionId})
	if err != nil || lh.LegalHold.Status != types.ObjectLockLegalHoldStatusOn {
		t.Fatalf("get legal hold: %v", err)
	}
	if _, err := e.client.PutObjectLegalHold(ctx, &s3.PutObjectLegalHoldInput{Bucket: aws.String("worm"), Key: aws.String("ledger"),
		VersionId: h.VersionId, LegalHold: &types.ObjectLockLegalHold{Status: types.ObjectLockLegalHoldStatusOff}}); err != nil {
		t.Fatal(err)
	}
	if err := del(*h.VersionId, false); err != nil {
		t.Fatalf("deleting after the hold was released: %v", err)
	}

	// Multipart uploads carry the lock to the completed object.
	mp, err := e.client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String("worm"), Key: aws.String("mp"),
		ObjectLockMode: types.ObjectLockModeCompliance, ObjectLockRetainUntilDate: aws.Time(now.Add(time.Hour))})
	if err != nil {
		t.Fatal(err)
	}
	part, err := e.client.UploadPart(ctx, &s3.UploadPartInput{Bucket: aws.String("worm"), Key: aws.String("mp"), UploadId: mp.UploadId,
		PartNumber: aws.Int32(1), Body: strings.NewReader("part")})
	if err != nil {
		t.Fatal(err)
	}
	done, err := e.client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{Bucket: aws.String("worm"), Key: aws.String("mp"), UploadId: mp.UploadId,
		MultipartUpload: &types.CompletedMultipartUpload{Parts: []types.CompletedPart{{PartNumber: aws.Int32(1), ETag: part.ETag}}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.client.DeleteObjects(ctx, &s3.DeleteObjectsInput{Bucket: aws.String("worm"), Delete: &types.Delete{
		Objects: []types.ObjectIdentifier{{Key: aws.String("mp"), VersionId: done.VersionId}}}}); err != nil {
		t.Fatal(err)
	} else if out, _ := e.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("worm"), Key: aws.String("mp"), VersionId: done.VersionId}); out == nil {
		t.Fatal("DeleteObjects removed a locked multipart object")
	}
}
