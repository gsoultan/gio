package s3api

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/feature/s3/manager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/gsoultan/gio/meta"
	"github.com/gsoultan/gio/s3err"
)

// replicaHeader marks a write made by bucket replication. The receiving
// gio records the object as a REPLICA and never replicates it again, which
// keeps two-way replication between sites from looping.
const replicaHeader = "X-Gio-Replication"

// replicationXML is a ReplicationConfiguration. A rule's destination
// bucket ARN names a replication target from the targets file and a
// bucket there: arn:gio:replication::<target id>:<bucket>. With exactly
// one target defined, arn:aws:s3:::<bucket> also works.
type replicationXML struct {
	XMLName xml.Name          `xml:"ReplicationConfiguration"`
	Xmlns   string            `xml:"xmlns,attr,omitempty"`
	Role    string            `xml:"Role,omitempty"`
	Rules   []replicationRule `xml:"Rule"`
}

type replicationRule struct {
	ID       string `xml:"ID,omitempty"`
	Priority int    `xml:"Priority,omitempty"`
	Status   string `xml:"Status"`
	Prefix   string `xml:"Prefix,omitempty"`
	Filter   *struct {
		Prefix string  `xml:"Prefix,omitempty"`
		Tag    *tagXML `xml:"Tag,omitempty"`
		And    *struct {
			Prefix string   `xml:"Prefix,omitempty"`
			Tags   []tagXML `xml:"Tag"`
		} `xml:"And,omitempty"`
	} `xml:"Filter,omitempty"`
	DeleteMarkerReplication *struct {
		Status string `xml:"Status"`
	} `xml:"DeleteMarkerReplication,omitempty"`
	Destination struct {
		Bucket       string `xml:"Bucket"`
		StorageClass string `xml:"StorageClass,omitempty"`
	} `xml:"Destination"`
	ExistingObjectReplication *struct {
		Status string `xml:"Status"`
	} `xml:"ExistingObjectReplication,omitempty"`
}

func (r *replicationRule) prefix() string {
	if r.Filter != nil {
		if r.Filter.And != nil {
			return r.Filter.And.Prefix
		}
		return r.Filter.Prefix
	}
	return r.Prefix
}

func (r *replicationRule) tags() []tagXML {
	if r.Filter == nil {
		return nil
	}
	if r.Filter.And != nil {
		return r.Filter.And.Tags
	}
	if r.Filter.Tag != nil {
		return []tagXML{*r.Filter.Tag}
	}
	return nil
}

func (r *replicationRule) matches(key string, tags map[string]string) bool {
	if r.Status != "Enabled" || !strings.HasPrefix(key, r.prefix()) {
		return false
	}
	for _, t := range r.tags() {
		if tags[t.Key] != t.Value {
			return false
		}
	}
	return true
}

func (s *Server) replicationTarget(id string) *ReplicationTarget {
	if s.Targets == nil {
		return nil
	}
	for i := range s.Targets.Replication {
		if s.Targets.Replication[i].ID == id {
			return &s.Targets.Replication[i]
		}
	}
	return nil
}

// destination resolves a rule's destination ARN.
func (s *Server) destination(arn string) (*ReplicationTarget, string, bool) {
	if b, ok := strings.CutPrefix(arn, "arn:aws:s3:::"); ok && s.Targets != nil && len(s.Targets.Replication) == 1 && b != "" {
		return &s.Targets.Replication[0], b, true
	}
	p := strings.Split(arn, ":")
	if len(p) != 6 || p[0] != "arn" || p[1] != "gio" || p[2] != "replication" || p[5] == "" {
		return nil, "", false
	}
	t := s.replicationTarget(p[4])
	return t, p[5], t != nil
}

