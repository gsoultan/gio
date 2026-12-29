package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gsoultan/gio/engine"
	"github.com/gsoultan/gio/engine/erasure"
	"github.com/gsoultan/gio/meta"
	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/raft"
)

// Options configure a cluster node.
type Options struct {
	Config *Config
	// Self is this node's id in the cluster file, or the id it will be
	// added under.
	Self string
	// Spec describes this node when it is not in the cluster file, for a
	// node that joins an existing cluster.
	Spec    *NodeSpec
	DataDir string
	// RaftBind overrides the address the Raft transport listens on, such
	// as 0.0.0.0:9100 behind NAT. Defaults to the node's raft address.
	RaftBind string
	Store    *meta.Bolt
	Logger   *slog.Logger
	// HealInterval is how often the leader checks every blob's shards.
	// Defaults to one hour; adding or removing a node starts a pass at once.
	HealInterval time.Duration
	// ScrubInterval is how often this node verifies its shards' checksums.
	// Defaults to 24 hours; negative disables scrubbing.
	ScrubInterval time.Duration
	// ShardStore is the address of a gio-node process that keeps this node's
	// shards under DataDir/cluster instead of this process, and codes and
	// reads the cluster's blobs while this node leads: http://127.0.0.1:9600
	// or unix:/path/to/socket. It also scrubs the shards.
	ShardStore string
	// GCGrace is how old an unreferenced shard must be before it is
	// deleted. Defaults to one hour.
	GCGrace time.Duration
	// NoSync skips fsync on shard writes. Tests only.
	NoSync bool
	// RaftTimeouts shortens Raft's timers. Tests only.
	FastRaft bool
}

// Node is one member of a gio cluster.
type Node struct {
	cfg    *Config
	self   string
	spec   NodeSpec
	opts   Options
	store  *meta.Bolt
	shards *ShardStore // nil if shardURL is set
	// shardURL is where another process serves this node's shards, or "".
	shardURL string
	raft     *raft.Raft
	logs     *logStore
	trans    *raft.NetworkTransport
	client   *http.Client
	local    *http.Client // reaches shardURL; client does if it is nil
	log      *slog.Logger
	api      http.Handler

	// Engine is the erasure-coding engine in Go. It heals the cluster, and
	// stores the blobs unless a gio-node does.
	Engine *erasure.Engine
	// Blobs stores object bytes across the cluster.
	Blobs engine.Engine
	// OnLayoutChange, when set, is called on the leader after SetLayout
	// changes the layout.
	OnLayoutChange func()

	mu         sync.RWMutex
	membersRaw []byte
	members    Members

	healNow  chan struct{}
	stop     chan struct{}
	wg       sync.WaitGroup
	reportMu sync.Mutex
	report   HealReport

	metrics nodeMetrics
}

type nodeMetrics struct {
	shardBytesIn atomic.Int64
	healPasses   atomic.Int64
	healCopied   atomic.Int64
	healRebuilt  atomic.Int64
	healRemoved  atomic.Int64
	healFailed   atomic.Int64
	gcDeleted    atomic.Int64
	scrubCorrupt atomic.Int64
}

