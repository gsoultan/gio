package cluster

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/gsoultan/gio/engine"
	"github.com/gsoultan/gio/engine/erasure"
)

// HealReport summarizes one healer pass.
type HealReport struct {
	Started  time.Time     `json:"started"`
	Duration time.Duration `json:"duration"`
	// Blobs is how many blobs metadata references.
	Blobs   int `json:"blobs"`
	Copied  int `json:"copied"`
	Rebuilt int `json:"rebuilt"`
	Removed int `json:"removed"`
	// Failed counts blobs the pass could not repair; Missing counts
	// referenced blobs with no shard on any reachable node.
	Failed    int      `json:"failed"`
	Missing   int      `json:"missing"`
	GCDeleted int      `json:"gcDeleted"`
	NodesDown []string `json:"nodesDown,omitempty"`
	// Drained lists nodes removed from the cluster after this pass.
	Drained []string `json:"drained,omitempty"`
}

// LastHeal returns the most recent healer report.
func (n *Node) LastHeal() HealReport {
	n.reportMu.Lock()
	defer n.reportMu.Unlock()
	return n.report
}

func (n *Node) healLoop() {
	defer n.wg.Done()
	t := time.NewTicker(n.opts.HealInterval)
	defer t.Stop()
	for {
		select {
		case <-n.stop:
			return
		case <-t.C:
		case <-n.healNow:
		}
		if !n.IsLeader() {
			continue
		}
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			select {
			case <-n.stop:
			case <-ctx.Done():
			}
			cancel()
		}()
		rep := n.HealPass(ctx)
		cancel()
		n.reportMu.Lock()
		n.report = rep
		n.reportMu.Unlock()
		if rep.Failed > 0 || rep.Missing > 0 || rep.Copied+rep.Rebuilt+rep.Removed+rep.GCDeleted > 0 {
			n.log.Info("heal pass", "blobs", rep.Blobs, "copied", rep.Copied, "rebuilt", rep.Rebuilt,
				"removed", rep.Removed, "gc", rep.GCDeleted, "failed", rep.Failed, "missing", rep.Missing,
				"nodes_down", rep.NodesDown, "took", rep.Duration.Round(time.Millisecond))
		}
	}
}

type blobState struct {
	loc    erasure.Locations
	total  int
	newest time.Time
}

