package s3api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/s3/manager"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/gsoultan/gio/lifecycle"
	"github.com/gsoultan/gio/meta"
	"github.com/gsoultan/gio/s3err"
)

// Tier is a remote storage tier: lifecycle transitions to its storage
// class move a version's bytes into a bucket on another S3 endpoint and
// free the local disk. Reads of a moved version are served from the
// tier transparently. Encrypted versions are moved as stored, so the
// tier only ever sees ciphertext.
type Tier struct {
	// StorageClass is the class lifecycle rules name to move versions
	// here, such as GLACIER or a name of your own like COLD.
	StorageClass string `json:"storageClass"`
	// Target is the id of a replication target: its endpoint and keys.
	Target string `json:"target"`
	// Bucket is the bucket on the target that holds the data.
	Bucket string `json:"bucket"`
	// Prefix is put in front of every key gio writes there.
	Prefix string `json:"prefix,omitempty"`
}

func (s *Server) tier(class string) (*Tier, *ReplicationTarget) {
	if s.Targets == nil || class == "" {
		return nil, nil
	}
	for i := range s.Targets.Tiers {
		if t := &s.Targets.Tiers[i]; t.StorageClass == class {
			return t, s.replicationTarget(t.Target)
		}
	}
	return nil, nil
}

func (s *Server) tierByName(name string) (*Tier, *ReplicationTarget) { return s.tier(name) }

// checkLifecycleClasses refuses transitions to a class that is neither an
// S3 storage class nor a configured tier.
func (s *Server) checkLifecycleClasses(cfg *lifecycle.Configuration) error {
	check := func(c string) error {
		if lifecycle.IsS3Class(c) {
			return nil
		}
		if t, _ := s.tier(c); t != nil {
			return nil
		}
		return s3err.InvalidStorageClass.WithMessage("The storage class " + c + " is not an S3 storage class or a tier of this server.")
	}
	for _, r := range cfg.Rules {
		for _, t := range r.Transitions {
			if err := check(t.StorageClass); err != nil {
				return err
			}
		}
		for _, t := range r.NoncurrentVersionTransitions {
			if err := check(t.StorageClass); err != nil {
				return err
			}
		}
	}
	return nil
}

// storedSegment returns n stored bytes of segment i of o from off, from
// the local engine or from the version's remote tier. n < 0 reads to the
// end of the segment.
func (s *Server) storedSegment(ctx context.Context, o *meta.Object, i int, off, n int64) (io.ReadCloser, error) {
	if o.Tier == nil {
		return s.Engine.Get(ctx, o.Segments[i].Blob, off, n)
	}
	t, rt := s.tierByName(o.Tier.Name)
	if t == nil || rt == nil || i >= len(o.Tier.Offsets) {
		return nil, s3err.ServiceUnavailable.WithMessage("The storage tier holding this object is not configured on this server.")
	}
	size := o.Tier.Sizes[i]
	if n < 0 || off+n > size {
		n = size - off
	}
	if n <= 0 {
		return io.NopCloser(strings.NewReader("")), nil
	}
	start := o.Tier.Offsets[i] + off
	out, err := s.replClient(rt).GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(t.Bucket), Key: aws.String(o.Tier.Key),
		Range: aws.String(fmt.Sprintf("bytes=%d-%d", start, start+n-1)),
	})
	if err != nil {
		s.log().Warn("tier read failed", "tier", o.Tier.Name, "key", o.Tier.Key, "err", err)
		return nil, s3err.ServiceUnavailable.WithMessage("The storage tier holding this object could not be read. Please retry.")
	}
	return out.Body, nil
}

// release frees the storage of a version that metadata no longer
// references: its local blobs, or its copy in a remote tier.
func (s *Server) release(o *meta.Object) {
	if o == nil || o.DeleteMarker {
		return
	}
	if o.Tier == nil {
		s.freeBlobs(o.Blobs()...)
		return
	}
	ref := *o.Tier
	go s.deleteFromTier(context.Background(), ref)
}

