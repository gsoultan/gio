package s3api

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/gsoultan/gio/lifecycle"
	"github.com/gsoultan/gio/meta"
	"github.com/gsoultan/gio/s3err"
)

func lifecycleError(err error) error {
	var le *lifecycle.Error
	if !errors.As(err, &le) {
		return err
	}
	switch le.Code {
	case "MalformedXML":
		return s3err.MalformedXML.WithMessage(le.Msg)
	case "NotImplemented":
		return s3err.NotImplemented.WithMessage(le.Msg)
	case "InvalidStorageClass":
		return s3err.InvalidStorageClass.WithMessage(le.Msg)
	}
	return s3err.InvalidArgument.WithMessage(le.Msg)
}

func (s *Server) putBucketLifecycle(w http.ResponseWriter, req *request) error {
	if _, err := s.bucketFor(req, req.bucket, "", actPutLifecycleConfiguration); err != nil {
		return err
	}
	body, err := bodyReader(req, req.auth.ContentLength)
	if err != nil {
		return err
	}
	raw, err := io.ReadAll(io.LimitReader(body, 2<<20))
	if err != nil {
		return err
	}
	cfg, err := lifecycle.Parse(raw)
	if err != nil {
		return lifecycleError(err)
	}
	if err := s.checkLifecycleClasses(cfg); err != nil {
		return err
	}
	cfg.Xmlns = xmlns
	cfg.AssignIDs()
	doc, err := xml.Marshal(cfg)
	if err != nil {
		return err
	}
	if err := s.Meta.UpdateBucket(req.bucket, func(b *meta.Bucket) error {
		b.Lifecycle = string(doc)
		return nil
	}); err != nil {
		return err
	}
	w.WriteHeader(http.StatusOK)
	return nil
}

func (s *Server) getBucketLifecycle(w http.ResponseWriter, req *request) error {
	b, err := s.bucketFor(req, req.bucket, "", actGetLifecycleConfiguration)
	if err != nil {
		return err
	}
	if b.Lifecycle == "" {
		return s3err.NoSuchLifecycleConfiguration
	}
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusOK)
	io.WriteString(w, xml.Header)
	_, err = io.WriteString(w, b.Lifecycle)
	return err
}

func (s *Server) deleteBucketLifecycle(w http.ResponseWriter, req *request) error {
	if _, err := s.bucketFor(req, req.bucket, "", actPutLifecycleConfiguration); err != nil {
		return err
	}
	if err := s.Meta.UpdateBucket(req.bucket, func(b *meta.Bucket) error {
		b.Lifecycle = ""
		return nil
	}); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) day() time.Duration {
	if s.LifecycleDay > 0 {
		return s.LifecycleDay
	}
	return 24 * time.Hour
}

// expirationHeader returns the x-amz-expiration value for a current
// object version, or "" when no rule expires it.
func (s *Server) expirationHeader(b meta.Bucket, o *meta.Object) string {
	if b.Lifecycle == "" || o.DeleteMarker || (o.VersionID != "" && !o.IsLatest && b.Versioning != "") {
		return ""
	}
	cfg, err := lifecycle.Parse([]byte(b.Lifecycle))
	if err != nil {
		return ""
	}
	var best time.Time
	bestID := ""
	for i := range cfg.Rules {
		r := &cfg.Rules[i]
		if !r.Enabled() || !r.Matches(o.Key, o.Tags, o.Size) {
			continue
		}
		if t, ok := r.ExpiresAt(o.Modified, s.day()); ok && (best.IsZero() || t.Before(best)) {
			best, bestID = t, r.ID
		}
	}
	if best.IsZero() {
		return ""
	}
	return fmt.Sprintf(`expiry-date="%s", rule-id="%s"`, best.UTC().Format(http.TimeFormat), bestID)
}

// LifecycleStats counts what one lifecycle pass did.
type LifecycleStats struct {
	Expired         int // current versions expired
	NoncurrentGone  int // noncurrent versions removed
	MarkersRemoved  int // expired delete markers removed
	UploadsAborted  int // incomplete multipart uploads aborted
	Transitioned    int // versions moved to another storage class
	BucketsScanned  int
	VersionsScanned int
}

