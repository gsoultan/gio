// Package sts implements the parts of the AWS Security Token Service that
// object storage clients use: AssumeRole, AssumeRoleWithWebIdentity (OIDC
// login) and GetCallerIdentity. It issues temporary credentials that the
// S3 API accepts with x-amz-security-token.
package sts

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gsoultan/gio/auth"
	"github.com/gsoultan/gio/policy"
	"github.com/gsoultan/gio/s3err"
)

// Config is the STS configuration file: OIDC providers and roles.
type Config struct {
	Providers []*Provider `json:"providers,omitempty"`
	Roles     []*Role     `json:"roles,omitempty"`
	// Console lets people sign in to the admin console with an OIDC
	// provider, as one of the listed roles.
	Console *ConsoleLogin `json:"console,omitempty"`
}

// ConsoleLogin configures OIDC sign-in to the admin console with the
// authorization code flow and PKCE. The ID token the provider returns
// must satisfy the webIdentity trust of one of Roles; the console session
// then acts as that role, as AssumeRoleWithWebIdentity would.
type ConsoleLogin struct {
	// Issuer names one of the configured providers.
	Issuer string `json:"issuer"`
	// ClientID and ClientSecret are the console's OIDC client. The client
	// id must be among the roles' accepted audiences. Public clients
	// leave the secret empty.
	ClientID     string `json:"clientId"`
	ClientSecret string `json:"clientSecret,omitempty"`
	// RedirectURL is the console's callback, such as
	// https://gio.example.com:9001/api/oidc/callback; register it with
	// the provider.
	RedirectURL string `json:"redirectUrl"`
	// Scopes default to openid, email and profile.
	Scopes []string `json:"scopes,omitempty"`
	// Roles are tried in order; the first whose trust the token
	// satisfies is used.
	Roles []string `json:"roles"`
	// AdminRoles are roles whose console sessions may manage access keys.
	AdminRoles []string `json:"adminRoles,omitempty"`
	// Name is shown on the sign-in button, such as "Google".
	Name string `json:"name,omitempty"`
}

// Role is an identity that callers can take on for a while.
type Role struct {
	Name string `json:"name"`
	// Owner is the account the role acts as: buckets it creates belong to
	// it, and it has the owner's rights on the owner's buckets, as far as
	// Policy allows.
	Owner string `json:"owner"`
	// Policy is an identity policy limiting what the role can do. Without
	// one, the role can do anything its owner can.
	Policy json.RawMessage `json:"policy,omitempty"`
	// Users can assume the role with AssumeRole: access keys or account
	// names, or "*" for any user with long-term keys.
	Users []string `json:"users,omitempty"`
	// WebIdentity lets holders of an OIDC ID token assume the role with
	// AssumeRoleWithWebIdentity.
	WebIdentity *WebTrust `json:"webIdentity,omitempty"`
	// MaxSessionSeconds caps session length; default one hour.
	MaxSessionSeconds int `json:"maxSessionSeconds,omitempty"`
}

// WebTrust says which ID tokens a role trusts.
type WebTrust struct {
	// Issuer names one of the configured providers.
	Issuer string `json:"issuer"`
	// Audiences lists accepted aud values, usually the OIDC client id.
	Audiences []string `json:"audiences"`
	// Claims the token must carry: each claim must have one of the listed
	// values ('*' and '?' wildcards allowed). An array claim, such as
	// groups, matches if any member does.
	Claims map[string][]string `json:"claims,omitempty"`
}

// ARN returns the role's ARN.
func (r *Role) ARN() string { return "arn:gio:iam::" + r.Owner + ":role/" + r.Name }

// SelfRole is the reserved role name AssumeRole uses for temporary
// credentials of the caller itself, optionally narrowed by a session
// policy: any role ARN ending in ":role/self".
const SelfRole = "self"

// LoadConfig reads and checks an STS configuration file.
func LoadConfig(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var c Config
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("sts config %s: %w", path, err)
	}
	if err := c.Check(); err != nil {
		return nil, fmt.Errorf("sts config %s: %w", path, err)
	}
	return &c, nil
}

