// Package meta stores S3 metadata: buckets, object records, multipart
// uploads and their parts. Object bytes live in the engine; records here
// point at engine blobs.
package meta

import (
	"errors"
	"time"

	"github.com/gsoultan/gio/engine"
)

// Errors returned by Store implementations.
var (
	ErrBucketExists   = errors.New("meta: bucket exists")
	ErrBucketNotFound = errors.New("meta: bucket not found")
	ErrBucketNotEmpty = errors.New("meta: bucket not empty")
	ErrObjectNotFound = errors.New("meta: object not found")
	ErrUploadNotFound = errors.New("meta: upload not found")
	ErrPartMismatch   = errors.New("meta: part changed or missing")
)

// Bucket is an S3 bucket.
type Bucket struct {
	Name    string    `json:"name"`
	Owner   string    `json:"owner"`
	Created time.Time `json:"created"`
}

// Segment is a run of object bytes stored in one engine blob.
type Segment struct {
	Blob engine.BlobID `json:"blob"`
	Size int64         `json:"size"`
}

// Object is the record for one object (one version, until versioning lands).
type Object struct {
	Bucket   string            `json:"-"`
	Key      string            `json:"-"`
	Size     int64             `json:"size"`
	ETag     string            `json:"etag"` // unquoted
	Modified time.Time         `json:"modified"`
	Owner    string            `json:"owner"`
	Headers  map[string]string `json:"headers,omitempty"` // Content-Type, Cache-Control, ...
	UserMeta map[string]string `json:"meta,omitempty"`    // x-amz-meta-* without the prefix
	Tags     map[string]string `json:"tags,omitempty"`
	// Segments hold the bytes in order. A multipart object has one per part.
	Segments []Segment `json:"segments"`
	// PartCount is the number of parts for a multipart object, else 0.
	PartCount int `json:"parts,omitempty"`
}

// Blobs returns the engine blobs the object references.
func (o *Object) Blobs() []engine.BlobID {
	if o == nil {
		return nil
	}
	ids := make([]engine.BlobID, len(o.Segments))
	for i, s := range o.Segments {
		ids[i] = s.Blob
	}
	return ids
}

// Upload is an in-progress multipart upload.
type Upload struct {
	Bucket    string            `json:"bucket"`
	Key       string            `json:"key"`
	ID        string            `json:"id"`
	Owner     string            `json:"owner"`
	Initiated time.Time         `json:"initiated"`
	Headers   map[string]string `json:"headers,omitempty"`
	UserMeta  map[string]string `json:"meta,omitempty"`
	Tags      map[string]string `json:"tags,omitempty"`
}

// Part is one uploaded part of a multipart upload.
type Part struct {
	Number   int           `json:"n"`
	ETag     string        `json:"etag"` // unquoted
	Size     int64         `json:"size"`
	Blob     engine.BlobID `json:"blob"`
	Modified time.Time     `json:"modified"`
}

// Precondition inspects the current object (nil if none) inside the write
// transaction and returns an error to abort the write.
type Precondition func(current *Object) error

// ListOptions controls ListObjects.
type ListOptions struct {
	Prefix    string
	Delimiter string
	// After lists entries strictly greater than this key or common prefix.
	After   string
	MaxKeys int
}

// ListResult is one page of ListObjects.
type ListResult struct {
	Objects        []Object
	CommonPrefixes []string
	Truncated      bool
	// Last is the last key or common prefix returned, for the next marker.
	Last string
}

// UploadListOptions controls ListUploads.
type UploadListOptions struct {
	Prefix         string
	Delimiter      string
	KeyMarker      string
	UploadIDMarker string
	MaxUploads     int
}

// UploadListResult is one page of ListUploads.
type UploadListResult struct {
	Uploads        []Upload
	CommonPrefixes []string
	Truncated      bool
	NextKeyMarker  string
	NextIDMarker   string
}

// Store is the metadata store contract.
type Store interface {
	CreateBucket(b Bucket) error
	GetBucket(name string) (Bucket, error)
	ListBuckets() ([]Bucket, error)
	// DeleteBucket fails with ErrBucketNotEmpty if it holds objects. Any
	// in-progress multipart uploads are dropped, as S3 does, and their parts
	// returned so the caller can free the blobs.
	DeleteBucket(name string) (abandoned []Part, err error)

	GetObject(bucket, key string) (Object, error)
	// PutObject writes obj, replacing any current object, and returns the
	// replaced object so the caller can free its blobs.
	PutObject(obj Object, cond Precondition) (replaced *Object, err error)
	// DeleteObject removes the object and returns it, or nil if it was absent.
	DeleteObject(bucket, key string, cond Precondition) (deleted *Object, err error)
	// UpdateObject rewrites an object record in place, such as its tags.
	UpdateObject(bucket, key string, fn func(o *Object) error) error
	ListObjects(bucket string, opts ListOptions) (ListResult, error)

	CreateUpload(u Upload) error
	GetUpload(bucket, key, id string) (Upload, error)
	// PutPart stores a part and returns the part it replaced, if any.
	PutPart(bucket, key, id string, p Part) (replaced *Part, err error)
	// ListParts returns parts with Number > after, in order.
	ListParts(bucket, key, id string, after, max int) (parts []Part, truncated bool, err error)
	// CompleteUpload atomically checks that every part in used still matches
	// the stored part, writes obj, and drops the upload. It returns the object
	// it replaced and the stored parts that obj does not use.
	CompleteUpload(bucket, key, id string, used []Part, obj Object, cond Precondition) (replaced *Object, unused []Part, err error)
	// AbortUpload drops the upload and returns all its parts.
	AbortUpload(bucket, key, id string) ([]Part, error)
	ListUploads(bucket string, opts UploadListOptions) (UploadListResult, error)

	Close() error
}
