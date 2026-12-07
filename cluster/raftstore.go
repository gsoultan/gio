package cluster

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"time"

	"github.com/hashicorp/raft"
	bolt "go.etcd.io/bbolt"
)

// logStore is a raft.LogStore and raft.StableStore on bbolt.
type logStore struct{ db *bolt.DB }

var (
	bkLogs   = []byte("logs")
	bkStable = []byte("stable")
	// raft compares this error's text.
	errKeyNotFound = errors.New("not found")
)

func openLogStore(path string) (*logStore, error) {
	db, err := bolt.Open(path, 0o600, &bolt.Options{Timeout: 2 * time.Second})
	if err != nil {
		return nil, err
	}
	err = db.Update(func(tx *bolt.Tx) error {
		for _, b := range [][]byte{bkLogs, bkStable} {
			if _, err := tx.CreateBucketIfNotExists(b); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		db.Close()
		return nil, err
	}
	return &logStore{db: db}, nil
}

func (s *logStore) Close() error { return s.db.Close() }

func u64(n uint64) []byte {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], n)
	return b[:]
}

// FirstIndex implements raft.LogStore.
func (s *logStore) FirstIndex() (uint64, error) {
	var n uint64
	err := s.db.View(func(tx *bolt.Tx) error {
		if k, _ := tx.Bucket(bkLogs).Cursor().First(); k != nil {
			n = binary.BigEndian.Uint64(k)
		}
		return nil
	})
	return n, err
}

// LastIndex implements raft.LogStore.
func (s *logStore) LastIndex() (uint64, error) {
	var n uint64
	err := s.db.View(func(tx *bolt.Tx) error {
		if k, _ := tx.Bucket(bkLogs).Cursor().Last(); k != nil {
			n = binary.BigEndian.Uint64(k)
		}
		return nil
	})
	return n, err
}

func encodeLog(l *raft.Log) []byte {
	b := make([]byte, 0, 8+8+1+8+8+len(l.Data)+8+len(l.Extensions))
	b = binary.BigEndian.AppendUint64(b, l.Index)
	b = binary.BigEndian.AppendUint64(b, l.Term)
	b = append(b, byte(l.Type))
	b = binary.BigEndian.AppendUint64(b, uint64(l.AppendedAt.UnixNano()))
	b = binary.BigEndian.AppendUint64(b, uint64(len(l.Data)))
	b = append(b, l.Data...)
	b = binary.BigEndian.AppendUint64(b, uint64(len(l.Extensions)))
	return append(b, l.Extensions...)
}

func decodeLog(b []byte, l *raft.Log) error {
	bad := errors.New("cluster: corrupt raft log entry")
	if len(b) < 33 {
		return bad
	}
	l.Index = binary.BigEndian.Uint64(b)
	l.Term = binary.BigEndian.Uint64(b[8:])
	l.Type = raft.LogType(b[16])
	l.AppendedAt = time.Unix(0, int64(binary.BigEndian.Uint64(b[17:])))
	n := binary.BigEndian.Uint64(b[25:])
	b = b[33:]
	if uint64(len(b)) < n+8 {
		return bad
	}
	l.Data = append([]byte(nil), b[:n]...)
	b = b[n:]
	m := binary.BigEndian.Uint64(b)
	b = b[8:]
	if uint64(len(b)) != m {
		return bad
	}
	if m > 0 {
		l.Extensions = append([]byte(nil), b...)
	} else {
		l.Extensions = nil
	}
	return nil
}

// GetLog implements raft.LogStore.
func (s *logStore) GetLog(index uint64, l *raft.Log) error {
	return s.db.View(func(tx *bolt.Tx) error {
		v := tx.Bucket(bkLogs).Get(u64(index))
		if v == nil {
			return raft.ErrLogNotFound
		}
		return decodeLog(v, l)
	})
}

// StoreLog implements raft.LogStore.
func (s *logStore) StoreLog(l *raft.Log) error { return s.StoreLogs([]*raft.Log{l}) }

// StoreLogs implements raft.LogStore.
func (s *logStore) StoreLogs(logs []*raft.Log) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bkLogs)
		for _, l := range logs {
			if err := b.Put(u64(l.Index), encodeLog(l)); err != nil {
				return err
			}
		}
		return nil
	})
}