// Start opens a node: its shard store, its Raft log and transport, and the
// replication of the metadata store. On first start, every node listed in
// the cluster file bootstraps Raft with the same configuration.
func Start(o Options) (*Node, error) {
	if o.Config == nil || o.Store == nil {
		return nil, errors.New("cluster: config and store are required")
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.HealInterval == 0 {
		o.HealInterval = time.Hour
	}
	if o.ScrubInterval == 0 {
		o.ScrubInterval = 24 * time.Hour
	}
	if o.GCGrace == 0 {
		o.GCGrace = time.Hour
	}
	n := &Node{
		cfg: o.Config, self: o.Self, opts: o, store: o.Store, log: o.Logger.With("node", o.Self),
		client:  &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 64, IdleConnTimeout: 90 * time.Second, ResponseHeaderTimeout: 30 * time.Second}},
		healNow: make(chan struct{}, 1), stop: make(chan struct{}),
	}
	inFile := false
	for _, s := range o.Config.Nodes {
		if s.ID == o.Self {
			n.spec, inFile = s, true
		}
	}
	if !inFile {
		if o.Spec == nil {
			return nil, fmt.Errorf("cluster: node %q is not in the cluster file; give its raft address and url to join", o.Self)
		}
		if err := o.Spec.check(); err != nil {
			return nil, err
		}
		n.spec = *o.Spec
	}
	var err error
	if o.ShardStore != "" {
		var socket string
		if n.shardURL, socket, err = parseShardURL(o.ShardStore); err != nil {
			return nil, err
		}
		// Every shard goes through this client then, often twice.
		t := n.client.Transport.(*http.Transport)
		t.ReadBufferSize, t.WriteBufferSize = 64<<10, 64<<10
		if socket != "" {
			t = t.Clone()
			t.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "unix", socket)
			}
			n.local = &http.Client{Transport: t}
		}
		if err := n.checkShardStore(); err != nil {
			return nil, err
		}
	} else {
		if n.shards, err = OpenShardStore(filepath.Join(o.DataDir, "cluster")); err != nil {
			return nil, err
		}
		n.shards.NoSync = o.NoSync
	}
	raftDir := filepath.Join(o.DataDir, "raft")
	if err := os.MkdirAll(raftDir, 0o755); err != nil {
		return nil, err
	}
	if n.logs, err = openLogStore(filepath.Join(raftDir, "raft.db")); err != nil {
		return nil, err
	}
	snaps, err := raft.NewFileSnapshotStoreWithLogger(raftDir, 2, hclogger("raft-snap"))
	if err != nil {
		return nil, err
	}
	bind := o.RaftBind
	if bind == "" {
		bind = n.spec.Raft
	}
	layer, err := newStreamLayer(bind, n.spec.Raft, o.Config.Secret)
	if err != nil {
		return nil, fmt.Errorf("cluster: raft listener: %w", err)
	}
	n.trans = raft.NewNetworkTransportWithConfig(&raft.NetworkTransportConfig{
		Stream: layer, MaxPool: 4, Timeout: 10 * time.Second, Logger: hclogger("raft-net"),
	})
	conf := raft.DefaultConfig()
	conf.LocalID = raft.ServerID(o.Self)
	conf.Logger = hclogger("raft")
	if o.FastRaft {
		conf.HeartbeatTimeout = 300 * time.Millisecond
		conf.ElectionTimeout = 300 * time.Millisecond
		conf.LeaderLeaseTimeout = 150 * time.Millisecond
		conf.CommitTimeout = 10 * time.Millisecond
		// Snapshot early and keep a short log, so joining nodes are
		// caught up from a snapshot.
		conf.SnapshotThreshold = 8
		conf.TrailingLogs = 4
		conf.SnapshotInterval = 200 * time.Millisecond
	}
	n.Engine = &erasure.Engine{T: n, P: n, Data: o.Config.Data, Parity: o.Config.Parity}
	n.Blobs = n.Engine
	if o.ShardStore != "" {
		if n.Blobs, err = newRustEngine(n); err != nil {
			return nil, err
		}
	}
	n.api = n.apiHandler()
	n.store.SetReplicator(n)
	if n.raft, err = raft.NewRaft(conf, &fsm{n: n}, n.logs, n.logs, snaps, n.trans); err != nil {
		return nil, err
	}
	has, err := raft.HasExistingState(n.logs, n.logs, snaps)
	if err != nil {
		return nil, err
	}
	if !has && inFile {
		var servers []raft.Server
		for _, s := range o.Config.Nodes {
			servers = append(servers, raft.Server{Suffrage: raft.Voter, ID: raft.ServerID(s.ID), Address: raft.ServerAddress(s.Raft)})
		}
		if err := n.raft.BootstrapCluster(raft.Configuration{Servers: servers}).Error(); err != nil && !errors.Is(err, raft.ErrCantBootstrap) {
			return nil, err
		}
	}
	n.wg.Add(3)
	go n.watchLeadership()
	go n.healLoop()
	go n.scrubLoop()
	return n, nil
}

