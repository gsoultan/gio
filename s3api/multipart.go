package s3api

import (
	"crypto/md5"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/gsoultan/gio/engine"
	"github.com/gsoultan/gio/meta"
	"github.com/gsoultan/gio/s3err"
)

func newUploadID() string {
	var b [24]byte
	rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func (s *Server) createMultipartUpload(w http.ResponseWriter, req *request) error {
	b, err := s.bucketFor(req, req.bucket, req.key, actPutObject)
	if err != nil {
		return err
	}
	headers, userMeta, err := objectHeaders(req.Header)
	if err != nil {
		return err
	}
	tags, err := parseTagging(req.Header.Get("X-Amz-Tagging"))
	if err != nil {
		return err
	}
	lock, err := s.lockFor(req, b, req.key)
	if err != nil {
		return err
	}
	enc, _, err := s.newEncryption(req, b, req.key)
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
	u := meta.Upload{Lock: lock,
		Bucket: req.bucket, Key: req.key, ID: newUploadID(),
		Owner: b.Owner, Initiated: s.now(),
		Headers: headers, UserMeta: userMeta, Tags: tags, SSE: enc, ACL: acl, StorageClass: class,
	}
	if err := s.Meta.CreateUpload(u); err != nil {
		return err
	}
	sseHeaders(w, enc)
	return writeXML(w, http.StatusOK, struct {
		XMLName  xml.Name `xml:"InitiateMultipartUploadResult"`
		Xmlns    string   `xml:"xmlns,attr"`
		Bucket   string   `xml:"Bucket"`
		Key      string   `xml:"Key"`
		UploadID string   `xml:"UploadId"`
	}{Xmlns: xmlns, Bucket: req.bucket, Key: req.key, UploadID: u.ID})
}

func partNumber(req *request) (int, error) {
	n, err := strconv.Atoi(req.query.Get("partNumber"))
	if err != nil || n < 1 || n > maxParts {
		return 0, s3err.InvalidArgument.WithMessage("Part number must be an integer between 1 and 10000, inclusive")
	}
	return n, nil
}

// uploadFor loads the upload a part request names and unseals its data
// key, which for SSE-C needs the customer key headers on every part.
func (s *Server) uploadFor(req *request) (meta.Upload, []byte, error) {
	u, err := s.Meta.GetUpload(req.bucket, req.key, req.query.Get("uploadId"))
	if err != nil {
		return u, nil, err
	}
	dataKey, err := s.dataKey(req, u.SSE, req.bucket, req.key, ownPrefix)
	return u, dataKey, err
}

// storePart writes a part blob and records it against the upload.
func (s *Server) storePart(req *request, n int, r io.Reader, dataKey []byte) (meta.Part, error) {
	blob, err := s.storeBlob(req.Context(), r, dataKey)
	if err != nil {
		return meta.Part{}, err
	}
	p := meta.Part{Number: n, ETag: engine.MD5Hex(blob.md5), Size: blob.size, Blob: blob.id, Nonce: blob.nonce, Modified: s.now()}
	replaced, err := s.Meta.PutPart(req.bucket, req.key, req.query.Get("uploadId"), p)
	if err != nil {
		s.freeBlobs(blob.id)
		return p, err
	}
	if replaced != nil {
		s.freeBlobs(replaced.Blob)
	}
	return p, nil
}

func (s *Server) uploadPart(w http.ResponseWriter, req *request) error {
	if _, err := s.bucketFor(req, req.bucket, req.key, actPutObject); err != nil {
		return err
	}
	n, err := partNumber(req)
	if err != nil {
		return err
	}
	u, dataKey, err := s.uploadFor(req)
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
	body, err := bodyReader(req, length)
	if err != nil {
		return err
	}
	p, err := s.storePart(req, n, body, dataKey)
	if err != nil {
		return err
	}
	checksumHeaders(w, req)
	sseHeaders(w, u.SSE)
	w.Header().Set("ETag", quoteETag(p.ETag))
	w.WriteHeader(http.StatusOK)
	return nil
}

func (s *Server) uploadPartCopy(w http.ResponseWriter, req *request) error {
	if _, err := s.bucketFor(req, req.bucket, req.key, actPutObject); err != nil {
		return err
	}
	n, err := partNumber(req)
	if err != nil {
		return err
	}
	u, dataKey, err := s.uploadFor(req)
	if err != nil {
		return err
	}
	src, srcKey, err := s.copySourceObject(w, req)
	if err != nil {
		return err
	}
	start, end := int64(0), src.Size-1
	if rh := req.Header.Get("X-Amz-Copy-Source-Range"); rh != "" {
		var a, b int64
		if _, err := fmt.Sscanf(rh, "bytes=%d-%d", &a, &b); err != nil || a < 0 || b < a || b >= src.Size {
			return s3err.InvalidArgument.WithMessage("The x-amz-copy-source-range value must be of the form bytes=first-last where first and last are the zero-based offsets of the first and last bytes to copy")
		}
		start, end = a, b
	}
	if end-start+1 > MaxPutSize {
		return s3err.InvalidRequest.WithMessage("The specified copy range is larger than 5 GiB.")
	}
	var rc io.ReadCloser = io.NopCloser(strings.NewReader(""))
	if end >= start {
		rc = s.objectReader(req.Context(), src, start, end, srcKey)
	}
	p, err := s.storePart(req, n, rc, dataKey)
	rc.Close()
	if err != nil {
		return err
	}
	sseHeaders(w, u.SSE)
	return writeXML(w, http.StatusOK, struct {
		XMLName      xml.Name `xml:"CopyPartResult"`
		Xmlns        string   `xml:"xmlns,attr"`
		ETag         string   `xml:"ETag"`
		LastModified string   `xml:"LastModified"`
	}{Xmlns: xmlns, ETag: quoteETag(p.ETag), LastModified: isoTime(p.Modified)})
}

func (s *Server) completeMultipartUpload(w http.ResponseWriter, req *request) error {
	b, err := s.bucketFor(req, req.bucket, req.key, actPutObject)
	if err != nil {
		return err
	}
	uploadID := req.query.Get("uploadId")
	u, err := s.Meta.GetUpload(req.bucket, req.key, uploadID)
	if err != nil {
		return err
	}
	body, err := bodyReader(req, req.auth.ContentLength)
	if err != nil {
		return err
	}
	var in struct {
		Parts []struct {
			PartNumber int    `xml:"PartNumber"`
			ETag       string `xml:"ETag"`
		} `xml:"Part"`
	}
	if err := readXML(body, &in); err != nil {
		return err
	}
	if len(in.Parts) == 0 {
		return s3err.MalformedXML.WithMessage("You must specify at least one part")
	}
	stored, _, err := s.Meta.ListParts(req.bucket, req.key, uploadID, 0, maxParts)
	if err != nil {
		return err
	}
	byNum := make(map[int]meta.Part, len(stored))
	for _, p := range stored {
		byNum[p.Number] = p
	}

	used := make([]meta.Part, 0, len(in.Parts))
	segments := make([]meta.Segment, 0, len(in.Parts))
	md5s := md5.New()
	var size int64
	for i := 1; i < len(in.Parts); i++ {
		if in.Parts[i].PartNumber <= in.Parts[i-1].PartNumber {
			return s3err.InvalidPartOrder
		}
	}
	for i, ip := range in.Parts {
		p, ok := byNum[ip.PartNumber]
		if !ok || unquoteETag(ip.ETag) != p.ETag {
			return s3err.InvalidPart
		}
		if i < len(in.Parts)-1 && p.Size < s.minPart() {
			return s3err.EntityTooSmall
		}
		raw, _ := hex.DecodeString(p.ETag)
		md5s.Write(raw)
		size += p.Size
		used = append(used, p)
		segments = append(segments, meta.Segment{Blob: p.Blob, Size: p.Size, Nonce: p.Nonce})
	}
	if size > MaxObjectSize {
		return s3err.EntityTooLarge
	}
	cond, err := writePreconditions(req.Header)
	if err != nil {
		return err
	}
	etag := fmt.Sprintf("%s-%d", hex.EncodeToString(md5s.Sum(nil)), len(used))
	obj := &meta.Object{
		Bucket: req.bucket, Key: req.key, Size: size, ETag: etag,
		Modified: s.now(), Owner: b.Owner,
		Headers: u.Headers, UserMeta: u.UserMeta, Tags: u.Tags, SSE: u.SSE,
		Segments: segments, PartCount: len(used), Event: meta.EventCompleteMultipart, Lock: u.Lock,
		ACL: u.ACL, StorageClass: u.StorageClass,
	}
	s.markReplication(req, b, obj)
	replaced, unused, err := s.Meta.CompleteUpload(req.bucket, req.key, uploadID, used, obj, cond)
	if err != nil {
		return err
	}
	s.freeBlobs(replaced.Blobs()...)
	for _, p := range unused {
		s.freeBlobs(p.Blob)
	}
	s.writeHeaders(w, b, obj)
	return writeXML(w, http.StatusOK, struct {
		XMLName  xml.Name `xml:"CompleteMultipartUploadResult"`
		Xmlns    string   `xml:"xmlns,attr"`
		Location string   `xml:"Location"`
		Bucket   string   `xml:"Bucket"`
		Key      string   `xml:"Key"`
		ETag     string   `xml:"ETag"`
	}{Xmlns: xmlns, Location: "/" + req.bucket + "/" + req.key, Bucket: req.bucket, Key: req.key, ETag: quoteETag(etag)})
}

func (s *Server) abortMultipartUpload(w http.ResponseWriter, req *request) error {
	if _, err := s.bucketFor(req, req.bucket, req.key, actAbortMultipartUpload); err != nil {
		return err
	}
	parts, err := s.Meta.AbortUpload(req.bucket, req.key, req.query.Get("uploadId"))
	if err != nil {
		return err
	}
	for _, p := range parts {
		s.freeBlobs(p.Blob)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) listParts(w http.ResponseWriter, req *request) error {
	if _, err := s.bucketFor(req, req.bucket, req.key, actListMultipartUploadParts); err != nil {
		return err
	}
	uploadID := req.query.Get("uploadId")
	u, err := s.Meta.GetUpload(req.bucket, req.key, uploadID)
	if err != nil {
		return err
	}
	maxP, err := maxKeysParam(req.query, "max-parts", maxListKeys)
	if err != nil {
		return err
	}
	marker := 0
	if v := req.query.Get("part-number-marker"); v != "" {
		if marker, err = strconv.Atoi(v); err != nil || marker < 0 {
			return s3err.InvalidArgument.WithMessage("Invalid part-number-marker")
		}
	}
	parts, truncated, err := s.Meta.ListParts(req.bucket, req.key, uploadID, marker, maxP)
	if err != nil {
		return err
	}
	type partXML struct {
		PartNumber   int    `xml:"PartNumber"`
		LastModified string `xml:"LastModified"`
		ETag         string `xml:"ETag"`
		Size         int64  `xml:"Size"`
	}
	var out struct {
		XMLName              xml.Name  `xml:"ListPartsResult"`
		Xmlns                string    `xml:"xmlns,attr"`
		Bucket               string    `xml:"Bucket"`
		Key                  string    `xml:"Key"`
		UploadID             string    `xml:"UploadId"`
		Initiator            *owner    `xml:"Initiator"`
		Owner                *owner    `xml:"Owner"`
		StorageClass         string    `xml:"StorageClass"`
		PartNumberMarker     int       `xml:"PartNumberMarker"`
		NextPartNumberMarker int       `xml:"NextPartNumberMarker"`
		MaxParts             int       `xml:"MaxParts"`
		IsTruncated          bool      `xml:"IsTruncated"`
		Parts                []partXML `xml:"Part"`
	}
	out.Xmlns = xmlns
	out.Bucket, out.Key, out.UploadID = req.bucket, req.key, uploadID
	out.Initiator, out.Owner = ownerOf(u.Owner), ownerOf(u.Owner)
	out.StorageClass = classOf(&meta.Object{StorageClass: u.StorageClass})
	out.PartNumberMarker = marker
	out.MaxParts = maxP
	out.IsTruncated = truncated
	for _, p := range parts {
		out.Parts = append(out.Parts, partXML{p.Number, isoTime(p.Modified), quoteETag(p.ETag), p.Size})
		out.NextPartNumberMarker = p.Number
	}
	return writeXML(w, http.StatusOK, out)
}

func (s *Server) listMultipartUploads(w http.ResponseWriter, req *request) error {
	if _, err := s.bucketFor(req, req.bucket, "", actListBucketMultipart); err != nil {
		return err
	}
	q := req.query
	enc, err := encoder(q)
	if err != nil {
		return err
	}
	maxU, err := maxKeysParam(q, "max-uploads", maxListKeys)
	if err != nil {
		return err
	}
	res, err := s.Meta.ListUploads(req.bucket, meta.UploadListOptions{
		Prefix: q.Get("prefix"), Delimiter: q.Get("delimiter"),
		KeyMarker: q.Get("key-marker"), UploadIDMarker: q.Get("upload-id-marker"),
		MaxUploads: maxU,
	})
	if err != nil {
		return err
	}
	type uploadXML struct {
		Key          string `xml:"Key"`
		UploadID     string `xml:"UploadId"`
		Initiator    *owner `xml:"Initiator"`
		Owner        *owner `xml:"Owner"`
		StorageClass string `xml:"StorageClass"`
		Initiated    string `xml:"Initiated"`
	}
	var out struct {
		XMLName            xml.Name    `xml:"ListMultipartUploadsResult"`
		Xmlns              string      `xml:"xmlns,attr"`
		Bucket             string      `xml:"Bucket"`
		KeyMarker          string      `xml:"KeyMarker"`
		UploadIDMarker     string      `xml:"UploadIdMarker"`
		NextKeyMarker      string      `xml:"NextKeyMarker"`
		NextUploadIDMarker string      `xml:"NextUploadIdMarker"`
		Prefix             string      `xml:"Prefix"`
		Delimiter          string      `xml:"Delimiter,omitempty"`
		MaxUploads         int         `xml:"MaxUploads"`
		IsTruncated        bool        `xml:"IsTruncated"`
		EncodingType       string      `xml:"EncodingType,omitempty"`
		Uploads            []uploadXML `xml:"Upload"`
		CommonPrefixes     []prefixXML `xml:"CommonPrefixes"`
	}
	out.Xmlns = xmlns
	out.Bucket = req.bucket
	out.KeyMarker = enc(q.Get("key-marker"))
	out.UploadIDMarker = q.Get("upload-id-marker")
	out.Prefix = enc(q.Get("prefix"))
	out.Delimiter = enc(q.Get("delimiter"))
	out.MaxUploads = maxU
	out.IsTruncated = res.Truncated
	out.EncodingType = q.Get("encoding-type")
	if res.Truncated {
		out.NextKeyMarker = enc(res.NextKeyMarker)
		out.NextUploadIDMarker = res.NextIDMarker
	}
	for _, u := range res.Uploads {
		out.Uploads = append(out.Uploads, uploadXML{enc(u.Key), u.ID, ownerOf(u.Owner), ownerOf(u.Owner), classOf(&meta.Object{StorageClass: u.StorageClass}), isoTime(u.Initiated)})
	}
	out.CommonPrefixes = prefixes(res.CommonPrefixes, enc)
	return writeXML(w, http.StatusOK, out)
}
