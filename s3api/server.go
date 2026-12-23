// Package s3api serves the Amazon S3 REST API on top of a gio engine and a
// metadata store.
package s3api

import (
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gsoultan/gio/auth"
	"github.com/gsoultan/gio/engine"
	"github.com/gsoultan/gio/kms"
	"github.com/gsoultan/gio/meta"
	"github.com/gsoultan/gio/s3err"
	"github.com/gsoultan/gio/sts"
)

// Limits from the Amazon S3 documentation.
const (
	MaxObjectSize    = 5 << 40 // 5 TiB via multipart
	MaxPutSize       = 5 << 30 // 5 GiB in one PUT or one part
	DefaultMinPart   = 5 << 20 // 5 MiB for every part but the last
	maxKeyLength     = 1024
	maxParts         = 10000
	maxListKeys      = 1000
	maxDeleteObjects = 1000
)

// Server is an http.Handler for the S3 API.
type Server struct {
	Engine   engine.Engine
	Meta     meta.Store
	Verifier *auth.Verifier
	// Region is reported by GetBucketLocation. Defaults to us-east-1.
	Region string
	// Domains enable virtual-hosted-style requests: a request to
	// <bucket>.<domain> addresses <bucket>. Path-style always works.
	Domains []string
	// WebsiteDomains are the domains of the static website endpoint: a
	// request to <bucket>.<website domain> is served as a website.
	WebsiteDomains []string
	// MinPartSize is the minimum size of every part but the last.
	MinPartSize int64
	Logger      *slog.Logger
	// Now is the clock for object timestamps. Defaults to time.Now.
	Now func() time.Time
	// MasterKey is the 256-bit key that seals per-object data keys for
	// SSE-S3. Without it, SSE-S3 requests are refused.
	MasterKey []byte
	// AllowInsecureSSEC accepts customer-provided keys over plain HTTP.
	// S3 refuses them; this exists for tests and TLS-terminating proxies.
	AllowInsecureSSEC bool
	// LifecycleDay is the length of a lifecycle "day". Defaults to 24h;
	// tests shorten it.
	LifecycleDay time.Duration

	// IsLeader, when set, says whether this node runs background work
	// such as lifecycle rules. In a cluster only the leader does.
	IsLeader func() bool
	// Targets are the webhooks and replication destinations bucket
	// configurations can name.
	Targets *Targets
	// STS, when set, serves Security Token Service calls sent to "/".
	STS http.Handler
	// KMS, when set, serves KMS key management calls sent to "/", and
	// KMSKeys seals SSE-KMS data keys. Without KMSKeys, SSE-KMS requests
	// are refused.
	KMS     http.Handler
	KMSKeys *kms.Manager
	// LayoutEpoch, when set, counts changes of the cluster's erasure
	// layout. When it moves past the last epoch the gateway finished, the
	// leader rewrites every blob stored with another layout.
	LayoutEpoch func() int

	policies         policyCache
	identityPolicies identityCache
	repl             replClients
	cacheFills       fills
	feedStats        feedCounters
	metrics          *serverMetrics

	lifecycleActions atomic.Int64
	relayout         relayoutState
}

func (s *Server) leader() bool { return s.IsLeader == nil || s.IsLeader() }

func (s *Server) region() string {
	if s.Region == "" {
		return "us-east-1"
	}
	return s.Region
}

func (s *Server) minPart() int64 {
	if s.MinPartSize > 0 {
		return s.MinPartSize
	}
	return DefaultMinPart
}

func (s *Server) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *Server) log() *slog.Logger {
	if s.Logger != nil {
		return s.Logger
	}
	return slog.Default()
}

// request carries per-request state through the handlers.
type request struct {
	*http.Request
	id     string
	bucket string
	key    string
	query  url.Values
	auth   *auth.Result
}

func newRequestID() string {
	var b [8]byte
	rand.Read(b[:])
	return strings.ToUpper(hex.EncodeToString(b[:]))
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.serve(w, r, nil)
}

