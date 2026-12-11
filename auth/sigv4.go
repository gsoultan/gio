// Package auth verifies AWS Signature Version 4 requests: the Authorization
// header, presigned URLs, and aws-chunked streaming bodies.
package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gsoultan/gio/s3err"
)

// Payload hash values a client can send in x-amz-content-sha256.
const (
	UnsignedPayload          = "UNSIGNED-PAYLOAD"
	StreamingSigned          = "STREAMING-AWS4-HMAC-SHA256-PAYLOAD"
	StreamingSignedTrailer   = "STREAMING-AWS4-HMAC-SHA256-PAYLOAD-TRAILER"
	StreamingUnsignedTrailer = "STREAMING-UNSIGNED-PAYLOAD-TRAILER"
	algorithm                = "AWS4-HMAC-SHA256"
	timeFormat               = "20060102T150405Z"
	dateFormat               = "20060102"
	emptySHA256              = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	maxPresignExpiry         = 7 * 24 * time.Hour
)

// Credentials is one access key pair.
type Credentials struct {
	AccessKey string
	SecretKey string
	// Owner is the account the key acts for. Buckets record it.
	Owner string
	// Admin users can manage other users in the admin console.
	Admin bool `json:",omitempty"`
	// Session is set for temporary credentials issued by STS.
	Session *Session `json:"-"`
}

// Session describes temporary credentials.
type Session struct {
	Expires time.Time
	// Policies are identity policy documents (JSON) that all have to
	// allow an action: the role's policy and any session policy.
	Policies []string
	// Role is the ARN of the role assumed, if any, and AssumedRole the
	// ARN of this session of it.
	Role, AssumedRole string
	// Subject is the web identity's subject, for sessions from OIDC.
	Subject string
}

// SessionOpener resolves temporary credentials from their session token.
type SessionOpener interface {
	// Open returns the credentials for accessKey that token carries, or
	// an error such as ErrExpiredToken or ErrInvalidToken.
	Open(accessKey, token string) (Credentials, error)
}

// Errors for session tokens.
var (
	ErrInvalidToken = &s3err.Error{Code: "InvalidToken", Status: http.StatusBadRequest, Message: "The provided token is malformed or otherwise invalid."}
	ErrExpiredToken = &s3err.Error{Code: "ExpiredToken", Status: http.StatusBadRequest, Message: "The provided token has expired."}
)

// Store looks up credentials by access key.
type Store interface {
	Lookup(accessKey string) (Credentials, bool)
}

// Static is a Store backed by a map.
type Static map[string]Credentials

// Lookup implements Store.
func (s Static) Lookup(ak string) (Credentials, bool) {
	c, ok := s[ak]
	return c, ok
}

// Verifier checks SigV4 signatures.
type Verifier struct {
	Creds Store
	// Sessions opens temporary credentials. Without it, requests with a
	// session token are refused.
	Sessions SessionOpener
	Now      func() time.Time
	MaxSkew  time.Duration
	// Service is the SigV4 service name requests must be signed for.
	// Defaults to "s3".
	Service string
}

func (v *Verifier) service() string {
	if v.Service != "" {
		return v.Service
	}
	return "s3"
}

// Result is what a verified request carries forward.
type Result struct {
	Creds Credentials
	// Anonymous is set for requests that carry no signature. Only bucket
	// policies can grant them access.
	Anonymous bool
	// Presigned is set when the signature came in the query string.
	Presigned bool
	// Body replaces r.Body. It verifies the payload hash or chunk
	// signatures as it is read and fails at EOF if they do not match.
	Body io.ReadCloser
	// ContentLength is the decoded body length, or -1 if unknown.
	ContentLength int64
	// Trailer returns trailing headers once Body has hit EOF (aws-chunked).
	Trailer func() http.Header
}

func (v *Verifier) now() time.Time {
	if v.Now != nil {
		return v.Now()
	}
	return time.Now()
}

func (v *Verifier) skew() time.Duration {
	if v.MaxSkew > 0 {
		return v.MaxSkew
	}
	return 15 * time.Minute
}

// IsSigned reports whether the request carries any SigV4 credentials.
func IsSigned(r *http.Request) bool {
	return strings.HasPrefix(r.Header.Get("Authorization"), algorithm) ||
		r.URL.Query().Get("X-Amz-Algorithm") == algorithm
}

