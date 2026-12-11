package metrics

import (
	"strings"
	"testing"
)

func TestExposition(t *testing.T) {
	r := New()
	c := r.Counter("reqs_total", "Requests.", "api", "code")
	c.Inc("GetObject", "200")
	c.Inc("GetObject", "200")
	c.Add(0.5, "PutObject", "500")
	h := r.Histogram("dur_seconds", "Latency.", []float64{0.1, 1}, "api")
	h.Observe(0.05, "GetObject")
	h.Observe(0.5, "GetObject")
	h.Observe(5, "GetObject")
	r.GaugeFunc("up", "Up.", func(emit func(float64, ...string)) { emit(1, `a"b`) }, "q")
	r.GaugeFunc("empty", "Never emits.", func(func(float64, ...string)) {})

	var b strings.Builder
	r.WriteTo(&b)
	want := `# HELP reqs_total Requests.
# TYPE reqs_total counter
reqs_total{api="GetObject",code="200"} 2
reqs_total{api="PutObject",code="500"} 0.5
# HELP dur_seconds Latency.
# TYPE dur_seconds histogram
dur_seconds_bucket{api="GetObject",le="0.1"} 1
dur_seconds_bucket{api="GetObject",le="1"} 2
dur_seconds_bucket{api="GetObject",le="+Inf"} 3
dur_seconds_sum{api="GetObject"} 5.55
dur_seconds_count{api="GetObject"} 3
# HELP up Up.
# TYPE up gauge
up{q="a\"b"} 1
`
	if b.String() != want {
		t.Fatalf("got\n%s\nwant\n%s", b.String(), want)
	}
}