// ServeAs serves a path-style S3 request on behalf of creds, which the
// caller has already authenticated. The admin console uses it so that
// browser actions go through the same handlers, policies and encryption
// as SDK requests.
func (s *Server) ServeAs(w http.ResponseWriter, r *http.Request, creds auth.Credentials) {
	s.serve(w, r, &auth.Result{Creds: creds, Body: r.Body, ContentLength: r.ContentLength})
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request, pre *auth.Result) {
	if pre == nil && s.isWebsite(r) {
		s.serveWebsite(w, r)
		return
	}
	if pre == nil && s.STS != nil && sts.IsRequest(r) {
		s.STS.ServeHTTP(w, r)
		return
	}
	if pre == nil && s.KMS != nil && kms.IsRequest(r) {
		s.KMS.ServeHTTP(w, r)
		return
	}
	req := &request{Request: r, id: newRequestID(), query: r.URL.Query()}
	w.Header().Set("X-Amz-Request-Id", req.id)
	w.Header().Set("Server", "gio")
	start := time.Now()
	rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
	defer func() {
		s.observe(req, rec, start)
		s.log().Debug("request", "id", req.id, "method", r.Method, "path", r.URL.Path,
			"status", rec.status, "dur", time.Since(start), "payload", payloadMode(r))
	}()

	res := pre
	if pre == nil {
		req.bucket, req.key = s.route(r)
		s.applyCORS(rec, r, req.bucket)
		if r.Method == http.MethodOptions {
			req.auth = &auth.Result{Anonymous: true}
			if err := s.preflight(rec, req); err != nil {
				s.writeError(rec, req, err)
			}
			return
		}
		var err error
		if res, err = s.Verifier.Verify(r); err != nil {
			s.writeError(rec, req, err)
			return
		}
	} else {
		req.bucket, req.key, _ = strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	}
	req.auth = res
	if res.Body != nil {
		r.Body = res.Body
	}
	if err := s.dispatch(rec, req); err != nil {
		s.writeError(rec, req, err)
	}
}

// route extracts the bucket and key from a virtual-hosted or path-style URL.
func (s *Server) route(r *http.Request) (bucket, key string) {
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.ToLower(host)
	for _, d := range s.Domains {
		d = strings.ToLower(d)
		if strings.HasSuffix(host, "."+d) {
			return strings.TrimSuffix(host, "."+d), strings.TrimPrefix(r.URL.Path, "/")
		}
	}
	p := strings.TrimPrefix(r.URL.Path, "/")
	bucket, key, _ = strings.Cut(p, "/")
	return bucket, key
}

// Subresources gio does not implement yet. Requests for them get a clean
// NotImplemented error instead of being mistaken for a plain object call.
var unsupportedSubresources = []string{
	"accelerate", "analytics", "attributes",
	"intelligent-tiering", "inventory", "logging",
	"metrics", "publicAccessBlock", "requestPayment", "restore", "torrent",
}

func (req *request) has(q string) bool { return req.query.Has(q) }

func (s *Server) dispatch(w http.ResponseWriter, req *request) error {
	if req.bucket == "" {
		if req.Method == http.MethodGet {
			return s.listBuckets(w, req)
		}
		return s3err.MethodNotAllowed
	}
	for _, sub := range unsupportedSubresources {
		if req.has(sub) {
			return s3err.NotImplemented.WithMessage("The " + sub + " subresource is not implemented.")
		}
	}
	if req.has("acl") {
		switch req.Method {
		case http.MethodGet:
			return s.getACL(w, req)
		case http.MethodPut:
			return s.putACL(w, req)
		}
		return s3err.MethodNotAllowed
	}
	if req.key == "" {
		return s.dispatchBucket(w, req)
	}
	return s.dispatchObject(w, req)
}

