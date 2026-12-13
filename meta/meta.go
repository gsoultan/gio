// Package meta stores S3 metadata: buckets, object versions, multipart
// uploads and their parts, and users. Object bytes live in the engine;
// records here point at engine blobs.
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
	ErrInvalidVersion = errors.New("meta: invalid version id")
	ErrUserExists     = errors.New("meta: user exists")
	ErrUserNotFound   = errors.New("meta: user not found")
)

// DeleteMarkerError is returned when a read lands on a delete marker. It
// matches ErrObjectNotFound with errors.Is.
type DeleteMarkerError struct {
	VersionID string
	// Explicit is true when the caller asked for this version by id. S3
	// answers MethodNotAllowed then, and NoSuchKey otherwise.
	Explicit bool
}

func (e *DeleteMarkerError) Error() string { return "meta: delete marker " + e.VersionID }

// Is makes a DeleteMarkerError match ErrObjectNotFound.
func (e *DeleteMarkerError) Is(target error) bool { return target == ErrObjectNotFound }

// Bucket versioning states, as S3 names them. The zero value means
// versioning was never enabled.
const (
	VersioningEnabled   = "Enabled"
	VersioningSuspended = "Suspended"
)

// NullVersion is the version id of objects written while versioning is
// off or suspended.
const NullVersion = "null"

// Bucket is an S3 bucket and its configuration.
type Bucket struct {
	Name    string    `json:"name"`
	Owner   string    `json:"owner"`
	Created time.Time `json:"created"`
	// Versioning is "", VersioningEnabled or VersioningSuspended.
	Versioning string `json:"versioning,omitempty"`
	// Policy is the bucket policy document, as JSON.
	Policy string `json:"policy,omitempty"`
	// Encryption is the default server-side encryption algorithm applied
	// to new objects that do not ask for one, such as "AES256".
	Encryption string `json:"encryption,omitempty"`
	// Lifecycle is the lifecycle configuration, as S3 XML.
	Lifecycle string `json:"lifecycle,omitempty"`
	// Notification is the event notification configuration, as S3 XML.
	Notification string `json:"notification,omitempty"`
	// Replication is the bucket replication configuration, as S3 XML.
	Replication string `json:"replication,omitempty"`
	// ObjectLock is set on buckets with Object Lock enabled. It cannot be
	// turned off again.
	ObjectLock *ObjectLock `json:"lock,omitempty"`
	// ACL is the bucket's access control list. Nil means the owner alone
	// has FULL_CONTROL; an empty list, left by revoking every grant, lists
	// no grants (the owner keeps its implicit access). JSON keeps the two
	// apart, so the field has no omitempty.
	ACL []Grant `json:"acl"`
	// Ownership is the bucket's object ownership setting:
	// "BucketOwnerEnforced" disables ACLs. Empty means ACLs are enabled.
	Ownership string `json:"own,omitempty"`
	// CORS is the CORS configuration, as S3 XML.
	CORS string `json:"cors,omitempty"`
	// Website is the static website configuration, as S3 XML.
	Website string `json:"web,omitempty"`
	// KMSKey is the default SSE-KMS key id when Encryption is "aws:kms".
	KMSKey string `json:"kms,omitempty"`
	// BucketKey records BucketKeyEnabled from the encryption configuration.
	BucketKey bool `json:"bkey,omitempty"`
}

// Grant gives a grantee one ACL permission.
type Grant struct {
	// Type is "CanonicalUser" (ID is an account), "Group" (URI) or
	// "AmazonCustomerByEmail" (Email).
	Type       string `json:"t"`
	ID         string `json:"id,omitempty"`
	URI        string `json:"uri,omitempty"`
	Email      string `json:"email,omitempty"`
	Permission string `json:"p"`
}

// Object Lock retention modes.
const (
	LockGovernance = "GOVERNANCE"
	LockCompliance = "COMPLIANCE"
)

// ObjectLock is a bucket's Object Lock configuration. Mode and Days or
// Years are the default retention for new versions, if any.
type ObjectLock struct {
	Mode  string `json:"mode,omitempty"`
	Days  int    `json:"days,omitempty"`
	Years int    `json:"years,omitempty"`
}

// Retention is an object version's Object Lock state.
type Retention struct {
	// Mode is LockGovernance or LockCompliance, with Until; or empty.
	Mode  string    `json:"mode,omitempty"`
	Until time.Time `json:"until,omitzero"`
	// LegalHold blocks deletes until it is released, regardless of Until.
	LegalHold bool `json:"hold,omitempty"`
}

// Locked reports whether the version cannot be removed or have its
// retention shortened at now. A governance lock can be bypassed.
func (r Retention) Locked(now time.Time, bypassGovernance bool) bool {
	if r.LegalHold {
		return true
	}
	if r.Mode == "" || !now.Before(r.Until) {
		return false
	}
	return r.Mode == LockCompliance || !bypassGovernance
}

