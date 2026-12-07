package cluster

import (
	"strconv"

	"github.com/gsoultan/gio/metrics"
)

// Instrument registers the node's metrics in r: leadership, Raft progress,
// members and the last healer pass.
func (n *Node) Instrument(r *metrics.Registry) {
	r.GaugeFunc("gio_cluster_leader", "1 if this node is the Raft leader.", func(emit func(float64, ...string)) {
		emit(b2f(n.IsLeader()))
	})
	r.GaugeFunc("gio_cluster_members", "Cluster members by state.", func(emit func(float64, ...string)) {
		m := n.Members()
		count := map[string]int{StateActive: 0, StateDraining: 0}
		for _, nd := range m.Nodes {
			count[nd.State]++
		}
		for st, c := range count {
			emit(float64(c), st)
		}
	}, "state")
	r.GaugeFunc("gio_raft_applied_index", "Last Raft log index applied on this node.", func(emit func(float64, ...string)) {
		emit(float64(n.raft.AppliedIndex()))
	})
	r.GaugeFunc("gio_raft_term", "Current Raft term.", func(emit func(float64, ...string)) {
		if t, err := strconv.ParseFloat(n.raft.Stats()["term"], 64); err == nil {
			emit(t)
		}
	})
	r.GaugeFunc("gio_heal_last_pass", "What the last healer pass on this node found and did.", func(emit func(float64, ...string)) {
		rep := n.LastHeal()
		if rep.Started.IsZero() {
			return
		}
		emit(float64(rep.Blobs), "blobs")
		emit(float64(rep.Copied), "copied")
		emit(float64(rep.Rebuilt), "rebuilt")
		emit(float64(rep.Removed), "removed")
		emit(float64(rep.Failed), "failed")
		emit(float64(rep.Missing), "missing")
		emit(float64(rep.GCDeleted), "gc_deleted")
		emit(float64(len(rep.NodesDown)), "nodes_down")
	}, "kind")
	r.GaugeFunc("gio_heal_last_pass_timestamp_seconds", "When the last healer pass started.", func(emit func(float64, ...string)) {
		if rep := n.LastHeal(); !rep.Started.IsZero() {
			emit(float64(rep.Started.Unix()))
		}
	})
	m := &n.metrics
	r.CounterFunc("gio_heal_passes_total", "Healer passes this node ran as leader.", func(emit func(float64, ...string)) {
		emit(float64(m.healPasses.Load()))
	})
	r.CounterFunc("gio_heal_shards_total", "Blobs repaired by the healer, by action.", func(emit func(float64, ...string)) {
		emit(float64(m.healCopied.Load()), "copied")
		emit(float64(m.healRebuilt.Load()), "rebuilt")
		emit(float64(m.healRemoved.Load()), "removed")
		emit(float64(m.healFailed.Load()), "failed")
		emit(float64(m.gcDeleted.Load()), "gc_deleted")
	}, "action")
	r.CounterFunc("gio_scrub_corrupt_shards_total", "Shards this node's scrubber found corrupt and set aside.", func(emit func(float64, ...string)) {
		emit(float64(m.scrubCorrupt.Load()))
	})
	r.CounterFunc("gio_shard_received_bytes_total", "Shard bytes read from other nodes.", func(emit func(float64, ...string)) {
		emit(float64(m.shardBytesIn.Load()))
	})
}

func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}
