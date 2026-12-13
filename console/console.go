// Package console serves gio's web admin console.
//
// The console is a small single-page app. Users sign in with an access key
// and secret key. Bucket and object actions are proxied to the S3 handler
// as the signed-in user, so they obey the same ownership, bucket policies,
// versioning and encryption as SDK requests. Admin users can also manage
// access keys.
package console

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gsoultan/gio/auth"
	"github.com/gsoultan/gio/meta"
	"github.com/gsoultan/gio/s3api"
	"github.com/gsoultan/gio/sts"
	"github.com/gsoultan/gio/users"
)

//go:embed assets
var assets embed.FS

const (
	cookieName = "gio_session"
	csrfHeader = "X-Gio-Console"
)

// Handler is the console's http.Handler.
type Handler struct {
	S3    *s3api.Server
	Users *users.Store
	// STS, when its config has a console section, lets people sign in
	// with an OpenID Connect provider as an STS role.
	STS    *sts.Handler
	Meta   meta.Store
	Region string
	// Endpoint is the S3 URL shown to users, such as http://host:9000.
	Endpoint string
	// Version is shown on the server page.
	Version string
	// Started is when the server started, for the uptime display.
	Started time.Time
	// SessionKey signs session cookies. A random key is used if nil, so
	// sessions end when the server restarts.
	SessionKey []byte
	// SessionTTL is how long a sign-in lasts. Defaults to 12 hours.
	SessionTTL time.Duration
	// SecureCookies marks cookies Secure; set it when serving over HTTPS.
	SecureCookies bool
	Logger        *slog.Logger

	once sync.Once
	mux  *http.ServeMux
}

func (h *Handler) log() *slog.Logger {
	if h.Logger != nil {
		return h.Logger
	}
	return slog.Default()
}

func (h *Handler) init() {
	if h.SessionKey == nil {
		h.SessionKey = make([]byte, 32)
		rand.Read(h.SessionKey)
	}
	if h.SessionTTL == 0 {
		h.SessionTTL = 12 * time.Hour
	}
	if h.Started.IsZero() {
		h.Started = time.Now()
	}
	static, _ := fs.Sub(assets, "assets")
	files := http.FileServer(http.FS(static))
	m := http.NewServeMux()
	m.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		files.ServeHTTP(w, r)
	})
	m.HandleFunc("POST /api/login", h.login)
	m.HandleFunc("POST /api/logout", h.logout)
	m.HandleFunc("GET /api/oidc", h.oidcConfig)
	m.HandleFunc("GET /api/oidc/login", h.oidcLogin)
	m.HandleFunc("GET /api/oidc/callback", h.oidcCallback)
	m.HandleFunc("GET /api/session", h.withUser(h.session))
	m.HandleFunc("GET /api/overview", h.withUser(h.overview))
	m.HandleFunc("GET /api/users", h.withAdmin(h.listUsers))
	m.HandleFunc("POST /api/users", h.withAdmin(h.createUser))
	m.HandleFunc("DELETE /api/users/{key}", h.withAdmin(h.deleteUser))
	m.HandleFunc("/api/s3/", h.withUser(h.proxyS3))
	h.mux = m
}

// ServeHTTP implements http.Handler.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.once.Do(h.init)
	hd := w.Header()
	hd.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
	hd.Set("X-Content-Type-Options", "nosniff")
	hd.Set("X-Frame-Options", "DENY")
	hd.Set("Referrer-Policy", "same-origin")
	if strings.HasPrefix(r.URL.Path, "/api/") && r.Method != http.MethodGet && r.Method != http.MethodHead && r.Header.Get(csrfHeader) == "" {
		// Browsers cannot add a custom header to a cross-site request
		// without a CORS preflight, which the console never allows.
		writeJSONError(w, http.StatusForbidden, "missing "+csrfHeader+" header")
		return
	}
	h.mux.ServeHTTP(w, r)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// sign returns the cookie value for a session.
