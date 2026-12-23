package console_test

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gsoultan/gio/auth"
	"github.com/gsoultan/gio/console"
	"github.com/gsoultan/gio/engine"
	"github.com/gsoultan/gio/meta"
	"github.com/gsoultan/gio/s3api"
	"github.com/gsoultan/gio/sts"
	"github.com/gsoultan/gio/users"
)

// idp is a minimal OpenID provider with the authorization code flow and
// PKCE. Its authorize endpoint signs in the user named by next at once.
type idp struct {
	srv  *httptest.Server
	key  *rsa.PrivateKey
	mu   sync.Mutex
	next map[string]any // claims of the next sign-in
	code map[string][2]string
}

func newIDP(t *testing.T) *idp {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p := &idp{key: key, code: map[string][2]string{}}
	enc := base64.RawURLEncoding
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]string{"issuer": p.srv.URL, "jwks_uri": p.srv.URL + "/keys",
			"authorization_endpoint": p.srv.URL + "/authorize", "token_endpoint": p.srv.URL + "/token"})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "kid": "k1", "use": "sig", "alg": "RS256",
			"n": enc.EncodeToString(key.N.Bytes()), "e": enc.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
		}}})
	})
	mux.HandleFunc("/authorize", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" || !strings.Contains(q.Get("scope"), "openid") {
			http.Error(w, "bad request", 400)
			return
		}
		p.mu.Lock()
		claims := map[string]any{}
		for k, v := range p.next {
			claims[k] = v
		}
		claims["iss"], claims["aud"], claims["nonce"] = p.srv.URL, q.Get("client_id"), q.Get("nonce")
		claims["exp"] = time.Now().Add(time.Hour).Unix()
		code := "code-" + q.Get("state")[:8]
		p.code[code] = [2]string{p.sign(claims), q.Get("code_challenge")}
		p.mu.Unlock()
		http.Redirect(w, r, q.Get("redirect_uri")+"?code="+code+"&state="+q.Get("state"), http.StatusFound)
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		id, secret, _ := r.BasicAuth()
		r.ParseForm()
		p.mu.Lock()
		c, ok := p.code[r.Form.Get("code")]
		delete(p.code, r.Form.Get("code"))
		p.mu.Unlock()
		sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
		if id != "console" || secret != "s3cret" || !ok || enc.EncodeToString(sum[:]) != c[1] || r.Form.Get("grant_type") != "authorization_code" {
			w.WriteHeader(400)
			json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant"})
			return
		}
		json.NewEncoder(w).Encode(map[string]string{"id_token": c[0], "token_type": "Bearer", "access_token": "x"})
	})
	p.srv = httptest.NewServer(mux)
	t.Cleanup(p.srv.Close)
	return p
}

func (p *idp) sign(claims map[string]any) string {
	enc := base64.RawURLEncoding
	hdr, _ := json.Marshal(map[string]string{"alg": "RS256", "kid": "k1", "typ": "JWT"})
	body, _ := json.Marshal(claims)
	signed := enc.EncodeToString(hdr) + "." + enc.EncodeToString(body)
	sum := sha256.Sum256([]byte(signed))
	sig, _ := rsa.SignPKCS1v15(rand.Reader, p.key, crypto.SHA256, sum[:])
	return signed + "." + enc.EncodeToString(sig)
}

