package s3api

import (
	"net/http"
	"strconv"
	"time"

	"github.com/gsoultan/gio/metrics"
)

type serverMetrics struct {
	requests *metrics.Counter
	duration *metrics.Histogram
	in, out  *metrics.Counter
	fills    *metrics.Counter
}

func (m *serverMetrics) cacheFill(result string) { m.fills.Inc(result) }

// Instrument registers the server's metrics in r: S3 requests by API and
// status, latency, bytes in and out, and the change feed counters.
func (s *Server) Instrument(r *metrics.Registry) {
	s.metrics = &serverMetrics{
		requests: r.Counter("gio_s3_requests_total", "S3 requests by API and HTTP status.", "api", "code"),
		duration: r.Histogram("gio_s3_request_duration_seconds", "Time to serve S3 requests, by API.", metrics.DefBuckets, "api"),
		in:       r.Counter("gio_s3_received_bytes_total", "Request body bytes received, by API.", "api"),
		out:      r.Counter("gio_s3_sent_bytes_total", "Response body bytes sent, by API.", "api"),
		fills:    r.Counter("gio_cache_fills_total", "Pull-through cache misses fetched from upstream, by result.", "result"),
	}
	r.CounterFunc("gio_feed_changes_total", "Change feed deliveries (events and replication), by result.",
		func(emit func(float64, ...string)) {
			st := s.FeedStats()
			emit(float64(st.Delivered), "delivered")
			emit(float64(st.Retried), "retried")
			emit(float64(st.Dropped), "dropped")
		}, "result")
	r.CounterFunc("gio_lifecycle_actions_total", "Object versions removed or uploads aborted by lifecycle rules.",
		func(emit func(float64, ...string)) {
			emit(float64(s.lifecycleActions.Load()))
		})
}

func (s *Server) observe(req *request, rec *statusRecorder, start time.Time) {
	m := s.metrics
	if m == nil {
		return
	}
	api := apiName(req)
	m.requests.Inc(api, strconv.Itoa(rec.status))
	m.duration.ObserveSince(start, api)
	if req.ContentLength > 0 {
		m.in.Add(float64(req.ContentLength), api)
	}
	if rec.bytes > 0 {
		m.out.Add(float64(rec.bytes), api)
	}
}

var bucketSubresources = []string{"versioning", "policyStatus", "policy", "encryption", "lifecycle", "notification",
	"replication", "object-lock", "uploads", "versions", "location", "delete", "tagging", "acl"}

// apiName is a short, bounded label for a request, such as
// "PutObject" or "GetBucketLifecycle".
func apiName(req *request) string {
	m := req.Method
	verb := map[string]string{http.MethodGet: "Get", http.MethodPut: "Put", http.MethodDelete: "Delete",
		http.MethodHead: "Head", http.MethodPost: "Post"}[m]
	if verb == "" {
		return "Other"
	}
	if req.bucket == "" {
		if m == http.MethodGet {
			return "ListBuckets"
		}
		return "Other"
	}
	if req.key == "" {
		for _, sub := range bucketSubresources {
			if req.has(sub) {
				switch sub {
				case "uploads":
					return "ListMultipartUploads"
				case "versions":
					return "ListObjectVersions"
				case "delete":
					return "DeleteObjects"
				case "location":
					return "GetBucketLocation"
				case "object-lock":
					return verb + "ObjectLockConfiguration"
				}
				return verb + "Bucket" + string(sub[0]-32) + sub[1:]
			}
		}
		switch m {
		case http.MethodGet:
			return "ListObjects"
		case http.MethodPut:
			return "CreateBucket"
		}
		return verb + "Bucket"
	}
	switch {
	case req.has("uploadId") && req.has("partNumber"):
		if req.Header.Get("X-Amz-Copy-Source") != "" {
			return "UploadPartCopy"
		}
		return "UploadPart"
	case req.has("uploads"):
		return "CreateMultipartUpload"
	case req.has("uploadId"):
		switch m {
		case http.MethodPost:
			return "CompleteMultipartUpload"
		case http.MethodDelete:
			return "AbortMultipartUpload"
		}
		return "ListParts"
	case req.has("select"):
		return "SelectObjectContent"
	case req.has("retention"):
		return verb + "ObjectRetention"
	case req.has("legal-hold"):
		return verb + "ObjectLegalHold"
	case req.has("tagging"):
		return verb + "ObjectTagging"
	case req.has("acl"):
		return verb + "ObjectAcl"
	case m == http.MethodPut && req.Header.Get("X-Amz-Copy-Source") != "":
		return "CopyObject"
	}
	return verb + "Object"
}
