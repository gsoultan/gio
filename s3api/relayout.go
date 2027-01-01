package s3api

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/gsoultan/gio/engine"
	"github.com/gsoultan/gio/meta"
)

// Changing the erasure layout of a live cluster: new blobs take the new
// data and parity counts at once, and this pass rewrites existing ones.
// The engine copies each blob stored with another layout to a new blob,
// which gets the current layout, and the version's segment is pointed at
// the copy in one metadata transaction; then the old blob is freed. Reads
// never notice: every blob's footer records its own layout, and a version
// that changes while it is copied is left for the next pass.

// relayoutDoneKey records the last layout epoch the pass finished.
const relayoutDoneKey = "relayout.done"

// relayouter is the part of the cluster engine the pass needs.
type relayouter interface {
	// Relayout stores a blob under a new id if its layout is not the one
	// that new blobs get, and says whether it was.
	Relayout(ctx context.Context, id engine.BlobID) (to engine.BlobID, moved bool, err error)
}

type relayoutState struct {
	once sync.Once
	now  chan struct{}
	mu   sync.Mutex
	last RelayoutStats
}

func (r *relayoutState) ch() chan struct{} {
	r.once.Do(func() { r.now = make(chan struct{}, 1) })
	return r.now
}

// RelayoutStats reports a relayout pass.
type RelayoutStats struct {
	Epoch     int           `json:"epoch"`
	Scanned   int           `json:"scanned"`
	Rewritten int           `json:"rewritten"`
	Skipped   int           `json:"skipped"`
	Failed    int           `json:"failed"`
	Finished  time.Time     `json:"finished"`
	Duration  time.Duration `json:"duration"`
}

// LastRelayout returns the report of the latest relayout pass.
func (s *Server) LastRelayout() RelayoutStats {
	s.relayout.mu.Lock()
	defer s.relayout.mu.Unlock()
	return s.relayout.last
}

// TriggerRelayout asks the relayout loop to check the layout now.
func (s *Server) TriggerRelayout() {
	select {
	case s.relayout.ch() <- struct{}{}:
	default:
	}
}

func (s *Server) relayoutDone() int {
	raw, err := s.Meta.GetConfig(relayoutDoneKey)
	if err != nil || raw == nil {
		return 0
	}
	n, _ := strconv.Atoi(string(raw))
	return n
}

// RelayoutPending says whether blobs may still have an old layout.
func (s *Server) RelayoutPending() bool {
	if s.LayoutEpoch == nil {
		return false
	}
	_, ok := s.Engine.(relayouter)
	return ok && s.LayoutEpoch() > s.relayoutDone()
}

// StartRelayout checks every interval, and whenever TriggerRelayout is
// called, whether the layout changed since the last finished pass, and
// runs one on the leader if so. A pass that leaves anything behind is
// retried at the next check.
func (s *Server) StartRelayout(ctx context.Context, interval time.Duration) {
	if s.LayoutEpoch == nil || interval <= 0 {
		return
	}
	if _, ok := s.Engine.(relayouter); !ok {
		return
	}
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			if s.leader() && s.RelayoutPending() {
				st, err := s.RunRelayout(ctx)
				if err != nil && ctx.Err() == nil {
					s.log().Warn("relayout pass failed", "err", err)
				} else if st.Rewritten+st.Failed+st.Skipped > 0 {
					s.log().Info("relayout pass", "epoch", st.Epoch, "rewritten", st.Rewritten,
						"skipped", st.Skipped, "failed", st.Failed, "took", st.Duration.Round(time.Millisecond))
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			case <-s.relayout.ch():
			}
		}
	}()
}

