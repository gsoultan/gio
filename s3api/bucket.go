package s3api

import (
	"encoding/base64"
	"encoding/xml"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/gsoultan/gio/meta"
	"github.com/gsoultan/gio/s3err"
)

var bucketAlreadyExists = &s3err.Error{Code: "BucketAlreadyExists", Status: http.StatusConflict,
	Message: "The requested bucket name is not available. Please select a different name and try again."}

// validBucketName applies the S3 general-purpose bucket naming rules.
func validBucketName(n string) bool {
	if len(n) < 3 || len(n) > 63 || strings.Contains(n, "..") || net.ParseIP(n) != nil {
		return false
	}
	for i := 0; i < len(n); i++ {
		c := n[i]
		alnum := ('a' <= c && c <= 'z') || ('0' <= c && c <= '9')
		if !alnum && c != '-' && c != '.' {
			return false
		}
		if (i == 0 || i == len(n)-1) && !alnum {
			return false
		}
	}
	return true
}

// bucketFor loads the bucket and checks the caller owns it.
func (s *Server) bucketFor(req *request, name string) (meta.Bucket, error) {
	b, err := s.Meta.GetBucket(name)
	if err != nil {
		return b, err
	}
	if b.Owner != req.auth.Creds.Owner {
		return b, s3err.AccessDenied
	}
	return b, nil
}

func (s *Server) createBucket(w http.ResponseWriter, req *request) error {
	if !validBucketName(req.bucket) {
		return s3err.InvalidBucketName
	}
	if req.ContentLength > 0 {
		var cfg struct {
			LocationConstraint string `xml:"LocationConstraint"`
		}
		if err := readXML(req.Body, &cfg); err != nil {
			return err
		}
	}
	err := s.Meta.CreateBucket(meta.Bucket{Name: req.bucket, Owner: req.auth.Creds.Owner, Created: s.now()})
	if errors.Is(err, meta.ErrBucketExists) {
		if b, gerr := s.Meta.GetBucket(req.bucket); gerr == nil && b.Owner != req.auth.Creds.Owner {
			return bucketAlreadyExists
		}
		return s3err.BucketAlreadyOwnedByYou
	}
	if err != nil {
		return err
	}
	w.Header().Set("Location", "/"+req.bucket)
	w.WriteHeader(http.StatusOK)
	return nil
}

func (s *Server) headBucket(w http.ResponseWriter, req *request) error {
	if _, err := s.bucketFor(req, req.bucket); err != nil {
		return err
	}
	w.Header().Set("X-Amz-Bucket-Region", s.region())
	w.WriteHeader(http.StatusOK)
	return nil
}

func (s *Server) deleteBucket(w http.ResponseWriter, req *request) error {
	if _, err := s.bucketFor(req, req.bucket); err != nil {
		return err
	}
	abandoned, err := s.Meta.DeleteBucket(req.bucket)
	if err != nil {
		return err
	}
	for _, p := range abandoned {
		s.freeBlobs(p.Blob)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) listBuckets(w http.ResponseWriter, req *request) error {
	all, err := s.Meta.ListBuckets()
	if err != nil {
		return err
	}
	type bucketXML struct {
		Name         string `xml:"Name"`
		CreationDate string `xml:"CreationDate"`
		BucketRegion string `xml:"BucketRegion"`
	}
	var out struct {
		XMLName xml.Name    `xml:"ListAllMyBucketsResult"`
		Xmlns   string      `xml:"xmlns,attr"`
		Owner   *owner      `xml:"Owner"`
		Buckets []bucketXML `xml:"Buckets>Bucket"`
	}
	out.Xmlns = xmlns
	out.Owner = ownerOf(req.auth.Creds.Owner)
	prefix := req.query.Get("prefix")
	for _, b := range all {
		if b.Owner != req.auth.Creds.Owner || !strings.HasPrefix(b.Name, prefix) {
			continue
		}
		out.Buckets = append(out.Buckets, bucketXML{b.Name, isoTime(b.Created), s.region()})
	}
	return writeXML(w, http.StatusOK, out)
}

func (s *Server) getBucketLocation(w http.ResponseWriter, req *request) error {
	if _, err := s.bucketFor(req, req.bucket); err != nil {
		return err
	}
	loc := s.region()
	if loc == "us-east-1" {
		loc = ""
	}
	return writeXML(w, http.StatusOK, struct {
		XMLName xml.Name `xml:"LocationConstraint"`
		Xmlns   string   `xml:"xmlns,attr"`
		Value   string   `xml:",chardata"`
	}{Xmlns: xmlns, Value: loc})
}

func (s *Server) getBucketVersioning(w http.ResponseWriter, req *request) error {
	if _, err := s.bucketFor(req, req.bucket); err != nil {
		return err
	}
	// Versioning is not implemented yet, so every bucket is unversioned.
	return writeXML(w, http.StatusOK, struct {
		XMLName xml.Name `xml:"VersioningConfiguration"`
		Xmlns   string   `xml:"xmlns,attr"`
	}{Xmlns: xmlns})
}

type contentXML struct {
	Key          string `xml:"Key"`
	LastModified string `xml:"LastModified"`
	ETag         string `xml:"ETag"`
	Size         int64  `xml:"Size"`
	StorageClass string `xml:"StorageClass"`
	Owner        *owner `xml:"Owner,omitempty"`
}

type prefixXML struct {
	Prefix string `xml:"Prefix"`
}

func maxKeysParam(q url.Values, name string, limit int) (int, error) {
	v := q.Get(name)
	if v == "" {
		return limit, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0, s3err.InvalidArgument.WithMessage(name + " must be a non-negative integer.")
	}
	if n > limit {
		n = limit
	}
	return n, nil
}

// encoder returns the key encoder for encoding-type.
func encoder(q url.Values) (func(string) string, error) {
	switch q.Get("encoding-type") {
	case "":
		return func(s string) string { return s }, nil
	case "url":
		return urlEncodeKey, nil
	}
	return nil, s3err.InvalidArgument.WithMessage("Invalid Encoding Method specified in Request")
}

// urlEncodeKey percent-encodes everything except unreserved characters
// and '/', the way S3 does for encoding-type=url.
func urlEncodeKey(s string) string {
	const hexChars = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if 'A' <= c && c <= 'Z' || 'a' <= c && c <= 'z' || '0' <= c && c <= '9' || strings.IndexByte("-_.~/", c) >= 0 {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hexChars[c>>4])
		b.WriteByte(hexChars[c&15])
	}
	return b.String()
}