// DeleteRange implements raft.LogStore.
func (s *logStore) DeleteRange(lo, hi uint64) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		c := tx.Bucket(bkLogs).Cursor()
		for k, _ := c.Seek(u64(lo)); k != nil && binary.BigEndian.Uint64(k) <= hi; k, _ = c.Next() {
			if err := c.Delete(); err != nil {
				return err
			}
		}
		return nil
	})
}

// Set implements raft.StableStore.
func (s *logStore) Set(k, v []byte) error {
	return s.db.Update(func(tx *bolt.Tx) error { return tx.Bucket(bkStable).Put(k, v) })
}

// Get implements raft.StableStore.
func (s *logStore) Get(k []byte) ([]byte, error) {
	var out []byte
	err := s.db.View(func(tx *bolt.Tx) error {
		v := tx.Bucket(bkStable).Get(k)
		if v == nil {
			return errKeyNotFound
		}
		out = append([]byte(nil), v...)
		return nil
	})
	return out, err
}

// SetUint64 implements raft.StableStore.
func (s *logStore) SetUint64(k []byte, v uint64) error { return s.Set(k, u64(v)) }

// GetUint64 implements raft.StableStore.
func (s *logStore) GetUint64(k []byte) (uint64, error) {
	v, err := s.Get(k)
	if err != nil {
		return 0, err
	}
	if len(v) != 8 {
		return 0, errors.New("cluster: bad stable value")
	}
	return binary.BigEndian.Uint64(v), nil
}

// streamLayer is a raft.StreamLayer over TCP that admits only peers that
// know the cluster secret. Each side proves it with an HMAC over a nonce
// the other side picked, so a recorded handshake cannot be replayed.
type streamLayer struct {
	net.Listener
	secret    []byte
	advertise net.Addr
}

const handshakeTimeout = 5 * time.Second

func newStreamLayer(bind string, advertise string, secret string) (*streamLayer, error) {
	ln, err := net.Listen("tcp", bind)
	if err != nil {
		return nil, err
	}
	adv, err := net.ResolveTCPAddr("tcp", advertise)
	if err != nil {
		ln.Close()
		return nil, err
	}
	return &streamLayer{Listener: ln, secret: []byte(secret), advertise: adv}, nil
}

func (s *streamLayer) Addr() net.Addr { return s.advertise }

func (s *streamLayer) proof(label string, nonce []byte) []byte {
	m := hmac.New(sha256.New, s.secret)
	m.Write([]byte("gio-raft-v1 " + label))
	m.Write(nonce)
	return m.Sum(nil)
}

// Accept implements net.Listener, completing the handshake first.
func (s *streamLayer) Accept() (net.Conn, error) {
	for {
		c, err := s.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if err := s.serverHandshake(c); err != nil {
			c.Close()
			continue
		}
		return c, nil
	}
}

func (s *streamLayer) serverHandshake(c net.Conn) error {
	c.SetDeadline(time.Now().Add(handshakeTimeout))
	defer c.SetDeadline(time.Time{})
	nonce := make([]byte, 32)
	rand.Read(nonce)
	if _, err := c.Write(nonce); err != nil {
		return err
	}
	msg := make([]byte, 64) // client proof, client nonce
	if _, err := io.ReadFull(c, msg); err != nil {
		return err
	}
	if !hmac.Equal(msg[:32], s.proof("client", nonce)) {
		return errors.New("cluster: raft peer failed authentication")
	}
	_, err := c.Write(s.proof("server", msg[32:]))
	return err
}

// Dial implements raft.StreamLayer.
func (s *streamLayer) Dial(addr raft.ServerAddress, timeout time.Duration) (net.Conn, error) {
	c, err := net.DialTimeout("tcp", string(addr), timeout)
	if err != nil {
		return nil, err
	}
	c.SetDeadline(time.Now().Add(handshakeTimeout))
	nonce := make([]byte, 32)
	if _, err := io.ReadFull(c, nonce); err != nil {
		c.Close()
		return nil, err
	}
	mine := make([]byte, 32)
	rand.Read(mine)
	if _, err := c.Write(append(s.proof("client", nonce), mine...)); err != nil {
		c.Close()
		return nil, err
	}
	reply := make([]byte, 32)
	if _, err := io.ReadFull(c, reply); err != nil || !hmac.Equal(reply, s.proof("server", mine)) {
		c.Close()
		return nil, fmt.Errorf("cluster: raft peer %s failed authentication", addr)
	}
	c.SetDeadline(time.Time{})
	return c, nil
}