// RunLifecycle applies every bucket's lifecycle rules once. Long-running
// servers call it periodically; see cmd/gio.
func (s *Server) RunLifecycle(ctx context.Context) (LifecycleStats, error) {
	var st LifecycleStats
	buckets, err := s.Meta.ListBuckets()
	if err != nil {
		return st, err
	}
	for _, b := range buckets {
		if b.Lifecycle == "" {
			continue
		}
		if err := ctx.Err(); err != nil {
			return st, err
		}
		cfg, err := lifecycle.Parse([]byte(b.Lifecycle))
		if err != nil {
			s.log().Warn("stored lifecycle configuration does not parse", "bucket", b.Name, "err", err)
			continue
		}
		st.BucketsScanned++
		if err := s.lifecycleBucket(ctx, b, cfg, &st); err != nil {
			s.log().Warn("lifecycle pass failed", "bucket", b.Name, "err", err)
		}
	}
	return st, nil
}

func (s *Server) lifecycleBucket(ctx context.Context, b meta.Bucket, cfg *lifecycle.Configuration, st *LifecycleStats) error {
	now := s.now()
	day := s.day()
	var rules []*lifecycle.Rule
	for i := range cfg.Rules {
		if cfg.Rules[i].Enabled() {
			rules = append(rules, &cfg.Rules[i])
		}
	}

	// Walk every version, a key at a time, so noncurrent ages and "only a
	// delete marker left" can be judged with the whole key in view.
	var group []meta.Object
	flush := func() error {
		if len(group) > 0 {
			if err := s.lifecycleKey(ctx, b, rules, group, now, day, st); err != nil {
				return err
			}
		}
		group = group[:0]
		return nil
	}
	opts := meta.VersionListOptions{MaxKeys: maxListKeys}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		res, err := s.Meta.ListVersions(b.Name, opts)
		if err != nil {
			return err
		}
		for _, v := range res.Versions {
			st.VersionsScanned++
			if len(group) > 0 && group[0].Key != v.Key {
				if err := flush(); err != nil {
					return err
				}
			}
			group = append(group, v)
		}
		if !res.Truncated {
			break
		}
		opts.KeyMarker, opts.VersionIDMarker = res.NextKeyMarker, res.NextVersionIDMarker
	}
	if err := flush(); err != nil {
		return err
	}

	// Abort stale multipart uploads.
	uopts := meta.UploadListOptions{MaxUploads: maxListKeys}
	for {
		res, err := s.Meta.ListUploads(b.Name, uopts)
		if err != nil {
			return err
		}
		for _, u := range res.Uploads {
			for _, r := range rules {
				a := r.AbortIncompleteMultipartUpload
				if a == nil || !r.Matches(u.Key, nil, 0) || now.Before(lifecycle.After(u.Initiated, a.DaysAfterInitiation, day)) {
					continue
				}
				parts, err := s.Meta.AbortUpload(b.Name, u.Key, u.ID)
				if err != nil && !errors.Is(err, meta.ErrUploadNotFound) {
					return err
				}
				for _, p := range parts {
					s.freeBlobs(p.Blob)
				}
				st.UploadsAborted++
				break
			}
		}
		if !res.Truncated {
			return nil
		}
		uopts.KeyMarker, uopts.UploadIDMarker = res.NextKeyMarker, res.NextIDMarker
	}
}

