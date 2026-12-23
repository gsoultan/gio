// Package kms is gio's built-in key management service. It holds named
// 256-bit keys, sealed with the server master key in the metadata store,
// and seals and opens the data keys of SSE-KMS objects with them. A
// subset of the AWS KMS JSON API is served on the S3 endpoint so that
// "aws kms" and the SDKs can create and manage keys.
//
// Disabling a key makes every object sealed with it unreadable until it
// is enabled again; deleting a key (after its waiting period) makes them
// unreadable for good.
package kms

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gsoultan/gio/meta"
	"github.com/gsoultan/gio/sse"
)

// Key states, as AWS KMS names them.
const (
	StateEnabled         = "Enabled"
	StateDisabled        = "Disabled"
	StatePendingDeletion = "PendingDeletion"
)

// DefaultAlias is the key S3 uses when SSE-KMS names no key. Each account
// gets its own, created on first use.
const DefaultAlias = "alias/aws/s3"

// Errors.
var (
	ErrNotFound = errors.New("kms: key not found")
	ErrDisabled = errors.New("kms: key is disabled")
	ErrPending  = errors.New("kms: key is pending deletion")
	ErrInvalid  = errors.New("kms: invalid ciphertext or encryption context")
	ErrAccess   = errors.New("kms: key belongs to another account")
)

// Key is one KMS key.
type Key struct {
	ID          string    `json:"id"`
	Owner       string    `json:"owner"`
	Description string    `json:"desc,omitempty"`
	Created     time.Time `json:"created"`
	State       string    `json:"state"`
	// DeletionDate is set while the key is pending deletion.
	DeletionDate time.Time `json:"deletion,omitzero"`
	// Material is the key, sealed with the master key.
	Material []byte `json:"material"`
	// Managed marks the per-account default key behind alias/aws/s3.
	Managed bool `json:"managed,omitempty"`
}

// ARN returns the key's ARN.
func (k *Key) ARN(region string) string {
	return "arn:aws:kms:" + region + ":" + k.Owner + ":key/" + k.ID
}

type keyring struct {
	Keys map[string]*Key `json:"keys"`
	// Aliases maps "<owner>/alias/<name>" to a key id.
	Aliases map[string]string `json:"aliases"`
}

const configKey = "kms.keys"

// Manager keeps the keys in the metadata store, so every node of a
// cluster sees the same ones.
type Manager struct {
	Meta      meta.Store
	MasterKey []byte
	Region    string
	Now       func() time.Time

	mu    sync.Mutex
	cache map[string][]byte // unsealed material by key id
}

func (m *Manager) now() time.Time {
	if m.Now != nil {
		return m.Now().UTC()
	}
	return time.Now().UTC()
}

func (m *Manager) region() string {
	if m.Region == "" {
		return "us-east-1"
	}
	return m.Region
}

func (m *Manager) load() (*keyring, error) {
	raw, err := m.Meta.GetConfig(configKey)
	if err != nil {
		return nil, err
	}
	return decode(raw)
}

func decode(raw []byte) (*keyring, error) {
	kr := &keyring{Keys: map[string]*Key{}, Aliases: map[string]string{}}
	if raw != nil {
		if err := json.Unmarshal(raw, kr); err != nil {
			return nil, err
		}
	}
	if kr.Keys == nil {
		kr.Keys = map[string]*Key{}
	}
	if kr.Aliases == nil {
		kr.Aliases = map[string]string{}
	}
	return kr, nil
}

func (m *Manager) update(fn func(kr *keyring) error) error {
	return m.Meta.UpdateConfig(configKey, func(old []byte) ([]byte, error) {
		kr, err := decode(old)
		if err != nil {
			return nil, err
		}
		if err := fn(kr); err != nil {
			return nil, err
		}
		return json.Marshal(kr)
	})
}

