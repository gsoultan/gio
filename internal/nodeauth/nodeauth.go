// Package nodeauth signs and checks requests between gio's own processes:
// cluster nodes, and a gateway and its blob engine.
//
// A request carries X-Gio-Auth: <unix time>:<hex HMAC-SHA256 of
// "method\npath\ntime">, keyed by a secret both sides share. The path is the
// escaped path without the query. Requests older or newer than Skew are
// refused.
package nodeauth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Header is the header that carries the signature.
const Header = "X-Gio-Auth"

// Skew is how far a request's time may be from the receiver's clock.
const Skew = 5 * time.Minute

// MinSecret is the shortest secret accepted, in bytes.
const MinSecret = 32

// Sign returns the header value for a request made at t.
func Sign(secret, method, path string, t time.Time) string {
	ts := strconv.FormatInt(t.Unix(), 10)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(method + "\n" + path + "\n" + ts))
	return ts + ":" + hex.EncodeToString(mac.Sum(nil))
}

// SignRequest signs r as of now.
func SignRequest(secret string, r *http.Request) {
	r.Header.Set(Header, Sign(secret, r.Method, r.URL.EscapedPath(), time.Now()))
}

// Verify reports whether r carries a valid, fresh signature.
func Verify(secret string, r *http.Request) bool {
	v := r.Header.Get(Header)
	ts, _, ok := strings.Cut(v, ":")
	if !ok {
		return false
	}
	sec, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return false
	}
	t := time.Unix(sec, 0)
	if d := time.Since(t); d > Skew || d < -Skew {
		return false
	}
	want := Sign(secret, r.Method, r.URL.EscapedPath(), t)
	return hmac.Equal([]byte(v), []byte(want))
}
