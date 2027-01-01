package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/gsoultan/gio/engine"
	"github.com/gsoultan/gio/engine/remote"
)

// rustEngine stores a cluster's blobs with this node's gio-node, which codes
// them and exchanges shards with the other nodes itself. It has to know which
// nodes there are, so it gets the member list before the first request that
// depends on it.
type rustEngine struct {
	n    *Node
	blob *remote.Client

	mu sync.Mutex // held while a list is sent
	// sent is the epoch of the list that gio-node has, plus one.
	sent   atomic.Int64
	warned sync.Once
}

func newRustEngine(n *Node) (*rustEngine, error) {
	blob, err := remote.New(n.opts.ShardStore, n.cfg.Secret)
	if err != nil {
		return nil, err
	}
	return &rustEngine{n: n, blob: blob}, nil
}

type memberList struct {
	Self   string       `json:"self"`
	Data   int          `json:"data"`
	Parity int          `json:"parity"`
	Nodes  []memberAddr `json:"nodes"`
}

type memberAddr struct {
	ID     string `json:"id"`
	Active bool   `json:"active"`
	URL    string `json:"url,omitempty"`
}

// errNeedsTLS means that a node's shards can only be reached over TLS, which
// gio-node does not speak.
var errNeedsTLS = errors.New("only an https URL")

// list makes the member list that gio-node gets.
func (e *rustEngine) list(m Members) ([]byte, error) {
	if len(m.Nodes) == 0 {
		return nil, errors.New("cluster: the member list is empty")
	}
	out := memberList{Self: e.n.self}
	out.Data, out.Parity = e.n.ErasureLayout()
	for _, node := range m.Nodes {
		addr := memberAddr{ID: node.ID, Active: node.State == StateActive}
		if node.ID != e.n.self {
			if addr.URL = e.n.shardsURL(node.ID); addr.URL == "" {
				addr.URL = node.URL
			}
			if !strings.HasPrefix(addr.URL, "http://") {
				return nil, fmt.Errorf("cluster: node %s: %w", node.ID, errNeedsTLS)
			}
		}
		out.Nodes = append(out.Nodes, addr)
	}
	return json.Marshal(out)
}

// ready makes sure that gio-node has the current member list. An older one
// would have it look for blobs in the wrong places.
func (e *rustEngine) ready(ctx context.Context) error {
	if e.sent.Load() == int64(e.n.Members().Epoch)+1 {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	m := e.n.Members()
	if e.sent.Load() == int64(m.Epoch)+1 {
		return nil
	}
	list, err := e.list(m)
	if err != nil {
		return err
	}
	if err := e.blob.SetMembers(ctx, list); err != nil {
		return fmt.Errorf("cluster: sending gio-node the member list: %w", err)
	}
	e.sent.Store(int64(m.Epoch) + 1)
	return nil
}

// run calls fn with the engine to use. If gio-node has lost the list, fn is
// called once more, unless it cannot be repeated.
func (e *rustEngine) run(ctx context.Context, again bool, fn func(engine.Engine) error) error {
	for {
		if err := e.ready(ctx); errors.Is(err, errNeedsTLS) {
			e.warned.Do(func() {
				e.n.log.Warn("blobs are coded in Go: gio-node cannot reach every node; give those a shards URL in the cluster file", "err", err)
			})
			return fn(e.n.Engine)
		} else if err != nil {
			return err
		}
		err := fn(e.blob)
		if !errors.Is(err, remote.ErrMembersUnknown) {
			return err
		}
		e.sent.Store(0)
		if !again {
			return err
		}
		again = false
	}
}

// Put implements engine.Engine.
func (e *rustEngine) Put(ctx context.Context, id engine.BlobID, r io.Reader) (info engine.BlobInfo, err error) {
	err = e.run(ctx, false, func(eng engine.Engine) error {
		info, err = eng.Put(ctx, id, r)
		return err
	})
	return info, err
}

// Get implements engine.Engine.
func (e *rustEngine) Get(ctx context.Context, id engine.BlobID, off, n int64) (rc io.ReadCloser, err error) {
	err = e.run(ctx, true, func(eng engine.Engine) error {
		rc, err = eng.Get(ctx, id, off, n)
		return err
	})
	return rc, err
}

// Delete implements engine.Engine.
func (e *rustEngine) Delete(ctx context.Context, id engine.BlobID) error {
	return e.run(ctx, true, func(eng engine.Engine) error { return eng.Delete(ctx, id) })
}

// Stat implements engine.Engine.
func (e *rustEngine) Stat(ctx context.Context, id engine.BlobID) (info engine.BlobInfo, err error) {
	err = e.run(ctx, true, func(eng engine.Engine) error {
		info, err = eng.Stat(ctx, id)
		return err
	})
	return info, err
}

// Relayout gives a blob the layout of new ones, if it has another.
func (e *rustEngine) Relayout(ctx context.Context, id engine.BlobID) (to engine.BlobID, moved bool, err error) {
	err = e.run(ctx, true, func(eng engine.Engine) error {
		if eng == e.n.Engine {
			to, moved, err = e.n.Engine.Relayout(ctx, id)
		} else {
			to, moved, err = e.blob.Relayout(ctx, id)
		}
		return err
	})
	return to, moved, err
}

// heal has gio-node run a pass of the healer over what the metadata refers to
// now. It fails with errNeedsTLS if the healer in Go has to do it.
func (e *rustEngine) heal(ctx context.Context, rep *HealReport) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	failed := map[engine.BlobID]error{}
	var last remote.HealReport
	err := e.run(ctx, true, func(eng engine.Engine) error {
		if eng == e.n.Engine {
			return errNeedsTLS
		}
		members := e.sent.Load()
		clear(failed)
		return e.blob.Heal(ctx, rep.Started.Add(-e.n.opts.GCGrace), e.n.store.ForEachBlob, func(now remote.HealReport) {
			last = now
			if !e.n.IsLeader() || int64(e.n.Members().Epoch)+1 != members {
				// Shards belong elsewhere now, or this is the new leader's job.
				e.n.TriggerHeal()
				cancel()
			}
		}, func(id engine.BlobID, err error) { failed[id] = err })
	})
	if errors.Is(err, errNeedsTLS) {
		return err
	}
	rep.Blobs, rep.Copied, rep.Rebuilt, rep.Removed = last.Blobs, last.Copied, last.Rebuilt, last.Removed
	rep.GCDeleted = last.Collected
	if err == nil && len(failed) > 0 {
		// Those that were deleted meanwhile are not missed.
		err = e.n.store.ForEachBlob(func(id engine.BlobID) error {
			switch why := failed[id]; {
			case why == nil:
				return nil
			case errors.Is(why, engine.ErrNotFound):
				rep.Missing++
				e.n.log.Error("blob has no shards on any node", "blob", id)
			default:
				rep.Failed++
				e.n.log.Warn("heal blob", "blob", id, "err", why)
			}
			delete(failed, id)
			return nil
		})
	}
	if err != nil {
		if ctx.Err() == nil {
			rep.Failed++
			e.n.log.Warn("heal pass", "err", err)
		}
		return err
	}
	down, blobs := map[string]bool{}, map[string]int{}
	for _, node := range last.Nodes {
		if blobs[node.ID] = node.Blobs; node.Down {
			down[node.ID] = true
			rep.NodesDown = append(rep.NodesDown, node.ID)
		}
	}
	e.n.finishDraining(ctx, rep, down, blobs)
	return nil
}