func (h *Handler) sign(ak string, exp time.Time) string {
	payload := base64.RawURLEncoding.EncodeToString([]byte(ak + "|" + strconv.FormatInt(exp.Unix(), 10)))
	m := hmac.New(sha256.New, h.SessionKey)
	m.Write([]byte(payload))
	return payload + "." + base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// verify returns the access key and expiry in a valid, unexpired cookie
// value.
func (h *Handler) verify(v string) (string, time.Time, bool) {
	payload, sig, ok := strings.Cut(v, ".")
	if !ok {
		return "", time.Time{}, false
	}
	m := hmac.New(sha256.New, h.SessionKey)
	m.Write([]byte(payload))
	want := base64.RawURLEncoding.EncodeToString(m.Sum(nil))
	if subtle.ConstantTimeCompare([]byte(sig), []byte(want)) != 1 {
		return "", time.Time{}, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return "", time.Time{}, false
	}
	ak, expStr, ok := strings.Cut(string(raw), "|")
	exp, err := strconv.ParseInt(expStr, 10, 64)
	if !ok || err != nil || time.Now().Unix() > exp {
		return "", time.Time{}, false
	}
	return ak, time.Unix(exp, 0), true
}

type userHandler func(w http.ResponseWriter, r *http.Request, c auth.Credentials)

// withUser resolves the session cookie. The key is looked up on every
// request, so a deleted key stops working at once.
func (h *Handler) withUser(next userHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ck, err := r.Cookie(cookieName)
		if err != nil {
			writeJSONError(w, http.StatusUnauthorized, "not signed in")
			return
		}
		ak, exp, ok := h.verify(ck.Value)
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "session expired")
			return
		}
		if strings.HasPrefix(ak, oidcPrefix) {
			c, ok := h.oidcUser(ak, exp)
			if !ok {
				writeJSONError(w, http.StatusUnauthorized, "your sign-in role no longer exists")
				return
			}
			next(w, r, c)
			return
		}
		c, ok := h.Users.Lookup(ak)
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "access key no longer exists")
			return
		}
		next(w, r, c)
	}
}

func (h *Handler) withAdmin(next userHandler) http.HandlerFunc {
	return h.withUser(func(w http.ResponseWriter, r *http.Request, c auth.Credentials) {
		if !c.Admin {
			writeJSONError(w, http.StatusForbidden, "admin access required")
			return
		}
		next(w, r, c)
	})
}

