package sts

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strings"
	"time"

	"github.com/gsoultan/gio/auth"
)

// Session tokens are stateless: the token is the temporary credentials
// themselves, sealed with AES-256-GCM under a key derived from the server
// master key, with the access key as additional data. Every node of a
// cluster can open them, and nothing is stored. The flip side is that a
// token cannot be revoked before it expires.

const tokenPrefix = "gio1."

// AccessKeyPrefix starts every temporary access key, as ASIA does in AWS.
const AccessKeyPrefix = "GSIA"

// Issuer mints and opens session tokens.
type Issuer struct {
	key  []byte
	Now  func() time.Time
	aead cipher.AEAD
}

// NewIssuer returns an Issuer whose key is derived from masterKey.
func NewIssuer(masterKey []byte) *Issuer {
	m := hmac.New(sha256.New, masterKey)
	m.Write([]byte("gio sts session token v1"))
	key := m.Sum(nil)
	block, _ := aes.NewCipher(key)
	aead, _ := cipher.NewGCM(block)
	return &Issuer{key: key, aead: aead}
}

func (i *Issuer) now() time.Time {
	if i.Now != nil {
		return i.Now()
	}
	return time.Now()
}

type sealed struct {
	Secret      string    `json:"s"`
	Owner       string    `json:"o"`
	Expires     time.Time `json:"e"`
	Policies    []string  `json:"p,omitempty"`
	Role        string    `json:"r,omitempty"`
	AssumedRole string    `json:"a,omitempty"`
	Subject     string    `json:"u,omitempty"`
}

const keyAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567"

func randomString(n int, alphabet string) string {
	b := make([]byte, n)
	rand.Read(b)
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(b)
}

// Mint returns new temporary credentials with s, valid until s.Expires.
func (i *Issuer) Mint(owner string, s auth.Session) (auth.Credentials, string, error) {
	ak := AccessKeyPrefix + randomString(16, keyAlphabet)
	secret := randomString(40, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/")
	raw, err := json.Marshal(sealed{Secret: secret, Owner: owner, Expires: s.Expires.UTC(), Policies: s.Policies,
		Role: s.Role, AssumedRole: s.AssumedRole, Subject: s.Subject})
	if err != nil {
		return auth.Credentials{}, "", err
	}
	nonce := make([]byte, i.aead.NonceSize())
	rand.Read(nonce)
	ct := i.aead.Seal(nonce, nonce, raw, []byte(ak))
	token := tokenPrefix + base64.RawURLEncoding.EncodeToString(ct)
	sess := s
	return auth.Credentials{AccessKey: ak, SecretKey: secret, Owner: owner, Session: &sess}, token, nil
}

// Open implements auth.SessionOpener.
func (i *Issuer) Open(ak, token string) (auth.Credentials, error) {
	rest, ok := strings.CutPrefix(token, tokenPrefix)
	if !ok || !strings.HasPrefix(ak, AccessKeyPrefix) {
		return auth.Credentials{}, auth.ErrInvalidToken
	}
	ct, err := base64.RawURLEncoding.DecodeString(rest)
	if err != nil || len(ct) < i.aead.NonceSize() {
		return auth.Credentials{}, auth.ErrInvalidToken
	}
	n := i.aead.NonceSize()
	raw, err := i.aead.Open(nil, ct[:n], ct[n:], []byte(ak))
	if err != nil {
		return auth.Credentials{}, auth.ErrInvalidToken
	}
	var s sealed
	if err := json.Unmarshal(raw, &s); err != nil {
		return auth.Credentials{}, auth.ErrInvalidToken
	}
	if !i.now().Before(s.Expires) {
		return auth.Credentials{}, auth.ErrExpiredToken
	}
	return auth.Credentials{AccessKey: ak, SecretKey: s.Secret, Owner: s.Owner, Session: &auth.Session{
		Expires: s.Expires, Policies: s.Policies, Role: s.Role, AssumedRole: s.AssumedRole, Subject: s.Subject,
	}}, nil
}