func (s *Server) parseReplication(raw []byte) (*replicationXML, error) {
	var c replicationXML
	if err := xml.Unmarshal(raw, &c); err != nil {
		return nil, s3err.MalformedXML
	}
	if len(c.Rules) == 0 || len(c.Rules) > 1000 {
		return nil, s3err.MalformedXML.WithMessage("A replication configuration needs between 1 and 1000 rules.")
	}
	ids := map[string]bool{}
	for i := range c.Rules {
		r := &c.Rules[i]
		if r.ID == "" {
			r.ID = fmt.Sprintf("rule-%d", i+1)
		}
		if ids[r.ID] {
			return nil, s3err.InvalidArgument.WithMessage("Rule IDs must be unique.")
		}
		ids[r.ID] = true
		if r.Status != "Enabled" && r.Status != "Disabled" {
			return nil, s3err.MalformedXML.WithMessage("Rule Status must be Enabled or Disabled.")
		}
		if _, _, ok := s.destination(r.Destination.Bucket); !ok {
			return nil, s3err.InvalidArgument.WithMessage("Destination bucket " + r.Destination.Bucket +
				" must be arn:gio:replication::<target id>:<bucket> with a target from the server's targets file.")
		}
		if r.ExistingObjectReplication != nil && r.ExistingObjectReplication.Status == "Enabled" {
			return nil, s3err.NotImplemented.WithMessage("Replicating existing objects is not supported.")
		}
	}
	c.Xmlns = xmlns
	return &c, nil
}

// replicationRuleFor picks the highest-priority enabled rule for a key.
func (s *Server) replicationRuleFor(b meta.Bucket, key string, tags map[string]string) *replicationRule {
	if b.Replication == "" {
		return nil
	}
	c, err := s.parseReplication([]byte(b.Replication))
	if err != nil {
		return nil
	}
	sort.SliceStable(c.Rules, func(i, j int) bool { return c.Rules[i].Priority > c.Rules[j].Priority })
	for i := range c.Rules {
		if c.Rules[i].matches(key, tags) {
			return &c.Rules[i]
		}
	}
	return nil
}

// markReplication sets a new version's replication state before it is
// stored: REPLICA for writes from another site, PENDING when a rule will
// copy it.
func (s *Server) markReplication(req *request, b meta.Bucket, o *meta.Object) {
	switch {
	case req.Header.Get(replicaHeader) == "replica":
		o.Replication = meta.ReplicationReplica
	case s.replicationRuleFor(b, o.Key, o.Tags) != nil:
		o.Replication = meta.ReplicationPending
	}
}

func (s *Server) putBucketReplication(w http.ResponseWriter, req *request) error {
	b, err := s.bucketFor(req, req.bucket, "", actPutReplicationConfiguration)
	if err != nil {
		return err
	}
	if b.Versioning != meta.VersioningEnabled {
		return s3err.InvalidRequest.WithMessage("Versioning must be 'Enabled' on the bucket to apply a replication configuration")
	}
	body, err := bodyReader(req, req.auth.ContentLength)
	if err != nil {
		return err
	}
	raw, err := io.ReadAll(io.LimitReader(body, 2<<20))
	if err != nil {
		return err
	}
	c, err := s.parseReplication(raw)
	if err != nil {
		return err
	}
	doc, err := xml.Marshal(c)
	if err != nil {
		return err
	}
	if err := s.Meta.UpdateBucket(req.bucket, func(b *meta.Bucket) error {
		b.Replication = string(doc)
		return nil
	}); err != nil {
		return err
	}
	w.WriteHeader(http.StatusOK)
	return nil
}

func (s *Server) getBucketReplication(w http.ResponseWriter, req *request) error {
	b, err := s.bucketFor(req, req.bucket, "", actGetReplicationConfiguration)
	if err != nil {
		return err
	}
	if b.Replication == "" {
		return s3err.ReplicationConfigurationNotFound
	}
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusOK)
	io.WriteString(w, xml.Header)
	_, err = io.WriteString(w, b.Replication)
	return err
}