func (h *Handler) login(w http.ResponseWriter, r *http.Request) {
	var in struct {
		AccessKey string `json:"accessKey"`
		SecretKey string `json:"secretKey"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&in); err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad request")
		return
	}
	c, ok := h.Users.Lookup(in.AccessKey)
	if !ok || subtle.ConstantTimeCompare([]byte(c.SecretKey), []byte(in.SecretKey)) != 1 {
		// Slow down guessing.
		time.Sleep(500 * time.Millisecond)
		h.log().Warn("console sign-in failed", "access_key", in.AccessKey, "remote", r.RemoteAddr)
		writeJSONError(w, http.StatusUnauthorized, "The access key or secret key is wrong.")
		return
	}
	exp := time.Now().Add(h.SessionTTL)
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: h.sign(c.AccessKey, exp), Path: "/", Expires: exp,
		HttpOnly: true, Secure: h.SecureCookies, SameSite: http.SameSiteStrictMode,
	})
	writeJSON(w, http.StatusOK, sessionInfo(c))
}

func (h *Handler) logout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: h.SecureCookies, SameSite: http.SameSiteStrictMode})
	w.WriteHeader(http.StatusNoContent)
}

func sessionInfo(c auth.Credentials) map[string]any {
	out := map[string]any{"accessKey": c.AccessKey, "owner": c.Owner, "admin": c.Admin}
	if c.Session != nil {
		out["role"] = c.Session.Role
	}
	return out
}

func (h *Handler) session(w http.ResponseWriter, r *http.Request, c auth.Credentials) {
	writeJSON(w, http.StatusOK, sessionInfo(c))
}

type bucketSummary struct {
	Name       string    `json:"name"`
	Owner      string    `json:"owner"`
	Created    time.Time `json:"created"`
	Versioning string    `json:"versioning"`
	Encryption string    `json:"encryption"`
	Policy     bool      `json:"policy"`
	Lifecycle  bool      `json:"lifecycle"`
	Objects    int       `json:"objects"`
	Bytes      int64     `json:"bytes"`
	// Partial is set when counting stopped early on a very large bucket.
	Partial bool `json:"partial"`
}

// maxCount bounds how many keys the overview counts per bucket.
const maxCount = 100000

func (h *Handler) summarize(b meta.Bucket) (bucketSummary, error) {
	s := bucketSummary{Name: b.Name, Owner: b.Owner, Created: b.Created, Versioning: b.Versioning,
		Encryption: b.Encryption, Policy: b.Policy != "", Lifecycle: b.Lifecycle != ""}
	after := ""
	for {
		res, err := h.Meta.ListObjects(b.Name, meta.ListOptions{After: after, MaxKeys: 1000})
		if err != nil {
			return s, err
		}
		for _, o := range res.Objects {
			s.Objects++
			s.Bytes += o.Size
		}
		if !res.Truncated {
			return s, nil
		}
		if s.Objects >= maxCount {
			s.Partial = true
			return s, nil
		}
		after = res.Last
	}
}

func (h *Handler) overview(w http.ResponseWriter, r *http.Request, c auth.Credentials) {
	all, err := h.Meta.ListBuckets()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := struct {
		Version  string          `json:"version"`
		Region   string          `json:"region"`
		Endpoint string          `json:"endpoint,omitempty"`
		Started  time.Time       `json:"started"`
		Buckets  []bucketSummary `json:"buckets"`
		AllCount int             `json:"allBuckets,omitempty"`
		AllBytes int64           `json:"allBytes,omitempty"`
		AllObjs  int             `json:"allObjects,omitempty"`
	}{Version: h.Version, Region: h.Region, Endpoint: h.Endpoint, Started: h.Started, Buckets: []bucketSummary{}}
	for _, b := range all {
		if b.Owner != c.Owner && !c.Admin {
			continue
		}
		s, err := h.summarize(b)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if c.Admin {
			out.AllCount++
			out.AllBytes += s.Bytes
			out.AllObjs += s.Objects
		}
		if b.Owner == c.Owner {
			out.Buckets = append(out.Buckets, s)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) listUsers(w http.ResponseWriter, r *http.Request, c auth.Credentials) {
	list, err := h.Users.List()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (h *Handler) createUser(w http.ResponseWriter, r *http.Request, c auth.Credentials) {
	var in struct {
		Owner string `json:"owner"`
		Admin bool   `json:"admin"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&in); err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad request")
		return
	}
	in.Owner = strings.TrimSpace(in.Owner)
	if len(in.Owner) > 64 || strings.ContainsAny(in.Owner, " /:\"'<>") {
		writeJSONError(w, http.StatusBadRequest, "The account name may not contain spaces or / : \" ' < >.")
		return
	}
	created, err := h.Users.Create(in.Owner, in.Admin)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	h.log().Info("console created access key", "by", c.AccessKey, "access_key", created.AccessKey, "owner", created.Owner, "admin", created.Admin)
	writeJSON(w, http.StatusCreated, map[string]any{
		"accessKey": created.AccessKey, "secretKey": created.SecretKey, "owner": created.Owner, "admin": created.Admin,
	})
}

func (h *Handler) deleteUser(w http.ResponseWriter, r *http.Request, c auth.Credentials) {
	ak := r.PathValue("key")
	if ak == c.AccessKey {
		writeJSONError(w, http.StatusBadRequest, "You cannot delete the key you are signed in with.")
		return
	}
	switch err := h.Users.Delete(ak); {
	case errors.Is(err, users.ErrFixed):
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	case errors.Is(err, users.ErrNotFound):
		writeJSONError(w, http.StatusNotFound, err.Error())
		return
	case err != nil:
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	h.log().Info("console deleted access key", "by", c.AccessKey, "access_key", ak)
	w.WriteHeader(http.StatusNoContent)
}

// proxyS3 hands /api/s3/<bucket>/<key>?<query> to the S3 handler as a
// path-style request from the signed-in user.
func (h *Handler) proxyS3(w http.ResponseWriter, r *http.Request, c auth.Credentials) {
	r2 := r.Clone(r.Context())
	r2.URL.Path = strings.TrimPrefix(r.URL.Path, "/api/s3")
	r2.URL.RawPath = ""
	r2.Header.Del("Cookie")
	r2.Header.Del("Authorization")
	h.S3.ServeAs(w, r2, c)
}
