package s3api

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/gsoultan/gio/meta"
	"github.com/gsoultan/gio/s3err"
)

// Targets are the destinations events and replication can be sent to.
// Operators define them in a file; bucket configurations refer to them
// by id.
type Targets struct {
	Webhooks    []Webhook           `json:"webhooks,omitempty"`
	Replication []ReplicationTarget `json:"replication,omitempty"`
	// Cache lists the buckets that are pull-through caches of a bucket
	// on a replication target.
	Cache []CacheBucket `json:"cache,omitempty"`
	// Tiers are remote storage tiers lifecycle transitions can move
	// object versions to.
	Tiers []Tier `json:"tiers,omitempty"`
}

// Webhook receives bucket events as S3 event notification JSON in a POST.
type Webhook struct {
	ID  string `json:"id"`
	URL string `json:"url"`
	// AuthToken, if set, is sent as "Authorization: Bearer <token>".
	AuthToken string `json:"authToken,omitempty"`
}

// ReplicationTarget is another S3 endpoint, gio or any other, that
// buckets can replicate to.
type ReplicationTarget struct {
	ID        string `json:"id"`
	Endpoint  string `json:"endpoint"`
	Region    string `json:"region,omitempty"`
	AccessKey string `json:"accessKey"`
	SecretKey string `json:"secretKey"`
	// PathStyle addresses buckets as endpoint/bucket rather than
	// bucket.endpoint. Most self-hosted servers need it.
	PathStyle bool `json:"pathStyle,omitempty"`
}

// LoadTargets reads a targets file.
func LoadTargets(path string) (*Targets, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var t Targets
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&t); err != nil {
		return nil, fmt.Errorf("targets file %s: %w", path, err)
	}
	seen := map[string]bool{}
	for _, w := range t.Webhooks {
		u, err := url.Parse(w.URL)
		if w.ID == "" || err != nil || (u.Scheme != "http" && u.Scheme != "https") {
			return nil, fmt.Errorf("targets file %s: webhook %q needs an id and an http(s) url", path, w.ID)
		}
		if seen["w"+w.ID] {
			return nil, fmt.Errorf("targets file %s: webhook %q listed twice", path, w.ID)
		}
		seen["w"+w.ID] = true
	}
	for _, r := range t.Replication {
		u, err := url.Parse(r.Endpoint)
		if r.ID == "" || err != nil || (u.Scheme != "http" && u.Scheme != "https") || r.AccessKey == "" || r.SecretKey == "" {
			return nil, fmt.Errorf("targets file %s: replication target %q needs an id, an http(s) endpoint and keys", path, r.ID)
		}
		if seen["r"+r.ID] {
			return nil, fmt.Errorf("targets file %s: replication target %q listed twice", path, r.ID)
		}
		seen["r"+r.ID] = true
	}
	for _, c := range t.Cache {
		if c.Bucket == "" || c.RemoteBucket == "" || !seen["r"+c.Target] {
			return nil, fmt.Errorf("targets file %s: cache bucket %q needs a bucket, a remoteBucket and the id of a replication target", path, c.Bucket)
		}
		if seen["c"+c.Bucket] {
			return nil, fmt.Errorf("targets file %s: cache bucket %q listed twice", path, c.Bucket)
		}
		seen["c"+c.Bucket] = true
	}
	for _, tr := range t.Tiers {
		if tr.StorageClass == "" || tr.StorageClass == classStandard || tr.Bucket == "" || !seen["r"+tr.Target] {
			return nil, fmt.Errorf("targets file %s: tier %q needs a storageClass other than STANDARD, a bucket and the id of a replication target", path, tr.StorageClass)
		}
		if seen["t"+tr.StorageClass] {
			return nil, fmt.Errorf("targets file %s: tier %q listed twice", path, tr.StorageClass)
		}
		seen["t"+tr.StorageClass] = true
	}
	return &t, nil
}

func (s *Server) webhook(id string) *Webhook {
	if s.Targets == nil {
		return nil
	}
	for i := range s.Targets.Webhooks {
		if s.Targets.Webhooks[i].ID == id {
			return &s.Targets.Webhooks[i]
		}
	}
	return nil
}

// notificationXML is a NotificationConfiguration. Only queue
// configurations are supported; their Queue ARN names a webhook target:
// arn:gio:sqs:<region>:<webhook id>:webhook.
type notificationXML struct {
	XMLName xml.Name      `xml:"NotificationConfiguration"`
	Xmlns   string        `xml:"xmlns,attr,omitempty"`
	Queues  []queueConfig `xml:"QueueConfiguration"`
	Topics  []struct {
		XMLName xml.Name `xml:"TopicConfiguration"`
	} `xml:"TopicConfiguration"`
	Lambdas []struct {
		XMLName xml.Name `xml:"CloudFunctionConfiguration"`
	} `xml:"CloudFunctionConfiguration"`
	EventBridge *struct{} `xml:"EventBridgeConfiguration"`
}

