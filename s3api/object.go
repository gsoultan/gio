package s3api

import (
	"context"
	"crypto/md5"
	"encoding/xml"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gsoultan/gio/engine"
	"github.com/gsoultan/gio/meta"
	"github.com/gsoultan/gio/s3err"
	"github.com/gsoultan/gio/sse"
)

// Standard headers stored with an object and returned on GET and HEAD.
var storedHeaders = []string{"Content-Type", "Content-Encoding", "Content-Disposition", "Content-Language", "Cache-Control", "Expires"}

// objectHeaders collects the stored headers, user metadata and tags from
// a PUT, CopyObject (with REPLACE) or CreateMultipartUpload request.
func objectHeaders(h http.Header) (headers, userMeta map[string]string, err error) {
	headers = map[string]string{}
	for _, k := range storedHeaders {
		v := h.Get(k)
		if k == "Content-Encoding" {
			// aws-chunked is a transfer detail, not part of the object.
			var keep []string
			for _, e := range strings.Split(v, ",") {
				if e = strings.TrimSpace(e); e != "" && e != "aws-chunked" {
					keep = append(keep, e)
				}
			}
			v = strings.Join(keep, ", ")
		}
		if v != "" {
			headers[k] = v
		}
	}
	if headers["Content-Type"] == "" {
		headers["Content-Type"] = "binary/octet-stream"
	}
	userMeta = map[string]string{}
	size := 0
	for k, vs := range h {
		lk := strings.ToLower(k)
		if strings.HasPrefix(lk, "x-amz-meta-") {
			name := strings.TrimPrefix(lk, "x-amz-meta-")
			val := strings.Join(vs, ",")
			userMeta[name] = val
			size += len(name) + len(val)
		}
	}
	if size > 2048 {
		return nil, nil, &s3err.Error{Code: "MetadataTooLarge", Status: http.StatusBadRequest, Message: "Your metadata headers exceed the maximum allowed metadata size."}
	}
	return headers, userMeta, nil
}

func parseTagging(raw string) (map[string]string, error) {
	if raw == "" {
		return nil, nil
	}
	q, err := url.ParseQuery(raw)
	if err != nil {
		return nil, s3err.InvalidTag
	}
	tags := map[string]string{}
	for k, vs := range q {
		tags[k] = vs[0]
	}
	return tags, validateTags(tags)
}

func validateTags(tags map[string]string) error {
	if len(tags) > 10 {
		return s3err.InvalidTag.WithMessage("Object tags cannot be greater than 10")
	}
	for k, v := range tags {
		if k == "" || len(k) > 128 || len(v) > 256 {
			return s3err.InvalidTag
		}
	}
	return nil
}

// storedBlob describes a blob written by storeBlob. Size and MD5 are of
// the plaintext, also for an encrypted blob.
type storedBlob struct {
	id    engine.BlobID
	size  int64
	md5   [16]byte
	nonce []byte
}

func (b storedBlob) segment() meta.Segment {
	return meta.Segment{Blob: b.id, Size: b.size, Nonce: b.nonce}
}

type countingReader struct {
	r io.Reader
	n int64
	h hash.Hash
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	c.h.Write(p[:n])
	return n, err
}

// storeBlob writes r to a new engine blob, encrypted with dataKey if it is
// not nil.
func (s *Server) storeBlob(ctx context.Context, r io.Reader, dataKey []byte) (storedBlob, error) {
	out := storedBlob{id: engine.NewBlobID()}
	var plain *countingReader
	if dataKey != nil {
		out.nonce = sse.NewPrefix()
		plain = &countingReader{r: r, h: md5.New()}
		enc, err := sse.NewEncryptReader(plain, dataKey, out.nonce)
		if err != nil {
			return out, err
		}
		r = enc
	}
	info, err := s.Engine.Put(ctx, out.id, r)
	if err != nil {
		s.Engine.Delete(context.WithoutCancel(ctx), out.id)
		return out, err
	}
	out.size, out.md5 = info.Size, info.MD5
	if plain != nil {
		out.size = plain.n
		copy(out.md5[:], plain.h.Sum(nil))
	}
	return out, nil
}

