package s3api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"github.com/gsoultan/gio/engine"
	"github.com/gsoultan/gio/meta"
	"github.com/gsoultan/gio/s3err"
)

// CacheBucket makes a local bucket a pull-through cache of a bucket on
// another S3 endpoint: a GET or HEAD for a key the bucket does not hold
// fetches it from the upstream bucket, stores it, and serves it. Writes,
// deletes and listings stay local.
type CacheBucket struct {
	// Bucket is the local bucket. It must exist.
	Bucket string `json:"bucket"`
	// Target is the id of a replication target: its endpoint and keys
	// are used to read the upstream bucket.
	Target string `json:"target"`
	// RemoteBucket is the upstream bucket.
	RemoteBucket string `json:"remoteBucket"`
	// RemotePrefix is put in front of the key upstream, so the local
	// bucket can mirror one folder of the upstream bucket.
	RemotePrefix string `json:"remotePrefix,omitempty"`
}

func (s *Server) cacheFor(bucket string) (*CacheBucket, *ReplicationTarget) {
	if s.Targets == nil {
		return nil, nil
	}
	for i := range s.Targets.Cache {
		if c := &s.Targets.Cache[i]; c.Bucket == bucket {
			return c, s.replicationTarget(c.Target)
		}
	}
	return nil, nil
}

// fills makes concurrent misses for one key share a single upstream read.
type fills struct {
	mu sync.Mutex
	m  map[string]*fill
}

type fill struct {
	done chan struct{}
	err  error
}

// cacheFill fetches bucket/key from the bucket's upstream and stores it.
// It returns s3err.NoSuchKey when the upstream does not have the key
// either, and nil once a copy is stored (by this call or another).
func (s *Server) cacheFill(ctx context.Context, req *request, b meta.Bucket) error {
	c, t := s.cacheFor(b.Name)
	if c == nil {
		return s3err.NoSuchKey
	}
	if t == nil {
		s.log().Warn("cache bucket names an unknown target", "bucket", b.Name, "target", c.Target)
		return s3err.NoSuchKey
	}
	id := b.Name + "\x00" + req.key
	s.cacheFills.mu.Lock()
	if f, ok := s.cacheFills.m[id]; ok {
		s.cacheFills.mu.Unlock()
		select {
		case <-f.done:
			return f.err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	f := &fill{done: make(chan struct{})}
	if s.cacheFills.m == nil {
		s.cacheFills.m = map[string]*fill{}
	}
	s.cacheFills.m[id] = f
	s.cacheFills.mu.Unlock()

	// The fill outlives a client that hangs up, so waiters still get it.
	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Minute)
	f.err = s.fetchUpstream(fctx, req, b, c, t)
	cancel()
	s.cacheFills.mu.Lock()
	delete(s.cacheFills.m, id)
	s.cacheFills.mu.Unlock()
	close(f.done)
	if s.metrics != nil {
		result := "filled"
		switch {
		case errors.Is(f.err, s3err.NoSuchKey):
			result = "upstream_miss"
		case f.err != nil:
			result = "error"
		}
		s.metrics.cacheFill(result)
	}
	return f.err
}

func (s *Server) fetchUpstream(ctx context.Context, req *request, b meta.Bucket, c *CacheBucket, t *ReplicationTarget) error {
	out, err := s.replClient(t).GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(c.RemoteBucket), Key: aws.String(c.RemotePrefix + req.key),
	})
	if err != nil {
		var nk *types.NoSuchKey
		var api smithy.APIError
		if errors.As(err, &nk) || (errors.As(err, &api) && (api.ErrorCode() == "NoSuchKey" || api.ErrorCode() == "NotFound")) {
			return s3err.NoSuchKey
		}
		s.log().Warn("cache upstream read failed", "bucket", b.Name, "key", req.key, "err", err)
		return s3err.ServiceUnavailable.WithMessage("The upstream bucket of this cache could not be read. Please retry.")
	}
	defer out.Body.Close()
	size := aws.ToInt64(out.ContentLength)
	if size > MaxPutSize {
		return s3err.EntityTooLarge.WithMessage("The upstream object is larger than a single PUT allows.")
	}
	h := http.Header{}
	set := func(k string, v *string) {
		if v != nil && *v != "" {
			h.Set(k, *v)
		}
	}
	set("Content-Type", out.ContentType)
	set("Content-Encoding", out.ContentEncoding)
	set("Content-Disposition", out.ContentDisposition)
	set("Content-Language", out.ContentLanguage)
	set("Cache-Control", out.CacheControl)
	set("Expires", out.ExpiresString)
	for k, v := range out.Metadata {
		h.Set("X-Amz-Meta-"+k, v)
	}
	headers, userMeta, err := objectHeaders(h)
	if err != nil {
		return err
	}
	// The copy gets the bucket's default encryption, as a PUT without
	// encryption headers would.
	plain := &request{Request: (&http.Request{Header: http.Header{}}).WithContext(ctx), id: req.id, bucket: b.Name, key: req.key}
	enc, dataKey, err := s.newEncryption(plain, b, req.key)
	if err != nil {
		return err
	}
	lock, err := s.lockFor(plain, b, req.key)
	if err != nil {
		return err
	}
	blob, err := s.storeBlob(ctx, io.LimitReader(out.Body, MaxPutSize+1), dataKey)
	if err != nil {
		return err
	}
	if size >= 0 && blob.size != size {
		s.freeBlobs(blob.id)
		return s3err.ServiceUnavailable.WithMessage(fmt.Sprintf("The upstream object was cut short (%d of %d bytes). Please retry.", blob.size, size))
	}
	obj := &meta.Object{
		Bucket: b.Name, Key: req.key, Size: blob.size, ETag: engine.MD5Hex(blob.md5),
		Modified: s.now(), Owner: b.Owner, Headers: headers, UserMeta: userMeta, SSE: enc,
		Segments: []meta.Segment{blob.segment()}, Lock: lock,
	}
	s.markReplication(plain, b, obj)
	// Never overwrite a version a client wrote while we were fetching.
	replaced, err := s.Meta.PutObject(obj, func(cur *meta.Object) error {
		if cur != nil {
			return errCacheRace
		}
		return nil
	})
	if err != nil {
		s.freeBlobs(blob.id)
		if errors.Is(err, errCacheRace) {
			return nil
		}
		return err
	}
	s.freeBlobs(replaced.Blobs()...)
	s.log().Info("cache filled", "bucket", b.Name, "key", req.key, "size", blob.size)
	return nil
}

var errCacheRace = errors.New("cache: the key was written while it was fetched")

// isCacheMiss reports whether a read error means the key is simply not
// there: not a delete marker, and not a request for a version.
func isCacheMiss(w http.ResponseWriter, req *request, err error) bool {
	return (errors.Is(err, s3err.NoSuchKey) || errors.Is(err, meta.ErrObjectNotFound)) && req.query.Get("versionId") == "" &&
		!strings.EqualFold(w.Header().Get("X-Amz-Delete-Marker"), "true")
}
