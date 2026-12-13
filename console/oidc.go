package console

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/gsoultan/gio/auth"
)

// Sign-in with OpenID Connect: the authorization code flow with PKCE.
// The state, nonce and code verifier travel in a short-lived signed
// cookie; the session cookie that results names the STS role the ID
// token was accepted for, and is turned back into that role's
// credentials on every request, so editing the STS config takes effect
// at once.

const (
	oidcCookie   = "gio_oidc"
	oidcPrefix   = "oidc:"
	oidcStateTTL = 10 * time.Minute
)

type oidcState struct {
	State    string `json:"s"`
	Nonce    string `json:"n"`
	Verifier string `json:"v"`
}

type oidcSession struct {
	Role    string `json:"r"`
	Subject string `json:"s"`
	Label   string `json:"l"`
}

func randomToken() string {
	b := make([]byte, 32)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func (h *Handler) oidcConfig(w http.ResponseWriter, r *http.Request) {
	out := map[string]any{"enabled": false}
	if h.STS != nil {
		if cl, prov := h.STS.ConsoleProvider(); cl != nil && prov != nil {
			name := cl.Name
			if name == "" {
				name = "single sign-on"
			}
			out = map[string]any{"enabled": true, "name": name}
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) oidcFail(w http.ResponseWriter, r *http.Request, msg string) {
	h.log().Warn("console OIDC sign-in failed", "reason", msg, "remote", r.RemoteAddr)
	http.Redirect(w, r, "/#sso-error="+url.QueryEscape(msg), http.StatusFound)
}

func (h *Handler) oidcLogin(w http.ResponseWriter, r *http.Request) {
	if h.STS == nil {
		writeJSONError(w, http.StatusNotFound, "single sign-on is not configured")
		return
	}
	cl, prov := h.STS.ConsoleProvider()
	if cl == nil || prov == nil {
		writeJSONError(w, http.StatusNotFound, "single sign-on is not configured")
		return
	}
	authorize, _, err := prov.Endpoints(r.Context())
	if err != nil {
		h.oidcFail(w, r, "The sign-in provider cannot be reached.")
		return
	}
	st := oidcState{State: randomToken(), Nonce: randomToken(), Verifier: randomToken()}
	raw, _ := json.Marshal(st)
	exp := time.Now().Add(oidcStateTTL)
	// Lax, so the cookie comes back on the provider's top-level redirect.
	http.SetCookie(w, &http.Cookie{Name: oidcCookie, Value: h.sign(base64.RawURLEncoding.EncodeToString(raw), exp),
		Path: "/api/oidc/", Expires: exp, HttpOnly: true, Secure: h.SecureCookies, SameSite: http.SameSiteLaxMode})
	sum := sha256.Sum256([]byte(st.Verifier))
	scopes := cl.Scopes
	if len(scopes) == 0 {
		scopes = []string{"openid", "email", "profile"}
	}
	if !slices.Contains(scopes, "openid") {
		scopes = append([]string{"openid"}, scopes...)
	}
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {cl.ClientID},
		"redirect_uri":          {cl.RedirectURL},
		"scope":                 {strings.Join(scopes, " ")},
		"state":                 {st.State},
		"nonce":                 {st.Nonce},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(sum[:])},
		"code_challenge_method": {"S256"},
	}
	sep := "?"
	if strings.Contains(authorize, "?") {
		sep = "&"
	}
	http.Redirect(w, r, authorize+sep+q.Encode(), http.StatusFound)
}

func (h *Handler) oidcCallback(w http.ResponseWriter, r *http.Request) {
	if h.STS == nil {
		writeJSONError(w, http.StatusNotFound, "single sign-on is not configured")
		return
	}
	cl, prov := h.STS.ConsoleProvider()
	if cl == nil || prov == nil {
		writeJSONError(w, http.StatusNotFound, "single sign-on is not configured")
		return
	}
	http.SetCookie(w, &http.Cookie{Name: oidcCookie, Value: "", Path: "/api/oidc/", MaxAge: -1,
		HttpOnly: true, Secure: h.SecureCookies, SameSite: http.SameSiteLaxMode})
	q := r.URL.Query()
	if e := q.Get("error"); e != "" {
		msg := "The sign-in provider refused: " + e
		if d := q.Get("error_description"); d != "" {
			msg += " (" + d + ")"
		}
		h.oidcFail(w, r, msg)
		return
	}
	ck, err := r.Cookie(oidcCookie)
	if err != nil {
		h.oidcFail(w, r, "The sign-in took too long or was started elsewhere. Try again.")
		return
	}
	payload, _, ok := h.verify(ck.Value)
	var st oidcState
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if !ok || err != nil || json.Unmarshal(raw, &st) != nil || st.State == "" ||
		subtle.ConstantTimeCompare([]byte(st.State), []byte(q.Get("state"))) != 1 {
		h.oidcFail(w, r, "The sign-in took too long or was started elsewhere. Try again.")
		return
	}
	idToken, err := h.exchangeCode(r.Context(), q.Get("code"), st.Verifier)
	if err != nil {
		h.oidcFail(w, r, "The sign-in provider did not issue a token: "+err.Error())
		return
	}
	claims, err := prov.Verify(r.Context(), idToken, time.Now())
	if err != nil {
		h.oidcFail(w, r, "The ID token is not valid: "+err.Error())
		return
	}
	if !slices.Contains(claims.Values("aud"), cl.ClientID) {
		h.oidcFail(w, r, "The ID token was issued for another client.")
		return
	}
	if subtle.ConstantTimeCompare([]byte(claims.String("nonce")), []byte(st.Nonce)) != 1 {
		h.oidcFail(w, r, "The ID token does not answer this sign-in.")
		return
	}
	role, _, err := h.STS.ConsoleRole(claims)
	if err != nil {
		h.oidcFail(w, r, "Your account is not allowed to use this console.")
		return
	}
	label := claims.String("email")
	if label == "" {
		label = claims.String("preferred_username")
	}
	if label == "" {
		label = claims.String("sub")
	}
	sess, _ := json.Marshal(oidcSession{Role: role.Name, Subject: claims.String("sub"), Label: label})
	ttl := h.SessionTTL
	if role.MaxSessionSeconds > 0 && time.Duration(role.MaxSessionSeconds)*time.Second < ttl {
		ttl = time.Duration(role.MaxSessionSeconds) * time.Second
	}
	exp := time.Now().Add(ttl)
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: h.sign(oidcPrefix+base64.RawURLEncoding.EncodeToString(sess), exp), Path: "/", Expires: exp,
		HttpOnly: true, Secure: h.SecureCookies, SameSite: http.SameSiteStrictMode,
	})
	h.log().Info("console OIDC sign-in", "issuer", prov.Issuer, "subject", claims.String("sub"), "role", role.Name)
	http.Redirect(w, r, "/", http.StatusFound)
}

