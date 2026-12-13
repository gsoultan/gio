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

func (s *Server) createBucket(w http.ResponseWriter, req *request) error {
	if err := requireSigned(req); err != nil {
		return err
	}
	if !validBucketName(req.bucket) {
		return s3err.InvalidBucketName
	}
	if err := s.sessionAllowed(req, "s3:CreateBucket", "arn:aws:s3:::"+req.bucket, ""); err != nil {
		return err
	}
	if req.ContentLength > 0 {
		var cfg struct {
			LocationConstraint string `xml:"LocationConstraint"`
		}
		if err := readXML(req.Body, &cfg); err != nil {
			return err
		}
	}
	bk := meta.Bucket{Name: req.bucket, Owner: req.auth.Creds.Owner, Created: s.now()}
	switch own := req.Header.Get("X-Amz-Object-Ownership"); own {
	case "":
	case ownershipEnforced, ownershipPreferred, ownershipWriter:
		bk.Ownership = own
	default:
		return s3err.InvalidArgument.WithMessage("Invalid x-amz-object-ownership header: " + own)
	}
	grants, set, err := headerACL(req.Header, bk.Owner)
	if err != nil {
		return err
	}
	if set {
		if bk.Ownership == ownershipEnforced && !ownerOnlyACL(grants, bk.Owner) {
			return errACLNotSupported
		}
		if bk.Ownership != ownershipEnforced {
			bk.ACL = grants
		}
	}
	if strings.EqualFold(req.Header.Get("X-Amz-Bucket-Object-Lock-Enabled"), "true") {
		// Object Lock needs versioning, which then stays enabled.
		bk.Versioning, bk.ObjectLock = meta.VersioningEnabled, &meta.ObjectLock{}
	}
	err = s.Meta.CreateBucket(bk)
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
	if _, err := s.bucketFor(req, req.bucket, "", actListBucket); err != nil {
		return err
	}
	w.Header().Set("X-Amz-Bucket-Region", s.region())
	w.WriteHeader(http.StatusOK)
	return nil
}

