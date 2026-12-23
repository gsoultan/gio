package sts

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Provider verifies ID tokens from one OpenID Connect issuer. Keys come
// from the issuer's JWKS, found through its discovery document, and are
// cached; an unknown key id triggers a refresh, at most once a minute.
type Provider struct {
	// Issuer is the iss claim tokens must carry, such as
	// "https://accounts.google.com".
	Issuer string `json:"issuer"`
	// JWKSURL overrides discovery.
	JWKSURL string `json:"jwksUrl,omitempty"`

	client  *http.Client
	disc    *discovery
	mu      sync.Mutex
	keys    map[string]crypto.PublicKey
	fetched time.Time
}

// Claims are the verified claims of an ID token.
type Claims map[string]any

// String returns a string claim, or "".
func (c Claims) String(name string) string {
	s, _ := c[name].(string)
	return s
}

// Values returns a claim as a list of strings: a string claim gives one
// value, an array claim its string members.
func (c Claims) Values(name string) []string {
	switch v := c[name].(type) {
	case string:
		return []string{v}
	case []any:
		var out []string
		for _, x := range v {
			if s, ok := x.(string); ok {
				out = append(out, s)
			}
		}
		return out
	case bool:
		return []string{fmt.Sprint(v)}
	case float64:
		return []string{fmt.Sprint(v)}
	}
	return nil
}

var errBadToken = errors.New("the web identity token is not valid")

func b64(s string) ([]byte, error) {
	return base64.RawURLEncoding.DecodeString(strings.TrimRight(s, "="))
}

// Verify checks token's signature, issuer and lifetime, and returns its
// claims. Audience is checked by the caller.
func (p *Provider) Verify(ctx context.Context, token string, now time.Time) (Claims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, errBadToken
	}
	hb, err := b64(parts[0])
	if err != nil {
		return nil, errBadToken
	}
	var hdr struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if json.Unmarshal(hb, &hdr) != nil {
		return nil, errBadToken
	}
	sig, err := b64(parts[2])
	if err != nil {
		return nil, errBadToken
	}
	key, err := p.key(ctx, hdr.Kid)
	if err != nil {
		return nil, err
	}
	if err := verifySignature(hdr.Alg, key, []byte(parts[0]+"."+parts[1]), sig); err != nil {
		return nil, err
	}
	cb, err := b64(parts[1])
	if err != nil {
		return nil, errBadToken
	}
	var c Claims
	dec := json.NewDecoder(strings.NewReader(string(cb)))
	dec.UseNumber()
	if dec.Decode(&c) != nil {
		return nil, errBadToken
	}
	for k, v := range c {
		if n, ok := v.(json.Number); ok {
			f, _ := n.Float64()
			c[k] = f
		}
	}
	if c.String("iss") != p.Issuer {
		return nil, errors.New("the web identity token was issued by another provider")
	}
	const leeway = time.Minute
	exp, ok := c["exp"].(float64)
	if !ok || now.After(time.Unix(int64(exp), 0).Add(leeway)) {
		return nil, errors.New("the web identity token has expired")
	}
	if nbf, ok := c["nbf"].(float64); ok && now.Add(leeway).Before(time.Unix(int64(nbf), 0)) {
		return nil, errors.New("the web identity token is not valid yet")
	}
	if c.String("sub") == "" {
		return nil, errors.New("the web identity token has no subject")
	}
	return c, nil
}

func verifySignature(alg string, key crypto.PublicKey, signed, sig []byte) error {
	var h crypto.Hash
	switch alg {
	case "RS256", "ES256", "PS256":
		h = crypto.SHA256
	case "RS384", "ES384", "PS384":
		h = crypto.SHA384
	case "RS512", "ES512", "PS512":
		h = crypto.SHA512
	default:
		return fmt.Errorf("signature algorithm %q is not accepted", alg)
	}
	var digest []byte
	switch h {
	case crypto.SHA256:
		d := sha256.Sum256(signed)
		digest = d[:]
	case crypto.SHA384:
		d := sha512.Sum384(signed)
		digest = d[:]
	default:
		d := sha512.Sum512(signed)
		digest = d[:]
	}
	switch k := key.(type) {
	case *rsa.PublicKey:
		var err error
		switch alg[0] {
		case 'R':
			err = rsa.VerifyPKCS1v15(k, h, digest, sig)
		case 'P':
			err = rsa.VerifyPSS(k, h, digest, sig, nil)
		default:
			return errBadToken
		}
		if err != nil {
			return errBadToken
		}
	case *ecdsa.PublicKey:
		if alg[0] != 'E' {
			return errBadToken
		}
		n := (k.Curve.Params().BitSize + 7) / 8
		if len(sig) != 2*n {
			return errBadToken
		}
		r, s := new(big.Int).SetBytes(sig[:n]), new(big.Int).SetBytes(sig[n:])
		if !ecdsa.Verify(k, digest, r, s) {
			return errBadToken
		}
	default:
		return errBadToken
	}
	return nil
}

func (p *Provider) httpClient() *http.Client {
	if p.client != nil {
		return p.client
	}
	return &http.Client{Timeout: 10 * time.Second}
}