type queueConfig struct {
	ID     string   `xml:"Id,omitempty"`
	Queue  string   `xml:"Queue"`
	Events []string `xml:"Event"`
	Filter *struct {
		Rules []filterRule `xml:"S3Key>FilterRule"`
	} `xml:"Filter,omitempty"`
}

type filterRule struct {
	Name  string `xml:"Name"`
	Value string `xml:"Value"`
}

// webhookID extracts the target id from a queue ARN.
func webhookID(arn string) (string, bool) {
	p := strings.Split(arn, ":")
	if len(p) != 6 || p[0] != "arn" || p[1] != "gio" || p[2] != "sqs" || p[5] != "webhook" || p[4] == "" {
		return "", false
	}
	return p[4], true
}

var eventNames = []string{
	"s3:ObjectCreated:*", "s3:ObjectCreated:Put", "s3:ObjectCreated:Post", "s3:ObjectCreated:Copy",
	"s3:ObjectCreated:CompleteMultipartUpload", "s3:ObjectRemoved:*", "s3:ObjectRemoved:Delete",
	"s3:ObjectRemoved:DeleteMarkerCreated", "s3:LifecycleExpiration:*", "s3:LifecycleExpiration:Delete",
	"s3:LifecycleExpiration:DeleteMarkerCreated",
}

func parseNotification(raw []byte, s *Server) (*notificationXML, error) {
	var n notificationXML
	if err := xml.Unmarshal(raw, &n); err != nil {
		return nil, s3err.MalformedXML
	}
	if len(n.Topics) > 0 || len(n.Lambdas) > 0 || n.EventBridge != nil {
		return nil, s3err.NotImplemented.WithMessage("Only QueueConfiguration with a gio webhook target is supported.")
	}
	ids := map[string]bool{}
	for i := range n.Queues {
		q := &n.Queues[i]
		if q.ID == "" {
			q.ID = fmt.Sprintf("notification-%d", i+1)
		}
		if ids[q.ID] {
			return nil, s3err.InvalidArgument.WithMessage("Configuration ids must be unique.")
		}
		ids[q.ID] = true
		id, ok := webhookID(q.Queue)
		if !ok || s.webhook(id) == nil {
			return nil, s3err.InvalidArgument.WithMessage("Unable to validate the following destination configurations: " + q.Queue +
				". Use arn:gio:sqs:<region>:<webhook id>:webhook with a webhook from the server's targets file.")
		}
		if len(q.Events) == 0 {
			return nil, s3err.InvalidArgument.WithMessage("A notification configuration needs at least one event.")
		}
		for _, e := range q.Events {
			valid := false
			for _, v := range eventNames {
				if e == v {
					valid = true
				}
			}
			if !valid {
				return nil, s3err.InvalidArgument.WithMessage("The event is not supported for notifications: " + e)
			}
		}
		if q.Filter != nil {
			seen := map[string]bool{}
			for _, r := range q.Filter.Rules {
				name := strings.ToLower(r.Name)
				if (name != "prefix" && name != "suffix") || seen[name] {
					return nil, s3err.InvalidArgument.WithMessage("Filter rule names must be prefix or suffix, each at most once.")
				}
				seen[name] = true
			}
		}
	}
	n.Xmlns = xmlns
	return &n, nil
}

func (q *queueConfig) matches(event, key string) bool {
	ok := false
	for _, e := range q.Events {
		e = strings.TrimPrefix(e, "s3:")
		if e == event || (strings.HasSuffix(e, ":*") && strings.HasPrefix(event, strings.TrimSuffix(e, "*"))) {
			ok = true
		}
	}
	if !ok {
		return false
	}
	if q.Filter != nil {
		for _, r := range q.Filter.Rules {
			switch strings.ToLower(r.Name) {
			case "prefix":
				if !strings.HasPrefix(key, r.Value) {
					return false
				}
			case "suffix":
				if !strings.HasSuffix(key, r.Value) {
					return false
				}
			}
		}
	}
	return true
}