// HealPass checks every referenced blob against placement, repairs and
// moves shards, deletes unreferenced shards older than the grace period,
// and finishes removing drained nodes. It runs on the leader.
func (n *Node) HealPass(ctx context.Context) (rep HealReport) {
	rep.Started = time.Now()
	defer func() {
		rep.Duration = time.Since(rep.Started)
		n.metrics.healPasses.Add(1)
		n.metrics.healCopied.Add(int64(rep.Copied))
		n.metrics.healRebuilt.Add(int64(rep.Rebuilt))
		n.metrics.healRemoved.Add(int64(rep.Removed))
		n.metrics.healFailed.Add(int64(rep.Failed))
		n.metrics.gcDeleted.Add(int64(rep.GCDeleted))
	}()
	// A new leader may not have applied all it has of the log yet, and would
	// take blobs for garbage that only the rest of it refers to.
	if err := n.raft.Barrier(time.Minute).Error(); err != nil {
		n.log.Warn("heal: waiting for the metadata", "err", err)
		rep.Failed++
		return rep
	}
	if rust, ok := n.Blobs.(*rustEngine); ok {
		if err := rust.heal(ctx, &rep); !errors.Is(err, errNeedsTLS) {
			return rep
		}
	}
	nodes := n.All()
	down := map[string]bool{}
	blobs := map[engine.BlobID]*blobState{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, node := range nodes {
		wg.Add(1)
		go func(node string) {
			defer wg.Done()
			local := map[engine.BlobID][]ShardEntry{}
			err := n.listShards(ctx, node, func(e ShardEntry) error {
				local[e.Blob] = append(local[e.Blob], e)
				return nil
			})
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				down[node] = true
				rep.NodesDown = append(rep.NodesDown, node)
				return
			}
			for id, es := range local {
				b := blobs[id]
				if b == nil {
					b = &blobState{loc: erasure.Locations{}}
					blobs[id] = b
				}
				for _, e := range es {
					b.loc[e.Index] = append(b.loc[e.Index], node)
					b.total = max(b.total, e.Total)
					if e.Modified.After(b.newest) {
						b.newest = e.Modified
					}
				}
			}
		}(node)
	}
	wg.Wait()

	referenced := map[engine.BlobID]bool{}
	if err := n.store.ForEachBlob(func(id engine.BlobID) error {
		referenced[id] = true
		return ctx.Err()
	}); err != nil {
		n.log.Warn("heal: reading metadata", "err", err)
		rep.Failed++
		return rep
	}
	rep.Blobs = len(referenced)

	active := n.Active()
	work := make(chan engine.BlobID)
	var hw sync.WaitGroup
	for i := 0; i < 8; i++ {
		hw.Add(1)
		go func() {
			defer hw.Done()
			for id := range work {
				res, err := n.Engine.Heal(ctx, id, blobs[id].loc, down)
				mu.Lock()
				rep.Copied += res.Copied
				rep.Rebuilt += res.Rebuilt
				rep.Removed += res.Removed
				if err != nil {
					rep.Failed++
					n.log.Warn("heal blob", "blob", id, "err", err)
				}
				mu.Unlock()
			}
		}()
	}
	for id := range referenced {
		if ctx.Err() != nil {
			break
		}
		b := blobs[id]
		if b == nil {
			if len(down) == 0 {
				rep.Missing++
				n.log.Error("blob has no shards on any node", "blob", id)
			} else {
				rep.Failed++
			}
			continue
		}
		if needsHeal(id, b, active, down) {
			work <- id
		}
	}
	close(work)
	hw.Wait()

	// Garbage: shards no metadata points at, old enough that no write
	// still in flight can be about to reference them.
	cutoff := rep.Started.Add(-n.opts.GCGrace)
	for id, b := range blobs {
		if referenced[id] || b.newest.After(cutoff) || ctx.Err() != nil {
			continue
		}
		holders := map[string]bool{}
		for _, ns := range b.loc {
			for _, node := range ns {
				holders[node] = true
			}
		}
		for node := range holders {
			if err := n.DeleteShard(ctx, node, id, -1); err == nil {
				rep.GCDeleted++
			}
		}
	}

	perNode := map[string]int{}
	for id, b := range blobs {
		if referenced[id] {
			for _, holders := range b.loc {
				for _, node := range holders {
					perNode[node]++
				}
			}
		}
	}
	n.finishDraining(ctx, &rep, down, perNode)
	return rep
}

// finishDraining removes the draining nodes that nothing depends on any more.
// used has how much of what is in use was found on each node before the pass.
func (n *Node) finishDraining(ctx context.Context, rep *HealReport, down map[string]bool, used map[string]int) {
	m := n.Members()
	for _, id := range m.ids(StateDraining) {
		switch {
		case ctx.Err() != nil:
			return
		case down[id] && (rep.Failed > 0 || rep.Missing > 0):
		case !down[id] && used[id] > 0:
			// What was just moved off it is gone now; the next pass has a
			// fresh listing.
			if rep.Copied+rep.Rebuilt+rep.Removed > 0 {
				n.TriggerHeal()
			} else {
				time.AfterFunc(time.Minute, n.TriggerHeal)
			}
		default:
			rep.Drained = append(rep.Drained, id)
			n.finishRemoval(id)
		}
	}
}

// needsHeal decides from the listing alone whether a blob's shards are
// exactly where placement wants them.
func needsHeal(id engine.BlobID, b *blobState, active []string, down map[string]bool) bool {
	if len(active) == 0 {
		return false
	}
	rank := erasure.Rank(id, active)
	for idx := 0; idx < b.total; idx++ {
		target := rank[idx%len(rank)]
		if down[target] {
			continue
		}
		if len(b.loc[idx]) != 1 || b.loc[idx][0] != target {
			return true
		}
	}
	for idx := range b.loc {
		if idx >= b.total {
			return true
		}
	}
	return false
}

func (n *Node) scrubLoop() {
	defer n.wg.Done()
	if n.opts.ScrubInterval < 0 || n.shards == nil {
		return
	}
	t := time.NewTicker(n.opts.ScrubInterval)
	defer t.Stop()
	for {
		select {
		case <-n.stop:
			return
		case <-t.C:
		}
		res, err := n.shards.Scrub(n.stop)
		if err != nil {
			n.log.Warn("scrub", "err", err)
		}
		if res.Corrupt > 0 {
			n.metrics.scrubCorrupt.Add(int64(res.Corrupt))
			n.log.Error("scrub found corrupt shards; the healer will rebuild them", "corrupt", res.Corrupt, "checked", res.Checked)
		}
	}
}