// Replication states of an object version, as the
// x-amz-replication-status header reports them.
const (
	ReplicationPending   = "PENDING"
	ReplicationCompleted = "COMPLETED"
	ReplicationFailed    = "FAILED"
	ReplicationReplica   = "REPLICA"
)

// Segment is a run of object bytes stored in one engine blob.
type Segment struct {
	Blob engine.BlobID `json:"blob"`
	// Size is the plaintext size. An encrypted blob is larger.
	Size int64 `json:"size"`
	// Nonce is the per-blob nonce prefix when the object is encrypted.
	Nonce []byte `json:"nonce,omitempty"`
}

// SSE records how an object is encrypted at rest.
type SSE struct {
	// Algorithm is "AES256" for SSE-S3 or "SSE-C" for customer keys.
	Algorithm string `json:"alg"`
	// SealedKey is the object's data key, sealed with the server master key
	// (SSE-S3) or the customer's key (SSE-C).
	SealedKey []byte `json:"key"`
	// KeyMD5 is the base64 MD5 of the customer key, for SSE-C responses.
	KeyMD5 string `json:"kmd5,omitempty"`
	// KMSKey is the KMS key id that sealed the data key, for SSE-KMS.
	KMSKey string `json:"kms,omitempty"`
	// Context is the SSE-KMS encryption context, as JSON.
	Context string `json:"ctx,omitempty"`
	// BucketKey echoes x-amz-server-side-encryption-bucket-key-enabled.
	BucketKey bool `json:"bkey,omitempty"`
}

// Object is the record for one object version, or a delete marker.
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
	// SSE is set when the object is encrypted at rest.
	SSE *SSE `json:"sse,omitempty"`

	// VersionID is NullVersion or the id assigned by the store.
	VersionID string `json:"vid,omitempty"`
	// DeleteMarker marks a version that records a delete.
	DeleteMarker bool `json:"dm,omitempty"`
	// Seq orders versions of a key, newest first. Set by the store.
	Seq string `json:"seq,omitempty"`
	// IsLatest is filled in on reads: the version is the key's newest.
	IsLatest bool `json:"-"`
	// Replication is the version's bucket replication state, if any.
	Replication string `json:"repl,omitempty"`
	// Lock is the version's Object Lock retention and legal hold.
	Lock Retention `json:"lock,omitzero"`
	// ACL is the version's access control list. Nil means the owner alone
	// has FULL_CONTROL.
	ACL []Grant `json:"acl,omitempty"`
	// StorageClass is the version's storage class. Empty means STANDARD.
	StorageClass string `json:"sc,omitempty"`
	// Tier is set when lifecycle moved the version's bytes to a remote
	// tier. Its segments then have no local blobs.
	Tier *TierRef `json:"tier,omitempty"`
	// Upstream records, for a copy in a pull-through cache bucket, the
	// upstream ETag and when the copy was last checked against it.
	Upstream *UpstreamRef `json:"up,omitempty"`

	// Event names the operation that wrote this version, for the change
	// log, such as EventCopy. Empty means EventPut. It is not stored.
	Event string `json:"-"`
}

// TierRef locates a version's bytes in a remote storage tier: the stored
// (possibly encrypted) segments, one after another, in one remote object.
type TierRef struct {
	// Name is the tier, as the targets file names it.
	Name string `json:"name"`
	// Key is the remote object key.
	Key string `json:"key"`
	// Offsets are where each segment's stored bytes start in the remote
	// object, and Sizes how long they are.
	Offsets []int64 `json:"off"`
	Sizes   []int64 `json:"sz"`
}

// UpstreamRef ties a pull-through cache copy to its upstream object.
type UpstreamRef struct {
	ETag    string    `json:"etag"`
	Checked time.Time `json:"checked"`
}