func (s *Server) dispatchBucket(w http.ResponseWriter, req *request) error {
	switch req.Method {
	case http.MethodPut:
		switch {
		case req.has("versioning"):
			return s.putBucketVersioning(w, req)
		case req.has("policy"):
			return s.putBucketPolicy(w, req)
		case req.has("encryption"):
			return s.putBucketEncryption(w, req)
		case req.has("lifecycle"):
			return s.putBucketLifecycle(w, req)
		case req.has("notification"):
			return s.putBucketNotification(w, req)
		case req.has("replication"):
			return s.putBucketReplication(w, req)
		case req.has("object-lock"):
			return s.putObjectLockConfiguration(w, req)
		case req.has("ownershipControls"):
			return s.putOwnershipControls(w, req)
		case req.has("cors"):
			return s.putBucketCORS(w, req)
		case req.has("website"):
			return s.putBucketWebsite(w, req)
		case req.has("tagging"):
			return s3err.NotImplemented
		}
		return s.createBucket(w, req)
	case http.MethodHead:
		return s.headBucket(w, req)
	case http.MethodDelete:
		switch {
		case req.has("policy"):
			return s.deleteBucketPolicy(w, req)
		case req.has("encryption"):
			return s.deleteBucketEncryption(w, req)
		case req.has("lifecycle"):
			return s.deleteBucketLifecycle(w, req)
		case req.has("replication"):
			return s.deleteBucketReplication(w, req)
		case req.has("ownershipControls"):
			return s.deleteOwnershipControls(w, req)
		case req.has("cors"):
			return s.deleteBucketCORS(w, req)
		case req.has("website"):
			return s.deleteBucketWebsite(w, req)
		case req.has("tagging"):
			return s3err.NotImplemented
		}
		return s.deleteBucket(w, req)
	case http.MethodGet:
		switch {
		case req.has("location"):
			return s.getBucketLocation(w, req)
		case req.has("versioning"):
			return s.getBucketVersioning(w, req)
		case req.has("policyStatus"):
			return s.getBucketPolicyStatus(w, req)
		case req.has("policy"):
			return s.getBucketPolicy(w, req)
		case req.has("encryption"):
			return s.getBucketEncryption(w, req)
		case req.has("lifecycle"):
			return s.getBucketLifecycle(w, req)
		case req.has("notification"):
			return s.getBucketNotification(w, req)
		case req.has("replication"):
			return s.getBucketReplication(w, req)
		case req.has("object-lock"):
			return s.getObjectLockConfiguration(w, req)
		case req.has("ownershipControls"):
			return s.getOwnershipControls(w, req)
		case req.has("cors"):
			return s.getBucketCORS(w, req)
		case req.has("website"):
			return s.getBucketWebsite(w, req)
		case req.has("uploads"):
			return s.listMultipartUploads(w, req)
		case req.has("versions"):
			return s.listObjectVersions(w, req)
		case req.has("tagging"):
			return s3err.NotImplemented
		case req.query.Get("list-type") == "2":
			return s.listObjectsV2(w, req)
		default:
			return s.listObjectsV1(w, req)
		}
	case http.MethodPost:
		if req.has("delete") {
			return s.deleteObjects(w, req)
		}
		return s3err.NotImplemented
	}
	return s3err.MethodNotAllowed
}

func (s *Server) dispatchObject(w http.ResponseWriter, req *request) error {
	if len(req.key) > maxKeyLength {
		return s3err.KeyTooLong
	}
	switch req.Method {
	case http.MethodPut:
		switch {
		case req.has("uploadId") && req.has("partNumber"):
			if req.Header.Get("X-Amz-Copy-Source") != "" {
				return s.uploadPartCopy(w, req)
			}
			return s.uploadPart(w, req)
		case req.has("tagging"):
			return s.putObjectTagging(w, req)
		case req.has("retention"):
			return s.putObjectRetention(w, req)
		case req.has("legal-hold"):
			return s.putObjectLegalHold(w, req)
		case req.Header.Get("X-Amz-Copy-Source") != "":
			return s.copyObject(w, req)
		default:
			return s.putObject(w, req)
		}
	case http.MethodGet:
		switch {
		case req.has("uploadId"):
			return s.listParts(w, req)
		case req.has("tagging"):
			return s.getObjectTagging(w, req)
		case req.has("retention"):
			return s.getObjectRetention(w, req)
		case req.has("legal-hold"):
			return s.getObjectLegalHold(w, req)
		default:
			return s.getObject(w, req, false)
		}
	case http.MethodHead:
		return s.getObject(w, req, true)
	case http.MethodDelete:
		switch {
		case req.has("uploadId"):
			return s.abortMultipartUpload(w, req)
		case req.has("tagging"):
			return s.deleteObjectTagging(w, req)
		default:
			return s.deleteObject(w, req)
		}
	case http.MethodPost:
		switch {
		case req.has("uploads"):
			return s.createMultipartUpload(w, req)
		case req.has("uploadId"):
			return s.completeMultipartUpload(w, req)
		case req.has("select"):
			return s.selectObjectContent(w, req)
		}
		return s3err.NotImplemented
	}
	return s3err.MethodNotAllowed
}

type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (s *statusRecorder) Write(p []byte) (int, error) {
	n, err := s.ResponseWriter.Write(p)
	s.bytes += int64(n)
	return n, err
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// payloadMode summarizes x-amz-content-sha256 for request logs.
func payloadMode(r *http.Request) string {
	v := r.Header.Get("X-Amz-Content-Sha256")
	if len(v) == 64 && !strings.HasPrefix(v, "STREAMING") {
		return "signed-sha256"
	}
	return v
}
