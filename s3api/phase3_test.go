package s3api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/s3/manager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/gsoultan/gio/metrics"
	"github.com/gsoultan/gio/s3api"
)

func TestEventNotifications(t *testing.T) {
	var mu sync.Mutex
	var got []map[string]any
	fail := 2
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if fail > 0 { // the first deliveries fail and must be retried
			fail--
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		var m map[string]any
		if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
			t.Error(err)
		}
		got = append(got, m)
	}))
	defer hook.Close()

	e := newEnv(t)
	e.h.Targets = &s3api.Targets{Webhooks: []s3api.Webhook{{ID: "hook", URL: hook.URL, AuthToken: "tok"}}}
	ctx := context.Background()
	e.mkBucket("evts")
	e.put("evts", "before.txt", "not announced")

	_, err := e.client.PutBucketNotificationConfiguration(ctx, &s3.PutBucketNotificationConfigurationInput{
		Bucket: aws.String("evts"),
		NotificationConfiguration: &types.NotificationConfiguration{QueueConfigurations: []types.QueueConfiguration{{
			Id: aws.String("q1"), QueueArn: aws.String("arn:gio:sqs:us-east-1:missing:webhook"),
			Events: []types.Event{"s3:ObjectCreated:*"},
		}}},
	})
	if errCode(err) == "" {
		t.Fatal("a notification naming an unknown webhook was accepted")
	}
	_, err = e.client.PutBucketNotificationConfiguration(ctx, &s3.PutBucketNotificationConfigurationInput{
		Bucket: aws.String("evts"),
		NotificationConfiguration: &types.NotificationConfiguration{QueueConfigurations: []types.QueueConfiguration{
			{
				Id: aws.String("created"), QueueArn: aws.String("arn:gio:sqs:us-east-1:hook:webhook"),
				Events: []types.Event{"s3:ObjectCreated:*"},
				Filter: &types.NotificationConfigurationFilter{Key: &types.S3KeyFilter{FilterRules: []types.FilterRule{
					{Name: "prefix", Value: aws.String("logs/")}, {Name: "suffix", Value: aws.String(".txt")},
				}}},
			},
			{
				Id: aws.String("removed"), QueueArn: aws.String("arn:gio:sqs:us-east-1:hook:webhook"),
				Events: []types.Event{"s3:ObjectRemoved:Delete"},
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := e.client.GetBucketNotificationConfiguration(ctx, &s3.GetBucketNotificationConfigurationInput{Bucket: aws.String("evts")})
	if err != nil || len(cfg.QueueConfigurations) != 2 {
		t.Fatalf("get notification: %v %+v", err, cfg)
	}

	e.put("evts", "logs/a.txt", "hello")
	e.put("evts", "logs/b.bin", "filtered out")
	e.put("evts", "other/c.txt", "filtered out")
	if _, err := e.client.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String("evts"), Key: aws.String("logs/copy.txt"),
		CopySource: aws.String("evts/logs/a.txt")}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String("evts"), Key: aws.String("other/c.txt")}); err != nil {
		t.Fatal(err)
	}

	if _, err := e.h.RunFeed(ctx); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	var names []string
	for _, m := range got {
		recs := m["Records"].([]any)
		r := recs[0].(map[string]any)
		obj := r["s3"].(map[string]any)["object"].(map[string]any)
		names = append(names, r["eventName"].(string)+" "+obj["key"].(string))
	}
	want := []string{"ObjectCreated:Put logs%2Fa.txt", "ObjectCreated:Copy logs%2Fcopy.txt", "ObjectRemoved:Delete other%2Fc.txt"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("events %q, want %q", names, want)
	}
	if st := e.h.FeedStats(); st.Retried != 2 || st.Dropped != 0 {
		t.Fatalf("stats %+v", st)
	}
	// The feed does not send anything twice.
	if n, _ := e.h.RunFeed(ctx); n != 0 {
		t.Fatalf("second run handled %d changes", n)
	}
}

func TestBucketReplication(t *testing.T) {
	src, dst := newEnv(t), newEnv(t)
	src.h.Targets = &s3api.Targets{Replication: []s3api.ReplicationTarget{{
		ID: "dr", Endpoint: dst.srv.URL, AccessKey: testAK, SecretKey: testSK, PathStyle: true,
	}}}
	ctx := context.Background()
	src.mkBucket("photos")
	dst.mkBucket("photos-copy")

	rule := &types.ReplicationConfiguration{Role: aws.String(""), Rules: []types.ReplicationRule{{
		ID: aws.String("all"), Status: types.ReplicationRuleStatusEnabled, Priority: aws.Int32(1),
		Filter:                  &types.ReplicationRuleFilter{Prefix: aws.String("")},
		DeleteMarkerReplication: &types.DeleteMarkerReplication{Status: types.DeleteMarkerReplicationStatusEnabled},
		Destination:             &types.Destination{Bucket: aws.String("arn:gio:replication::dr:photos-copy")},
	}}}
	_, err := src.client.PutBucketReplication(ctx, &s3.PutBucketReplicationInput{Bucket: aws.String("photos"), ReplicationConfiguration: rule})
	if errCode(err) == "" {
		t.Fatal("replication accepted on an unversioned bucket")
	}
	src.enableVersioning("photos", types.BucketVersioningStatusEnabled)
	dst.enableVersioning("photos-copy", types.BucketVersioningStatusEnabled)
	if _, err := src.client.PutBucketReplication(ctx, &s3.PutBucketReplicationInput{Bucket: aws.String("photos"),
		ReplicationConfiguration: rule}); err != nil {
		t.Fatal(err)
	}
	got, err := src.client.GetBucketReplication(ctx, &s3.GetBucketReplicationInput{Bucket: aws.String("photos")})
	if err != nil || len(got.ReplicationConfiguration.Rules) != 1 {
		t.Fatalf("get replication: %v", err)
	}

	big := randomBytes(20 << 20)
	if _, err := manager.NewUploader(src.client).Upload(ctx, &s3.PutObjectInput{Bucket: aws.String("photos"),
		Key: aws.String("big.raw"), Body: strings.NewReader(string(big))}); err != nil {
		t.Fatal(err)
	}
	if _, err := src.client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("photos"), Key: aws.String("a.jpg"),
		Body: strings.NewReader("jpeg"), ContentType: aws.String("image/jpeg"),
		Metadata: map[string]string{"camera": "x100"}, Tagging: aws.String("trip=alps")}); err != nil {
		t.Fatal(err)
	}
	_, err = src.client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("photos"), Key: aws.String("sealed.jpg"),
		Body: strings.NewReader("secret"), ServerSideEncryption: types.ServerSideEncryptionAes256})
	if err != nil {
		t.Fatal(err)
	}
	head, err := src.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("photos"), Key: aws.String("a.jpg")})
	if err != nil || head.ReplicationStatus != types.ReplicationStatusPending {
		t.Fatalf("source status before the feed ran: %v %q", err, head.ReplicationStatus)
	}

	if _, err := src.h.RunFeed(ctx); err != nil {
		t.Fatal(err)
	}
	head, err = src.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("photos"), Key: aws.String("a.jpg")})
	if err != nil || head.ReplicationStatus != types.ReplicationStatusCompleted {
		t.Fatalf("source status after the feed ran: %v %q", err, head.ReplicationStatus)
	}
	rep, err := dst.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("photos-copy"), Key: aws.String("a.jpg")})
	if err != nil {
		t.Fatal(err)
	}
	if rep.ReplicationStatus != types.ReplicationStatusReplica || aws.ToString(rep.ContentType) != "image/jpeg" ||
		rep.Metadata["camera"] != "x100" || aws.ToInt32(rep.TagCount) != 1 {
		t.Fatalf("replica %q %q %v tags=%d", rep.ReplicationStatus, aws.ToString(rep.ContentType), rep.Metadata, aws.ToInt32(rep.TagCount))
	}
	if dst.get("photos-copy", "a.jpg") != "jpeg" || dst.get("photos-copy", "sealed.jpg") != "secret" ||
		dst.get("photos-copy", "big.raw") != string(big) {
		t.Fatal("replica bodies differ")
	}
	sh, _ := dst.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("photos-copy"), Key: aws.String("sealed.jpg")})
	if sh.ServerSideEncryption != types.ServerSideEncryptionAes256 {
		t.Fatalf("replica of an SSE-S3 object is not encrypted: %q", sh.ServerSideEncryption)
	}

	// A delete marker follows; the destination's own copy loops no further.
	if _, err := src.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String("photos"), Key: aws.String("a.jpg")}); err != nil {
		t.Fatal(err)
	}
	if _, err := src.h.RunFeed(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := dst.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("photos-copy"), Key: aws.String("a.jpg")}); errCode(err) == "" {
		t.Fatal("delete marker was not replicated")
	}
	if n, _ := dst.h.RunFeed(ctx); n == 0 {
		t.Fatal("destination feed saw no changes")
	}

	// An unreachable destination ends in FAILED, not a stuck feed.
	dst.srv.Close()
	s3api.SetFeedBackoff(time.Millisecond)
	defer s3api.SetFeedBackoff(200 * time.Millisecond)
	if _, err := src.client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("photos"), Key: aws.String("b.jpg"),
		Body: strings.NewReader("b")}); err != nil {
		t.Fatal(err)
	}
	if _, err := src.h.RunFeed(ctx); err != nil {
		t.Fatal(err)
	}
	head, err = src.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("photos"), Key: aws.String("b.jpg")})
	if err != nil || head.ReplicationStatus != types.ReplicationStatusFailed {
		t.Fatalf("status with the destination down: %v %q", err, head.ReplicationStatus)
	}

	if _, err := src.client.DeleteBucketReplication(ctx, &s3.DeleteBucketReplicationInput{Bucket: aws.String("photos")}); err != nil {
		t.Fatal(err)
	}
	if _, err := src.client.GetBucketReplication(ctx, &s3.GetBucketReplicationInput{Bucket: aws.String("photos")}); errCode(err) != "ReplicationConfigurationNotFoundError" {
		t.Fatalf("after delete: %v", err)
	}
}

func TestMetrics(t *testing.T) {
	e := newEnv(t)
	reg := metrics.New()
	e.h.Instrument(reg)
	e.mkBucket("metered")
	e.put("metered", "k", "12345")
	e.get("metered", "k")
	e.get("metered", "k")
	e.client.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("metered"), Key: aws.String("missing")})
	e.client.GetBucketVersioning(context.Background(), &s3.GetBucketVersioningInput{Bucket: aws.String("metered")})
	var b strings.Builder
	reg.WriteTo(&b)
	out := b.String()
	for _, want := range []string{
		`gio_s3_requests_total{api="CreateBucket",code="200"} 1`,
		`gio_s3_requests_total{api="PutObject",code="200"} 1`,
		`gio_s3_requests_total{api="GetObject",code="200"} 2`,
		`gio_s3_requests_total{api="GetObject",code="404"} 1`,
		`gio_s3_requests_total{api="GetBucketVersioning",code="200"} 1`,
		`gio_s3_received_bytes_total{api="PutObject"} 5`,
		`gio_s3_sent_bytes_total{api="GetObject"} `,
		`gio_s3_request_duration_seconds_count{api="GetObject"} 3`,
		`gio_feed_changes_total{result="delivered"} 0`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
}
