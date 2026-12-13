package s3api

import (
	"crypto/md5"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"errors"
	"net/http"
	"strings"

	"github.com/gsoultan/gio/kms"
	"github.com/gsoultan/gio/meta"
	"github.com/gsoultan/gio/s3err"
	"github.com/gsoultan/gio/sse"
)

// Server-side encryption algorithms as stored in meta.SSE.
const (
	sseS3  = "AES256"
	sseC   = "SSE-C"
	sseKMS = "aws:kms"
)

const (
	hdrSSE          = "X-Amz-Server-Side-Encryption"
	hdrSSECAlgo     = "X-Amz-Server-Side-Encryption-Customer-Algorithm"
	hdrSSECKey      = "X-Amz-Server-Side-Encryption-Customer-Key"
	hdrSSECKeyMD5   = "X-Amz-Server-Side-Encryption-Customer-Key-Md5"
	hdrKMSKey       = "X-Amz-Server-Side-Encryption-Aws-Kms-Key-Id"
	hdrKMSContext   = "X-Amz-Server-Side-Encryption-Context"
	hdrBucketKey    = "X-Amz-Server-Side-Encryption-Bucket-Key-Enabled"
	copySourcePrefx = "X-Amz-Copy-Source-"
	ownPrefix       = "X-Amz-"
)

var (
	errSSECRequired = s3err.InvalidRequest.WithMessage("The object was stored using a form of Server Side Encryption. The correct parameters must be provided to retrieve the object.")
	errSSECNotUsed  = s3err.InvalidRequest.WithMessage("The encryption parameters are not applicable to this object.")
	errSSECKey      = s3err.AccessDenied.WithMessage("The provided encryption key does not match the key the object was stored with.")
	errSSECInsecure = s3err.InvalidRequest.WithMessage("Requests specifying Server Side Encryption with Customer provided keys must be made over a secure connection.")
	errNoMasterKey  = s3err.NotImplemented.WithMessage("Server-side encryption is not configured on this server.")
	errDSSE         = s3err.NotImplemented.WithMessage("Dual-layer SSE-KMS (aws:kms:dsse) is not supported. Use aws:kms, AES256 or customer-provided keys.")
	errNoKMS        = s3err.NotImplemented.WithMessage("SSE-KMS is not configured on this server.")
)

// keyAAD binds a sealed data key to the object it belongs to.
func keyAAD(bucket, key string) []byte { return []byte("gio-sse-v1\x00" + bucket + "\x00" + key) }

// customerKey parses SSE-C headers, with prefix ownPrefix for the
// request's own object or copySourcePrefx for a copy source. present is
// false when none of the headers are set.
func (s *Server) customerKey(req *request, prefix string) (key []byte, keyMD5 string, present bool, err error) {
	name := func(h string) string { return prefix + strings.TrimPrefix(h, ownPrefix) }
	algo := req.Header.Get(name(hdrSSECAlgo))
	k := req.Header.Get(name(hdrSSECKey))
	sum := req.Header.Get(name(hdrSSECKeyMD5))
	if algo == "" && k == "" && sum == "" {
		return nil, "", false, nil
	}
	if req.TLS == nil && !s.AllowInsecureSSEC {
		return nil, "", true, errSSECInsecure
	}
	if algo != "AES256" {
		return nil, "", true, s3err.InvalidArgument.WithMessage("The encryption algorithm specified is not valid. Only AES256 is supported.")
	}
	key, err = base64.StdEncoding.DecodeString(k)
	if err != nil || len(key) != sse.KeySize {
		return nil, "", true, s3err.InvalidArgument.WithMessage("The secret key was invalid for the specified algorithm.")
	}
	h := md5.Sum(key)
	want := base64.StdEncoding.EncodeToString(h[:])
	if sum == "" {
		return nil, "", true, s3err.InvalidArgument.WithMessage("Requests specifying Server Side Encryption with Customer provided keys must provide the client calculated MD5 of the secret key.")
	}
	if sum != want {
		return nil, "", true, s3err.InvalidArgument.WithMessage("The calculated MD5 hash of the key did not match the hash that was provided.")
	}
	return key, want, true, nil
}

