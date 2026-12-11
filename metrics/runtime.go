package metrics

import (
	"runtime"
	"time"
)

// RegisterRuntime adds Go runtime and process metrics and a build info
// gauge carrying version.
func (r *Registry) RegisterRuntime(version string) {
	start := time.Now()
	r.GaugeFunc("gio_build_info", "Always 1; the version label says which gio is running.", func(emit func(float64, ...string)) {
		emit(1, version, runtime.Version())
	}, "version", "goversion")
	r.GaugeFunc("process_start_time_seconds", "Start time of the process since the Unix epoch.", func(emit func(float64, ...string)) {
		emit(float64(start.Unix()))
	})
	r.GaugeFunc("go_goroutines", "Number of goroutines.", func(emit func(float64, ...string)) {
		emit(float64(runtime.NumGoroutine()))
	})
	r.GaugeFunc("go_memstats_heap_alloc_bytes", "Bytes of allocated heap objects.", func(emit func(float64, ...string)) {
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		emit(float64(m.HeapAlloc))
	})
}