func hclogger(name string) hclog.Logger {
	level := hclog.Warn
	if v := os.Getenv("GIO_RAFT_LOG"); v != "" {
		level = hclog.LevelFromString(v)
	}
	return hclog.New(&hclog.LoggerOptions{Name: name, Level: level, Output: os.Stderr})
}

// Close stops the node.
func (n *Node) Close() error {
	select {
	case <-n.stop:
		return nil
	default:
	}
	close(n.stop)
	err := n.raft.Shutdown().Error()
	n.trans.Close()
	n.wg.Wait()
	n.logs.Close()
	return err
}

// ID returns this node's id.
func (n *Node) ID() string { return n.self }

// fsm applies replicated metadata writes to the local store.
type fsm struct{ n *Node }

func (f *fsm) Apply(l *raft.Log) any {
	if l.Type != raft.LogCommand {
		return nil
	}
	if err := f.n.store.ApplyOpsAt(l.Index, l.Data); err != nil {
		f.n.log.Error("applying replicated write", "index", l.Index, "err", err)
		return err
	}
	return nil
}

type fsmSnapshot struct{ p *meta.PointInTime }

func (f *fsm) Snapshot() (raft.FSMSnapshot, error) {
	p, err := f.n.store.BeginSnapshot()
	if err != nil {
		return nil, err
	}
	return &fsmSnapshot{p: p}, nil
}

func (s *fsmSnapshot) Persist(sink raft.SnapshotSink) error {
	if _, err := s.p.WriteTo(sink); err != nil {
		sink.Cancel()
		return err
	}
	return sink.Close()
}

func (s *fsmSnapshot) Release() { s.p.Release() }

func (f *fsm) Restore(rc io.ReadCloser) error {
	defer rc.Close()
	return f.n.store.Restore(rc, f.n.opts.DataDir)
}

// Apply implements meta.Replicator.
func (n *Node) Apply(ops []byte) error {
	if n.raft.State() != raft.Leader {
		return meta.ErrNotLeader
	}
	f := n.raft.Apply(ops, 30*time.Second)
	if err := f.Error(); err != nil {
		if errors.Is(err, raft.ErrNotLeader) || errors.Is(err, raft.ErrLeadershipLost) {
			return meta.ErrNotLeader
		}
		return err
	}
	if err, ok := f.Response().(error); ok {
		return err
	}
	return nil
}

// IsLeader reports whether this node is the Raft leader.
func (n *Node) IsLeader() bool { return n.raft.State() == raft.Leader }

// Leader returns the leader's spec, if a leader is known.
func (n *Node) Leader() (NodeSpec, bool) {
	_, id := n.raft.LeaderWithID()
	if id == "" {
		return NodeSpec{}, false
	}
	return n.spec4(string(id))
}

func (n *Node) spec4(id string) (NodeSpec, bool) {
	if id == n.self {
		return n.spec, true
	}
	m := n.Members()
	if mm := m.find(id); mm != nil {
		return mm.NodeSpec, true
	}
	for _, s := range n.cfg.Nodes {
		if s.ID == id {
			return s, true
		}
	}
	return NodeSpec{}, false
}

func (n *Node) nodeURL(id string) string {
	s, ok := n.spec4(id)
	if !ok {
		return ""
	}
	return s.URL
}

// shardsURL is where a node's shards can be reached without a hop through its
// Go process, or "". The cluster file counts too, so that it is enough to add
// the address there and restart.
func (n *Node) shardsURL(id string) string {
	if s, ok := n.spec4(id); ok && s.Shards != "" {
		return s.Shards
	}
	for _, s := range n.cfg.Nodes {
		if s.ID == id {
			return s.Shards
		}
	}
	return ""
}

// shardClient reaches this node's own shard store.
func (n *Node) shardClient() *http.Client {
	if n.local != nil {
		return n.local
	}
	return n.client
}