func (s *Server) deleteBucketReplication(w http.ResponseWriter, req *request) error {
	if _, err := s.bucketFor(req, req.bucket, "", actPutReplicationConfiguration); err != nil {
		return err
	}
	if err := s.Meta.UpdateBucket(req.bucket, func(b *meta.Bucket) error {
		b.Replication = ""
		return nil
	}); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// replClients caches an S3 client per replication target.
type replClients struct {
	mu sync.Mutex
	m  map[string]*s3.Client
}

func (s *Server) replClient(t *ReplicationTarget) *s3.Client {
	s.repl.mu.Lock()
	defer s.repl.mu.Unlock()
	if c, ok := s.repl.m[t.ID]; ok {
		return c
	}
	region := t.Region
	if region == "" {
		region = "us-east-1"
	}
	c := s3.New(s3.Options{
		BaseEndpoint: aws.String(t.Endpoint),
		UsePathStyle: t.PathStyle,
		Region:       region,
		Credentials:  credentials.NewStaticCredentialsProvider(t.AccessKey, t.SecretKey, ""),
		APIOptions:   []func(*middleware.Stack) error{smithyhttp.AddHeaderValue(replicaHeader, "replica")},
	})
	if s.repl.m == nil {
		s.repl.m = map[string]*s3.Client{}
	}
	s.repl.m[t.ID] = c
	return c
}

// errReplicationSkipped marks a version that cannot be replicated at all.
var errReplicationSkipped = errors.New("replication: object cannot be replicated")

// replicate copies one change to the bucket's replication destination.
func (s *Server) replicate(ctx context.Context, c meta.Change) error {
	if c.Replica {
		return nil
	}
	b, err := s.Meta.GetBucket(c.Bucket)
	if err != nil || b.Replication == "" {
		return nil
	}
	switch c.Event {
	case meta.EventDeleteMarker:
		rule := s.replicationRuleFor(b, c.Key, nil)
		if rule == nil || rule.DeleteMarkerReplication == nil || rule.DeleteMarkerReplication.Status != "Enabled" {
			return nil
		}
		t, bucket, ok := s.destination(rule.Destination.Bucket)
		if !ok {
			return nil
		}
		_, err := s.replClient(t).DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(c.Key)})
		return err
	case meta.EventPut, meta.EventPost, meta.EventCopy, meta.EventCompleteMultipart:
	default:
		return nil
	}
	o, err := s.Meta.GetObject(c.Bucket, c.Key, c.VersionID)
	if err != nil {
		return nil // already gone
	}
	if o.Replication != meta.ReplicationPending {
		return nil
	}
	rule := s.replicationRuleFor(b, c.Key, o.Tags)
	if rule == nil {
		return s.setReplication(c, "")
	}
	t, bucket, ok := s.destination(rule.Destination.Bucket)
	if !ok {
		return s.setReplication(c, meta.ReplicationFailed)
	}
	if o.SSE != nil && o.SSE.Algorithm == sseC {
		// The customer's key is not ours to use.
		s.log().Warn("cannot replicate an SSE-C object", "bucket", c.Bucket, "key", c.Key)
		return s.setReplication(c, meta.ReplicationFailed)
	}
	var dataKey []byte
	if o.SSE != nil {
		if dataKey, err = s.unsealS3(o.SSE, c.Bucket, c.Key); err != nil {
			return s.setReplication(c, meta.ReplicationFailed)
		}
	}
	var body io.ReadCloser = io.NopCloser(strings.NewReader(""))
	if o.Size > 0 {
		body = s.objectReader(ctx, o, 0, o.Size-1, dataKey)
	}
	defer body.Close()
	in := &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(c.Key), Body: body, Metadata: o.UserMeta}
	if v := o.Headers["Content-Type"]; v != "" {
		in.ContentType = aws.String(v)
	}
	if v := o.Headers["Cache-Control"]; v != "" {
		in.CacheControl = aws.String(v)
	}
	if v := o.Headers["Content-Disposition"]; v != "" {
		in.ContentDisposition = aws.String(v)
	}
	if v := o.Headers["Content-Encoding"]; v != "" {
		in.ContentEncoding = aws.String(v)
	}
	if len(o.Tags) > 0 {
		q := url.Values{}
		for k, v := range o.Tags {
			q.Set(k, v)
		}
		in.Tagging = aws.String(q.Encode())
	}
	if o.SSE != nil {
		in.ServerSideEncryption = "AES256"
	}
	up := manager.NewUploader(s.replClient(t), func(u *manager.Uploader) { u.PartSize = 16 << 20 })
	if _, err := up.Upload(ctx, in); err != nil {
		return err
	}
	return s.setReplication(c, meta.ReplicationCompleted)
}

func (s *Server) setReplication(c meta.Change, state string) error {
	err := s.Meta.UpdateObject(c.Bucket, c.Key, c.VersionID, func(o *meta.Object) error {
		o.Replication = state
		return nil
	})
	if errors.Is(err, meta.ErrObjectNotFound) || errors.Is(err, meta.ErrBucketNotFound) {
		return nil
	}
	return err
}
