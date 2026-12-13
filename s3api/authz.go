package s3api

import (
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gsoultan/gio/meta"
	"github.com/gsoultan/gio/policy"
	"github.com/gsoultan/gio/s3err"
)

// S3 action names used in bucket policies.
const (
	actGetObject                   = "s3:GetObject"
	actGetObjectVersion            = "s3:GetObjectVersion"
	actPutObject                   = "s3:PutObject"
	actDeleteObject                = "s3:DeleteObject"
	actDeleteObjectVersion         = "s3:DeleteObjectVersion"
	actGetObjectTagging            = "s3:GetObjectTagging"
	actGetObjectVersionTagging     = "s3:GetObjectVersionTagging"
	actPutObjectTagging            = "s3:PutObjectTagging"
	actPutObjectVersionTagging     = "s3:PutObjectVersionTagging"
	actDeleteObjectTagging         = "s3:DeleteObjectTagging"
	actDeleteObjectVerTagging      = "s3:DeleteObjectVersionTagging"
	actAbortMultipartUpload        = "s3:AbortMultipartUpload"
	actListMultipartUploadParts    = "s3:ListMultipartUploadParts"
	actListBucket                  = "s3:ListBucket"
	actListBucketVersions          = "s3:ListBucketVersions"
	actListBucketMultipart         = "s3:ListBucketMultipartUploads"
	actGetBucketLocation           = "s3:GetBucketLocation"
	actDeleteBucket                = "s3:DeleteBucket"
	actGetBucketVersioning         = "s3:GetBucketVersioning"
	actPutBucketVersioning         = "s3:PutBucketVersioning"
	actGetBucketPolicy             = "s3:GetBucketPolicy"
	actPutBucketPolicy             = "s3:PutBucketPolicy"
	actDeleteBucketPolicy          = "s3:DeleteBucketPolicy"
	actGetBucketPolicyStatus       = "s3:GetBucketPolicyStatus"
	actGetEncryptionConfig         = "s3:GetEncryptionConfiguration"
	actPutEncryptionConfig         = "s3:PutEncryptionConfiguration"
	actGetLifecycleConfiguration   = "s3:GetLifecycleConfiguration"
	actPutLifecycleConfiguration   = "s3:PutLifecycleConfiguration"
	actGetBucketNotification       = "s3:GetBucketNotification"
	actPutBucketNotification       = "s3:PutBucketNotification"
	actGetReplicationConfiguration = "s3:GetReplicationConfiguration"
	actPutReplicationConfiguration = "s3:PutReplicationConfiguration"
	actPutObjectRetention          = "s3:PutObjectRetention"
	actGetObjectRetention          = "s3:GetObjectRetention"
	actPutObjectLegalHold          = "s3:PutObjectLegalHold"
	actGetObjectLegalHold          = "s3:GetObjectLegalHold"
	actBypassGovernance            = "s3:BypassGovernanceRetention"
	actPutBucketObjectLock         = "s3:PutBucketObjectLockConfiguration"
	actGetBucketObjectLock         = "s3:GetBucketObjectLockConfiguration"
)

// ownerOnly lists actions the bucket owner can always perform, even when
// the policy denies them, so an owner cannot lock themselves out.
var ownerOnly = map[string]bool{
	actGetBucketPolicy:    true,
	actPutBucketPolicy:    true,
	actDeleteBucketPolicy: true,
}

// policyCache keeps parsed bucket policies keyed by their JSON text.
type policyCache struct {
	mu sync.Mutex
	m  map[string]*policy.Policy
}

func (c *policyCache) get(bucket, doc string) (*policy.Policy, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	k := bucket + "\x00" + doc
	if p, ok := c.m[k]; ok {
		return p, nil
	}
	p, err := policy.Parse([]byte(doc), bucket)
	if err != nil {
		return nil, err
	}
	if c.m == nil || len(c.m) > 1000 {
		c.m = map[string]*policy.Policy{}
	}
	c.m[k] = p
	return p, nil
}

// principals returns every name a policy can use for the caller.
func principals(req *request) []string {
	if req.auth.Anonymous {
		return nil
	}
	c := req.auth.Creds
	ids := []string{c.Owner, c.AccessKey,
		"arn:aws:iam::" + c.Owner + ":root",
		"arn:aws:iam::" + c.Owner + ":user/" + c.AccessKey,
	}
	if sess := c.Session; sess != nil {
		// A role session is known by its role, not by its temporary key.
		ids = []string{c.AccessKey, sess.Role, sess.AssumedRole}
		if sess.Subject != "" {
			ids = append(ids, sess.Subject)
		}
	}
	return ids
}