// Members returns the replicated member list. Before the first leader
// writes it, the cluster file's nodes are the members.
func (n *Node) Members() Members {
	raw, err := n.store.GetConfig(membersKey)
	if err != nil || raw == nil {
		m := Members{}
		for _, s := range n.cfg.Nodes {
			m.Nodes = append(m.Nodes, Member{NodeSpec: s, State: StateActive})
		}
		return m
	}
	n.mu.RLock()
	if bytes.Equal(raw, n.membersRaw) {
		m := n.members
		n.mu.RUnlock()
		return m
	}
	n.mu.RUnlock()
	var m Members
	if err := json.Unmarshal(raw, &m); err != nil {
		n.log.Error("corrupt member list", "err", err)
		return Members{}
	}
	n.mu.Lock()
	n.membersRaw, n.members = raw, m
	n.mu.Unlock()
	return m
}

// ErasureLayout implements erasure.LayoutSource: the replicated layout,
// or the cluster file's until SetLayout changes it.
func (n *Node) ErasureLayout() (data, parity int) {
	if m := n.Members(); m.Data > 0 {
		return m.Data, m.Parity
	}
	return n.cfg.Data, n.cfg.Parity
}

// LayoutEpoch counts SetLayout changes; 0 means the cluster file's
// layout was never changed.
func (n *Node) LayoutEpoch() int { return n.Members().LayoutEpoch }

// SetLayout changes the data and parity counts on a live cluster. New
// blobs use them at once; existing blobs keep their layout until the
// gateway rewrites them (see OnLayoutChange). It must run on the leader.
func (n *Node) SetLayout(data, parity int) error {
	if err := CheckLayout(data, parity); err != nil {
		return err
	}
	if !n.IsLeader() {
		return meta.ErrNotLeader
	}
	changed := false
	err := n.updateMembers(func(m *Members) error {
		d, p := m.Data, m.Parity
		if d == 0 {
			d, p = n.cfg.Data, n.cfg.Parity
		}
		if d != data || p != parity {
			m.Data, m.Parity = data, parity
			m.LayoutEpoch++
			changed = true
		}
		return nil
	})
	if err == nil && changed {
		n.log.Info("erasure layout changed", "data", data, "parity", parity)
		if n.OnLayoutChange != nil {
			n.OnLayoutChange()
		}
	}
	return err
}

// Active implements erasure.Placement.
func (n *Node) Active() []string { return n.Members().ids(StateActive) }

// All implements erasure.Placement.
func (n *Node) All() []string { return n.Members().ids(StateActive, StateDraining) }

// watchLeadership writes the initial member list when this node first
// becomes leader of a new cluster.
func (n *Node) watchLeadership() {
	defer n.wg.Done()
	ch := n.raft.LeaderCh()
	for {
		select {
		case <-n.stop:
			return
		case leader := <-ch:
			if !leader {
				continue
			}
			n.log.Info("became cluster leader")
			if err := n.raft.Barrier(30 * time.Second).Error(); err != nil {
				n.log.Warn("leader barrier", "err", err)
				continue
			}
			err := n.store.UpdateConfig(membersKey, func(old []byte) ([]byte, error) {
				if old != nil {
					return old, nil
				}
				m := Members{Epoch: 1}
				for _, s := range n.cfg.Nodes {
					m.Nodes = append(m.Nodes, Member{NodeSpec: s, State: StateActive})
				}
				return json.Marshal(m)
			})
			if err != nil {
				n.log.Warn("initializing member list", "err", err)
			}
			n.TriggerHeal()
		}
	}
}

// TriggerHeal asks the leader's healer to run a pass now.
func (n *Node) TriggerHeal() {
	select {
	case n.healNow <- struct{}{}:
	default:
	}
}

// AddMember adds a node to Raft and to placement. Shards are moved onto
// it by the healer. It must run on the leader.
func (n *Node) AddMember(s NodeSpec) error {
	if err := s.check(); err != nil {
		return err
	}
	if !n.IsLeader() {
		return meta.ErrNotLeader
	}
	if err := n.raft.AddVoter(raft.ServerID(s.ID), raft.ServerAddress(s.Raft), 0, 30*time.Second).Error(); err != nil {
		return err
	}
	err := n.updateMembers(func(m *Members) error {
		if old := m.find(s.ID); old != nil {
			old.NodeSpec, old.State = s, StateActive
			return nil
		}
		m.Nodes = append(m.Nodes, Member{NodeSpec: s, State: StateActive})
		return nil
	})
	if err == nil {
		n.log.Info("node added", "id", s.ID)
		n.TriggerHeal()
	}
	return err
}