// freeBlobs deletes blobs that no metadata record points at any more.
// Failures leave orphans for a future garbage-collection sweep.
func (s *Server) freeBlobs(ids ...engine.BlobID) {
	ctx := context.Background()
	for _, id := range ids {
		if err := s.Engine.Delete(ctx, id); err != nil {
			s.log().Warn("orphaned blob", "blob", id, "err", err)
		}
	}
}

// writePreconditions enforces If-None-Match: * and If-Match on writes,
// atomically inside the metadata transaction.
func writePreconditions(h http.Header) (meta.Precondition, error) {
	inm, im := h.Get("If-None-Match"), h.Get("If-Match")
	if inm != "" && strings.TrimSpace(inm) != "*" {
		return nil, s3err.NotImplemented.WithMessage("If-None-Match on writes only supports \"*\".")
	}
	if inm == "" && im == "" {
		return nil, nil
	}
	return func(cur *meta.Object) error {
		if inm != "" && cur != nil {
			return s3err.PreconditionFailed
		}
		if im != "" {
			if cur == nil {
				return s3err.NoSuchKey
			}
			if !etagMatches(im, cur.ETag) {
				return s3err.PreconditionFailed
			}
		}
		return nil
	}, nil
}

func etagMatches(header, etag string) bool {
	for _, e := range strings.Split(header, ",") {
		e = unquoteETag(e)
		if e == "*" || e == etag {
			return true
		}
	}
	return false
}

func (s *Server) putObject(w http.ResponseWriter, req *request) error {
	b, err := s.bucketFor(req, req.bucket, req.key, actPutObject)
	if err != nil {
		return err
	}
	length, err := contentLength(req)
	if err != nil {
		return err
	}
	if length > MaxPutSize {
		return s3err.EntityTooLarge
	}
	headers, userMeta, err := objectHeaders(req.Header)
	if err != nil {
		return err
	}
	tags, err := parseTagging(req.Header.Get("X-Amz-Tagging"))
	if err != nil {
		return err
	}
	cond, err := writePreconditions(req.Header)
	if err != nil {
		return err
	}
	lock, err := s.lockFor(req, b, req.key)
	if err != nil {
		return err
	}
	enc, dataKey, err := s.newEncryption(req, b, req.key)
	if err != nil {
		return err
	}
	acl, err := newObjectACL(req, b)
	if err != nil {
		return err
	}
	class, err := storageClass(req.Header)
	if err != nil {
		return err
	}
	redirect, err := websiteRedirect(req.Header)
	if err != nil {
		return err
	}
	if redirect != "" {
		headers[hdrWebsiteRedirect] = redirect
	}
	body, err := bodyReader(req, length)
	if err != nil {
		return err
	}
	blob, err := s.storeBlob(req.Context(), body, dataKey)
	if err != nil {
		return err
	}
	obj := &meta.Object{
		Bucket: req.bucket, Key: req.key, Size: blob.size, ETag: engine.MD5Hex(blob.md5),
		Modified: s.now(), Owner: b.Owner,
		Headers: headers, UserMeta: userMeta, Tags: tags, SSE: enc,
		Segments: []meta.Segment{blob.segment()}, Lock: lock, ACL: acl, StorageClass: class,
	}
	s.markReplication(req, b, obj)
	replaced, err := s.Meta.PutObject(obj, cond)
	if err != nil {
		s.freeBlobs(blob.id)
		return err
	}
	s.release(replaced)
	checksumHeaders(w, req)
	s.writeHeaders(w, b, obj)
	w.Header().Set("ETag", quoteETag(obj.ETag))
	w.WriteHeader(http.StatusOK)
	return nil
}

// writeHeaders sets the version, encryption and expiration headers that
// object writes and reads share.
func (s *Server) writeHeaders(w http.ResponseWriter, b meta.Bucket, o *meta.Object) {
	// Like S3, writes to a bucket that has never been versioned or whose
	// versioning is suspended (the "null" version) carry no version id.
	if b.Versioning != "" && o.VersionID != "" && o.VersionID != meta.NullVersion {
		w.Header().Set("X-Amz-Version-Id", o.VersionID)
	}
	if o.Replication != "" {
		w.Header().Set("X-Amz-Replication-Status", o.Replication)
	}
	sseHeaders(w, o.SSE)
	if exp := s.expirationHeader(b, o); exp != "" {
		w.Header().Set("X-Amz-Expiration", exp)
	}
}