func (s *Server) putBucketNotification(w http.ResponseWriter, req *request) error {
	if _, err := s.bucketFor(req, req.bucket, "", actPutBucketNotification); err != nil {
		return err
	}
	body, err := bodyReader(req, req.auth.ContentLength)
	if err != nil {
		return err
	}
	raw, err := io.ReadAll(io.LimitReader(body, 1<<20))
	if err != nil {
		return err
	}
	n, err := parseNotification(raw, s)
	if err != nil {
		return err
	}
	doc := ""
	if len(n.Queues) > 0 {
		out, err := xml.Marshal(n)
		if err != nil {
			return err
		}
		doc = string(out)
	}
	if err := s.Meta.UpdateBucket(req.bucket, func(b *meta.Bucket) error {
		b.Notification = doc
		return nil
	}); err != nil {
		return err
	}
	w.WriteHeader(http.StatusOK)
	return nil
}

func (s *Server) getBucketNotification(w http.ResponseWriter, req *request) error {
	b, err := s.bucketFor(req, req.bucket, "", actGetBucketNotification)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusOK)
	io.WriteString(w, xml.Header)
	if b.Notification == "" {
		_, err = io.WriteString(w, `<NotificationConfiguration xmlns="`+xmlns+`"></NotificationConfiguration>`)
		return err
	}
	_, err = io.WriteString(w, b.Notification)
	return err
}

// eventRecord is one record of an S3 event notification message.
type eventRecord struct {
	EventVersion string    `json:"eventVersion"`
	EventSource  string    `json:"eventSource"`
	AwsRegion    string    `json:"awsRegion"`
	EventTime    string    `json:"eventTime"`
	EventName    string    `json:"eventName"`
	S3           eventS3   `json:"s3"`
	UserIdentity eventUser `json:"userIdentity"`
}

type eventUser struct {
	PrincipalID string `json:"principalId"`
}

type eventS3 struct {
	SchemaVersion   string      `json:"s3SchemaVersion"`
	ConfigurationID string      `json:"configurationId"`
	Bucket          eventBucket `json:"bucket"`
	Object          eventObject `json:"object"`
}

type eventBucket struct {
	Name          string    `json:"name"`
	OwnerIdentity eventUser `json:"ownerIdentity"`
	Arn           string    `json:"arn"`
}

type eventObject struct {
	Key       string `json:"key"`
	Size      int64  `json:"size,omitempty"`
	ETag      string `json:"eTag,omitempty"`
	VersionID string `json:"versionId,omitempty"`
	Sequencer string `json:"sequencer"`
}

// notify delivers one change to the webhooks its bucket subscribes.
func (s *Server) notify(ctx context.Context, c meta.Change) error {
	b, err := s.Meta.GetBucket(c.Bucket)
	if err != nil || b.Notification == "" {
		return nil // bucket gone or not configured
	}
	n, err := parseNotification([]byte(b.Notification), s)
	if err != nil {
		// A webhook was removed from the targets file; skip it.
		var raw notificationXML
		if xml.Unmarshal([]byte(b.Notification), &raw) != nil {
			return nil
		}
		n = &raw
	}
	for _, q := range n.Queues {
		if !q.matches(c.Event, c.Key) {
			continue
		}
		id, _ := webhookID(q.Queue)
		wh := s.webhook(id)
		if wh == nil {
			continue
		}
		rec := eventRecord{
			EventVersion: "2.1", EventSource: "aws:s3", AwsRegion: s.region(),
			EventTime: c.Time.UTC().Format("2006-01-02T15:04:05.000Z"), EventName: c.Event,
			UserIdentity: eventUser{PrincipalID: b.Owner},
			S3: eventS3{SchemaVersion: "1.0", ConfigurationID: q.ID,
				Bucket: eventBucket{Name: c.Bucket, OwnerIdentity: eventUser{PrincipalID: b.Owner}, Arn: "arn:aws:s3:::" + c.Bucket},
				Object: eventObject{Key: url.QueryEscape(c.Key), Size: c.Size, ETag: c.ETag, VersionID: c.VersionID,
					Sequencer: fmt.Sprintf("%016X", c.Seq)}},
		}
		if c.VersionID == meta.NullVersion {
			rec.S3.Object.VersionID = ""
		}
		if err := s.postWebhook(ctx, wh, map[string]any{"EventName": "s3:" + c.Event, "Key": c.Bucket + "/" + c.Key,
			"Records": []eventRecord{rec}}); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) postWebhook(ctx context.Context, wh *Webhook, msg any) error {
	body, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, wh.URL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if wh.AuthToken != "" {
		req.Header.Set("Authorization", "Bearer "+wh.AuthToken)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("webhook %s answered %s", wh.ID, strconv.Itoa(resp.StatusCode))
	}
	return nil
}