// RemoveMember starts draining a node: placement stops using it, the
// healer moves or rebuilds its shards elsewhere, and once nothing depends
// on it the node leaves Raft and the member list.
func (n *Node) RemoveMember(id string) error {
	if !n.IsLeader() {
		return meta.ErrNotLeader
	}
	err := n.updateMembers(func(m *Members) error {
		mm := m.find(id)
		if mm == nil {
			return fmt.Errorf("cluster: no node %q", id)
		}
		if len(m.ids(StateActive)) <= 1 && mm.State == StateActive {
			return errors.New("cluster: cannot remove the last active node")
		}
		mm.State = StateDraining
		return nil
	})
	if err == nil {
		n.log.Info("draining node", "id", id)
		n.TriggerHeal()
	}
	return err
}

func (n *Node) updateMembers(fn func(m *Members) error) error {
	return n.store.UpdateConfig(membersKey, func(old []byte) ([]byte, error) {
		m := n.Members()
		if old != nil {
			m = Members{}
			if err := json.Unmarshal(old, &m); err != nil {
				return nil, err
			}
		}
		if err := fn(&m); err != nil {
			return nil, err
		}
		m.Epoch++
		sort.Slice(m.Nodes, func(i, j int) bool { return m.Nodes[i].ID < m.Nodes[j].ID })
		return json.Marshal(m)
	})
}

// finishRemoval drops a drained node from Raft and the member list.
func (n *Node) finishRemoval(id string) {
	if id == n.self {
		// The leader leaves last: hand over leadership first.
		if err := n.raft.LeadershipTransfer().Error(); err != nil {
			n.log.Warn("leadership transfer before removing self", "err", err)
		}
		return
	}
	if err := n.raft.RemoveServer(raft.ServerID(id), 0, 30*time.Second).Error(); err != nil {
		n.log.Warn("removing node from raft", "id", id, "err", err)
		return
	}
	if err := n.updateMembers(func(m *Members) error {
		out := m.Nodes[:0]
		for _, x := range m.Nodes {
			if x.ID != id {
				out = append(out, x)
			}
		}
		m.Nodes = out
		return nil
	}); err != nil {
		n.log.Warn("removing node from member list", "id", id, "err", err)
		return
	}
	n.log.Info("node removed", "id", id)
}

// Status describes the node and the cluster as it sees them.
type Status struct {
	ID       string     `json:"id"`
	State    string     `json:"state"`
	Leader   string     `json:"leader"`
	Term     string     `json:"term"`
	Applied  uint64     `json:"applied"`
	Members  Members    `json:"members"`
	LastHeal HealReport `json:"lastHeal"`
	Data     int        `json:"data"`
	Parity   int        `json:"parity"`
	// RelayoutDone is the last layout epoch whose blobs the gateway has
	// finished rewriting; it equals members.layoutEpoch when no blob has
	// an old layout.
	RelayoutDone int `json:"relayoutDone"`
}

// relayoutDoneKey is where the gateway records finished relayout passes.
const relayoutDoneKey = "relayout.done"

// Status returns the node's view of the cluster.
func (n *Node) Status() Status {
	_, leader := n.raft.LeaderWithID()
	n.reportMu.Lock()
	rep := n.report
	n.reportMu.Unlock()
	st := Status{
		ID: n.self, State: n.raft.State().String(), Leader: string(leader),
		Term: n.raft.Stats()["term"], Applied: n.raft.AppliedIndex(),
		Members: n.Members(), LastHeal: rep,
	}
	st.Data, st.Parity = n.ErasureLayout()
	if raw, err := n.store.GetConfig(relayoutDoneKey); err == nil && raw != nil {
		st.RelayoutDone, _ = strconv.Atoi(string(raw))
	}
	return st
}

// WaitLeader blocks until the cluster has a leader or ctx ends.
func (n *Node) WaitLeader(ctx context.Context) error {
	for {
		if _, id := n.raft.LeaderWithID(); id != "" {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}