// newEncryption decides how a new object is encrypted, from the request's
// headers or the bucket default. It returns the record to store and the
// unsealed data key, or nils for a plaintext object.
func (s *Server) newEncryption(req *request, b meta.Bucket, key string) (*meta.SSE, []byte, error) {
	ck, ckMD5, hasC, err := s.customerKey(req, ownPrefix)
	if err != nil {
		return nil, nil, err
	}
	algo := req.Header.Get(hdrSSE)
	if hasC && algo != "" {
		return nil, nil, s3err.InvalidArgument.WithMessage("Server Side Encryption with Customer provided key is incompatible with the encryption method specified")
	}
	if hasC {
		dek := sse.NewKey()
		sealed, err := sse.Seal(ck, dek, keyAAD(b.Name, key))
		if err != nil {
			return nil, nil, err
		}
		return &meta.SSE{Algorithm: sseC, SealedKey: sealed, KeyMD5: ckMD5}, dek, nil
	}
	keyID := req.Header.Get(hdrKMSKey)
	bucketKey := strings.EqualFold(req.Header.Get(hdrBucketKey), "true")
	switch algo {
	case "":
		if keyID != "" || req.Header.Get(hdrKMSContext) != "" {
			return nil, nil, s3err.InvalidArgument.WithMessage("Server Side Encryption with AWS KMS managed key requires HTTP header x-amz-server-side-encryption : aws:kms")
		}
		algo, keyID, bucketKey = b.Encryption, b.KMSKey, b.BucketKey
	case sseS3:
		if keyID != "" {
			return nil, nil, s3err.InvalidArgument.WithMessage("Server Side Encryption with AWS KMS managed key requires HTTP header x-amz-server-side-encryption : aws:kms")
		}
	case sseKMS:
		if keyID == "" && b.Encryption == sseKMS {
			keyID = b.KMSKey
		}
	case "aws:kms:dsse":
		return nil, nil, errDSSE
	default:
		return nil, nil, s3err.InvalidArgument.WithMessage("The encryption method specified is not supported")
	}
	if algo == "" {
		return nil, nil, nil
	}
	if algo == sseKMS {
		return s.newKMSEncryption(req, b, key, keyID, bucketKey)
	}
	if s.MasterKey == nil {
		return nil, nil, errNoMasterKey
	}
	dek := sse.NewKey()
	sealed, err := sse.Seal(s.MasterKey, dek, keyAAD(b.Name, key))
	if err != nil {
		return nil, nil, err
	}
	return &meta.SSE{Algorithm: sseS3, SealedKey: sealed}, dek, nil
}

// dataKey unseals the data key of an existing object or upload. For SSE-C
// the request must carry the customer key under the given header prefix.
// It returns nil for a plaintext object.
func (s *Server) dataKey(req *request, rec *meta.SSE, bucket, key, prefix string) ([]byte, error) {
	ck, _, hasC, err := s.customerKey(req, prefix)
	if err != nil {
		return nil, err
	}
	if rec == nil || rec.Algorithm != sseC {
		if hasC {
			return nil, errSSECNotUsed
		}
	}
	if rec == nil {
		return nil, nil
	}
	switch rec.Algorithm {
	case sseC:
		if !hasC {
			return nil, errSSECRequired
		}
		dek, err := sse.Open(ck, rec.SealedKey, keyAAD(bucket, key))
		if errors.Is(err, sse.ErrAuth) {
			return nil, errSSECKey
		}
		return dek, err
	case sseS3:
		if s.MasterKey == nil {
			return nil, errNoMasterKey
		}
		return sse.Open(s.MasterKey, rec.SealedKey, keyAAD(bucket, key))
	case sseKMS:
		return s.openKMS(rec, bucket, key)
	}
	return nil, s3err.InternalError
}

// sseHeaders reports an object's encryption in a response.
func sseHeaders(w http.ResponseWriter, rec *meta.SSE) {
	if rec == nil {
		return
	}
	switch rec.Algorithm {
	case sseS3:
		w.Header().Set(hdrSSE, sseS3)
	case sseC:
		w.Header().Set(hdrSSECAlgo, "AES256")
		w.Header().Set(hdrSSECKeyMD5, rec.KeyMD5)
	case sseKMS:
		w.Header().Set(hdrSSE, sseKMS)
		w.Header().Set(hdrKMSKey, kmsARN(rec))
		if rec.BucketKey {
			w.Header().Set(hdrBucketKey, "true")
		}
	}
}

