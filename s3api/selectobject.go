package s3api

import (
	"context"
	"errors"
	"io"
	"net/http"

	"github.com/gsoultan/gio/meta"
	"github.com/gsoultan/gio/s3err"
	"github.com/gsoultan/gio/s3select"
)

// selectObjectContent runs an S3 Select query over one object and
// streams the results as an event stream.
func (s *Server) selectObjectContent(w http.ResponseWriter, req *request) error {
	if req.query.Get("select-type") != "2" {
		return s3err.InvalidArgument.WithMessage("select-type must be 2")
	}
	if _, err := s.bucketFor(req, req.bucket, req.key, actGetObject); err != nil {
		return err
	}
	body, err := bodyReader(req, req.auth.ContentLength)
	if err != nil {
		return err
	}
	sq, err := s3select.ParseRequest(body)
	if err != nil {
		var se *s3select.Error
		if errors.As(err, &se) {
			code := se.Code
			status := http.StatusBadRequest
			if code == "NotImplemented" {
				status = http.StatusNotImplemented
			}
			return &s3err.Error{Code: code, Status: status, Message: se.Message}
		}
		return err
	}
	o, err := s.loadObject(nil, req, req.bucket, req.key, "")
	if err != nil {
		return err
	}
	dataKey, err := s.dataKey(req, o.SSE, req.bucket, req.key, ownPrefix)
	if err != nil {
		return err
	}
	if sq.IsParquet() {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		var flush func()
		if f, ok := w.(http.Flusher); ok {
			flush = f.Flush
		}
		ra := &objectReaderAt{s: s, ctx: req.Context(), o: o, dataKey: dataKey}
		return logSelect(s, req, sq.RunParquet(req.Context(), ra, o.Size, w, flush))
	}
	start := sq.Range(o.Size)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.WriteHeader(http.StatusOK)
	var flush func()
	if f, ok := w.(http.Flusher); ok {
		flush = f.Flush
	}
	if o.Size == 0 || start >= o.Size {
		return logSelect(s, req, sq.Run(req.Context(), http.NoBody, start, w, flush))
	}
	rc := s.objectReader(req.Context(), o, start, o.Size-1, dataKey)
	defer rc.Close()
	return logSelect(s, req, sq.Run(req.Context(), rc, start, w, flush))
}

// logSelect logs a failure after the response has started; nothing more
// can be sent to the client.
func logSelect(s *Server, req *request, err error) error {
	if err != nil {
		s.log().Warn("SelectObjectContent stream failed", "id", req.id, "bucket", req.bucket, "key", req.key, "err", err)
	}
	return nil
}

// objectReaderAt gives random access to an object's plaintext, which
// Parquet needs: its footer is at the end and columns are read by offset.
type objectReaderAt struct {
	s       *Server
	ctx     context.Context
	o       meta.Object
	dataKey []byte
}

func (r *objectReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off >= r.o.Size {
		return 0, io.EOF
	}
	end := min(off+int64(len(p)), r.o.Size) - 1
	rc := r.s.objectReader(r.ctx, r.o, off, end, r.dataKey)
	defer rc.Close()
	n, err := io.ReadFull(rc, p[:end-off+1])
	if err == nil && n < len(p) {
		err = io.EOF
	}
	return n, err
}