func (p *Provider) key(ctx context.Context, kid string) (crypto.PublicKey, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	pick := func() (crypto.PublicKey, bool) {
		if k, ok := p.keys[kid]; ok {
			return k, true
		}
		if kid == "" && len(p.keys) == 1 {
			for _, k := range p.keys {
				return k, true
			}
		}
		return nil, false
	}
	if k, ok := pick(); ok && time.Since(p.fetched) < time.Hour {
		return k, nil
	}
	if p.keys == nil || time.Since(p.fetched) > time.Minute {
		keys, err := p.fetchKeys(ctx)
		if err != nil {
			if k, ok := pick(); ok {
				return k, nil // keep serving the keys we have
			}
			return nil, fmt.Errorf("cannot fetch the keys of %s: %w", p.Issuer, err)
		}
		p.keys, p.fetched = keys, time.Now()
	}
	if k, ok := pick(); ok {
		return k, nil
	}
	return nil, errors.New("the web identity token is signed with an unknown key")
}

func (p *Provider) getJSON(ctx context.Context, url string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := p.httpClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s answered %s", url, resp.Status)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(v)
}

type discovery struct {
	Issuer                string `json:"issuer"`
	JWKSURI               string `json:"jwks_uri"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	fetched               time.Time
}

// discover fetches the issuer's discovery document, cached for an hour.
// The caller may hold p.mu, so the cache has its own lock.
func (p *Provider) discover(ctx context.Context) (*discovery, error) {
	discMu.Lock()
	d := p.disc
	discMu.Unlock()
	if d != nil && time.Since(d.fetched) < time.Hour {
		return d, nil
	}
	var nd discovery
	if err := p.getJSON(ctx, strings.TrimRight(p.Issuer, "/")+"/.well-known/openid-configuration", &nd); err != nil {
		if d != nil {
			return d, nil
		}
		return nil, err
	}
	if nd.Issuer != p.Issuer {
		return nil, errors.New("the discovery document does not match the issuer")
	}
	nd.fetched = time.Now()
	discMu.Lock()
	p.disc = &nd
	discMu.Unlock()
	return &nd, nil
}

var discMu sync.Mutex

// Endpoints returns the provider's authorization and token endpoints,
// from its discovery document.
func (p *Provider) Endpoints(ctx context.Context) (authorize, token string, err error) {
	d, err := p.discover(ctx)
	if err != nil {
		return "", "", fmt.Errorf("cannot fetch the discovery document of %s: %w", p.Issuer, err)
	}
	if d.AuthorizationEndpoint == "" || d.TokenEndpoint == "" {
		return "", "", fmt.Errorf("%s does not publish authorization and token endpoints", p.Issuer)
	}
	return d.AuthorizationEndpoint, d.TokenEndpoint, nil
}

// HTTPClient is the client used to reach the provider.
func (p *Provider) HTTPClient() *http.Client { return p.httpClient() }

func (p *Provider) fetchKeys(ctx context.Context) (map[string]crypto.PublicKey, error) {
	url := p.JWKSURL
	if url == "" {
		disc, err := p.discover(ctx)
		if err != nil {
			return nil, err
		}
		if disc.JWKSURI == "" {
			return nil, errors.New("the discovery document has no jwks_uri")
		}
		url = disc.JWKSURI
	}
	var set struct {
		Keys []struct {
			Kty string `json:"kty"`
			Kid string `json:"kid"`
			Use string `json:"use"`
			N   string `json:"n"`
			E   string `json:"e"`
			Crv string `json:"crv"`
			X   string `json:"x"`
			Y   string `json:"y"`
		} `json:"keys"`
	}
	if err := p.getJSON(ctx, url, &set); err != nil {
		return nil, err
	}
	keys := map[string]crypto.PublicKey{}
	for _, k := range set.Keys {
		if k.Use != "" && k.Use != "sig" {
			continue
		}
		switch k.Kty {
		case "RSA":
			n, err1 := b64(k.N)
			e, err2 := b64(k.E)
			if err1 != nil || err2 != nil || len(e) > 4 {
				continue
			}
			pk := &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}
			if pk.N.BitLen() < 2048 {
				continue
			}
			keys[k.Kid] = pk
		case "EC":
			var curve elliptic.Curve
			switch k.Crv {
			case "P-256":
				curve = elliptic.P256()
			case "P-384":
				curve = elliptic.P384()
			case "P-521":
				curve = elliptic.P521()
			default:
				continue
			}
			x, err1 := b64(k.X)
			y, err2 := b64(k.Y)
			if err1 != nil || err2 != nil {
				continue
			}
			pk := &ecdsa.PublicKey{Curve: curve, X: new(big.Int).SetBytes(x), Y: new(big.Int).SetBytes(y)}
			if !curve.IsOnCurve(pk.X, pk.Y) {
				continue
			}
			keys[k.Kid] = pk
		}
	}
	if len(keys) == 0 {
		return nil, errors.New("the provider publishes no usable signing keys")
	}
	return keys, nil
}