// Blobs returns the engine blobs the object references. A version moved
// to a remote tier references none.
func (o *Object) Blobs() []engine.BlobID {
	if o == nil || o.Tier != nil {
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
	// SSE is the encryption every part is written with, if any.
	SSE *SSE `json:"sse,omitempty"`
	// Lock is applied to the object when the upload completes.
	Lock Retention `json:"lock,omitzero"`
	// ACL and StorageClass are applied to the object when it completes.
	ACL          []Grant `json:"acl,omitempty"`
	StorageClass string  `json:"sc,omitempty"`
}

// Part is one uploaded part of a multipart upload.
type Part struct {
	Number   int           `json:"n"`
	ETag     string        `json:"etag"` // unquoted
	Size     int64         `json:"size"`
	Blob     engine.BlobID `json:"blob"`
	Modified time.Time     `json:"modified"`
	Nonce    []byte        `json:"nonce,omitempty"`
}

// User is an access key stored in the metadata store.
type User struct {
	AccessKey string `json:"ak"`
	// SealedSecret is the secret key sealed with the server master key.
	SealedSecret []byte    `json:"secret"`
	Owner        string    `json:"owner"`
	Admin        bool      `json:"admin,omitempty"`
	Created      time.Time `json:"created"`
}

// Precondition inspects the current object (nil if none, or if the latest
// version is a delete marker) inside the write transaction and returns an
// error to abort the write.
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

// VersionListOptions controls ListVersions.
type VersionListOptions struct {
	Prefix    string
	Delimiter string
	// KeyMarker alone lists keys after it. With VersionIDMarker, listing
	// resumes after that version of KeyMarker.
	KeyMarker       string
	VersionIDMarker string
	MaxKeys         int
}

// VersionListResult is one page of ListVersions. Versions holds objects
// and delete markers, ordered by key and then newest first.
type VersionListResult struct {
	Versions            []Object
	CommonPrefixes      []string
	Truncated           bool
	NextKeyMarker       string
	NextVersionIDMarker string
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

// DeleteResult describes what a DeleteObject call changed.
type DeleteResult struct {
	// Removed is the version that was permanently removed, if any. Its
	// blobs are no longer referenced unless it was a delete marker.
	Removed *Object
	// Marker is the delete marker that was created, if any.
	Marker *Object
}

// DeleteOptions modify DeleteObject.
type DeleteOptions struct {
	// Cause is "" for a client request or CauseLifecycle.
	Cause string
	// Guard, if set, is called inside the transaction with each version
	// about to be removed for good, and aborts the delete with its error.
	// Object Lock uses it.
	Guard func(target *Object) error
}

// Store is the metadata store contract.
type Store interface {
	CreateBucket(b Bucket) error
	GetBucket(name string) (Bucket, error)
	ListBuckets() ([]Bucket, error)
	// UpdateBucket changes a bucket's configuration. Name, Owner and
	// Created cannot be changed.
	UpdateBucket(name string, fn func(b *Bucket) error) error
	// DeleteBucket fails with ErrBucketNotEmpty if it holds any object
	// version or delete marker. In-progress multipart uploads are dropped,
	// as S3 does, and their parts returned so the caller can free the blobs.
	DeleteBucket(name string) (abandoned []Part, err error)

	// GetObject returns a version of an object. An empty versionID means
	// the latest version; if that is a delete marker, the error is a
	// *DeleteMarkerError.
	GetObject(bucket, key, versionID string) (Object, error)
	// PutObject writes obj as the new latest version. The store assigns
	// obj.VersionID from the bucket's versioning state. It returns the
	// version that was overwritten and is no longer referenced, if any, so
	// the caller can free its blobs.
	PutObject(obj *Object, cond Precondition) (replaced *Object, err error)
	// DeleteObject deletes the latest version (versionID == "") the way the
	// bucket's versioning state says, or removes one version permanently.
	DeleteObject(bucket, key, versionID string, cond Precondition, opts DeleteOptions) (DeleteResult, error)
	// UpdateObject rewrites one version's record in place, such as its tags.
	UpdateObject(bucket, key, versionID string, fn func(o *Object) error) error
	// ListObjects lists latest versions that are not delete markers.
	ListObjects(bucket string, opts ListOptions) (ListResult, error)
	// ListVersions lists every version and delete marker.
	ListVersions(bucket string, opts VersionListOptions) (VersionListResult, error)

	CreateUpload(u Upload) error
	GetUpload(bucket, key, id string) (Upload, error)
	// PutPart stores a part and returns the part it replaced, if any.
	PutPart(bucket, key, id string, p Part) (replaced *Part, err error)
	// ListParts returns parts with Number > after, in order.
	ListParts(bucket, key, id string, after, max int) (parts []Part, truncated bool, err error)
	// CompleteUpload atomically checks that every part in used still matches
	// the stored part, writes obj as PutObject does, and drops the upload.
	// It returns the version it replaced and the stored parts obj does not use.
	CompleteUpload(bucket, key, id string, used []Part, obj *Object, cond Precondition) (replaced *Object, unused []Part, err error)
	// AbortUpload drops the upload and returns all its parts.
	AbortUpload(bucket, key, id string) ([]Part, error)
	ListUploads(bucket string, opts UploadListOptions) (UploadListResult, error)

	CreateUser(u User) error
	GetUser(accessKey string) (User, error)
	ListUsers() ([]User, error)
	DeleteUser(accessKey string) error

	// Changes returns change log entries with Seq > after, oldest first.
	Changes(after uint64, limit int) ([]Change, error)
	// TrimChanges drops change log entries with Seq <= upTo.
	TrimChanges(upTo uint64) (int, error)
	// GetConfig and PutConfig hold small server-wide settings.
	GetConfig(name string) ([]byte, error)
	PutConfig(name string, value []byte) error
	UpdateConfig(name string, fn func(old []byte) ([]byte, error)) error
	// ForEachBlob visits every blob that metadata references.
	ForEachBlob(fn func(id engine.BlobID) error) error

	Close() error
}