func (s *Server) listPage(req *request, after string, maxKeys int) (meta.ListResult, error) {
	if _, err := s.bucketFor(req, req.bucket); err != nil {
		return meta.ListResult{}, err
	}
	return s.Meta.ListObjects(req.bucket, meta.ListOptions{
		Prefix:    req.query.Get("prefix"),
		Delimiter: req.query.Get("delimiter"),
		After:     after,
		MaxKeys:   maxKeys,
	})
}

func contents(objs []meta.Object, enc func(string) string, withOwner bool) []contentXML {
	out := make([]contentXML, len(objs))
	for i, o := range objs {
		out[i] = contentXML{
			Key:          enc(o.Key),
			LastModified: isoTime(o.Modified),
			ETag:         quoteETag(o.ETag),
			Size:         o.Size,
			StorageClass: "STANDARD",
		}
		if withOwner {
			out[i].Owner = ownerOf(o.Owner)
		}
	}
	return out
}

func prefixes(ps []string, enc func(string) string) []prefixXML {
	out := make([]prefixXML, len(ps))
	for i, p := range ps {
		out[i] = prefixXML{enc(p)}
	}
	return out
}

func (s *Server) listObjectsV2(w http.ResponseWriter, req *request) error {
	q := req.query
	enc, err := encoder(q)
	if err != nil {
		return err
	}
	maxKeys, err := maxKeysParam(q, "max-keys", maxListKeys)
	if err != nil {
		return err
	}
	after := q.Get("start-after")
	token := q.Get("continuation-token")
	if token != "" {
		raw, err := base64.RawURLEncoding.DecodeString(token)
		if err != nil {
			return s3err.InvalidArgument.WithMessage("The continuation token provided is incorrect")
		}
		after = string(raw)
	}
	res, err := s.listPage(req, after, maxKeys)
	if err != nil {
		return err
	}
	var out struct {
		XMLName               xml.Name     `xml:"ListBucketResult"`
		Xmlns                 string       `xml:"xmlns,attr"`
		Name                  string       `xml:"Name"`
		Prefix                string       `xml:"Prefix"`
		Delimiter             string       `xml:"Delimiter,omitempty"`
		MaxKeys               int          `xml:"MaxKeys"`
		KeyCount              int          `xml:"KeyCount"`
		IsTruncated           bool         `xml:"IsTruncated"`
		ContinuationToken     string       `xml:"ContinuationToken,omitempty"`
		NextContinuationToken string       `xml:"NextContinuationToken,omitempty"`
		StartAfter            string       `xml:"StartAfter,omitempty"`
		EncodingType          string       `xml:"EncodingType,omitempty"`
		Contents              []contentXML `xml:"Contents"`
		CommonPrefixes        []prefixXML  `xml:"CommonPrefixes"`
	}
	out.Xmlns = xmlns
	out.Name = req.bucket
	out.Prefix = enc(q.Get("prefix"))
	out.Delimiter = enc(q.Get("delimiter"))
	out.MaxKeys = maxKeys
	out.KeyCount = len(res.Objects) + len(res.CommonPrefixes)
	out.IsTruncated = res.Truncated
	out.ContinuationToken = token
	out.StartAfter = enc(q.Get("start-after"))
	out.EncodingType = q.Get("encoding-type")
	if res.Truncated {
		out.NextContinuationToken = base64.RawURLEncoding.EncodeToString([]byte(res.Last))
	}
	out.Contents = contents(res.Objects, enc, q.Get("fetch-owner") == "true")
	out.CommonPrefixes = prefixes(res.CommonPrefixes, enc)
	return writeXML(w, http.StatusOK, out)
}