func (s *Server) deleteBucket(w http.ResponseWriter, req *request) error {
	if _, err := s.bucketFor(req, req.bucket, "", actDeleteBucket); err != nil {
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
	if err := requireSigned(req); err != nil {
		return err
	}
	if err := s.sessionAllowed(req, "s3:ListAllMyBuckets", "arn:aws:s3:::*", ""); err != nil {
		return err
	}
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
	if _, err := s.bucketFor(req, req.bucket, "", actGetBucketLocation); err != nil {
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

type versioningXML struct {
	XMLName   xml.Name `xml:"VersioningConfiguration"`
	Xmlns     string   `xml:"xmlns,attr,omitempty"`
	Status    string   `xml:"Status,omitempty"`
	MfaDelete string   `xml:"MfaDelete,omitempty"`
}

func (s *Server) getBucketVersioning(w http.ResponseWriter, req *request) error {
	b, err := s.bucketFor(req, req.bucket, "", actGetBucketVersioning)
	if err != nil {
		return err
	}
	return writeXML(w, http.StatusOK, versioningXML{Xmlns: xmlns, Status: b.Versioning})
}

func (s *Server) putBucketVersioning(w http.ResponseWriter, req *request) error {
	if _, err := s.bucketFor(req, req.bucket, "", actPutBucketVersioning); err != nil {
		return err
	}
	body, err := bodyReader(req, req.auth.ContentLength)
	if err != nil {
		return err
	}
	var in versioningXML
	if err := readXML(body, &in); err != nil {
		return err
	}
	if in.MfaDelete == "Enabled" {
		return s3err.NotImplemented.WithMessage("MFA Delete is not supported.")
	}
	switch in.Status {
	case meta.VersioningEnabled, meta.VersioningSuspended:
	default:
		return s3err.MalformedXML
	}
	if err := s.Meta.UpdateBucket(req.bucket, func(b *meta.Bucket) error {
		if b.ObjectLock != nil && in.Status != meta.VersioningEnabled {
			return errLockVersioning
		}
		b.Versioning = in.Status
		return nil
	}); err != nil {
		return err
	}
	w.WriteHeader(http.StatusOK)
	return nil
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
	b, err := s.bucketFor(req, req.bucket, "", actListBucket)
	if err != nil {
		return meta.ListResult{}, err
	}
	opts := meta.ListOptions{
		Prefix:    req.query.Get("prefix"),
		Delimiter: req.query.Get("delimiter"),
		After:     after,
		MaxKeys:   maxKeys,
	}
	res, err := s.Meta.ListObjects(req.bucket, opts)
	if err != nil || maxKeys == 0 {
		return res, err
	}
	return s.listUpstream(req.Context(), b, opts, res)
}

func contents(objs []meta.Object, enc func(string) string, withOwner bool) []contentXML {
	out := make([]contentXML, len(objs))
	for i, o := range objs {
		out[i] = contentXML{
			Key:          enc(o.Key),
			LastModified: isoTime(o.Modified),
			ETag:         quoteETag(o.ETag),
			Size:         o.Size,
			StorageClass: classOf(&o),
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
	if _, err := s.bucketFor(req, req.bucket, "", actListBucketVersions); err != nil {
		return err
	}
	if q.Get("version-id-marker") != "" && q.Get("key-marker") == "" {
		return s3err.InvalidArgument.WithMessage("A version-id marker cannot be specified without a key marker.")
	}
	res, err := s.Meta.ListVersions(req.bucket, meta.VersionListOptions{
		Prefix:          q.Get("prefix"),
		Delimiter:       q.Get("delimiter"),
		KeyMarker:       q.Get("key-marker"),
		VersionIDMarker: q.Get("version-id-marker"),
		MaxKeys:         maxKeys,
	})
	if err != nil {
		return err
	}
	// Versions and delete markers interleave in key order, so each entry
	// names its own element.
	type entryXML struct {
		XMLName      xml.Name
		Key          string `xml:"Key"`
		VersionID    string `xml:"VersionId"`
		IsLatest     bool   `xml:"IsLatest"`
		LastModified string `xml:"LastModified"`
		ETag         string `xml:"ETag,omitempty"`
		Size         *int64 `xml:"Size,omitempty"`
		StorageClass string `xml:"StorageClass,omitempty"`
		Owner        *owner `xml:"Owner"`
	}
	var out struct {
		XMLName             xml.Name    `xml:"ListVersionsResult"`
		Xmlns               string      `xml:"xmlns,attr"`
		Name                string      `xml:"Name"`
		Prefix              string      `xml:"Prefix"`
		KeyMarker           string      `xml:"KeyMarker"`
		VersionIDMarker     string      `xml:"VersionIdMarker"`
		NextKeyMarker       string      `xml:"NextKeyMarker,omitempty"`
		NextVersionIDMarker string      `xml:"NextVersionIdMarker,omitempty"`
		MaxKeys             int         `xml:"MaxKeys"`
		Delimiter           string      `xml:"Delimiter,omitempty"`
		IsTruncated         bool        `xml:"IsTruncated"`
		EncodingType        string      `xml:"EncodingType,omitempty"`
		Entries             []entryXML  `xml:",any"`
		CommonPrefixes      []prefixXML `xml:"CommonPrefixes"`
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
		out.NextKeyMarker = enc(res.NextKeyMarker)
		out.NextVersionIDMarker = res.NextVersionIDMarker
	}
	for _, o := range res.Versions {
		e := entryXML{Key: enc(o.Key), VersionID: o.VersionID, IsLatest: o.IsLatest,
			LastModified: isoTime(o.Modified), Owner: ownerOf(o.Owner)}
		if o.DeleteMarker {
			e.XMLName.Local = "DeleteMarker"
		} else {
			size := o.Size
			e.XMLName.Local = "Version"
			e.ETag, e.Size, e.StorageClass = quoteETag(o.ETag), &size, classOf(&o)
		}
		out.Entries = append(out.Entries, e)
	}
	out.CommonPrefixes = prefixes(res.CommonPrefixes, enc)
	return writeXML(w, http.StatusOK, out)
}