// Check validates the configuration.
func (c *Config) Check() error {
	issuers := map[string]bool{}
	for _, p := range c.Providers {
		u, err := url.Parse(p.Issuer)
		if err != nil || u.Scheme != "https" && u.Hostname() != "localhost" && u.Hostname() != "127.0.0.1" {
			return fmt.Errorf("provider issuer %q must be an https URL", p.Issuer)
		}
		issuers[p.Issuer] = true
	}
	names := map[string]bool{}
	for _, r := range c.Roles {
		if !roleName.MatchString(r.Name) || r.Name == SelfRole {
			return fmt.Errorf("role name %q is not valid", r.Name)
		}
		if names[r.Name] {
			return fmt.Errorf("role %q is listed twice", r.Name)
		}
		names[r.Name] = true
		if r.Owner == "" {
			return fmt.Errorf("role %q needs an owner", r.Name)
		}
		if len(r.Policy) > 0 {
			if _, err := policy.ParseIdentity(r.Policy); err != nil {
				return fmt.Errorf("role %q policy: %w", r.Name, err)
			}
		}
		if w := r.WebIdentity; w != nil {
			if !issuers[w.Issuer] {
				return fmt.Errorf("role %q trusts issuer %q, which is not a configured provider", r.Name, w.Issuer)
			}
			if len(w.Audiences) == 0 {
				return fmt.Errorf("role %q must list the audiences it accepts", r.Name)
			}
		}
		if len(r.Users) == 0 && r.WebIdentity == nil {
			return fmt.Errorf("role %q trusts nobody: give it users or webIdentity", r.Name)
		}
		if r.MaxSessionSeconds != 0 && (r.MaxSessionSeconds < minDuration || r.MaxSessionSeconds > maxDuration) {
			return fmt.Errorf("role %q maxSessionSeconds must be between %d and %d", r.Name, minDuration, maxDuration)
		}
	}
	if cl := c.Console; cl != nil {
		if !issuers[cl.Issuer] {
			return fmt.Errorf("console issuer %q is not a configured provider", cl.Issuer)
		}
		if cl.ClientID == "" {
			return errors.New("console needs a clientId")
		}
		u, err := url.Parse(cl.RedirectURL)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return errors.New("console redirectUrl must be the console's http(s) callback URL")
		}
		if len(cl.Roles) == 0 {
			return errors.New("console needs at least one role")
		}
		for _, name := range append(append([]string{}, cl.Roles...), cl.AdminRoles...) {
			r := c.role(name)
			if r == nil {
				return fmt.Errorf("console role %q is not defined", name)
			}
			if r.WebIdentity == nil || r.WebIdentity.Issuer != cl.Issuer || !slices.Contains(r.WebIdentity.Audiences, cl.ClientID) {
				return fmt.Errorf("console role %q must trust issuer %q with audience %q", name, cl.Issuer, cl.ClientID)
			}
		}
	}
	return nil
}

func (c *Config) role(name string) *Role {
	for _, r := range c.Roles {
		if r.Name == name {
			return r
		}
	}
	return nil
}

var (
	roleName    = regexp.MustCompile(`^[\w+=,.@-]{1,64}$`)
	sessionName = regexp.MustCompile(`^[\w+=,.@-]{2,64}$`)
)

const (
	minDuration     = 900
	maxDuration     = 43200
	defaultDuration = 3600
	stsXmlns        = "https://sts.amazonaws.com/doc/2011-06-15/"
	maxPolicySize   = 16 << 10
)

// Handler serves STS requests.
type Handler struct {
	// Verifier checks signed requests; its Service must be "sts".
	Verifier *auth.Verifier
	Issuer   *Issuer
	Config   *Config
	Logger   *slog.Logger
	Now      func() time.Time
}

func (h *Handler) now() time.Time {
	if h.Now != nil {
		return h.Now().UTC()
	}
	return time.Now().UTC()
}

func (h *Handler) log() *slog.Logger {
	if h.Logger != nil {
		return h.Logger
	}
	return slog.Default()
}

// IsRequest reports whether r is an STS call rather than an S3 one: a
// query or form POST to "/" with an Action.
func IsRequest(r *http.Request) bool {
	if r.URL.Path != "/" {
		return false
	}
	if r.Method == http.MethodPost && strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
		return true
	}
	return r.URL.Query().Get("Action") != "" && r.URL.Query().Get("Version") != ""
}