// RunRelayout rewrites every object version whose blobs have another
// layout than new blobs get now. When nothing is left behind it records
// the layout epoch as done.
func (s *Server) RunRelayout(ctx context.Context) (RelayoutStats, error) {
	start := time.Now()
	var st RelayoutStats
	defer func() {
		st.Finished, st.Duration = time.Now(), time.Since(start)
		s.relayout.mu.Lock()
		s.relayout.last = st
		s.relayout.mu.Unlock()
	}()
	rl, ok := s.Engine.(relayouter)
	if !ok {
		return st, errors.New("the storage engine has no erasure layout")
	}
	if s.LayoutEpoch != nil {
		st.Epoch = s.LayoutEpoch()
	}
	buckets, err := s.Meta.ListBuckets()
	if err != nil {
		return st, err
	}
	for _, b := range buckets {
		opts := meta.VersionListOptions{MaxKeys: maxListKeys}
		for {
			if err := ctx.Err(); err != nil {
				return st, err
			}
			res, err := s.Meta.ListVersions(b.Name, opts)
			if err != nil {
				return st, err
			}
			for _, v := range res.Versions {
				if v.DeleteMarker || v.Tier != nil {
					continue
				}
				st.Scanned++
				switch err := s.relayoutVersion(ctx, rl, b.Name, v); {
				case err == nil:
				case errors.Is(err, errRelayoutNone),
					errors.Is(err, meta.ErrObjectNotFound), errors.Is(err, meta.ErrBucketNotFound):
					// Nothing to do, or the version is gone.
					continue
				case errors.Is(err, errRelayoutRace):
					st.Skipped++
					continue
				default:
					if ctx.Err() != nil {
						return st, ctx.Err()
					}
					st.Failed++
					s.log().Warn("relayout", "bucket", b.Name, "key", v.Key, "version", v.VersionID, "err", err)
					continue
				}
				st.Rewritten++
			}
			if !res.Truncated {
				break
			}
			opts.KeyMarker, opts.VersionIDMarker = res.NextKeyMarker, res.NextVersionIDMarker
		}
	}
	if st.Failed == 0 && st.Skipped == 0 && st.Epoch > 0 {
		if err := s.Meta.UpdateConfig(relayoutDoneKey, func(old []byte) ([]byte, error) {
			if n, _ := strconv.Atoi(string(old)); n >= st.Epoch {
				return old, nil
			}
			return []byte(strconv.Itoa(st.Epoch)), nil
		}); err != nil {
			return st, err
		}
	} else if st.Skipped > 0 {
		// Versions that changed under the pass get another look soon.
		go func() {
			select {
			case <-ctx.Done():
			case <-time.After(time.Minute):
				s.TriggerRelayout()
			}
		}()
	}
	return st, nil
}

var (
	errRelayoutNone = errors.New("relayout: nothing to do")
	errRelayoutRace = errors.New("relayout: the version changed while it was rewritten")
)

// relayoutHold is how long copies may wait for the version to point at them.
// The healer takes blobs without a reference for garbage after an hour, and a
// large version has more of them than can be copied in that time.
const relayoutHold = 5 * time.Minute

// relayoutVersion rewrites the blobs of one version that need it.
func (s *Server) relayoutVersion(ctx context.Context, rl relayouter, bucket string, o meta.Object) (err error) {
	blobs := o.Blobs() // as the version should still have them
	moved := map[engine.BlobID]engine.BlobID{}
	var since time.Time
	defer func() {
		if err != nil {
			s.freeBlobs(slices.Collect(maps.Values(moved))...)
		}
	}()
	swap := func() error {
		err := s.Meta.UpdateObject(bucket, o.Key, o.VersionID, func(cur *meta.Object) error {
			if cur.Seq != o.Seq || cur.ETag != o.ETag || cur.Tier != nil || !slices.Equal(cur.Blobs(), blobs) {
				return errRelayoutRace
			}
			for i := range cur.Segments {
				if id, ok := moved[cur.Segments[i].Blob]; ok {
					cur.Segments[i].Blob = id
				}
			}
			return nil
		})
		if err != nil {
			if !errors.Is(err, errRelayoutRace) && !errors.Is(err, meta.ErrObjectNotFound) && !errors.Is(err, meta.ErrBucketNotFound) {
				// It may have happened all the same, and then the version
				// needs the copies. If not, the healer deletes them.
				clear(moved)
			}
			return err
		}
		for i, id := range blobs {
			if to, ok := moved[id]; ok {
				blobs[i] = to
			}
		}
		s.freeBlobs(slices.Collect(maps.Keys(moved))...)
		clear(moved)
		return nil
	}
	result := errRelayoutNone
	seen := map[engine.BlobID]bool{}
	for _, seg := range o.Segments {
		if seen[seg.Blob] {
			continue
		}
		seen[seg.Blob] = true
		to, ok, err := rl.Relayout(ctx, seg.Blob)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		if len(moved) == 0 {
			since = time.Now()
		}
		moved[seg.Blob] = to
		result = nil
		if time.Since(since) > relayoutHold {
			if err := swap(); err != nil {
				return err
			}
		}
	}
	if len(moved) > 0 {
		return swap()
	}
	return result
}