// exchangeCode redeems an authorization code at the token endpoint and
// returns the ID token.
func (h *Handler) exchangeCode(ctx context.Context, code, verifier string) (string, error) {
	if code == "" {
		return "", errors.New("no authorization code")
	}
	cl, prov := h.STS.ConsoleProvider()
	_, tokenURL, err := prov.Endpoints(ctx)
	if err != nil {
		return "", err
	}
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {cl.RedirectURL},
		"code_verifier": {verifier},
	}
	if cl.ClientSecret == "" {
		form.Set("client_id", cl.ClientID)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if cl.ClientSecret != "" {
		req.SetBasicAuth(url.QueryEscape(cl.ClientID), url.QueryEscape(cl.ClientSecret))
	}
	resp, err := prov.HTTPClient().Do(req)
	if err != nil {
		return "", errors.New("the token endpoint cannot be reached")
	}
	defer resp.Body.Close()
	var out struct {
		IDToken string `json:"id_token"`
		Error   string `json:"error"`
		Desc    string `json:"error_description"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return "", errors.New("the token endpoint answered " + resp.Status)
	}
	if out.Error != "" {
		return "", errors.New(strings.TrimSpace(out.Error + " " + out.Desc))
	}
	if resp.StatusCode != http.StatusOK || out.IDToken == "" {
		return "", errors.New("the token endpoint answered " + resp.Status + " without an ID token")
	}
	return out.IDToken, nil
}

// oidcUser rebuilds the credentials of a console session signed in with
// OIDC.
func (h *Handler) oidcUser(ak string, exp time.Time) (auth.Credentials, bool) {
	if h.STS == nil {
		return auth.Credentials{}, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(ak, oidcPrefix))
	var s oidcSession
	if err != nil || json.Unmarshal(raw, &s) != nil {
		return auth.Credentials{}, false
	}
	return h.STS.ConsoleSession(s.Role, s.Subject, s.Label, exp)
}