type parsedAuth struct {
	accessKey     string
	date          string // yyyymmdd
	region        string
	service       string
	signedHeaders []string
	signature     string
	amzDate       time.Time
}

func (p parsedAuth) scope() string {
	return p.date + "/" + p.region + "/" + p.service + "/aws4_request"
}

// Verify authenticates r. It does not read the body; reading Result.Body
// completes payload verification.
func (v *Verifier) Verify(r *http.Request) (*Result, error) {
	if h := r.Header.Get("Authorization"); h != "" {
		if !strings.HasPrefix(h, algorithm+" ") {
			return nil, s3err.InvalidRequest.WithMessage("Only AWS Signature Version 4 is supported.")
		}
		return v.verifyHeader(r, h)
	}
	q := r.URL.Query()
	if q.Has("X-Amz-Algorithm") || q.Has("X-Amz-Signature") {
		return v.verifyQuery(r, q)
	}
	if q.Has("Signature") || q.Has("AWSAccessKeyId") {
		return nil, s3err.InvalidRequest.WithMessage("Only AWS Signature Version 4 is supported.")
	}
	return &Result{Anonymous: true, Body: r.Body, ContentLength: r.ContentLength}, nil
}

func parseCredential(s string) (ak, date, region, service string, ok bool) {
	parts := strings.Split(s, "/")
	if len(parts) != 5 || parts[4] != "aws4_request" {
		return "", "", "", "", false
	}
	return parts[0], parts[1], parts[2], parts[3], true
}

func (v *Verifier) verifyHeader(r *http.Request, h string) (*Result, error) {
	var p parsedAuth
	fields := strings.Split(strings.TrimPrefix(h, algorithm+" "), ",")
	var cred string
	for _, f := range fields {
		k, val, ok := strings.Cut(strings.TrimSpace(f), "=")
		if !ok {
			return nil, s3err.AuthorizationHeaderMalformed
		}
		switch k {
		case "Credential":
			cred = val
		case "SignedHeaders":
			p.signedHeaders = strings.Split(val, ";")
		case "Signature":
			p.signature = val
		}
	}
	var ok bool
	if p.accessKey, p.date, p.region, p.service, ok = parseCredential(cred); !ok || p.signature == "" || len(p.signedHeaders) == 0 {
		return nil, s3err.AuthorizationHeaderMalformed
	}
	amz := r.Header.Get("X-Amz-Date")
	if amz == "" {
		amz = r.Header.Get("Date")
	}
	t, err := time.Parse(timeFormat, amz)
	if err != nil {
		if t, err = http.ParseTime(amz); err != nil {
			return nil, s3err.AccessDenied.WithMessage("AWS authentication requires a valid Date or x-amz-date header")
		}
	}
	p.amzDate = t.UTC()
	if d := v.now().Sub(p.amzDate); d > v.skew() || d < -v.skew() {
		return nil, s3err.RequestTimeTooSkewed
	}
	payloadHash := r.Header.Get("X-Amz-Content-Sha256")
	if payloadHash == "" {
		return nil, s3err.MissingSecurityHeader.WithMessage("Missing required header for this request: x-amz-content-sha256")
	}
	creds, sigKey, err := v.check(r, p, r.URL.Query(), payloadHash)
	if err != nil {
		return nil, err
	}
	res := &Result{Creds: creds, Body: r.Body, ContentLength: r.ContentLength}
	switch payloadHash {
	case UnsignedPayload:
	case StreamingSigned, StreamingSignedTrailer, StreamingUnsignedTrailer:
		dl, err := strconv.ParseInt(r.Header.Get("X-Amz-Decoded-Content-Length"), 10, 64)
		if err != nil || dl < 0 {
			return nil, s3err.MissingContentLength
		}
		cr := &chunkedReader{
			r:         newLineReader(r.Body),
			closer:    r.Body,
			signed:    payloadHash != StreamingUnsignedTrailer,
			trailer:   payloadHash != StreamingSigned,
			key:       sigKey,
			amzDate:   p.amzDate.Format(timeFormat),
			scope:     p.scope(),
			prevSig:   p.signature,
			remaining: dl,
		}
		res.Body = cr
		res.ContentLength = dl
		res.Trailer = cr.Trailer
	default:
		want, err := hex.DecodeString(payloadHash)
		if err != nil || len(want) != sha256.Size {
			return nil, s3err.XAmzContentSHA256Mismatch.WithMessage("x-amz-content-sha256 must be UNSIGNED-PAYLOAD, a streaming value, or a valid sha256 value.")
		}
		res.Body = &hashReader{r: r.Body, h: sha256.New(), want: want}
	}
	return res, nil
}

