// Package users resolves access keys to credentials. The root key and any
// keys from a users file are fixed at startup; keys created in the admin
// console live in the metadata store with their secrets sealed under the
// server master key.
package users

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/gsoultan/gio/auth"
	"github.com/gsoultan/gio/meta"
	"github.com/gsoultan/gio/sse"
)

// Errors returned by Store.
var (
	ErrFixed    = errors.New("users: this key comes from the server configuration and cannot be changed here")
	ErrNotFound = errors.New("users: no such access key")
)

// Source says where a key is defined.
type Source string

// Key sources.
const (
	SourceRoot    Source = "root"
	SourceFile    Source = "file"
	SourceConsole Source = "console"
)

// Info describes a key without its secret.
type Info struct {
	AccessKey string    `json:"accessKey"`
	Owner     string    `json:"owner"`
	Admin     bool      `json:"admin"`
	Source    Source    `json:"source"`
	Created   time.Time `json:"created,omitempty"`
}

// Store implements auth.Store over the fixed keys and the metadata store.
type Store struct {
	Root      auth.Credentials
	File      auth.Static
	Meta      meta.Store
	MasterKey []byte
	Now       func() time.Time
}

func aad(ak string) []byte { return []byte("gio-user-v1\x00" + ak) }

// Lookup implements auth.Store.
func (s *Store) Lookup(ak string) (auth.Credentials, bool) {
	if ak == s.Root.AccessKey {
		c := s.Root
		c.Admin = true
		return c, true
	}
	if c, ok := s.File[ak]; ok {
		return c, true
	}
	if s.Meta == nil || s.MasterKey == nil {
		return auth.Credentials{}, false
	}
	u, err := s.Meta.GetUser(ak)
	if err != nil {
		return auth.Credentials{}, false
	}
	secret, err := sse.Open(s.MasterKey, u.SealedSecret, aad(ak))
	if err != nil {
		return auth.Credentials{}, false
	}
	return auth.Credentials{AccessKey: u.AccessKey, SecretKey: string(secret), Owner: u.Owner, Admin: u.Admin}, true
}

// RandomKey returns n characters of uppercase letters and digits.
func RandomKey(n int) string {
	var b strings.Builder
	buf := make([]byte, n*2)
	for b.Len() < n {
		rand.Read(buf)
		for _, c := range strings.ToUpper(base64.RawURLEncoding.EncodeToString(buf)) {
			if b.Len() < n && (c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
				b.WriteRune(c)
			}
		}
	}
	return b.String()
}

// RandomSecret returns a 40-character secret key.
func RandomSecret() string {
	buf := make([]byte, 30)
	rand.Read(buf)
	return base64.RawURLEncoding.EncodeToString(buf)
}

// Create makes a new key pair. An empty owner makes the key its own
// account, which sees only its own buckets.
func (s *Store) Create(owner string, admin bool) (auth.Credentials, error) {
	if s.MasterKey == nil {
		return auth.Credentials{}, errors.New("users: no master key configured")
	}
	c := auth.Credentials{AccessKey: "GIO" + RandomKey(17), SecretKey: RandomSecret(), Owner: owner, Admin: admin}
	if c.Owner == "" {
		c.Owner = c.AccessKey
	}
	sealed, err := sse.Seal(s.MasterKey, []byte(c.SecretKey), aad(c.AccessKey))
	if err != nil {
		return c, err
	}
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	err = s.Meta.CreateUser(meta.User{AccessKey: c.AccessKey, SealedSecret: sealed, Owner: c.Owner, Admin: admin, Created: now().UTC()})
	return c, err
}

// Delete removes a key created in the console.
func (s *Store) Delete(ak string) error {
	if ak == s.Root.AccessKey {
		return ErrFixed
	}
	if _, ok := s.File[ak]; ok {
		return ErrFixed
	}
	if err := s.Meta.DeleteUser(ak); err != nil {
		if errors.Is(err, meta.ErrUserNotFound) {
			return ErrNotFound
		}
		return err
	}
	return nil
}

// List returns every key, root first.
func (s *Store) List() ([]Info, error) {
	out := []Info{{AccessKey: s.Root.AccessKey, Owner: s.Root.Owner, Admin: true, Source: SourceRoot}}
	var file []Info
	for _, c := range s.File {
		file = append(file, Info{AccessKey: c.AccessKey, Owner: c.Owner, Admin: c.Admin, Source: SourceFile})
	}
	sort.Slice(file, func(i, j int) bool { return file[i].AccessKey < file[j].AccessKey })
	out = append(out, file...)
	stored, err := s.Meta.ListUsers()
	if err != nil {
		return nil, err
	}
	for _, u := range stored {
		out = append(out, Info{AccessKey: u.AccessKey, Owner: u.Owner, Admin: u.Admin, Source: SourceConsole, Created: u.Created})
	}
	return out, nil
}
