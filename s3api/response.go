package s3api

import (
	"context"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/gsoultan/gio/meta"
	"github.com/gsoultan/gio/s3err"
)

const xmlns = "http://s3.amazonaws.com/doc/2006-03-01/"

type errorBody struct {
	XMLName    xml.Name `xml:"Error"`
	Code       string   `xml:"Code"`
	Message    string   `xml:"Message"`
	Resource   string   `xml:"Resource,omitempty"`
	BucketName string   `xml:"BucketName,omitempty"`
	Key        string   `xml:"Key,omitempty"`
	RequestID  string   `xml:"RequestId"`
	HostID     string   `xml:"HostId"`
}

// toS3Error maps internal errors onto S3 error codes.
func toS3Error(err error) (*s3err.Error, bool) {
	var se *s3err.Error
	switch {
	case errors.As(err, &se):
		return se, true
	case errors.Is(err, meta.ErrBucketNotFound):
		return s3err.NoSuchBucket, true
	case errors.Is(err, meta.ErrObjectNotFound):
		return s3err.NoSuchKey, true
	case errors.Is(err, meta.ErrUploadNotFound):
		return s3err.NoSuchUpload, true
	case errors.Is(err, meta.ErrBucketNotEmpty):
		return s3err.BucketNotEmpty, true
	case errors.Is(err, meta.ErrBucketExists):
		return s3err.BucketAlreadyOwnedByYou, true
	case errors.Is(err, meta.ErrInvalidVersion):
		return s3err.InvalidArgument.WithMessage("Invalid version id specified"), true
	case errors.Is(err, meta.ErrNotLeader):
		return s3err.ServiceUnavailable, true
	case errors.Is(err, meta.ErrPartMismatch):
		return s3err.InvalidPart, true
	case errors.Is(err, io.ErrUnexpectedEOF):
		return s3err.IncompleteBody, true
	case errors.Is(err, context.Canceled):
		return s3err.IncompleteBody.WithMessage("Request canceled."), true
	}
	return s3err.InternalError, false
}

func (s *Server) writeError(w http.ResponseWriter, req *request, err error) {
	se, known := toS3Error(err)
	if !known {
		s.log().Error("internal error", "id", req.id, "method", req.Method, "path", req.URL.Path, "err", err)
	}
	if se.Status == http.StatusNotModified {
		w.WriteHeader(se.Status)
		return
	}
	if req.Method == http.MethodHead {
		w.WriteHeader(se.Status)
		return
	}
	body := errorBody{
		Code:      se.Code,
		Message:   se.Message,
		Resource:  req.URL.Path,
		RequestID: req.id,
		HostID:    req.id,
	}
	switch se.Code {
	case "NoSuchBucket", "BucketNotEmpty", "BucketAlreadyOwnedByYou", "BucketAlreadyExists":
		body.BucketName = req.bucket
	case "NoSuchKey", "NoSuchVersion":
		body.Key = req.key
	}
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(se.Status)
	io.WriteString(w, xml.Header)
	xml.NewEncoder(w).Encode(body)
}

func writeXML(w http.ResponseWriter, status int, v any) error {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	io.WriteString(w, xml.Header)
	return xml.NewEncoder(w).Encode(v)
}

// readXML decodes a small request body into v.
func readXML(r io.Reader, v any) error {
	data, err := io.ReadAll(io.LimitReader(r, 2<<20))
	if err != nil {
		return err
	}
	if err := xml.Unmarshal(data, v); err != nil {
		return s3err.MalformedXML
	}
	return nil
}

func isoTime(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

func quoteETag(e string) string { return `"` + e + `"` }

func unquoteETag(e string) string {
	e = strings.TrimSpace(e)
	e = strings.TrimPrefix(e, "W/")
	return strings.Trim(e, `"`)
}

type owner struct {
	ID          string `xml:"ID"`
	DisplayName string `xml:"DisplayName"`
}

func ownerOf(id string) *owner { return &owner{ID: id, DisplayName: id} }