// objectReader streams bytes [start, end] of an object across its
// segments, decrypting with dataKey if the object is encrypted.
func (s *Server) objectReader(ctx context.Context, o meta.Object, start, end int64, dataKey []byte) io.ReadCloser {
	pr, pw := io.Pipe()
	go func() {
		var off int64
		for i, seg := range o.Segments {
			segStart, segEnd := off, off+seg.Size-1
			off += seg.Size
			if segEnd < start || segStart > end {
				continue
			}
			from := max(start, segStart) - segStart
			to := min(end, segEnd) - segStart
			var rc io.ReadCloser
			var err error
			if dataKey != nil {
				fetch := func(off, n int64) (io.ReadCloser, error) { return s.storedSegment(ctx, &o, i, off, n) }
				rc, err = sse.NewDecryptReader(fetch, dataKey, seg.Nonce, seg.Size, from, to)
			} else {
				rc, err = s.storedSegment(ctx, &o, i, from, to-from+1)
			}
			if err != nil {
				pw.CloseWithError(err)
				return
			}
			_, err = io.Copy(pw, rc)
			rc.Close()
			if err != nil {
				pw.CloseWithError(err)
				return
			}
		}
		pw.Close()
	}()
	return pr
}

// parseRange parses a single "bytes=" range. ok is false when the header
// should be ignored (absent or multi-range), err when it is unsatisfiable.
func parseRange(h string, size int64) (start, end int64, ok bool, err error) {
	if h == "" || !strings.HasPrefix(h, "bytes=") || strings.Contains(h, ",") {
		return 0, 0, false, nil
	}
	a, b, found := strings.Cut(strings.TrimPrefix(h, "bytes="), "-")
	if !found {
		return 0, 0, false, nil
	}
	switch {
	case a == "":
		n, perr := strconv.ParseInt(b, 10, 64)
		if perr != nil {
			return 0, 0, false, nil
		}
		if n == 0 || size == 0 {
			return 0, 0, false, s3err.InvalidRange
		}
		if n > size {
			n = size
		}
		return size - n, size - 1, true, nil
	default:
		s, perr := strconv.ParseInt(a, 10, 64)
		if perr != nil {
			return 0, 0, false, nil
		}
		e := size - 1
		if b != "" {
			if e, perr = strconv.ParseInt(b, 10, 64); perr != nil || e < s {
				return 0, 0, false, nil
			}
		}
		if s >= size {
			return 0, 0, false, s3err.InvalidRange
		}
		if e >= size {
			e = size - 1
		}
		return s, e, true, nil
	}
}

func parseHTTPTime(v string) (time.Time, bool) {
	t, err := http.ParseTime(v)
	return t, err == nil
}

// readPreconditions applies If-Match, If-None-Match, If-Modified-Since
// and If-Unmodified-Since, in the order RFC 9110 gives them.
func readPreconditions(h http.Header, o meta.Object) error {
	mod := o.Modified.Truncate(time.Second)
	if im := h.Get("If-Match"); im != "" {
		if !etagMatches(im, o.ETag) {
			return s3err.PreconditionFailed
		}
	} else if v := h.Get("If-Unmodified-Since"); v != "" {
		if t, ok := parseHTTPTime(v); ok && mod.After(t) {
			return s3err.PreconditionFailed
		}
	}
	if inm := h.Get("If-None-Match"); inm != "" {
		if etagMatches(inm, o.ETag) {
			return s3err.NotModified
		}
	} else if v := h.Get("If-Modified-Since"); v != "" {
		if t, ok := parseHTTPTime(v); ok && !mod.After(t) {
			return s3err.NotModified
		}
	}
	return nil
}