func newID() string {
	var b [16]byte
	rand.Read(b[:])
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

func materialAAD(id string) []byte { return []byte("gio-kms-key-v1\x00" + id) }

func (m *Manager) newKey(owner, desc string, managed bool) (*Key, error) {
	if m.MasterKey == nil {
		return nil, errors.New("kms: no master key")
	}
	id := newID()
	sealed, err := sse.Seal(m.MasterKey, sse.NewKey(), materialAAD(id))
	if err != nil {
		return nil, err
	}
	return &Key{ID: id, Owner: owner, Description: desc, Created: m.now(), State: StateEnabled, Material: sealed, Managed: managed}, nil
}

// CreateKey makes a new key for an account.
func (m *Manager) CreateKey(owner, desc string) (*Key, error) {
	k, err := m.newKey(owner, desc, false)
	if err != nil {
		return nil, err
	}
	return k, m.update(func(kr *keyring) error {
		kr.Keys[k.ID] = k
		return nil
	})
}

// resolve finds a key id from an id, a key ARN, an alias name or an alias
// ARN, as seen by account owner.
func resolve(kr *keyring, owner, ref string) (string, bool) {
	if i := strings.Index(ref, ":key/"); strings.HasPrefix(ref, "arn:") && i >= 0 {
		ref = ref[i+len(":key/"):]
	}
	if i := strings.Index(ref, ":alias/"); strings.HasPrefix(ref, "arn:") && i >= 0 {
		// arn:aws:kms:region:account:alias/name
		parts := strings.SplitN(ref, ":", 6)
		if len(parts) == 6 {
			owner, ref = parts[4], parts[5]
		}
	}
	if strings.HasPrefix(ref, "alias/") {
		id, ok := kr.Aliases[owner+"/"+ref]
		return id, ok
	}
	_, ok := kr.Keys[ref]
	return ref, ok
}

// purgeExpired drops keys whose deletion date has passed.
func (m *Manager) purgeExpired(kr *keyring) bool {
	now := m.now()
	changed := false
	for id, k := range kr.Keys {
		if k.State == StatePendingDeletion && !now.Before(k.DeletionDate) {
			delete(kr.Keys, id)
			for a, kid := range kr.Aliases {
				if kid == id {
					delete(kr.Aliases, a)
				}
			}
			changed = true
		}
	}
	return changed
}

// Describe returns the key ref names for account owner. Keys of other
// accounts are not found.
func (m *Manager) Describe(owner, ref string) (*Key, error) {
	kr, err := m.load()
	if err != nil {
		return nil, err
	}
	id, ok := resolve(kr, owner, ref)
	k := kr.Keys[id]
	if !ok || k == nil || k.Owner != owner {
		return nil, ErrNotFound
	}
	if k.State == StatePendingDeletion && !m.now().Before(k.DeletionDate) {
		m.update(func(kr *keyring) error { m.purgeExpired(kr); return nil })
		return nil, ErrNotFound
	}
	return k, nil
}

// List returns an account's keys, oldest first.
func (m *Manager) List(owner string) ([]*Key, error) {
	kr, err := m.load()
	if err != nil {
		return nil, err
	}
	var out []*Key
	for _, k := range kr.Keys {
		if k.Owner == owner && (k.State != StatePendingDeletion || m.now().Before(k.DeletionDate)) {
			out = append(out, k)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.Before(out[j].Created) })
	return out, nil
}

// Aliases returns an account's aliases and the key ids they name.
func (m *Manager) Aliases(owner string) (map[string]string, error) {
	kr, err := m.load()
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for a, id := range kr.Aliases {
		if name, ok := strings.CutPrefix(a, owner+"/"); ok {
			out[name] = id
		}
	}
	return out, nil
}

// SetState enables or disables a key, schedules it for deletion after
// days, or cancels a scheduled deletion (state Disabled).
func (m *Manager) SetState(owner, ref, state string, days int) (*Key, error) {
	var out *Key
	err := m.update(func(kr *keyring) error {
		m.purgeExpired(kr)
		id, ok := resolve(kr, owner, ref)
		k := kr.Keys[id]
		if !ok || k == nil || k.Owner != owner {
			return ErrNotFound
		}
		if k.Managed && state != StateEnabled {
			return fmt.Errorf("kms: %s is an AWS managed key and cannot be changed", DefaultAlias)
		}
		switch state {
		case StateEnabled:
			if k.State == StatePendingDeletion {
				return ErrPending
			}
		case StatePendingDeletion:
			if days < 7 || days > 30 {
				return fmt.Errorf("kms: PendingWindowInDays must be between 7 and 30")
			}
			k.DeletionDate = m.now().Add(time.Duration(days) * 24 * time.Hour)
		case StateDisabled:
			k.DeletionDate = time.Time{}
		}
		k.State = state
		out = k
		return nil
	})
	return out, err
}

// CreateAlias points alias/<name> at a key of the same account.
func (m *Manager) CreateAlias(owner, alias, ref string) error {
	if !strings.HasPrefix(alias, "alias/") || strings.HasPrefix(alias, "alias/aws/") || len(alias) <= len("alias/") {
		return fmt.Errorf("kms: alias must start with alias/ and not alias/aws/")
	}
	return m.update(func(kr *keyring) error {
		id, ok := resolve(kr, owner, ref)
		if !ok || kr.Keys[id].Owner != owner {
			return ErrNotFound
		}
		if _, exists := kr.Aliases[owner+"/"+alias]; exists {
			return fmt.Errorf("kms: alias %s already exists", alias)
		}
		kr.Aliases[owner+"/"+alias] = id
		return nil
	})
}

// DeleteAlias removes an alias.
func (m *Manager) DeleteAlias(owner, alias string) error {
	return m.update(func(kr *keyring) error {
		if _, ok := kr.Aliases[owner+"/"+alias]; !ok || strings.HasPrefix(alias, "alias/aws/") {
			return ErrNotFound
		}
		delete(kr.Aliases, owner+"/"+alias)
		return nil
	})
}

// ForUse resolves the key an S3 write names for bucket owner owner,
// creating the account's default key for alias/aws/s3 on first use. The
// key must be enabled.
func (m *Manager) ForUse(owner, ref string) (*Key, error) {
	if ref == "" {
		ref = DefaultAlias
	}
	k, err := m.Describe(owner, ref)
	if errors.Is(err, ErrNotFound) && (ref == DefaultAlias || strings.HasSuffix(ref, ":"+DefaultAlias)) {
		var created *Key
		err = m.update(func(kr *keyring) error {
			if id, ok := kr.Aliases[owner+"/"+DefaultAlias]; ok && kr.Keys[id] != nil {
				created = kr.Keys[id]
				return nil
			}
			nk, err := m.newKey(owner, "Default key that protects my S3 objects when no other key is defined", true)
			if err != nil {
				return err
			}
			kr.Keys[nk.ID], kr.Aliases[owner+"/"+DefaultAlias] = nk, nk.ID
			created = nk
			return nil
		})
		k = created
	}
	if err != nil {
		return nil, err
	}
	return k, usable(k)
}

func usable(k *Key) error {
	switch k.State {
	case StateEnabled:
		return nil
	case StatePendingDeletion:
		return ErrPending
	}
	return ErrDisabled
}

func (m *Manager) material(k *Key) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if b, ok := m.cache[k.ID]; ok {
		return b, nil
	}
	b, err := sse.Open(m.MasterKey, k.Material, materialAAD(k.ID))
	if err != nil {
		return nil, err
	}
	if m.cache == nil {
		m.cache = map[string][]byte{}
	}
	m.cache[k.ID] = b
	return b, nil
}

