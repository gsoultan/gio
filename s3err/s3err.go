// Package s3err defines S3 error codes and their HTTP statuses.
package s3err

import "net/http"

// Error is an S3 API error, rendered as an XML <Error> body.
type Error struct {
	Code    string
	Message string
	Status  int
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

// WithMessage returns a copy of e with a different message.
func (e *Error) WithMessage(msg string) *Error {
	c := *e
	c.Message = msg
	return &c
}

func def(code string, status int, msg string) *Error {
	return &Error{Code: code, Status: status, Message: msg}
}

// Error codes, as named in the Amazon S3 API reference.
var (
	AccessDenied                      = def("AccessDenied", http.StatusForbidden, "Access Denied")
	AuthorizationHeaderMalformed      = def("AuthorizationHeaderMalformed", http.StatusBadRequest, "The authorization header is malformed.")
	AuthorizationQueryParametersError = def("AuthorizationQueryParametersError", http.StatusBadRequest, "Error parsing the X-Amz-Credential parameter.")
	BadDigest                         = def("BadDigest", http.StatusBadRequest, "The Content-MD5 or checksum you specified did not match what was received.")
	BucketAlreadyOwnedByYou           = def("BucketAlreadyOwnedByYou", http.StatusConflict, "Your previous request to create the named bucket succeeded and you already own it.")
	BucketNotEmpty                    = def("BucketNotEmpty", http.StatusConflict, "The bucket you tried to delete is not empty.")
	EntityTooLarge                    = def("EntityTooLarge", http.StatusBadRequest, "Your proposed upload exceeds the maximum allowed object size.")
	EntityTooSmall                    = def("EntityTooSmall", http.StatusBadRequest, "Your proposed upload is smaller than the minimum allowed object size.")
	ExpiredToken                      = def("AccessDenied", http.StatusForbidden, "Request has expired.")
	IncompleteBody                    = def("IncompleteBody", http.StatusBadRequest, "You did not provide the number of bytes specified by the Content-Length HTTP header.")
	ReplicationConfigurationNotFound  = def("ReplicationConfigurationNotFoundError", http.StatusNotFound, "The replication configuration was not found.")
	ServiceUnavailable                = def("ServiceUnavailable", http.StatusServiceUnavailable, "The cluster is electing a leader. Please retry.")
	InternalError                     = def("InternalError", http.StatusInternalServerError, "We encountered an internal error. Please try again.")
	InvalidAccessKeyID                = def("InvalidAccessKeyId", http.StatusForbidden, "The AWS access key ID you provided does not exist in our records.")
	InvalidArgument                   = def("InvalidArgument", http.StatusBadRequest, "Invalid argument.")
	InvalidBucketName                 = def("InvalidBucketName", http.StatusBadRequest, "The specified bucket is not valid.")
	InvalidDigest                     = def("InvalidDigest", http.StatusBadRequest, "The Content-MD5 you specified is not valid.")
	InvalidPart                       = def("InvalidPart", http.StatusBadRequest, "One or more of the specified parts could not be found. The part might not have been uploaded, or the specified entity tag might not have matched the part's entity tag.")
	InvalidPartOrder                  = def("InvalidPartOrder", http.StatusBadRequest, "The list of parts was not in ascending order. The parts list must be specified in order by part number.")
	InvalidRange                      = def("InvalidRange", http.StatusRequestedRangeNotSatisfiable, "The requested range is not satisfiable")
	InvalidRequest                    = def("InvalidRequest", http.StatusBadRequest, "Invalid Request")
	InvalidTag                        = def("InvalidTag", http.StatusBadRequest, "The tag provided was not a valid tag.")
	KeyTooLong                        = def("KeyTooLongError", http.StatusBadRequest, "Your key is too long.")
	MalformedXML                      = def("MalformedXML", http.StatusBadRequest, "The XML you provided was not well-formed or did not validate against our published schema.")
	MethodNotAllowed                  = def("MethodNotAllowed", http.StatusMethodNotAllowed, "The specified method is not allowed against this resource.")
	MissingContentLength              = def("MissingContentLength", http.StatusLengthRequired, "You must provide the Content-Length HTTP header.")
	MissingSecurityHeader             = def("MissingSecurityHeader", http.StatusBadRequest, "Your request was missing a required header.")
	NoSuchBucket                      = def("NoSuchBucket", http.StatusNotFound, "The specified bucket does not exist.")
	NoSuchKey                         = def("NoSuchKey", http.StatusNotFound, "The specified key does not exist.")
	NoSuchVersion                     = def("NoSuchVersion", http.StatusNotFound, "The specified version does not exist.")
	NoSuchBucketPolicy                = def("NoSuchBucketPolicy", http.StatusNotFound, "The bucket policy does not exist.")
	NoSuchLifecycleConfiguration      = def("NoSuchLifecycleConfiguration", http.StatusNotFound, "The lifecycle configuration does not exist.")
	MalformedPolicy                   = def("MalformedPolicy", http.StatusBadRequest, "Policies must be valid JSON and the first byte must be '{'")
	NoSuchUpload                      = def("NoSuchUpload", http.StatusNotFound, "The specified multipart upload does not exist. The upload ID might be invalid, or the multipart upload might have been aborted or completed.")
	NotImplemented                    = def("NotImplemented", http.StatusNotImplemented, "A header or operation you provided implies functionality that is not implemented.")
	NotModified                       = def("NotModified", http.StatusNotModified, "Not Modified")
	PreconditionFailed                = def("PreconditionFailed", http.StatusPreconditionFailed, "At least one of the preconditions you specified did not hold.")
	ConditionalRequestConflict        = def("ConditionalRequestConflict", http.StatusConflict, "A conflicting operation occurred. Retry the request.")
	RequestTimeTooSkewed              = def("RequestTimeTooSkewed", http.StatusForbidden, "The difference between the request time and the server's time is too large.")
	SignatureDoesNotMatch             = def("SignatureDoesNotMatch", http.StatusForbidden, "The request signature we calculated does not match the signature you provided. Check your key and signing method.")
	MalformedACLError                 = def("MalformedACLError", http.StatusBadRequest, "The XML you provided was not well-formed or did not validate against our published schema.")
	UnexpectedContent                 = def("UnexpectedContent", http.StatusBadRequest, "This request does not support content.")
	InvalidStorageClass               = def("InvalidStorageClass", http.StatusBadRequest, "The storage class you specified is not valid.")
	XAmzContentSHA256Mismatch         = def("XAmzContentSHA256Mismatch", http.StatusBadRequest, "The provided 'x-amz-content-sha256' header does not match what was computed.")
)
