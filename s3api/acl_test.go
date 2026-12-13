package s3api_test

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

func TestACLs(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	other := clientFor(e.srv.URL, "OTHER", "other-secret-key")

	// A public-read bucket can be listed by anyone, and a public-read
	// object read by anyone.
	if _, err := e.client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("pub"), ACL: types.BucketCannedACLPublicRead}); err != nil {
		t.Fatal(err)
	}
	if code, _ := anonGet(t, e.srv.URL+"/pub"); code != http.StatusOK {
		t.Fatalf("anonymous list of public-read bucket: %d", code)
	}
	e.put("pub", "private.txt", "secret")
	if code, _ := anonGet(t, e.srv.URL+"/pub/private.txt"); code != http.StatusForbidden {
		t.Fatalf("anonymous read of private object: %d", code)
	}
	if _, err := e.client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("pub"), Key: aws.String("open.txt"),
		Body: strings.NewReader("hello"), ACL: types.ObjectCannedACLPublicRead}); err != nil {
		t.Fatal(err)
	}
	if code, body := anonGet(t, e.srv.URL+"/pub/open.txt"); code != http.StatusOK || body != "hello" {
		t.Fatalf("anonymous read of public-read object: %d %q", code, body)
	}
	acl, err := e.client.GetObjectAcl(ctx, &s3.GetObjectAclInput{Bucket: aws.String("pub"), Key: aws.String("open.txt")})
	if err != nil || len(acl.Grants) != 2 || aws.ToString(acl.Owner.ID) != "root" {
		t.Fatalf("object acl: %+v %v", acl, err)
	}
	var sawAllUsers bool
	for _, g := range acl.Grants {
		if g.Grantee.Type == types.TypeGroup && strings.HasSuffix(aws.ToString(g.Grantee.URI), "/AllUsers") && g.Permission == types.PermissionRead {
			sawAllUsers = true
		}
	}
	if !sawAllUsers {
		t.Fatalf("missing AllUsers READ: %+v", acl.Grants)
	}

	// Turning the object private again with PutObjectAcl closes it.
	if _, err := e.client.PutObjectAcl(ctx, &s3.PutObjectAclInput{Bucket: aws.String("pub"), Key: aws.String("open.txt"), ACL: types.ObjectCannedACLPrivate}); err != nil {
		t.Fatal(err)
	}
	if code, _ := anonGet(t, e.srv.URL+"/pub/open.txt"); code != http.StatusForbidden {
		t.Fatalf("after private: %d", code)
	}

	// Grants to another account by id, with an XML body.
	e.mkBucket("shared")
	_, err = e.client.PutBucketAcl(ctx, &s3.PutBucketAclInput{Bucket: aws.String("shared"), AccessControlPolicy: &types.AccessControlPolicy{
		Owner: &types.Owner{ID: aws.String("root")},
		Grants: []types.Grant{
			{Grantee: &types.Grantee{Type: types.TypeCanonicalUser, ID: aws.String("root")}, Permission: types.PermissionFullControl},
			{Grantee: &types.Grantee{Type: types.TypeCanonicalUser, ID: aws.String("other")}, Permission: types.PermissionWrite},
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("shared"), Key: aws.String("drop.txt"), Body: strings.NewReader("x")}); err != nil {
		t.Fatalf("WRITE grant should allow upload: %v", err)
	}
	if _, err := other.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String("shared")}); errCode(err) != "AccessDenied" {
		t.Fatalf("WRITE grant should not allow listing: %v", err)
	}
	// Header grants.
	if _, err := e.client.PutBucketAcl(ctx, &s3.PutBucketAclInput{Bucket: aws.String("shared"), GrantRead: aws.String(`id="other"`)}); err != nil {
		t.Fatal(err)
	}
	if _, err := other.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String("shared")}); err != nil {
		t.Fatalf("READ grant should allow listing: %v", err)
	}
	if _, err := other.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("shared"), Key: aws.String("drop.txt")}); errCode(err) != "AccessDenied" {
		t.Fatalf("bucket READ does not grant object reads: %v", err)
	}
	if _, err := e.client.PutObjectAcl(ctx, &s3.PutObjectAclInput{Bucket: aws.String("shared"), Key: aws.String("drop.txt"),
		GrantRead: aws.String(`id="other"`)}); err != nil {
		t.Fatal(err)
	}
	out, err := other.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("shared"), Key: aws.String("drop.txt")})
	if err != nil {
		t.Fatalf("object READ grant: %v", err)
	}
	b, _ := io.ReadAll(out.Body)
	out.Body.Close()
	if string(b) != "x" {
		t.Fatal(string(b))
	}
	// Grants by e-mail cannot be resolved.
	if _, err := e.client.PutBucketAcl(ctx, &s3.PutBucketAclInput{Bucket: aws.String("shared"), GrantRead: aws.String(`emailAddress="a@b.c"`)}); errCode(err) != "UnresolvableGrantByEmailAddress" {
		t.Fatalf("email grant: %v", err)
	}

	// BucketOwnerEnforced turns ACLs off.
	if _, err := e.client.PutBucketOwnershipControls(ctx, &s3.PutBucketOwnershipControlsInput{Bucket: aws.String("pub"),
		OwnershipControls: &types.OwnershipControls{Rules: []types.OwnershipControlsRule{{ObjectOwnership: types.ObjectOwnershipBucketOwnerEnforced}}}}); err != nil {
		t.Fatal(err)
	}
	oc, err := e.client.GetBucketOwnershipControls(ctx, &s3.GetBucketOwnershipControlsInput{Bucket: aws.String("pub")})
	if err != nil || oc.OwnershipControls.Rules[0].ObjectOwnership != types.ObjectOwnershipBucketOwnerEnforced {
		t.Fatalf("ownership: %+v %v", oc, err)
	}
	if code, _ := anonGet(t, e.srv.URL+"/pub"); code != http.StatusForbidden {
		t.Fatalf("ACLs disabled, listing still public: %d", code)
	}
	if _, err := e.client.PutBucketAcl(ctx, &s3.PutBucketAclInput{Bucket: aws.String("pub"), ACL: types.BucketCannedACLPublicRead}); errCode(err) != "AccessControlListNotSupported" {
		t.Fatalf("public ACL on enforced bucket: %v", err)
	}
	if _, err := e.client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("pub"), Key: aws.String("y"), Body: strings.NewReader("y"),
		ACL: types.ObjectCannedACLBucketOwnerFullControl}); err != nil {
		t.Fatalf("bucket-owner-full-control is allowed with ACLs disabled: %v", err)
	}
	if _, err := e.client.DeleteBucketOwnershipControls(ctx, &s3.DeleteBucketOwnershipControlsInput{Bucket: aws.String("pub")}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.client.GetBucketOwnershipControls(ctx, &s3.GetBucketOwnershipControlsInput{Bucket: aws.String("pub")}); errCode(err) != "OwnershipControlsNotFoundError" {
		t.Fatalf("after delete: %v", err)
	}
}
