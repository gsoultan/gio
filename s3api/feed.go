package s3api

import (
	"context"
	"encoding/binary"
	"sync/atomic"
	"time"

	"github.com/gsoultan/gio/meta"
)

// The change feed: every object version created or removed is appended to
// the metadata change log in the same transaction as the change. Event
// notifications and bucket replication each read the log from their own
// cursor, so a change is delivered at least once even across crashes and
// leader changes. Entries every consumer has passed are trimmed.

type feedConsumer struct {
	name string
	// handle processes one change. An error means try again later.
	handle func(ctx context.Context, c meta.Change) error
	// maxAttempts bounds retries of one change; then it is dropped and
	// the consumer moves on. 0 retries forever.
	maxAttempts int
}

type feedCounters struct {
	Delivered, Retried, Dropped atomic.Int64
}

// FeedStats counts change feed work, for metrics.
type FeedStats struct {
	Delivered, Retried, Dropped int64
}

// FeedStats returns the change feed counters.
func (s *Server) FeedStats() FeedStats {
	return FeedStats{s.feedStats.Delivered.Load(), s.feedStats.Retried.Load(), s.feedStats.Dropped.Load()}
}

// feedBackoff is the first wait before a failed delivery is retried.
var feedBackoff = 200 * time.Millisecond

func cursorKey(name string) string { return "feed.cursor." + name }

func (s *Server) cursor(name string) uint64 {
	raw, err := s.Meta.GetConfig(cursorKey(name))
	if err != nil || len(raw) != 8 {
		return 0
	}
	return binary.BigEndian.Uint64(raw)
}

func (s *Server) setCursor(name string, n uint64) error {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], n)
	return s.Meta.PutConfig(cursorKey(name), b[:])
}

func (s *Server) consumers() []feedConsumer {
	return []feedConsumer{
		{name: "notify", handle: s.notify, maxAttempts: 10},
		{name: "replicate", handle: s.replicate, maxAttempts: 8},
	}
}

// RunFeed processes pending changes once for every consumer and trims the
// change log. It returns the number of changes handled.
func (s *Server) RunFeed(ctx context.Context) (int, error) {
	total := 0
	low := uint64(0)
	for i, c := range s.consumers() {
		n, cur, err := s.runConsumer(ctx, c)
		total += n
		if err != nil {
			return total, err
		}
		if i == 0 || cur < low {
			low = cur
		}
	}
	if low > 0 {
		if _, err := s.Meta.TrimChanges(low); err != nil {
			return total, err
		}
	}
	return total, nil
}

func (s *Server) runConsumer(ctx context.Context, c feedConsumer) (int, uint64, error) {
	cur := s.cursor(c.name)
	done := 0
	for ctx.Err() == nil {
		changes, err := s.Meta.Changes(cur, 256)
		if err != nil {
			return done, cur, err
		}
		if len(changes) == 0 {
			break
		}
		for _, ch := range changes {
			if err := s.deliver(ctx, c, ch); err != nil {
				// Keep the change for the next run.
				s.setCursor(c.name, cur)
				return done, cur, nil
			}
			cur = ch.Seq
			done++
		}
		if err := s.setCursor(c.name, cur); err != nil {
			return done, cur, err
		}
	}
	return done, cur, nil
}

// deliver retries one change with backoff, up to the consumer's limit.
func (s *Server) deliver(ctx context.Context, c feedConsumer, ch meta.Change) error {
	wait := feedBackoff
	for attempt := 1; ; attempt++ {
		err := c.handle(ctx, ch)
		if err == nil {
			s.feedStats.Delivered.Add(1)
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if c.maxAttempts > 0 && attempt >= c.maxAttempts {
			s.feedStats.Dropped.Add(1)
			s.log().Error("giving up on change", "consumer", c.name, "bucket", ch.Bucket, "key", ch.Key,
				"version", ch.VersionID, "event", ch.Event, "err", err)
			if c.name == "replicate" && ch.VersionID != "" {
				s.setReplication(ch, meta.ReplicationFailed)
			}
			return nil
		}
		s.feedStats.Retried.Add(1)
		s.log().Warn("change delivery failed, retrying", "consumer", c.name, "bucket", ch.Bucket, "key", ch.Key,
			"attempt", attempt, "err", err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
		wait = min(wait*2, 30*time.Second)
	}
}

// StartFeed runs the change feed every interval on the leader.
func (s *Server) StartFeed(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		return
	}
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			if s.leader() {
				if _, err := s.RunFeed(ctx); err != nil && ctx.Err() == nil {
					s.log().Warn("change feed", "err", err)
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
}