type sseRuleXML struct {
	Apply struct {
		SSEAlgorithm   string `xml:"SSEAlgorithm"`
		KMSMasterKeyID string `xml:"KMSMasterKeyID,omitempty"`
	} `xml:"ApplyServerSideEncryptionByDefault"`
	BucketKeyEnabled bool `xml:"BucketKeyEnabled,omitempty"`
}

type sseConfigXML struct {
	XMLName xml.Name     `xml:"ServerSideEncryptionConfiguration"`
	Xmlns   string       `xml:"xmlns,attr,omitempty"`
	Rules   []sseRuleXML `xml:"Rule"`
}

var errNoEncryptionConfig = &s3err.Error{Code: "ServerSideEncryptionConfigurationNotFoundError", Status: http.StatusNotFound,
	Message: "The server side encryption configuration was not found"}

func (s *Server) putBucketEncryption(w http.ResponseWriter, req *request) error {
	if _, err := s.bucketFor(req, req.bucket, "", actPutEncryptionConfig); err != nil {
		return err
	}
	body, err := bodyReader(req, req.auth.ContentLength)
	if err != nil {
		return err
	}
	var in sseConfigXML
	if err := readXML(body, &in); err != nil {
		return err
	}
	if len(in.Rules) != 1 {
		return s3err.MalformedXML
	}
	algo := strings.TrimSpace(in.Rules[0].Apply.SSEAlgorithm)
	keyID := strings.TrimSpace(in.Rules[0].Apply.KMSMasterKeyID)
	switch algo {
	case sseS3:
		if keyID != "" {
			return s3err.InvalidArgument.WithMessage("a KMSMasterKeyID is not applicable if the default sse algorithm is not aws:kms")
		}
	case sseKMS:
		if s.KMSKeys == nil {
			return errNoKMS
		}
		if keyID != "" {
			if _, err := s.KMSKeys.Describe(req.auth.Creds.Owner, keyID); err != nil {
				return kmsError(err)
			}
		}
	case "aws:kms:dsse":
		return errDSSE
	default:
		return s3err.MalformedXML
	}
	if s.MasterKey == nil {
		return errNoMasterKey
	}
	if err := s.Meta.UpdateBucket(req.bucket, func(b *meta.Bucket) error {
		b.Encryption, b.KMSKey, b.BucketKey = algo, keyID, in.Rules[0].BucketKeyEnabled
		return nil
	}); err != nil {
		return err
	}
	w.WriteHeader(http.StatusOK)
	return nil
}

func (s *Server) getBucketEncryption(w http.ResponseWriter, req *request) error {
	b, err := s.bucketFor(req, req.bucket, "", actGetEncryptionConfig)
	if err != nil {
		return err
	}
	if b.Encryption == "" {
		return errNoEncryptionConfig
	}
	var rule sseRuleXML
	rule.Apply.SSEAlgorithm = b.Encryption
	rule.Apply.KMSMasterKeyID = b.KMSKey
	rule.BucketKeyEnabled = b.BucketKey
	return writeXML(w, http.StatusOK, sseConfigXML{Xmlns: xmlns, Rules: []sseRuleXML{rule}})
}