func (s *Server) listObjectsV1(w http.ResponseWriter, req *request) error {
	q := req.query
	enc, err := encoder(q)
	if err != nil {
		return err
	}
	maxKeys, err := maxKeysParam(q, "max-keys", maxListKeys)
	if err != nil {
		return err
	}
	res, err := s.listPage(req, q.Get("marker"), maxKeys)
	if err != nil {
		return err
	}
	var out struct {
		XMLName        xml.Name     `xml:"ListBucketResult"`
		Xmlns          string       `xml:"xmlns,attr"`
		Name           string       `xml:"Name"`
		Prefix         string       `xml:"Prefix"`
		Marker         string       `xml:"Marker"`
		NextMarker     string       `xml:"NextMarker,omitempty"`
		Delimiter      string       `xml:"Delimiter,omitempty"`
		MaxKeys        int          `xml:"MaxKeys"`
		IsTruncated    bool         `xml:"IsTruncated"`
		EncodingType   string       `xml:"EncodingType,omitempty"`
		Contents       []contentXML `xml:"Contents"`
		CommonPrefixes []prefixXML  `xml:"CommonPrefixes"`
	}
	out.Xmlns = xmlns
	out.Name = req.bucket
	out.Prefix = q.Get("prefix") // S3 does not encode Prefix in ListObjects v1
	out.Marker = enc(q.Get("marker"))
	out.Delimiter = enc(q.Get("delimiter"))
	out.MaxKeys = maxKeys
	out.IsTruncated = res.Truncated
	out.EncodingType = q.Get("encoding-type")
	if res.Truncated && q.Get("delimiter") != "" {
		out.NextMarker = enc(res.Last)
	}
	out.Contents = contents(res.Objects, enc, true)
	out.CommonPrefixes = prefixes(res.CommonPrefixes, enc)
	return writeXML(w, http.StatusOK, out)
}

// listObjectVersions serves ListObjectVersions for unversioned buckets:
// every object has exactly one version, "null". Clients and test suites
// use this call to empty buckets, so it must work before versioning does.
func (s *Server) listObjectVersions(w http.ResponseWriter, req *request) error {
	q := req.query
	enc, err := encoder(q)
	if err != nil {
		return err
	}
	maxKeys, err := maxKeysParam(q, "max-keys", maxListKeys)
	if err != nil {
		return err
	}
	res, err := s.listPage(req, q.Get("key-marker"), maxKeys)
	if err != nil {
		return err
	}
	type versionXML struct {
		Key          string `xml:"Key"`
		VersionID    string `xml:"VersionId"`
		IsLatest     bool   `xml:"IsLatest"`
		LastModified string `xml:"LastModified"`
		ETag         string `xml:"ETag"`
		Size         int64  `xml:"Size"`
		StorageClass string `xml:"StorageClass"`
		Owner        *owner `xml:"Owner"`
	}
	var out struct {
		XMLName             xml.Name     `xml:"ListVersionsResult"`
		Xmlns               string       `xml:"xmlns,attr"`
		Name                string       `xml:"Name"`
		Prefix              string       `xml:"Prefix"`
		KeyMarker           string       `xml:"KeyMarker"`
		VersionIDMarker     string       `xml:"VersionIdMarker"`
		NextKeyMarker       string       `xml:"NextKeyMarker,omitempty"`
		NextVersionIDMarker string       `xml:"NextVersionIdMarker,omitempty"`
		MaxKeys             int          `xml:"MaxKeys"`
		Delimiter           string       `xml:"Delimiter,omitempty"`
		IsTruncated         bool         `xml:"IsTruncated"`
		EncodingType        string       `xml:"EncodingType,omitempty"`
		Versions            []versionXML `xml:"Version"`
		CommonPrefixes      []prefixXML  `xml:"CommonPrefixes"`
	}
	out.Xmlns = xmlns
	out.Name = req.bucket
	out.Prefix = enc(q.Get("prefix"))
	out.KeyMarker = enc(q.Get("key-marker"))
	out.VersionIDMarker = q.Get("version-id-marker")
	out.MaxKeys = maxKeys
	out.Delimiter = enc(q.Get("delimiter"))
	out.IsTruncated = res.Truncated
	out.EncodingType = q.Get("encoding-type")
	if res.Truncated {
		out.NextKeyMarker = enc(res.Last)
		out.NextVersionIDMarker = "null"
	}
	for _, o := range res.Objects {
		out.Versions = append(out.Versions, versionXML{enc(o.Key), "null", true, isoTime(o.Modified), quoteETag(o.ETag), o.Size, "STANDARD", ownerOf(o.Owner)})
	}
	out.CommonPrefixes = prefixes(res.CommonPrefixes, enc)
	return writeXML(w, http.StatusOK, out)
}
