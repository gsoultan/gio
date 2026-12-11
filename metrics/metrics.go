// Package metrics keeps counters and latency histograms and writes them in
// the Prometheus text exposition format. It has no dependencies; gio's
// metric set is small enough not to need a client library.
package metrics

import (
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Registry holds metrics. The zero value is not usable; call New.
type Registry struct {
	mu       sync.Mutex
	families map[string]*family
	order    []string
}

type kind string

const (
	counterKind   kind = "counter"
	gaugeKind     kind = "gauge"
	histogramKind kind = "histogram"
)

type family struct {
	name, help string
	kind       kind
	labels     []string
	buckets    []float64

	mu     sync.Mutex
	series map[string]*series
	// collect, for gauge and counter functions, reports values at scrape
	// time.
	collect func(emit func(value float64, labelValues ...string))
}

type series struct {
	labelValues []string
	value       atomic.Uint64 // float64 bits, for counters
	counts      []atomic.Uint64
	sum         atomic.Uint64 // float64 bits
	count       atomic.Uint64
}

// New returns an empty registry.
func New() *Registry { return &Registry{families: map[string]*family{}} }

func (r *Registry) add(f *family) *family {
	r.mu.Lock()
	defer r.mu.Unlock()
	if old, ok := r.families[f.name]; ok {
		return old
	}
	f.series = map[string]*series{}
	r.families[f.name] = f
	r.order = append(r.order, f.name)
	return f
}

// Counter is a monotonically increasing value with labels.
type Counter struct{ f *family }

// Counter registers a counter.
func (r *Registry) Counter(name, help string, labels ...string) *Counter {
	return &Counter{r.add(&family{name: name, help: help, kind: counterKind, labels: labels})}
}

// Add adds v to the series with the given label values.
func (c *Counter) Add(v float64, labelValues ...string) {
	s := c.f.get(labelValues)
	for {
		old := s.value.Load()
		if s.value.CompareAndSwap(old, math.Float64bits(math.Float64frombits(old)+v)) {
			return
		}
	}
}

// Inc adds one.
func (c *Counter) Inc(labelValues ...string) { c.Add(1, labelValues...) }

// Histogram counts observations in buckets.
type Histogram struct{ f *family }

// DefBuckets are latency buckets in seconds.
var DefBuckets = []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30, 60}

// Histogram registers a histogram.
func (r *Registry) Histogram(name, help string, buckets []float64, labels ...string) *Histogram {
	return &Histogram{r.add(&family{name: name, help: help, kind: histogramKind, labels: labels, buckets: buckets})}
}

// Observe records v.
func (h *Histogram) Observe(v float64, labelValues ...string) {
	s := h.f.get(labelValues)
	for i, b := range h.f.buckets {
		if v <= b {
			s.counts[i].Add(1)
		}
	}
	s.count.Add(1)
	for {
		old := s.sum.Load()
		if s.sum.CompareAndSwap(old, math.Float64bits(math.Float64frombits(old)+v)) {
			return
		}
	}
}

// ObserveSince records the seconds since t.
func (h *Histogram) ObserveSince(t time.Time, labelValues ...string) {
	h.Observe(time.Since(t).Seconds(), labelValues...)
}

// GaugeFunc registers a gauge whose values are read at scrape time.
func (r *Registry) GaugeFunc(name, help string, collect func(emit func(v float64, labelValues ...string)), labels ...string) {
	r.add(&family{name: name, help: help, kind: gaugeKind, labels: labels, collect: collect})
}

// CounterFunc registers a counter whose values are read at scrape time.
func (r *Registry) CounterFunc(name, help string, collect func(emit func(v float64, labelValues ...string)), labels ...string) {
	r.add(&family{name: name, help: help, kind: counterKind, labels: labels, collect: collect})
}

func (f *family) get(labelValues []string) *series {
	if len(labelValues) != len(f.labels) {
		panic(fmt.Sprintf("metrics: %s wants %d label values, got %d", f.name, len(f.labels), len(labelValues)))
	}
	key := strings.Join(labelValues, "\xff")
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.series[key]
	if !ok {
		s = &series{labelValues: append([]string(nil), labelValues...), counts: make([]atomic.Uint64, len(f.buckets))}
		f.series[key] = s
	}
	return s
}

// WriteTo writes every metric in the Prometheus text format.
func (r *Registry) WriteTo(w io.Writer) (int64, error) {
	r.mu.Lock()
	fams := make([]*family, 0, len(r.order))
	for _, n := range r.order {
		fams = append(fams, r.families[n])
	}
	r.mu.Unlock()
	var b strings.Builder
	for _, f := range fams {
		f.write(&b)
	}
	n, err := io.WriteString(w, b.String())
	return int64(n), err
}

func (f *family) write(b *strings.Builder) {
	type line struct {
		labels string
		value  float64
	}
	var lines []line
	if f.collect != nil {
		f.collect(func(v float64, lv ...string) {
			lines = append(lines, line{labelString(f.labels, lv, "", ""), v})
		})
		if len(lines) == 0 {
			return
		}
	}
	fmt.Fprintf(b, "# HELP %s %s\n# TYPE %s %s\n", f.name, f.help, f.name, f.kind)
	if f.collect != nil {
		for _, l := range lines {
			fmt.Fprintf(b, "%s%s %s\n", f.name, l.labels, num(l.value))
		}
		return
	}
	f.mu.Lock()
	all := make([]*series, 0, len(f.series))
	for _, s := range f.series {
		all = append(all, s)
	}
	f.mu.Unlock()
	sort.Slice(all, func(i, j int) bool {
		return strings.Join(all[i].labelValues, "\xff") < strings.Join(all[j].labelValues, "\xff")
	})
	for _, s := range all {
		if f.kind != histogramKind {
			fmt.Fprintf(b, "%s%s %s\n", f.name, labelString(f.labels, s.labelValues, "", ""), num(math.Float64frombits(s.value.Load())))
			continue
		}
		for i, ub := range f.buckets {
			fmt.Fprintf(b, "%s_bucket%s %d\n", f.name, labelString(f.labels, s.labelValues, "le", num(ub)), s.counts[i].Load())
		}
		fmt.Fprintf(b, "%s_bucket%s %d\n", f.name, labelString(f.labels, s.labelValues, "le", "+Inf"), s.count.Load())
		fmt.Fprintf(b, "%s_sum%s %s\n", f.name, labelString(f.labels, s.labelValues, "", ""), num(math.Float64frombits(s.sum.Load())))
		fmt.Fprintf(b, "%s_count%s %d\n", f.name, labelString(f.labels, s.labelValues, "", ""), s.count.Load())
	}
}

func labelString(names, values []string, extraName, extraValue string) string {
	if len(names) == 0 && extraName == "" {
		return ""
	}
	var parts []string
	for i, n := range names {
		v := ""
		if i < len(values) {
			v = values[i]
		}
		parts = append(parts, n+`="`+escape(v)+`"`)
	}
	if extraName != "" {
		parts = append(parts, extraName+`="`+escape(extraValue)+`"`)
	}
	return "{" + strings.Join(parts, ",") + "}"
}

func escape(v string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(v)
}

func num(v float64) string {
	switch {
	case math.IsInf(v, 1):
		return "+Inf"
	case math.IsInf(v, -1):
		return "-Inf"
	}
	return strconv.FormatFloat(v, 'g', -1, 64)
}

// Handler serves the registry.
func (r *Registry) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		r.WriteTo(w)
	})
}