var responseOverrides = map[string]string{
	"response-content-type":        "Content-Type",
	"response-content-language":    "Content-Language",
	"response-expires":             "Expires",
	"response-cache-control":       "Cache-Control",
	"response-content-disposition": "Content-Disposition",
	"response-content-encoding":    "Content-Encoding",
}

func setObjectHeaders(w http.ResponseWriter, o meta.Object) {
	h := w.Header()
	for k, v := range o.Headers {
		h.Set(k, v)
	}
	for k, v := range o.UserMeta {
		h["X-Amz-Meta-"+k] = []string{v}
	}
	h.Set("ETag", quoteETag(o.ETag))
	h.Set("Last-Modified", o.Modified.Format(http.TimeFormat))
	h.Set("Accept-Ranges", "bytes")
	if len(o.Tags) > 0 {
		h.Set("X-Amz-Tagging-Count", strconv.Itoa(len(o.Tags)))
	}
	if o.PartCount > 0 {
		h.Set("X-Amz-Mp-Parts-Count", strconv.Itoa(o.PartCount))
	}
	if o.StorageClass != "" {
		h.Set("X-Amz-Storage-Class", o.StorageClass)
	}
}

// loadObject reads the version of an object a request names. A request
// that lands on a delete marker gets the marker headers S3 sends.
func (s *Server) loadObject(w http.ResponseWriter, req *request, bucket, key, versionID string) (meta.Object, error) {
	o, err := s.Meta.GetObject(bucket, key, versionID)
	var dm *meta.DeleteMarkerError
	switch {
	case errors.As(err, &dm):
		if w != nil {
			w.Header().Set("X-Amz-Delete-Marker", "true")
			w.Header().Set("X-Amz-Version-Id", dm.VersionID)
		}
		if dm.Explicit {
			return o, s3err.MethodNotAllowed
		}
		return o, s3err.NoSuchKey
	case errors.Is(err, meta.ErrObjectNotFound) && versionID != "":
		return o, s3err.NoSuchVersion
	}
	return o, err
}

func (s *Server) getObject(w http.ResponseWriter, req *request, head bool) error {
	vid := req.query.Get("versionId")
	if req.Header.Get(hdrSSE) != "" {
		// S3 refuses encryption headers on reads: the stored object says
		// how it is encrypted.
		return s3err.InvalidArgument.WithMessage("x-amz-server-side-encryption header is not supported for this operation.")
	}
	b, err := s.bucketFor(req, req.bucket, req.key, versionedAction(req, actGetObject, actGetObjectVersion))
	if errors.Is(err, s3err.AccessDenied) && vid == "" && s.Meta != nil {
		// As in S3, a caller who may list the bucket learns that a key
		// does not exist instead of being denied.
		cb, _ := s.cacheFor(req.bucket)
		if _, gerr := s.Meta.GetObject(req.bucket, req.key, ""); errors.Is(gerr, meta.ErrObjectNotFound) &&
			cb == nil && s.allowed(req, b, "", actListBucket) == nil {
			return s3err.NoSuchKey
		}
	}
	if err != nil {
		return err
	}
	o, err := s.loadObject(w, req, req.bucket, req.key, vid)
	if err != nil && isCacheMiss(w, req, err) {
		if err = s.cacheFill(req.Context(), req, b); err == nil {
			o, err = s.loadObject(w, req, req.bucket, req.key, vid)
		}
	} else if err == nil && o.Upstream != nil && s.revalidate(req.Context(), req, b, &o) {
		o, err = s.loadObject(w, req, req.bucket, req.key, vid)
	}
	if err != nil {
		return err
	}
	if err := readPreconditions(req.Header, o); err != nil {
		if errors.Is(err, s3err.NotModified) {
			w.Header().Set("ETag", quoteETag(o.ETag))
			w.Header().Set("Last-Modified", o.Modified.Format(http.TimeFormat))
		}
		return err
	}
	start, end := int64(0), o.Size-1
	partial := false
	if pn := req.query.Get("partNumber"); pn != "" {
		n, err := strconv.Atoi(pn)
		if err != nil || n < 1 || n > maxParts {
			return s3err.InvalidArgument.WithMessage("Part number must be an integer between 1 and 10000, inclusive")
		}
		if req.Header.Get("Range") != "" {
			return s3err.InvalidRequest.WithMessage("Cannot specify both Range header and partNumber query parameter")
		}
		if o.PartCount == 0 {
			if n != 1 {
				return s3err.InvalidPart
			}
		} else {
			if n > len(o.Segments) {
				return s3err.InvalidPart
			}
			start = 0
			for _, seg := range o.Segments[:n-1] {
				start += seg.Size
			}
			end = start + o.Segments[n-1].Size - 1
			partial = true
		}
	} else {
		rs, re, ok, err := parseRange(req.Header.Get("Range"), o.Size)
		if err != nil {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", o.Size))
			return err
		}
		if ok {
			start, end, partial = rs, re, true
		}
	}

	dataKey, err := s.dataKey(req, o.SSE, req.bucket, req.key, ownPrefix)
	if err != nil {
		return err
	}
	setObjectHeaders(w, o)
	if vid != "" {
		w.Header().Set("X-Amz-Version-Id", o.VersionID)
	}
	s.writeHeaders(w, b, &o)
	lockHeaders(w, o.Lock)
	for param, header := range responseOverrides {
		if v := req.query.Get(param); v != "" {
			w.Header().Set(header, v)
		}
	}
	length := end - start + 1
	w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
	status := http.StatusOK
	if partial {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, o.Size))
		status = http.StatusPartialContent
	}
	if head || length == 0 {
		w.WriteHeader(status)
		return nil
	}
	rc := s.objectReader(req.Context(), o, start, end, dataKey)
	defer rc.Close()
	w.WriteHeader(status)
	if _, err := io.Copy(w, rc); err != nil {
		// Headers are sent; all we can do is cut the connection short.
		s.log().Warn("GetObject stream failed", "id", req.id, "bucket", req.bucket, "key", req.key, "err", err)
	}
	return nil
}