func (s *Server) deleteFromTier(ctx context.Context, ref meta.TierRef) {
	t, rt := s.tierByName(ref.Name)
	if t == nil || rt == nil {
		s.log().Warn("orphaned tier object: tier not configured", "tier", ref.Name, "key", ref.Key)
		return
	}
	if _, err := s.replClient(rt).DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(t.Bucket), Key: aws.String(ref.Key)}); err != nil {
		s.log().Warn("orphaned tier object", "tier", ref.Name, "key", ref.Key, "err", err)
	}
}

var errTransitionRace = errors.New("tier: the version changed while it was moved")

// transition moves one version to storage class class. Without a tier for
// the class only the label changes and the bytes stay local.
func (s *Server) transition(ctx context.Context, b meta.Bucket, o meta.Object, class string) error {
	if o.DeleteMarker || classOf(&o) == class {
		return nil
	}
	same := func(cur *meta.Object) bool {
		return cur.ETag == o.ETag && cur.Seq == o.Seq && slices.Equal(cur.Blobs(), o.Blobs()) &&
			(cur.Tier == nil) == (o.Tier == nil) && (cur.Tier == nil || cur.Tier.Key == o.Tier.Key)
	}
	t, rt := s.tier(class)
	if t == nil || rt == nil {
		return s.Meta.UpdateObject(b.Name, o.Key, o.VersionID, func(cur *meta.Object) error {
			if !same(cur) {
				return errTransitionRace
			}
			cur.StorageClass = class
			return nil
		})
	}
	if o.Tier != nil && o.Tier.Name == t.StorageClass {
		return nil
	}
	// The stored size of each segment: an encrypted blob is larger than
	// its plaintext.
	ref := &meta.TierRef{Name: t.StorageClass, Key: t.Prefix + b.Name + "/" + o.Key + "/" + randomHex(12)}
	var total int64
	for i, seg := range o.Segments {
		size := seg.Size
		switch {
		case o.Tier != nil:
			size = o.Tier.Sizes[i]
		case o.SSE != nil:
			info, err := s.Engine.Stat(ctx, seg.Blob)
			if err != nil {
				return err
			}
			size = info.Size
		}
		ref.Offsets = append(ref.Offsets, total)
		ref.Sizes = append(ref.Sizes, size)
		total += size
	}
	pr, pw := io.Pipe()
	go func() {
		for i := range o.Segments {
			rc, err := s.storedSegment(ctx, &o, i, 0, -1)
			if err != nil {
				pw.CloseWithError(err)
				return
			}
			n, err := io.Copy(pw, rc)
			rc.Close()
			if err == nil && n != ref.Sizes[i] {
				err = fmt.Errorf("tier: segment %d is %d bytes, expected %d", i, n, ref.Sizes[i])
			}
			if err != nil {
				pw.CloseWithError(err)
				return
			}
		}
		pw.Close()
	}()
	up := manager.NewUploader(s.replClient(rt), func(u *manager.Uploader) { u.PartSize = 64 << 20 })
	_, err := up.Upload(ctx, &s3.PutObjectInput{
		Bucket: aws.String(t.Bucket), Key: aws.String(ref.Key), Body: pr,
		ContentType: aws.String("application/octet-stream"),
		Metadata:    map[string]string{"gio-bucket": b.Name, "gio-version": o.VersionID},
	})
	pr.CloseWithError(err)
	if err != nil {
		return fmt.Errorf("tier %s: upload: %w", t.StorageClass, err)
	}
	err = s.Meta.UpdateObject(b.Name, o.Key, o.VersionID, func(cur *meta.Object) error {
		if !same(cur) {
			return errTransitionRace
		}
		cur.Tier, cur.StorageClass = ref, class
		return nil
	})
	if err != nil {
		s.deleteFromTier(context.WithoutCancel(ctx), *ref)
		return err
	}
	// The old copy is no longer referenced.
	s.release(&o)
	s.log().Info("version moved to tier", "bucket", b.Name, "key", o.Key, "version", o.VersionID, "tier", t.StorageClass, "bytes", total)
	return nil
}

func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}