// Seal seals a data key with key k, bound to aad.
func (m *Manager) Seal(k *Key, dataKey, aad []byte) ([]byte, error) {
	if err := usable(k); err != nil {
		return nil, err
	}
	mat, err := m.material(k)
	if err != nil {
		return nil, err
	}
	return sse.Seal(mat, dataKey, aad)
}

// Open unseals a data key sealed with key id for objects of account
// owner.
func (m *Manager) Open(owner, id string, sealed, aad []byte) ([]byte, error) {
	kr, err := m.load()
	if err != nil {
		return nil, err
	}
	k := kr.Keys[id]
	if k == nil || (k.State == StatePendingDeletion && !m.now().Before(k.DeletionDate)) {
		return nil, ErrNotFound
	}
	if k.Owner != owner {
		return nil, ErrAccess
	}
	if err := usable(k); err != nil {
		return nil, err
	}
	mat, err := m.material(k)
	if err != nil {
		return nil, err
	}
	dk, err := sse.Open(mat, sealed, aad)
	if errors.Is(err, sse.ErrAuth) {
		return nil, ErrInvalid
	}
	return dk, err
}

// KeyARN returns the ARN of key id.
func (m *Manager) KeyARN(owner, id string) string {
	return "arn:aws:kms:" + m.region() + ":" + owner + ":key/" + id
}
