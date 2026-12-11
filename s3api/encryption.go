package s3api

import (
	"crypto/md5"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"net/http"
	"strings"

	"github.com/gsoultan/gio/meta"
	"github.com/gsoultan/gio/s3err"
	"github.com/gsoultan/gio/sse"
)

// Server-side encryption algorithms as stored in meta.SSE.
const (
	sseS3 = "AES256"
	sseC  = "SSE-C"
)

const (
	hdrSSE          = "X-Amz-Server-Side-Encryption"
	hdrSSECAlgo     = "X-Amz-Server-Side-Encryption-Customer-Algorithm"
	hdrSSECKey      = "X-Amz-Server-Side-Encryption-Customer-Key"
	hdrSSECKeyMD5   = "X-Amz-Server-Side-Encryption-Customer-Key-Md5"
	copySourcePrefx = "X-Amz-Copy-Source-"
	ownPrefix       = "X-Amz-"
)

var (
	errSSECRequired = s3err.InvalidRequest.WithMessage("The object was stored using a form of Server Side Encryption. The correct parameters must be provided to retrieve the object.")
	errSSECNotUsed  = s3err.InvalidRequest.WithMessage("The encryption parameters are not applicable to this object.")
	errSSECKey      = s3err.AccessDenied.WithMessage("The provided encryption key does not match the key the object was stored with.")
	errSSECInsecure = s3err.InvalidRequest.WithMessage("Requests specifying Server Side Encryption with Customer provided keys must be made over a secure connection.")
	errNoMasterKey  = s3err.NotImplemented.WithMessage("Server-side encryption is not configured on this server.")
	errKMS          = s3err.NotImplemented.WithMessage("SSE-KMS is not supported. Use AES256 (SSE-S3) or customer-provided keys (SSE-C).")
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
	switch algo {
	case "":
		algo = b.Encryption
	case sseS3:
	case "aws:kms", "aws:kms:dsse":
		return nil, nil, errKMS
	default:
		return nil, nil, s3err.InvalidArgument.WithMessage("The encryption method specified is not supported")
	}
	if algo == "" {
		return nil, nil, nil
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
	switch algo {
	case sseS3:
	case "aws:kms", "aws:kms:dsse":
		return errKMS
	default:
		return s3err.MalformedXML
	}
	if s.MasterKey == nil {
		return errNoMasterKey
	}
	if err := s.Meta.UpdateBucket(req.bucket, func(b *meta.Bucket) error {
		b.Encryption = algo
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
	return writeXML(w, http.StatusOK, sseConfigXML{Xmlns: xmlns, Rules: []sseRuleXML{rule}})
}

func (s *Server) deleteBucketEncryption(w http.ResponseWriter, req *request) error {
	if _, err := s.bucketFor(req, req.bucket, "", actPutEncryptionConfig); err != nil {
		return err
	}
	if err := s.Meta.UpdateBucket(req.bucket, func(b *meta.Bucket) error {
		b.Encryption = ""
		return nil
	}); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// unsealS3 opens an SSE-S3 data key without a request, for background work.
func (s *Server) unsealS3(rec *meta.SSE, bucket, key string) ([]byte, error) {
	if rec.Algorithm != sseS3 || s.MasterKey == nil {
		return nil, errNoMasterKey
	}
	return sse.Open(s.MasterKey, rec.SealedKey, keyAAD(bucket, key))
}