func TestConsoleOIDC(t *testing.T) {
	p := newIDP(t)
	store, err := meta.OpenBolt(filepath.Join(t.TempDir(), "meta.db"), true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	keys := &users.Store{
		Root:      auth.Credentials{AccessKey: "ROOTKEY", SecretKey: "root-secret-key", Owner: "root"},
		Meta:      store,
		MasterKey: bytes.Repeat([]byte{1}, 32),
	}
	s3 := &s3api.Server{Engine: engine.NewMem(), Meta: store, Verifier: &auth.Verifier{Creds: keys}, MasterKey: keys.MasterKey}
	con := &console.Handler{S3: s3, Users: keys, Meta: store, Region: "us-east-1"}
	srv := httptest.NewServer(con)
	t.Cleanup(srv.Close)

	cfg := &sts.Config{
		Providers: []*sts.Provider{{Issuer: p.srv.URL}},
		Roles: []*sts.Role{
			{Name: "ops", Owner: "root", WebIdentity: &sts.WebTrust{Issuer: p.srv.URL, Audiences: []string{"console"},
				Claims: map[string][]string{"groups": {"ops"}}}},
			{Name: "readers", Owner: "root", WebIdentity: &sts.WebTrust{Issuer: p.srv.URL, Audiences: []string{"console"},
				Claims: map[string][]string{"email": {"*@example.com"}}},
				Policy: json.RawMessage(`{"Statement":[{"Effect":"Allow","Action":["s3:ListAllMyBuckets","s3:ListBucket","s3:GetObject"],"Resource":"*"}]}`)},
		},
		Console: &sts.ConsoleLogin{Issuer: p.srv.URL, ClientID: "console", ClientSecret: "s3cret",
			RedirectURL: srv.URL + "/api/oidc/callback", Roles: []string{"readers"}, AdminRoles: []string{"ops"}, Name: "Example"},
	}
	if err := cfg.Check(); err != nil {
		t.Fatal(err)
	}
	con.STS = &sts.Handler{Config: cfg}

	newClient := func() *client {
		jar, _ := cookiejar.New(nil)
		return &client{t: t, url: srv.URL, c: &http.Client{Jar: jar}}
	}
	signIn := func(c *client, claims map[string]any) *http.Response {
		p.mu.Lock()
		p.next = claims
		p.mu.Unlock()
		resp, _ := c.do("GET", "/api/oidc/login", "", nil)
		return resp
	}

	c := newClient()
	if _, body := c.do("GET", "/api/oidc", "", nil); !strings.Contains(body, `"enabled":true`) || !strings.Contains(body, "Example") {
		t.Fatalf("oidc config: %s", body)
	}

	// A reader: may list and read, not create buckets or manage keys.
	resp := signIn(c, map[string]any{"sub": "u1", "email": "ann@example.com"})
	if resp.StatusCode != 200 || resp.Request.URL.Path != "/" || resp.Request.URL.Fragment != "" {
		t.Fatalf("sign-in ended at %s (%d)", resp.Request.URL, resp.StatusCode)
	}
	_, body := c.do("GET", "/api/session", "", nil)
	if !strings.Contains(body, `"accessKey":"oidc:ann@example.com"`) || !strings.Contains(body, "role/readers") || !strings.Contains(body, `"admin":false`) {
		t.Fatalf("session: %s", body)
	}
	if r, b := c.do("PUT", "/api/s3/newbucket", "", nil); r.StatusCode != 403 {
		t.Fatalf("reader created a bucket: %d %s", r.StatusCode, b)
	}
	if r, _ := c.do("GET", "/api/s3/", "", nil); r.StatusCode != 200 {
		t.Fatalf("reader cannot list buckets: %d", r.StatusCode)
	}
	if r, _ := c.do("GET", "/api/users", "", nil); r.StatusCode != 403 {
		t.Fatalf("reader listed access keys: %d", r.StatusCode)
	}

	// An admin role.
	a := newClient()
	signIn(a, map[string]any{"sub": "u2", "email": "bo@corp.test", "groups": []string{"ops", "dev"}})
	if _, body := a.do("GET", "/api/session", "", nil); !strings.Contains(body, `"admin":true`) {
		t.Fatalf("admin session: %s", body)
	}
	if r, b := a.do("PUT", "/api/s3/newbucket", "", nil); r.StatusCode != 200 {
		t.Fatalf("admin cannot create a bucket: %d %s", r.StatusCode, b)
	}
	if r, _ := a.do("GET", "/api/users", "", nil); r.StatusCode != 200 {
		t.Fatalf("admin cannot list access keys: %d", r.StatusCode)
	}

	// Someone no role trusts.
	x := newClient()
	resp = signIn(x, map[string]any{"sub": "u3", "email": "eve@elsewhere.test"})
	if !strings.HasPrefix(resp.Request.URL.Fragment, "sso-error=") {
		t.Fatalf("stranger was let in: %s", resp.Request.URL)
	}
	if r, _ := x.do("GET", "/api/session", "", nil); r.StatusCode != 401 {
		t.Fatalf("stranger has a session: %d", r.StatusCode)
	}

	// A callback without the state cookie, or with the wrong state, fails.
	if r, _ := newClient().do("GET", "/api/oidc/callback?code=x&state=y", "", nil); !strings.HasPrefix(r.Request.URL.Fragment, "sso-error=") {
		t.Fatalf("callback without state: %s", r.Request.URL)
	}

	// Removing the role from the console ends its sessions.
	cfg.Console.Roles = nil
	if r, _ := c.do("GET", "/api/session", "", nil); r.StatusCode != 401 {
		t.Fatalf("session outlived its role: %d", r.StatusCode)
	}
}
