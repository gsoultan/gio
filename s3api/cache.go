package s3api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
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
// fetches it from the upstream bucket, stores it, and serves it. Writes
// and deletes stay local. Listings can include upstream keys, and cached
// copies can be revalidated against upstream.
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
	// ListUpstream merges the upstream bucket's keys into ListObjects
	// results, so clients see what they can read, cached or not.
	ListUpstream bool `json:"listUpstream,omitempty"`
	// RevalidateSeconds, when set, makes a read of a cached copy older
	// than this check upstream first: a changed object is fetched again
	// and a deleted one removed. A read with "Cache-Control: no-cache"
	// always checks.
	RevalidateSeconds int `json:"revalidateSeconds,omitempty"`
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
	f.err = s.fetchUpstream(fctx, req, b, c, t, nil)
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

// fetchUpstream copies the upstream object into the bucket. With stale
// set, it replaces that cached copy, unless a client wrote the key since.
func (s *Server) fetchUpstream(ctx context.Context, req *request, b meta.Bucket, c *CacheBucket, t *ReplicationTarget, stale *meta.Object) error {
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
		Upstream: &meta.UpstreamRef{ETag: unquoteETag(aws.ToString(out.ETag)), Checked: s.now()},
	}
	s.markReplication(plain, b, obj)
	// Never overwrite a version a client wrote while we were fetching.
	replaced, err := s.Meta.PutObject(obj, func(cur *meta.Object) error {
		if stale == nil && cur != nil {
			return errCacheRace
		}
		if stale != nil && (cur == nil || cur.VersionID != stale.VersionID || cur.ETag != stale.ETag || cur.Upstream == nil) {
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

// revalidate checks a cached copy against upstream when it is older than
// the bucket's revalidation period, or when the client asks with
// Cache-Control: no-cache. A changed upstream object is fetched again; a
// deleted one is removed here too. If upstream cannot be reached the
// cached copy is served. It reports whether the copy was replaced or
// removed, so the caller reloads it.
func (s *Server) revalidate(ctx context.Context, req *request, b meta.Bucket, o *meta.Object) bool {
	c, t := s.cacheFor(b.Name)
	if c == nil || t == nil || o.Upstream == nil || req.query.Get("versionId") != "" {
		return false
	}
	force := strings.Contains(strings.ToLower(req.Header.Get("Cache-Control")), "no-cache")
	if !force && (c.RevalidateSeconds <= 0 || s.now().Sub(o.Upstream.Checked) < time.Duration(c.RevalidateSeconds)*time.Second) {
		return false
	}
	head, err := s.replClient(t).HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(c.RemoteBucket), Key: aws.String(c.RemotePrefix + req.key),
	})
	var api smithy.APIError
	switch {
	case err == nil && unquoteETag(aws.ToString(head.ETag)) == o.Upstream.ETag:
		checked := s.now()
		s.Meta.UpdateObject(b.Name, req.key, o.VersionID, func(cur *meta.Object) error {
			if cur.Upstream == nil || cur.ETag != o.ETag {
				return errCacheRace
			}
			cur.Upstream.Checked = checked
			return nil
		})
		return false
	case err == nil:
		if ferr := s.fetchUpstream(ctx, req, b, c, t, o); ferr != nil && !errors.Is(ferr, errCacheRace) {
			s.log().Warn("cache refresh failed; serving the cached copy", "bucket", b.Name, "key", req.key, "err", ferr)
			return false
		}
		s.log().Info("cache refreshed", "bucket", b.Name, "key", req.key)
		return true
	case errors.As(err, &api) && (api.ErrorCode() == "NotFound" || api.ErrorCode() == "NoSuchKey"):
		_, derr := s.deleteVersion(b.Name, req.key, o.VersionID, func(cur *meta.Object) error {
			if cur == nil || cur.ETag != o.ETag || cur.Upstream == nil {
				return errCacheRace
			}
			return nil
		}, meta.DeleteOptions{Guard: s.deleteGuard(false)})
		if derr == nil {
			s.log().Info("cache copy removed: gone upstream", "bucket", b.Name, "key", req.key)
			return true
		}
		return false
	default:
		s.log().Warn("cache revalidation failed; serving the cached copy", "bucket", b.Name, "key", req.key, "err", err)
		return false
	}
}

// listUpstream merges one page of the upstream bucket's keys into a local
// listing page for a cache bucket that asks for it.
func (s *Server) listUpstream(ctx context.Context, b meta.Bucket, opts meta.ListOptions, local meta.ListResult) (meta.ListResult, error) {
	c, t := s.cacheFor(b.Name)
	if c == nil || t == nil || !c.ListUpstream {
		return local, nil
	}
	in := &s3.ListObjectsV2Input{
		Bucket: aws.String(c.RemoteBucket), Prefix: aws.String(c.RemotePrefix + opts.Prefix),
		MaxKeys: aws.Int32(int32(opts.MaxKeys)),
	}
	if opts.Delimiter != "" {
		in.Delimiter = aws.String(opts.Delimiter)
	}
	if opts.After != "" {
		in.StartAfter = aws.String(c.RemotePrefix + opts.After)
	}
	up, err := s.replClient(t).ListObjectsV2(ctx, in)
	if err != nil {
		s.log().Warn("cache upstream listing failed", "bucket", b.Name, "err", err)
		return local, s3err.ServiceUnavailable.WithMessage("The upstream bucket of this cache could not be listed. Please retry.")
	}
	type entry struct {
		key    string
		obj    *meta.Object
		prefix bool
	}
	merged := map[string]entry{}
	for i := range local.Objects {
		o := &local.Objects[i]
		merged[o.Key] = entry{key: o.Key, obj: o}
	}
	for _, p := range local.CommonPrefixes {
		merged[p] = entry{key: p, prefix: true}
	}
	for _, uo := range up.Contents {
		key := strings.TrimPrefix(aws.ToString(uo.Key), c.RemotePrefix)
		if _, ok := merged[key]; ok {
			continue
		}
		// A key deleted here (a delete marker) stays hidden.
		var dm *meta.DeleteMarkerError
		if _, err := s.Meta.GetObject(b.Name, key, ""); errors.As(err, &dm) {
			continue
		}
		o := &meta.Object{Bucket: b.Name, Key: key, Size: aws.ToInt64(uo.Size), ETag: unquoteETag(aws.ToString(uo.ETag)),
			Modified: aws.ToTime(uo.LastModified), Owner: b.Owner}
		if sc := string(uo.StorageClass); sc != "" && sc != classStandard {
			o.StorageClass = sc
		}
		merged[key] = entry{key: key, obj: o}
	}
	for _, p := range up.CommonPrefixes {
		key := strings.TrimPrefix(aws.ToString(p.Prefix), c.RemotePrefix)
		if _, ok := merged[key]; !ok {
			merged[key] = entry{key: key, prefix: true}
		}
	}
	// A key past the last one a truncated page returned may hide keys
	// from that side, so the merged page stops there.
	limit, limited := "", false
	bound := func(last string) {
		if !limited || last < limit {
			limit, limited = last, true
		}
	}
	if local.Truncated {
		bound(local.Last)
	}
	if aws.ToBool(up.IsTruncated) {
		upLast := ""
		if n := len(up.Contents); n > 0 {
			upLast = strings.TrimPrefix(aws.ToString(up.Contents[n-1].Key), c.RemotePrefix)
		}
		if n := len(up.CommonPrefixes); n > 0 {
			if p := strings.TrimPrefix(aws.ToString(up.CommonPrefixes[n-1].Prefix), c.RemotePrefix); p > upLast {
				upLast = p
			}
		}
		bound(upLast)
	}
	keys := make([]string, 0, len(merged))
	for k := range merged {
		if !limited || k <= limit {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	out := meta.ListResult{Truncated: limited}
	for _, k := range keys {
		if len(out.Objects)+len(out.CommonPrefixes) == opts.MaxKeys {
			out.Truncated = true
			break
		}
		e := merged[k]
		if e.prefix {
			out.CommonPrefixes = append(out.CommonPrefixes, k)
		} else {
			out.Objects = append(out.Objects, *e.obj)
		}
		out.Last = k
	}
	return out, nil
}