func (v *Verifier) verifyQuery(r *http.Request, q url.Values) (*Result, error) {
	if q.Get("X-Amz-Algorithm") != algorithm {
		return nil, s3err.AuthorizationQueryParametersError.WithMessage("X-Amz-Algorithm only supports \"AWS4-HMAC-SHA256\"")
	}
	var p parsedAuth
	var ok bool
	if p.accessKey, p.date, p.region, p.service, ok = parseCredential(q.Get("X-Amz-Credential")); !ok {
		return nil, s3err.AuthorizationQueryParametersError
	}
	t, err := time.Parse(timeFormat, q.Get("X-Amz-Date"))
	if err != nil {
		return nil, s3err.AuthorizationQueryParametersError.WithMessage("X-Amz-Date must be in the ISO8601 Long Format \"yyyyMMdd'T'HHmmss'Z'\"")
	}
	p.amzDate = t.UTC()
	exp, err := strconv.Atoi(q.Get("X-Amz-Expires"))
	if err != nil || exp < 1 || time.Duration(exp)*time.Second > maxPresignExpiry {
		return nil, s3err.AuthorizationQueryParametersError.WithMessage("X-Amz-Expires must be between 1 and 604800 seconds")
	}
	now := v.now()
	if now.Before(p.amzDate.Add(-v.skew())) {
		return nil, s3err.AccessDenied.WithMessage("Request is not valid yet")
	}
	if now.After(p.amzDate.Add(time.Duration(exp) * time.Second)) {
		return nil, s3err.ExpiredToken
	}
	p.signedHeaders = strings.Split(q.Get("X-Amz-SignedHeaders"), ";")
	p.signature = q.Get("X-Amz-Signature")
	if p.signature == "" || len(p.signedHeaders) == 0 {
		return nil, s3err.AuthorizationQueryParametersError
	}
	payloadHash := UnsignedPayload
	if h := q.Get("X-Amz-Content-Sha256"); h != "" {
		payloadHash = h
	}
	cq := url.Values{}
	for k, vs := range q {
		if k != "X-Amz-Signature" {
			cq[k] = vs
		}
	}
	creds, _, err := v.check(r, p, cq, payloadHash)
	if err != nil {
		return nil, err
	}
	return &Result{Creds: creds, Presigned: true, Body: r.Body, ContentLength: r.ContentLength}, nil
}

// check rebuilds the canonical request and compares signatures.
func (v *Verifier) check(r *http.Request, p parsedAuth, query url.Values, payloadHash string) (Credentials, []byte, error) {
	if p.service != v.service() {
		return Credentials{}, nil, s3err.AuthorizationHeaderMalformed.WithMessage("The authorization header is malformed; incorrect service \"" + p.service + "\". This endpoint belongs to \"" + v.service() + "\".")
	}
	if p.date != p.amzDate.Format(dateFormat) {
		return Credentials{}, nil, s3err.AuthorizationHeaderMalformed.WithMessage("The authorization header is malformed; the credential date does not match the request date.")
	}
	var creds Credentials
	if token := sessionToken(r, query); token != "" {
		if v.Sessions == nil {
			return Credentials{}, nil, ErrInvalidToken
		}
		c, err := v.Sessions.Open(p.accessKey, token)
		if err != nil {
			return Credentials{}, nil, err
		}
		if c.Session != nil && !v.now().Before(c.Session.Expires) {
			return Credentials{}, nil, ErrExpiredToken
		}
		creds = c
	} else {
		c, ok := v.Creds.Lookup(p.accessKey)
		if !ok {
			return Credentials{}, nil, s3err.InvalidAccessKeyID
		}
		creds = c
	}
	hasHost := false
	for _, h := range p.signedHeaders {
		if h == "host" {
			hasHost = true
		}
	}
	if !hasHost {
		return Credentials{}, nil, s3err.AccessDenied.WithMessage("The host header must be signed.")
	}
	creq := canonicalRequest(r, query, p.signedHeaders, payloadHash)
	sts := stringToSign(p.amzDate.Format(timeFormat), p.scope(), creq)
	key := signingKey(creds.SecretKey, p.date, p.region, p.service)
	want := hex.EncodeToString(hmacSHA256(key, sts))
	if subtle.ConstantTimeCompare([]byte(want), []byte(p.signature)) != 1 {
		return Credentials{}, nil, s3err.SignatureDoesNotMatch
	}
	return creds, key, nil
}