// conditionContext collects the condition keys a policy can test.
func conditionContext(req *request, key string) map[string][]string {
	ctx := map[string][]string{}
	set := func(k, v string) {
		if v != "" {
			ctx[k] = []string{v}
		}
	}
	if host, _, err := net.SplitHostPort(req.RemoteAddr); err == nil {
		set("aws:sourceip", host)
	}
	set("aws:securetransport", strconv.FormatBool(req.TLS != nil))
	set("aws:useragent", req.UserAgent())
	set("aws:referer", req.Referer())
	now := time.Now().UTC()
	set("aws:currenttime", now.Format(time.RFC3339))
	set("aws:epochtime", strconv.FormatInt(now.Unix(), 10))
	if req.auth.Anonymous {
		set("aws:principaltype", "Anonymous")
	} else {
		set("aws:principaltype", "User")
		set("aws:username", req.auth.Creds.AccessKey)
		set("aws:userid", req.auth.Creds.AccessKey)
		set("aws:principalaccount", req.auth.Creds.Owner)
		set("s3:signatureversion", "AWS4-HMAC-SHA256")
		if req.auth.Presigned {
			set("s3:authtype", "REST-QUERY-STRING")
		} else {
			set("s3:authtype", "REST-HEADER")
		}
	}
	q := req.query
	if key == "" {
		if q.Has("prefix") {
			ctx["s3:prefix"] = []string{q.Get("prefix")}
		}
		set("s3:delimiter", q.Get("delimiter"))
		set("s3:max-keys", q.Get("max-keys"))
	}
	set("s3:versionid", q.Get("versionId"))
	for _, h := range []string{"x-amz-server-side-encryption", "x-amz-server-side-encryption-customer-algorithm",
		"x-amz-acl", "x-amz-grant-read", "x-amz-grant-write", "x-amz-grant-read-acp", "x-amz-grant-write-acp",
		"x-amz-grant-full-control", "x-amz-server-side-encryption-aws-kms-key-id", "x-amz-copy-source", "x-amz-metadata-directive", "x-amz-content-sha256", "x-amz-storage-class"} {
		set("s3:"+h, req.Header.Get(h))
	}
	if raw := req.Header.Get("X-Amz-Tagging"); raw != "" {
		if tags, err := parseTagging(raw); err == nil {
			var keys []string
			for k, v := range tags {
				ctx["s3:requestobjecttag/"+strings.ToLower(k)] = []string{v}
				keys = append(keys, k)
			}
			ctx["s3:requestobjecttagkeys"] = keys
		}
	}
	return ctx
}

// bucketFor loads a bucket and checks that the caller may perform action
// on it, or on key inside it when key is not empty. The bucket owner may
// do anything the bucket policy does not explicitly deny. Anyone else,
// including anonymous callers, needs an Allow from the policy.
func (s *Server) bucketFor(req *request, name, key, action string) (meta.Bucket, error) {
	b, err := s.Meta.GetBucket(name)
	if err != nil {
		return b, err
	}
	return b, s.allowed(req, b, key, action)
}

// allowed checks that the caller may perform action on bucket b, or on
// key inside it when key is not empty.
func (s *Server) allowed(req *request, b meta.Bucket, key, action string) error {
	name := b.Name
	resource := policy.BucketARN(name)
	if key != "" {
		resource = policy.ObjectARN(name, key)
	}
	if err := s.sessionAllowed(req, action, resource, key); err != nil {
		return err
	}
	isOwner := !req.auth.Anonymous && req.auth.Creds.Owner == b.Owner
	if isOwner && ownerOnly[action] {
		return nil
	}
	decision := policy.Default
	if b.Policy != "" {
		p, err := s.policies.get(b.Name, b.Policy)
		if err != nil {
			// A stored policy always parsed once; treat a failure as deny.
			s.log().Error("stored bucket policy does not parse", "bucket", b.Name, "err", err)
			return s3err.AccessDenied
		}
		conds := conditionContext(req, key)
		if key != "" && strings.Contains(strings.ToLower(b.Policy), "s3:existingobjecttag/") {
			// Only load the object when the policy can look at its tags.
			if o, err := s.Meta.GetObject(name, key, req.query.Get("versionId")); err == nil {
				for k, v := range o.Tags {
					conds["s3:existingobjecttag/"+strings.ToLower(k)] = []string{v}
				}
			}
		}
		decision = p.Evaluate(policy.Request{
			Principals: principals(req),
			Action:     action,
			Resource:   resource,
			Conditions: conds,
		})
	}
	switch {
	case decision == policy.Deny:
		return s3err.AccessDenied
	case isOwner, decision == policy.Allow:
		return nil
	case s.aclAllows(req, b, key, action):
		return nil
	}
	return s3err.AccessDenied
}

// sessionAllowed applies the identity policies of temporary credentials:
// a role's policy and the session policy each have to allow the action.
// Long-term credentials have none.
func (s *Server) sessionAllowed(req *request, action, resource, key string) error {
	if req.auth == nil || req.auth.Anonymous || req.auth.Creds.Session == nil {
		return nil
	}
	for _, doc := range req.auth.Creds.Session.Policies {
		p, err := s.identityPolicies.get(doc)
		if err != nil {
			s.log().Error("session policy does not parse", "err", err)
			return s3err.AccessDenied
		}
		d := p.Evaluate(policy.Request{Principals: principals(req), Action: action, Resource: resource,
			Conditions: conditionContext(req, key)})
		if d != policy.Allow {
			return s3err.AccessDenied
		}
	}
	return nil
}

// identityCache keeps parsed identity policies keyed by their JSON text.
type identityCache struct {
	mu sync.Mutex
	m  map[string]*policy.Policy
}

func (c *identityCache) get(doc string) (*policy.Policy, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if p, ok := c.m[doc]; ok {
		return p, nil
	}
	p, err := policy.ParseIdentity([]byte(doc))
	if err != nil {
		return nil, err
	}
	if c.m == nil || len(c.m) > 1000 {
		c.m = map[string]*policy.Policy{}
	}
	c.m[doc] = p
	return p, nil
}

// requireSigned rejects anonymous callers for operations that have no
// bucket to take a policy from.
func requireSigned(req *request) error {
	if req.auth.Anonymous {
		return s3err.AccessDenied
	}
	return nil
}

// versionedAction picks the version-specific action name when the request
// names a version.
func versionedAction(req *request, plain, versioned string) string {
	if req.query.Get("versionId") != "" {
		return versioned
	}
	return plain
}
