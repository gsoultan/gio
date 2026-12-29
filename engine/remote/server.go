package remote

import (
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/gsoultan/gio/engine"
	"github.com/gsoultan/gio/internal/nodeauth"
)

// Prefix is the path every blob lives under.
const Prefix = "/_gio/v1/blob/"

// MembersPrefix is the path of a cluster's list of nodes. The SHA-256 of the
// list follows.
const MembersPrefix = "/_gio/v1/cluster/"

// Response headers of the blob API.
const (
	sizeHeader  = "X-Gio-Blob-Size"
	md5Header   = "X-Gio-Blob-Md5"
	errorHeader = "X-Gio-Error"
)

// Values of X-Gio-Error.
const (
	errNotFound       = "blob-not-found"
	errMembersUnknown = "members-unknown"
)

// Handler serves an engine over the blob API.
type Handler struct {
	Engine engine.Engine
	// Secret signs every request. It is required.
	Secret string
	Logger *slog.Logger
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if len(h.Secret) < nodeauth.MinSecret || !nodeauth.Verify(h.Secret, r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	name, ok := strings.CutPrefix(r.URL.Path, Prefix)
	if !ok {
		http.NotFound(w, r)
		return
	}
	id, err := engine.ParseBlobID(name)
	if err != nil {
		http.Error(w, "bad blob id", http.StatusBadRequest)
		return
	}
	switch r.Method {
	case http.MethodPut:
		h.put(w, r, id)
	case http.MethodGet:
		h.get(w, r, id)
	case http.MethodHead:
		h.head(w, r, id)
	case http.MethodDelete:
		if err := h.Engine.Delete(r.Context(), id); err != nil {
			h.fail(w, r, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		w.Header().Set("Allow", "PUT, GET, HEAD, DELETE")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (h *Handler) fail(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, engine.ErrNotFound) {
		w.Header().Set(errorHeader, errNotFound)
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	if r.Context().Err() == nil && h.Logger != nil {
		h.Logger.Error("blob request failed", "method", r.Method, "path", r.URL.Path, "err", err)
	}
	http.Error(w, err.Error(), http.StatusInternalServerError)
}

func setInfo(w http.ResponseWriter, info engine.BlobInfo) {
	w.Header().Set(sizeHeader, strconv.FormatInt(info.Size, 10))
	w.Header().Set(md5Header, hex.EncodeToString(info.MD5[:]))
}

func (h *Handler) put(w http.ResponseWriter, r *http.Request, id engine.BlobID) {
	// A body cut short makes Read fail, so the engine stores nothing.
	info, err := h.Engine.Put(r.Context(), id, r.Body)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	setInfo(w, info)
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) head(w http.ResponseWriter, r *http.Request, id engine.BlobID) {
	info, err := h.Engine.Stat(r.Context(), id)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	setInfo(w, info)
	w.Header().Set("Content-Length", strconv.FormatInt(info.Size, 10))
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) size(r *http.Request, id engine.BlobID) (int64, error) {
	if s, ok := h.Engine.(engine.Sizer); ok {
		return s.Size(r.Context(), id)
	}
	info, err := h.Engine.Stat(r.Context(), id)
	return info.Size, err
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request, id engine.BlobID) {
	off, last := int64(0), int64(-1)
	rng := r.Header.Get("Range")
	if rng != "" {
		var ok bool
		if off, last, ok = parseRange(rng); !ok {
			http.Error(w, "range must be bytes=first-last or bytes=first-", http.StatusBadRequest)
			return
		}
	}
	size, err := h.size(r, id)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	w.Header().Set(sizeHeader, strconv.FormatInt(size, 10))
	if rng != "" && off >= size {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", size))
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	}
	if last < 0 || last >= size {
		last = size - 1
	}
	n := last - off + 1
	rc, err := h.Engine.Get(r.Context(), id, off, n)
	if err != nil {
		w.Header().Del(sizeHeader)
		h.fail(w, r, err)
		return
	}
	defer rc.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(n, 10))
	code := http.StatusOK
	if rng != "" {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", off, last, size))
		code = http.StatusPartialContent
	}
	w.WriteHeader(code)
	if _, err := io.CopyN(w, rc, n); err != nil {
		if r.Context().Err() == nil && h.Logger != nil {
			h.Logger.Error("blob read failed", "path", r.URL.Path, "err", err)
		}
		// Cut the connection: the client must not take this for the end.
		panic(http.ErrAbortHandler)
	}
}

// parseRange reads "bytes=first-last" or "bytes=first-"; last is -1 when
// absent. The other forms HTTP allows have no use here and are refused
// rather than ignored, which would send the whole blob.
func parseRange(s string) (first, last int64, ok bool) {
	s, ok = strings.CutPrefix(s, "bytes=")
	if !ok {
		return 0, 0, false
	}
	a, b, ok := strings.Cut(s, "-")
	if !ok {
		return 0, 0, false
	}
	first, ok = parseOffset(a)
	if !ok {
		return 0, 0, false
	}
	if b == "" {
		return first, -1, true
	}
	last, ok = parseOffset(b)
	return first, last, ok && last >= first
}

func parseOffset(s string) (int64, bool) {
	n, err := strconv.ParseUint(s, 10, 63)
	return int64(n), err == nil
}