func (s *Server) deleteBucketEncryption(w http.ResponseWriter, req *request) error {
	if _, err := s.bucketFor(req, req.bucket, "", actPutEncryptionConfig); err != nil {
		return err
	}
	if err := s.Meta.UpdateBucket(req.bucket, func(b *meta.Bucket) error {
		b.Encryption, b.KMSKey, b.BucketKey = "", "", false
		return nil
	}); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// unsealS3 opens an SSE-S3 or SSE-KMS data key without a request, for
// background work.
func (s *Server) unsealS3(rec *meta.SSE, bucket, key string) ([]byte, error) {
	if rec.Algorithm == sseKMS {
		return s.openKMS(rec, bucket, key)
	}
	if rec.Algorithm != sseS3 || s.MasterKey == nil {
		return nil, errNoMasterKey
	}
	return sse.Open(s.MasterKey, rec.SealedKey, keyAAD(bucket, key))
}

// kmsAAD binds an SSE-KMS data key to its object and encryption context.
func kmsAAD(bucket, key, context string) []byte {
	return append(keyAAD(bucket, key), []byte("\x00kms\x00"+context)...)
}

// kmsOwner is the account whose keys seal a bucket's objects.
func (s *Server) kmsOwner(bucket string) (string, error) {
	b, err := s.Meta.GetBucket(bucket)
	return b.Owner, err
}

func kmsARN(rec *meta.SSE) string { return rec.KMSKey }

// kmsError maps key errors onto the errors S3 returns for them.
func kmsError(err error) error {
	switch {
	case errors.Is(err, kms.ErrNotFound), errors.Is(err, kms.ErrAccess):
		return s3err.InvalidArgument.WithMessage("Invalid arn or key id: the KMS key does not exist or belongs to another account")
	case errors.Is(err, kms.ErrDisabled):
		return &s3err.Error{Code: "KMS.DisabledException", Status: http.StatusBadRequest, Message: "The KMS key is disabled."}
	case errors.Is(err, kms.ErrPending):
		return &s3err.Error{Code: "KMS.KMSInvalidStateException", Status: http.StatusBadRequest, Message: "The KMS key is pending deletion."}
	case errors.Is(err, kms.ErrInvalid):
		return &s3err.Error{Code: "KMS.InvalidCiphertextException", Status: http.StatusBadRequest, Message: "The data key could not be decrypted."}
	}
	return err
}

// encryptionContext reads x-amz-server-side-encryption-context, base64
// JSON of string pairs, and adds the default aws:s3:arn entry.
func encryptionContext(req *request, bucket, key string) (string, error) {
	ctx := map[string]string{}
	if v := req.Header.Get(hdrKMSContext); v != "" {
		raw, err := base64.StdEncoding.DecodeString(v)
		if err != nil || json.Unmarshal(raw, &ctx) != nil {
			return "", s3err.InvalidArgument.WithMessage("The header 'x-amz-server-side-encryption-context' shall be Base64-encoded UTF-8 string holding JSON which represents a string-string map")
		}
	}
	if _, ok := ctx["aws:s3:arn"]; !ok {
		ctx["aws:s3:arn"] = "arn:aws:s3:::" + bucket + "/" + key
	}
	out, err := json.Marshal(ctx) // sorted keys: canonical
	return string(out), err
}

func (s *Server) newKMSEncryption(req *request, b meta.Bucket, key, keyID string, bucketKey bool) (*meta.SSE, []byte, error) {
	if s.KMSKeys == nil || s.MasterKey == nil {
		return nil, nil, errNoKMS
	}
	k, err := s.KMSKeys.ForUse(b.Owner, keyID)
	if err != nil {
		return nil, nil, kmsError(err)
	}
	ctx, err := encryptionContext(req, b.Name, key)
	if err != nil {
		return nil, nil, err
	}
	dek := sse.NewKey()
	sealed, err := s.KMSKeys.Seal(k, dek, kmsAAD(b.Name, key, ctx))
	if err != nil {
		return nil, nil, kmsError(err)
	}
	return &meta.SSE{Algorithm: sseKMS, SealedKey: sealed, KMSKey: s.KMSKeys.KeyARN(b.Owner, k.ID), Context: ctx, BucketKey: bucketKey}, dek, nil
}

func (s *Server) openKMS(rec *meta.SSE, bucket, key string) ([]byte, error) {
	if s.KMSKeys == nil {
		return nil, errNoKMS
	}
	owner, err := s.kmsOwner(bucket)
	if err != nil {
		return nil, err
	}
	id := rec.KMSKey
	if i := strings.LastIndex(id, ":key/"); i >= 0 {
		id = id[i+len(":key/"):]
	}
	dek, err := s.KMSKeys.Open(owner, id, rec.SealedKey, kmsAAD(bucket, key, rec.Context))
	if err != nil {
		return nil, kmsError(err)
	}
	return dek, nil
}