// sessionToken returns the request's x-amz-security-token, from the
// headers or, for presigned URLs, the query.
func sessionToken(r *http.Request, query url.Values) string {
	if t := r.Header.Get("X-Amz-Security-Token"); t != "" {
		return t
	}
	return query.Get("X-Amz-Security-Token")
}

func canonicalRequest(r *http.Request, query url.Values, signed []string, payloadHash string) string {
	var b strings.Builder
	b.WriteString(r.Method)
	b.WriteByte('\n')
	b.WriteString(encodePath(r.URL.Path))
	b.WriteByte('\n')
	b.WriteString(canonicalQuery(query))
	b.WriteByte('\n')
	for _, h := range signed {
		b.WriteString(h)
		b.WriteByte(':')
		b.WriteString(headerValue(r, h))
		b.WriteByte('\n')
	}
	b.WriteByte('\n')
	b.WriteString(strings.Join(signed, ";"))
	b.WriteByte('\n')
	b.WriteString(payloadHash)
	return b.String()
}

func headerValue(r *http.Request, name string) string {
	switch name {
	case "host":
		return r.Host
	case "content-length":
		if v := r.Header.Get("Content-Length"); v != "" {
			return v
		}
		if r.ContentLength >= 0 {
			return strconv.FormatInt(r.ContentLength, 10)
		}
	case "transfer-encoding":
		return strings.Join(r.TransferEncoding, ",")
	}
	vals := r.Header.Values(name)
	out := make([]string, len(vals))
	for i, v := range vals {
		out[i] = strings.Join(strings.Fields(v), " ")
	}
	return strings.Join(out, ",")
}

func canonicalQuery(q url.Values) string {
	type kv struct{ k, v string }
	var pairs []kv
	for k, vs := range q {
		for _, v := range vs {
			pairs = append(pairs, kv{uriEncode(k, true), uriEncode(v, true)})
		}
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].k != pairs[j].k {
			return pairs[i].k < pairs[j].k
		}
		return pairs[i].v < pairs[j].v
	})
	parts := make([]string, len(pairs))
	for i, p := range pairs {
		parts[i] = p.k + "=" + p.v
	}
	return strings.Join(parts, "&")
}

func encodePath(p string) string {
	if p == "" {
		return "/"
	}
	return uriEncode(p, false)
}

// uriEncode implements the SigV4 UriEncode function.
func uriEncode(s string, encodeSlash bool) string {
	const hexChars = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case 'A' <= c && c <= 'Z', 'a' <= c && c <= 'z', '0' <= c && c <= '9',
			c == '-', c == '_', c == '.', c == '~':
			b.WriteByte(c)
		case c == '/' && !encodeSlash:
			b.WriteByte(c)
		default:
			b.WriteByte('%')
			b.WriteByte(hexChars[c>>4])
			b.WriteByte(hexChars[c&15])
		}
	}
	return b.String()
}

func stringToSign(amzDate, scope, creq string) string {
	h := sha256.Sum256([]byte(creq))
	return algorithm + "\n" + amzDate + "\n" + scope + "\n" + hex.EncodeToString(h[:])
}

func hmacSHA256(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(data))
	return m.Sum(nil)
}

func signingKey(secret, date, region, service string) []byte {
	k := hmacSHA256([]byte("AWS4"+secret), date)
	k = hmacSHA256(k, region)
	k = hmacSHA256(k, service)
	return hmacSHA256(k, "aws4_request")
}

// hashReader checks the body's SHA-256 at EOF.
type hashReader struct {
	r io.ReadCloser
	h interface {
		Write([]byte) (int, error)
		Sum([]byte) []byte
	}
	want []byte
}

func (h *hashReader) Read(p []byte) (int, error) {
	n, err := h.r.Read(p)
	h.h.Write(p[:n])
	if err == io.EOF {
		if !hmac.Equal(h.h.Sum(nil), h.want) {
			return n, s3err.XAmzContentSHA256Mismatch
		}
	}
	return n, err
}

func (h *hashReader) Close() error { return h.r.Close() }