// Error is an STS error.
type Error struct {
	Status  int
	Code    string
	Message string
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

func stsErr(status int, code, msg string) *Error { return &Error{status, code, msg} }

var (
	errAccessDenied = func(msg string) *Error { return stsErr(http.StatusForbidden, "AccessDenied", msg) }
	errValidation   = func(msg string) *Error { return stsErr(http.StatusBadRequest, "ValidationError", msg) }
	errMissing      = func(p string) *Error {
		return stsErr(http.StatusBadRequest, "MissingParameter", "The request must contain the parameter "+p)
	}
)

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	reqID := randomString(16, "0123456789ABCDEF")
	body, err := io.ReadAll(io.LimitReader(r.Body, 128<<10))
	if err != nil {
		h.writeError(w, reqID, stsErr(http.StatusBadRequest, "InvalidRequest", "cannot read the request body"))
		return
	}
	sum := sha256.Sum256(body)
	if r.Header.Get("X-Amz-Content-Sha256") == "" {
		// STS clients do not send it; the verifier wants it.
		r.Header.Set("X-Amz-Content-Sha256", hex.EncodeToString(sum[:]))
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	params := r.URL.Query()
	if r.Method == http.MethodPost {
		form, err := url.ParseQuery(string(body))
		if err != nil {
			h.writeError(w, reqID, errValidation("the request body is not a valid form"))
			return
		}
		for k, v := range form {
			params[k] = v
		}
	}
	var res any
	switch params.Get("Action") {
	case "AssumeRole":
		res, err = h.assumeRole(r, params)
	case "AssumeRoleWithWebIdentity":
		res, err = h.assumeRoleWithWebIdentity(r.Context(), params)
	case "GetCallerIdentity":
		res, err = h.getCallerIdentity(r)
	default:
		err = stsErr(http.StatusBadRequest, "InvalidAction", "Could not find operation "+params.Get("Action")+" for version 2011-06-15")
	}
	if err != nil {
		h.writeError(w, reqID, err)
		return
	}
	w.Header().Set("Content-Type", "text/xml")
	w.Header().Set("X-Amzn-Requestid", reqID)
	w.WriteHeader(http.StatusOK)
	io.WriteString(w, xml.Header)
	enc := xml.NewEncoder(w)
	enc.Encode(withRequestID(res, reqID))
}

func (h *Handler) writeError(w http.ResponseWriter, reqID string, err error) {
	var e *Error
	if !errors.As(err, &e) {
		var se *s3err.Error
		if errors.As(err, &se) {
			code := se.Code
			if code == "InvalidAccessKeyId" {
				code = "InvalidClientTokenId"
			}
			e = stsErr(se.Status, code, se.Message)
		} else {
			h.log().Error("sts request failed", "err", err)
			e = stsErr(http.StatusInternalServerError, "InternalFailure", "The request processing has failed because of an unknown error.")
		}
	}
	w.Header().Set("Content-Type", "text/xml")
	w.Header().Set("X-Amzn-Requestid", reqID)
	w.WriteHeader(e.Status)
	io.WriteString(w, xml.Header)
	kind := "Sender"
	if e.Status >= 500 {
		kind = "Receiver"
	}
	xml.NewEncoder(w).Encode(struct {
		XMLName   xml.Name `xml:"ErrorResponse"`
		Xmlns     string   `xml:"xmlns,attr"`
		Type      string   `xml:"Error>Type"`
		Code      string   `xml:"Error>Code"`
		Message   string   `xml:"Error>Message"`
		RequestID string   `xml:"RequestId"`
	}{Xmlns: stsXmlns, Type: kind, Code: e.Code, Message: e.Message, RequestID: reqID})
}

type credentialsXML struct {
	AccessKeyID     string `xml:"AccessKeyId"`
	SecretAccessKey string `xml:"SecretAccessKey"`
	SessionToken    string `xml:"SessionToken"`
	Expiration      string `xml:"Expiration"`
}

type assumedRoleUserXML struct {
	Arn           string `xml:"Arn"`
	AssumedRoleID string `xml:"AssumedRoleId"`
}

type assumeRoleResponse struct {
	XMLName         xml.Name           `xml:"AssumeRoleResponse"`
	Xmlns           string             `xml:"xmlns,attr"`
	Credentials     credentialsXML     `xml:"AssumeRoleResult>Credentials"`
	AssumedRoleUser assumedRoleUserXML `xml:"AssumeRoleResult>AssumedRoleUser"`
	RequestID       string             `xml:"ResponseMetadata>RequestId"`
}

type webIdentityResponse struct {
	XMLName                     xml.Name           `xml:"AssumeRoleWithWebIdentityResponse"`
	Xmlns                       string             `xml:"xmlns,attr"`
	Credentials                 credentialsXML     `xml:"AssumeRoleWithWebIdentityResult>Credentials"`
	SubjectFromWebIdentityToken string             `xml:"AssumeRoleWithWebIdentityResult>SubjectFromWebIdentityToken"`
	AssumedRoleUser             assumedRoleUserXML `xml:"AssumeRoleWithWebIdentityResult>AssumedRoleUser"`
	Provider                    string             `xml:"AssumeRoleWithWebIdentityResult>Provider"`
	Audience                    string             `xml:"AssumeRoleWithWebIdentityResult>Audience"`
	RequestID                   string             `xml:"ResponseMetadata>RequestId"`
}

type callerIdentityResponse struct {
	XMLName   xml.Name `xml:"GetCallerIdentityResponse"`
	Xmlns     string   `xml:"xmlns,attr"`
	Arn       string   `xml:"GetCallerIdentityResult>Arn"`
	UserID    string   `xml:"GetCallerIdentityResult>UserId"`
	Account   string   `xml:"GetCallerIdentityResult>Account"`
	RequestID string   `xml:"ResponseMetadata>RequestId"`
}

func withRequestID(v any, id string) any {
	switch r := v.(type) {
	case *assumeRoleResponse:
		r.Xmlns, r.RequestID = stsXmlns, id
	case *webIdentityResponse:
		r.Xmlns, r.RequestID = stsXmlns, id
	case *callerIdentityResponse:
		r.Xmlns, r.RequestID = stsXmlns, id
	}
	return v
}

// findRole resolves a role ARN: any ARN ending in ":role/<name>".
func (h *Handler) findRole(arn string) (*Role, bool) {
	_, name, ok := strings.Cut(arn, ":role/")
	if !ok || !strings.HasPrefix(arn, "arn:") {
		return nil, false
	}
	if name == SelfRole {
		return nil, true
	}
	if h.Config != nil {
		for _, r := range h.Config.Roles {
			if r.Name == name {
				return r, true
			}
		}
	}
	return nil, false
}

// common checks the parameters both AssumeRole calls share.
func (h *Handler) common(p url.Values) (session string, dur time.Duration, sessionPolicy string, err error) {
	if p.Get("RoleArn") == "" {
		return "", 0, "", errMissing("RoleArn")
	}
	session = p.Get("RoleSessionName")
	if session == "" {
		return "", 0, "", errMissing("RoleSessionName")
	}
	if !sessionName.MatchString(session) {
		return "", 0, "", errValidation("1 validation error detected: Value at 'roleSessionName' failed to satisfy constraint: Member must satisfy regular expression pattern: [\\w+=,.@-]*")
	}
	secs := defaultDuration
	if v := p.Get("DurationSeconds"); v != "" {
		if secs, err = strconv.Atoi(v); err != nil || secs < minDuration || secs > maxDuration {
			return "", 0, "", errValidation("1 validation error detected: Value at 'durationSeconds' failed to satisfy constraint: Member must have value between 900 and 43200")
		}
	}
	if sessionPolicy = p.Get("Policy"); sessionPolicy != "" {
		if len(sessionPolicy) > maxPolicySize {
			return "", 0, "", stsErr(http.StatusBadRequest, "PackedPolicyTooLarge", "The session policy is too large.")
		}
		if _, err := policy.ParseIdentity([]byte(sessionPolicy)); err != nil {
			return "", 0, "", stsErr(http.StatusBadRequest, "MalformedPolicyDocument", err.Error())
		}
	}
	return session, time.Duration(secs) * time.Second, sessionPolicy, nil
}

func capDuration(r *Role, d time.Duration) (time.Duration, error) {
	max := time.Duration(defaultDuration) * time.Second
	if r != nil && r.MaxSessionSeconds > 0 {
		max = time.Duration(r.MaxSessionSeconds) * time.Second
	}
	if r == nil {
		max = maxDuration * time.Second
	}
	if d > max {
		return 0, errValidation(fmt.Sprintf("The requested DurationSeconds exceeds the MaxSessionDuration set for this role (%d).", int(max.Seconds())))
	}
	return d, nil
}

func (h *Handler) mint(owner string, sess auth.Session) (credentialsXML, error) {
	c, token, err := h.Issuer.Mint(owner, sess)
	if err != nil {
		return credentialsXML{}, err
	}
	return credentialsXML{AccessKeyID: c.AccessKey, SecretAccessKey: c.SecretKey, SessionToken: token,
		Expiration: sess.Expires.UTC().Format("2006-01-02T15:04:05Z")}, nil
}

func (h *Handler) assumeRole(r *http.Request, p url.Values) (any, error) {
	res, err := h.Verifier.Verify(r)
	if err != nil {
		return nil, err
	}
	if res.Anonymous {
		return nil, stsErr(http.StatusForbidden, "MissingAuthenticationToken", "Request is missing Authentication Token")
	}
	if _, err := io.Copy(io.Discard, res.Body); err != nil {
		return nil, err
	}
	caller := res.Creds
	if caller.Session != nil {
		return nil, errAccessDenied("Temporary credentials cannot assume roles; use long-term access keys.")
	}
	session, dur, sessionPolicy, err := h.common(p)
	if err != nil {
		return nil, err
	}
	role, ok := h.findRole(p.Get("RoleArn"))
	if !ok {
		return nil, errAccessDenied("User: " + caller.AccessKey + " is not authorized to perform: sts:AssumeRole on resource: " + p.Get("RoleArn"))
	}
	if dur, err = capDuration(role, dur); err != nil {
		return nil, err
	}
	sess := auth.Session{Expires: h.now().Add(dur)}
	owner := caller.Owner
	name := SelfRole
	if role != nil {
		trusted := false
		for _, u := range role.Users {
			if u == "*" || u == caller.AccessKey || u == caller.Owner {
				trusted = true
			}
		}
		if !trusted {
			return nil, errAccessDenied("User: " + caller.AccessKey + " is not authorized to perform: sts:AssumeRole on resource: " + role.ARN())
		}
		owner, name = role.Owner, role.Name
		sess.Role = role.ARN()
		if len(role.Policy) > 0 {
			sess.Policies = append(sess.Policies, string(role.Policy))
		}
	} else {
		sess.Role = "arn:gio:iam::" + owner + ":role/" + SelfRole
	}
	if sessionPolicy != "" {
		sess.Policies = append(sess.Policies, sessionPolicy)
	}
	sess.AssumedRole = "arn:gio:sts::" + owner + ":assumed-role/" + name + "/" + session
	creds, err := h.mint(owner, sess)
	if err != nil {
		return nil, err
	}
	h.log().Info("sts: AssumeRole", "caller", caller.AccessKey, "role", sess.Role, "session", session, "expires", sess.Expires)
	return &assumeRoleResponse{Credentials: creds,
		AssumedRoleUser: assumedRoleUserXML{Arn: sess.AssumedRole, AssumedRoleID: creds.AccessKeyID + ":" + session}}, nil
}

func (h *Handler) provider(issuer string) *Provider {
	if h.Config == nil {
		return nil
	}
	for _, p := range h.Config.Providers {
		if p.Issuer == issuer {
			return p
		}
	}
	return nil
}

func (h *Handler) assumeRoleWithWebIdentity(ctx context.Context, p url.Values) (any, error) {
	session, dur, sessionPolicy, err := h.common(p)
	if err != nil {
		return nil, err
	}
	token := p.Get("WebIdentityToken")
	if token == "" {
		return nil, errMissing("WebIdentityToken")
	}
	role, ok := h.findRole(p.Get("RoleArn"))
	if !ok || role == nil || role.WebIdentity == nil {
		return nil, errAccessDenied("Not authorized to perform sts:AssumeRoleWithWebIdentity")
	}
	claims, audience, prov, err := h.trustWeb(ctx, role, token)
	if err != nil {
		return nil, err
	}
	if dur, err = capDuration(role, dur); err != nil {
		return nil, err
	}
	sess := auth.Session{Expires: h.now().Add(dur), Role: role.ARN(), Subject: claims.String("sub"),
		AssumedRole: "arn:gio:sts::" + role.Owner + ":assumed-role/" + role.Name + "/" + session}
	if len(role.Policy) > 0 {
		sess.Policies = append(sess.Policies, string(role.Policy))
	}
	if sessionPolicy != "" {
		sess.Policies = append(sess.Policies, sessionPolicy)
	}
	creds, err := h.mint(role.Owner, sess)
	if err != nil {
		return nil, err
	}
	h.log().Info("sts: AssumeRoleWithWebIdentity", "issuer", prov.Issuer, "subject", sess.Subject, "role", sess.Role, "expires", sess.Expires)
	return &webIdentityResponse{Credentials: creds, SubjectFromWebIdentityToken: sess.Subject,
		AssumedRoleUser: assumedRoleUserXML{Arn: sess.AssumedRole, AssumedRoleID: creds.AccessKeyID + ":" + session},
		Provider:        prov.Issuer, Audience: audience}, nil
}

// trustWeb verifies an ID token and checks it against role's web
// identity trust.
func (h *Handler) trustWeb(ctx context.Context, role *Role, token string) (Claims, string, *Provider, error) {
	trust := role.WebIdentity
	prov := h.provider(trust.Issuer)
	if prov == nil {
		return nil, "", nil, errAccessDenied("Not authorized to perform sts:AssumeRoleWithWebIdentity")
	}
	claims, err := prov.Verify(ctx, token, h.now())
	if err != nil {
		code := "InvalidIdentityToken"
		if strings.Contains(err.Error(), "expired") {
			code = "ExpiredTokenException"
		} else if strings.Contains(err.Error(), "cannot fetch") {
			code = "IDPCommunicationError"
		}
		return nil, "", nil, stsErr(http.StatusBadRequest, code, err.Error())
	}
	audience := ""
	for _, a := range claims.Values("aud") {
		for _, want := range trust.Audiences {
			if a == want {
				audience = a
			}
		}
	}
	if audience == "" {
		return nil, "", nil, stsErr(http.StatusBadRequest, "InvalidIdentityToken", "Incorrect token audience")
	}
	if err := matchClaims(trust, claims); err != nil {
		return nil, "", nil, err
	}
	return claims, audience, prov, nil
}

func matchClaims(trust *WebTrust, claims Claims) error {
	for claim, allowed := range trust.Claims {
		match := false
		for _, have := range claims.Values(claim) {
			for _, want := range allowed {
				if policy.Match(want, have) {
					match = true
				}
			}
		}
		if !match {
			return errAccessDenied("Not authorized to perform sts:AssumeRoleWithWebIdentity: claim " + claim + " does not match the role's trust")
		}
	}
	return nil
}

// ConsoleProvider returns the provider console sign-in uses, or nil.
func (h *Handler) ConsoleProvider() (*ConsoleLogin, *Provider) {
	if h.Config == nil || h.Config.Console == nil {
		return nil, nil
	}
	return h.Config.Console, h.provider(h.Config.Console.Issuer)
}

// ConsoleRole picks the first console role whose trust verified claims
// satisfy. The token's signature, issuer, lifetime and audience must
// already be checked.
func (h *Handler) ConsoleRole(claims Claims) (*Role, bool, error) {
	cl, _ := h.ConsoleProvider()
	if cl == nil {
		return nil, false, errors.New("console sign-in with OIDC is not configured")
	}
	try := func(names []string) *Role {
		for _, name := range names {
			if r := h.Config.role(name); r != nil && r.WebIdentity != nil && matchClaims(r.WebIdentity, claims) == nil {
				return r
			}
		}
		return nil
	}
	if r := try(cl.AdminRoles); r != nil {
		return r, true, nil
	}
	if r := try(cl.Roles); r != nil {
		return r, false, nil
	}
	return nil, false, errors.New("your account is not allowed to use this console")
}

// ConsoleSession rebuilds the credentials of a console session as role,
// for subject, until expires. It fails once the role is gone.
func (h *Handler) ConsoleSession(roleName, subject, label string, expires time.Time) (auth.Credentials, bool) {
	cl, _ := h.ConsoleProvider()
	if cl == nil || (!slices.Contains(cl.Roles, roleName) && !slices.Contains(cl.AdminRoles, roleName)) {
		return auth.Credentials{}, false
	}
	r := h.Config.role(roleName)
	if r == nil {
		return auth.Credentials{}, false
	}
	sess := &auth.Session{Expires: expires, Role: r.ARN(), Subject: subject,
		AssumedRole: "arn:gio:sts::" + r.Owner + ":assumed-role/" + r.Name + "/" + label}
	if len(r.Policy) > 0 {
		sess.Policies = []string{string(r.Policy)}
	}
	return auth.Credentials{AccessKey: "oidc:" + label, Owner: r.Owner, Admin: slices.Contains(cl.AdminRoles, roleName), Session: sess}, true
}

func (h *Handler) getCallerIdentity(r *http.Request) (any, error) {
	res, err := h.Verifier.Verify(r)
	if err != nil {
		return nil, err
	}
	if res.Anonymous {
		return nil, stsErr(http.StatusForbidden, "MissingAuthenticationToken", "Request is missing Authentication Token")
	}
	if _, err := io.Copy(io.Discard, res.Body); err != nil {
		return nil, err
	}
	c := res.Creds
	out := &callerIdentityResponse{Account: c.Owner, UserID: c.AccessKey,
		Arn: "arn:aws:iam::" + c.Owner + ":user/" + c.AccessKey}
	if c.Session != nil {
		out.Arn = c.Session.AssumedRole
	}
	return out, nil
}