// lifecycleKey applies the rules to all versions of one key, newest first.
func (s *Server) lifecycleKey(ctx context.Context, b meta.Bucket, rules []*lifecycle.Rule, versions []meta.Object, now time.Time, day time.Duration, st *LifecycleStats) error {
	key := versions[0].Key
	remaining := len(versions)

	// Current version expiry.
	if cur := versions[0]; cur.IsLatest && !cur.DeleteMarker {
		for _, r := range rules {
			if !r.Matches(key, cur.Tags, cur.Size) {
				continue
			}
			if t, ok := r.ExpiresAt(cur.Modified, day); ok && !now.Before(t) {
				res, err := s.deleteVersion(b.Name, key, "", nil, s.lifecycleDelete())
				if err != nil {
					return err
				}
				st.Expired++
				if res.Marker == nil {
					remaining--
				}
				// The expired version is now noncurrent; it is judged
				// against noncurrent rules on a later pass.
				return nil
			}
		}
		for _, r := range rules {
			if !r.Matches(key, cur.Tags, cur.Size) {
				continue
			}
			if class, ok := r.TransitionDue(cur.Modified, now, day); ok && class != classOf(&cur) {
				s.lifecycleTransition(ctx, b, cur, class, st)
				break
			}
		}
	}

	// Noncurrent versions. A version became noncurrent when the next newer
	// version was written.
	noncurrentIdx := 0
	for i := 1; i < len(versions); i++ {
		v := versions[i]
		since := versions[i-1].Modified
		gone := false
		for _, r := range rules {
			n := r.NoncurrentVersionExpiration
			if n == nil || !r.Matches(key, v.Tags, v.Size) {
				continue
			}
			if noncurrentIdx < n.NewerNoncurrentVersions {
				continue
			}
			if now.Before(lifecycle.After(since, n.NoncurrentDays, day)) {
				continue
			}
			if _, err := s.deleteVersion(b.Name, key, v.VersionID, nil, s.lifecycleDelete()); err != nil {
				if errors.Is(err, errObjectLocked) {
					break // Object Lock keeps it; try again on a later pass.
				}
				return err
			}
			st.NoncurrentGone++
			remaining--
			gone = true
			break
		}
		if !gone && !v.DeleteMarker {
			for _, r := range rules {
				if !r.Matches(key, v.Tags, v.Size) {
					continue
				}
				if class, ok := r.NoncurrentTransitionDue(since, now, noncurrentIdx, day); ok && class != classOf(&v) {
					s.lifecycleTransition(ctx, b, v, class, st)
					break
				}
			}
		}
		noncurrentIdx++
	}

	// A delete marker with nothing left behind it is clutter.
	if cur := versions[0]; cur.IsLatest && cur.DeleteMarker && remaining == 1 {
		for _, r := range rules {
			e := r.Expiration
			if !r.Matches(key, nil, 0) || e == nil {
				continue
			}
			expiredMarker := e.ExpiredObjectDeleteMarker != nil && *e.ExpiredObjectDeleteMarker
			// A Days rule also cleans up expired delete markers, as in S3.
			if expiredMarker || e.Days > 0 {
				if _, err := s.deleteVersion(b.Name, key, cur.VersionID, nil, s.lifecycleDelete()); err != nil {
					return err
				}
				st.MarkersRemoved++
				break
			}
		}
	}
	return nil
}

// lifecycleTransition moves a version to class, logging failures for a
// later pass to retry.
func (s *Server) lifecycleTransition(ctx context.Context, b meta.Bucket, v meta.Object, class string, st *LifecycleStats) {
	if err := s.transition(ctx, b, v, class); err != nil {
		if !errors.Is(err, errTransitionRace) && ctx.Err() == nil {
			s.log().Warn("lifecycle transition failed", "bucket", b.Name, "key", v.Key, "version", v.VersionID, "class", class, "err", err)
		}
		return
	}
	st.Transitioned++
}

// lifecycleDelete is how lifecycle rules delete: they never remove a
// version that Object Lock protects.
func (s *Server) lifecycleDelete() meta.DeleteOptions {
	return meta.DeleteOptions{Cause: meta.CauseLifecycle, Guard: s.deleteGuard(false)}
}

// StartLifecycle runs RunLifecycle every interval until ctx ends.
func (s *Server) StartLifecycle(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		return
	}
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			if !s.leader() {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
				}
				continue
			}
			st, err := s.RunLifecycle(ctx)
			s.lifecycleActions.Add(int64(st.Expired + st.NoncurrentGone + st.MarkersRemoved + st.UploadsAborted + st.Transitioned))
			if err != nil && ctx.Err() == nil {
				s.log().Warn("lifecycle run failed", "err", err)
			} else if st.Expired+st.NoncurrentGone+st.MarkersRemoved+st.UploadsAborted+st.Transitioned > 0 {
				s.log().Info("lifecycle run", "expired", st.Expired, "noncurrent_removed", st.NoncurrentGone,
					"markers_removed", st.MarkersRemoved, "uploads_aborted", st.UploadsAborted, "transitioned", st.Transitioned)
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
}