func ifMatchCondition(im string) meta.Precondition {
	if im == "" {
		return nil
	}
	return func(cur *meta.Object) error {
		if cur == nil {
			return s3err.NoSuchKey
		}
		if !etagMatches(im, cur.ETag) {
			return s3err.PreconditionFailed
		}
		return nil
	}
}

// deleteVersion runs a delete and frees blobs nothing points at any more.
func (s *Server) deleteVersion(bucket, key, versionID string, cond meta.Precondition, opts meta.DeleteOptions) (meta.DeleteResult, error) {
	res, err := s.Meta.DeleteObject(bucket, key, versionID, cond, opts)
	if err != nil {
		return res, err
	}
	s.release(res.Removed)
	return res, nil
}

func (s *Server) deleteObject(w http.ResponseWriter, req *request) error {
	vid := req.query.Get("versionId")
	b, err := s.bucketFor(req, req.bucket, req.key, versionedAction(req, actDeleteObject, actDeleteObjectVersion))
	if err != nil {
		return err
	}
	res, err := s.deleteVersion(req.bucket, req.key, vid, ifMatchCondition(req.Header.Get("If-Match")),
		meta.DeleteOptions{Guard: s.deleteGuard(s.bypassGovernance(req, b, req.key))})
	if err != nil {
		return err
	}
	switch {
	case res.Marker != nil:
		w.Header().Set("X-Amz-Delete-Marker", "true")
		w.Header().Set("X-Amz-Version-Id", res.Marker.VersionID)
	case vid != "":
		w.Header().Set("X-Amz-Version-Id", vid)
		if res.Removed != nil && res.Removed.DeleteMarker {
			w.Header().Set("X-Amz-Delete-Marker", "true")
		}
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) deleteObjects(w http.ResponseWriter, req *request) error {
	b, err := s.Meta.GetBucket(req.bucket)
	if err != nil {
		return err
	}
	body, err := bodyReader(req, req.auth.ContentLength)
	if err != nil {
		return err
	}
	var in struct {
		Quiet   bool `xml:"Quiet"`
		Objects []struct {
			Key       string `xml:"Key"`
			VersionID string `xml:"VersionId"`
		} `xml:"Object"`
	}
	if err := readXML(body, &in); err != nil {
		return err
	}
	if len(in.Objects) == 0 || len(in.Objects) > maxDeleteObjects {
		return s3err.MalformedXML
	}
	type deletedXML struct {
		Key                   string `xml:"Key"`
		VersionID             string `xml:"VersionId,omitempty"`
		DeleteMarker          bool   `xml:"DeleteMarker,omitempty"`
		DeleteMarkerVersionID string `xml:"DeleteMarkerVersionId,omitempty"`
	}
	type errorXML struct {
		Key       string `xml:"Key"`
		VersionID string `xml:"VersionId,omitempty"`
		Code      string `xml:"Code"`
		Message   string `xml:"Message"`
	}
	var out struct {
		XMLName xml.Name     `xml:"DeleteResult"`
		Xmlns   string       `xml:"xmlns,attr"`
		Deleted []deletedXML `xml:"Deleted"`
		Errors  []errorXML   `xml:"Error"`
	}
	out.Xmlns = xmlns
	anyAllowed := false
	for _, o := range in.Objects {
		action := actDeleteObject
		if o.VersionID != "" {
			action = actDeleteObjectVersion
		}
		if err := s.allowed(req, b, o.Key, action); err != nil {
			se, _ := toS3Error(err)
			out.Errors = append(out.Errors, errorXML{o.Key, o.VersionID, se.Code, se.Message})
			continue
		}
		anyAllowed = true
		res, err := s.deleteVersion(req.bucket, o.Key, o.VersionID, nil,
			meta.DeleteOptions{Guard: s.deleteGuard(s.bypassGovernance(req, b, o.Key))})
		if err != nil {
			se, _ := toS3Error(err)
			out.Errors = append(out.Errors, errorXML{o.Key, o.VersionID, se.Code, se.Message})
			continue
		}
		if in.Quiet {
			continue
		}
		d := deletedXML{Key: o.Key, VersionID: o.VersionID}
		if res.Marker != nil {
			d.DeleteMarker, d.DeleteMarkerVersionID = true, res.Marker.VersionID
		} else if res.Removed != nil && res.Removed.DeleteMarker {
			d.DeleteMarker, d.DeleteMarkerVersionID = true, res.Removed.VersionID
		}
		out.Deleted = append(out.Deleted, d)
	}
	if !anyAllowed && req.auth.Anonymous {
		return s3err.AccessDenied
	}
	return writeXML(w, http.StatusOK, out)
}

// copySource parses x-amz-copy-source into a bucket, key and version.
func copySource(req *request) (bucket, key, version string, err error) {
	src := req.Header.Get("X-Amz-Copy-Source")
	src, version, _ = strings.Cut(src, "?versionId=")
	src, err = url.PathUnescape(src)
	if err != nil {
		return "", "", "", s3err.InvalidArgument.WithMessage("Invalid copy source encoding")
	}
	bucket, key, ok := strings.Cut(strings.TrimPrefix(src, "/"), "/")
	if !ok || bucket == "" || key == "" {
		return "", "", "", s3err.InvalidArgument.WithMessage("Copy Source must mention the source bucket and key: sourcebucket/sourcekey")
	}
	return bucket, key, version, nil
}

// copySourceObject loads and checks the source object of a copy, and
// returns its data key if it is encrypted.
func (s *Server) copySourceObject(w http.ResponseWriter, req *request) (meta.Object, []byte, error) {
	sb, sk, sv, err := copySource(req)
	if err != nil {
		return meta.Object{}, nil, err
	}
	action := actGetObject
	if sv != "" {
		action = actGetObjectVersion
	}
	if _, err := s.bucketFor(req, sb, sk, action); err != nil {
		return meta.Object{}, nil, err
	}
	src, err := s.loadObject(nil, req, sb, sk, sv)
	if err != nil {
		if errors.Is(err, s3err.MethodNotAllowed) {
			err = s3err.InvalidRequest.WithMessage("The source of a copy request may not specifically refer to a delete marker by version id.")
		}
		return src, nil, err
	}
	h := http.Header{}
	for _, k := range []string{"If-Match", "If-None-Match", "If-Modified-Since", "If-Unmodified-Since"} {
		if v := req.Header.Get("X-Amz-Copy-Source-" + k); v != "" {
			h.Set(k, v)
		}
	}
	if err := readPreconditions(h, src); err != nil {
		return src, nil, s3err.PreconditionFailed
	}
	dataKey, err := s.dataKey(req, src.SSE, sb, sk, copySourcePrefx)
	if err != nil {
		return src, nil, err
	}
	if src.VersionID != "" && (sv != "" || src.VersionID != meta.NullVersion) {
		w.Header().Set("X-Amz-Copy-Source-Version-Id", src.VersionID)
	}
	return src, dataKey, nil
}

func (s *Server) copyObject(w http.ResponseWriter, req *request) error {
	b, err := s.bucketFor(req, req.bucket, req.key, actPutObject)
	if err != nil {
		return err
	}
	src, srcKey, err := s.copySourceObject(w, req)
	if err != nil {
		return err
	}
	if src.Size > MaxPutSize {
		return s3err.InvalidRequest.WithMessage("The specified copy source is larger than the maximum allowable size for a copy source: 5368709120")
	}
	metaDirective := strings.ToUpper(req.Header.Get("X-Amz-Metadata-Directive"))
	tagDirective := strings.ToUpper(req.Header.Get("X-Amz-Tagging-Directive"))
	changesEncryption := req.Header.Get(hdrSSE) != "" || req.Header.Get(hdrSSECAlgo) != "" ||
		(src.SSE != nil && src.SSE.Algorithm == sseC)
	changesClass := req.Header.Get("X-Amz-Storage-Class") != "" && req.Header.Get("X-Amz-Storage-Class") != src.StorageClass
	if src.Bucket == req.bucket && src.Key == req.key && metaDirective != "REPLACE" && tagDirective != "REPLACE" &&
		!changesEncryption && !changesClass && req.Header.Get(hdrWebsiteRedirect) == "" {
		return s3err.InvalidRequest.WithMessage("This copy request is illegal because it is trying to copy an object to itself without changing the object's metadata, storage class, website redirect location or encryption attributes.")
	}
	headers, userMeta, tags := src.Headers, src.UserMeta, src.Tags
	switch metaDirective {
	case "", "COPY":
	case "REPLACE":
		if headers, userMeta, err = objectHeaders(req.Header); err != nil {
			return err
		}
	default:
		return s3err.InvalidArgument.WithMessage("Unknown metadata directive.")
	}
	switch tagDirective {
	case "", "COPY":
	case "REPLACE":
		if tags, err = parseTagging(req.Header.Get("X-Amz-Tagging")); err != nil {
			return err
		}
	default:
		return s3err.InvalidArgument.WithMessage("Unknown tagging directive.")
	}
	cond, err := writePreconditions(req.Header)
	if err != nil {
		return err
	}
	lock, err := s.lockFor(req, b, req.key)
	if err != nil {
		return err
	}
	enc, dataKey, err := s.newEncryption(req, b, req.key)
	if err != nil {
		return err
	}
	acl, err := newObjectACL(req, b)
	if err != nil {
		return err
	}
	class, err := storageClass(req.Header)
	if err != nil {
		return err
	}
	if metaDirective == "REPLACE" {
		redirect, err := websiteRedirect(req.Header)
		if err != nil {
			return err
		}
		if redirect != "" {
			headers[hdrWebsiteRedirect] = redirect
		}
	}

	var rc io.ReadCloser = io.NopCloser(strings.NewReader(""))
	if src.Size > 0 {
		rc = s.objectReader(req.Context(), src, 0, src.Size-1, srcKey)
	}
	blob, err := s.storeBlob(req.Context(), rc, dataKey)
	rc.Close()
	if err != nil {
		return err
	}
	obj := &meta.Object{
		Bucket: req.bucket, Key: req.key, Size: blob.size, ETag: engine.MD5Hex(blob.md5),
		Modified: s.now(), Owner: b.Owner,
		Headers: headers, UserMeta: userMeta, Tags: tags, SSE: enc,
		Segments: []meta.Segment{blob.segment()},
		Event:    meta.EventCopy, Lock: lock, ACL: acl, StorageClass: class,
	}
	s.markReplication(req, b, obj)
	replaced, err := s.Meta.PutObject(obj, cond)
	if err != nil {
		s.freeBlobs(blob.id)
		return err
	}
	s.release(replaced)
	s.writeHeaders(w, b, obj)
	return writeXML(w, http.StatusOK, struct {
		XMLName      xml.Name `xml:"CopyObjectResult"`
		Xmlns        string   `xml:"xmlns,attr"`
		ETag         string   `xml:"ETag"`
		LastModified string   `xml:"LastModified"`
	}{Xmlns: xmlns, ETag: quoteETag(obj.ETag), LastModified: isoTime(obj.Modified)})
}

type tagXML struct {
	Key   string `xml:"Key"`
	Value string `xml:"Value"`
}

type taggingXML struct {
	XMLName xml.Name `xml:"Tagging"`
	Xmlns   string   `xml:"xmlns,attr,omitempty"`
	TagSet  []tagXML `xml:"TagSet>Tag"`
}

func (s *Server) getObjectTagging(w http.ResponseWriter, req *request) error {
	vid := req.query.Get("versionId")
	if _, err := s.bucketFor(req, req.bucket, req.key, versionedAction(req, actGetObjectTagging, actGetObjectVersionTagging)); err != nil {
		return err
	}
	o, err := s.loadObject(w, req, req.bucket, req.key, vid)
	if err != nil {
		return err
	}
	if vid != "" {
		w.Header().Set("X-Amz-Version-Id", o.VersionID)
	}
	out := taggingXML{Xmlns: xmlns, TagSet: []tagXML{}}
	for k, v := range o.Tags {
		out.TagSet = append(out.TagSet, tagXML{k, v})
	}
	sort.Slice(out.TagSet, func(i, j int) bool { return out.TagSet[i].Key < out.TagSet[j].Key })
	return writeXML(w, http.StatusOK, out)
}

// updateTags changes the tags of the version a request names.
func (s *Server) updateTags(w http.ResponseWriter, req *request, tags map[string]string) error {
	vid := req.query.Get("versionId")
	var version string
	err := s.Meta.UpdateObject(req.bucket, req.key, vid, func(o *meta.Object) error {
		o.Tags = tags
		version = o.VersionID
		return nil
	})
	var dm *meta.DeleteMarkerError
	switch {
	case errors.As(err, &dm) && dm.Explicit:
		return s3err.MethodNotAllowed
	case errors.Is(err, meta.ErrObjectNotFound) && vid != "":
		return s3err.NoSuchVersion
	case err != nil:
		return err
	}
	if vid != "" {
		w.Header().Set("X-Amz-Version-Id", version)
	}
	return nil
}

func (s *Server) putObjectTagging(w http.ResponseWriter, req *request) error {
	if _, err := s.bucketFor(req, req.bucket, req.key, versionedAction(req, actPutObjectTagging, actPutObjectVersionTagging)); err != nil {
		return err
	}
	body, err := bodyReader(req, req.auth.ContentLength)
	if err != nil {
		return err
	}
	var in taggingXML
	if err := readXML(body, &in); err != nil {
		return err
	}
	tags := map[string]string{}
	for _, t := range in.TagSet {
		if _, dup := tags[t.Key]; dup {
			return s3err.InvalidTag.WithMessage("Cannot provide multiple Tags with the same key")
		}
		tags[t.Key] = t.Value
	}
	if err := validateTags(tags); err != nil {
		return err
	}
	if err := s.updateTags(w, req, tags); err != nil {
		return err
	}
	w.WriteHeader(http.StatusOK)
	return nil
}

func (s *Server) deleteObjectTagging(w http.ResponseWriter, req *request) error {
	if _, err := s.bucketFor(req, req.bucket, req.key, versionedAction(req, actDeleteObjectTagging, actDeleteObjectVerTagging)); err != nil {
		return err
	}
	if err := s.updateTags(w, req, nil); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
