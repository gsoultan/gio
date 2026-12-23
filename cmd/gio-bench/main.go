// Command gio-bench measures an S3 server or a blob engine: throughput,
// latency, and the memory and processor time the server spends.
//
//	gio-bench --s3 http://127.0.0.1:9000 --pids 123 --label single-node
//	gio-bench --engine http://127.0.0.1:9100 --secret-file secret --pids 123
//
// It speaks plain S3, so the same driver measures gio, in Go and in Rust, and
// MinIO. S3 credentials come from AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY.
// Every cell of the result is one line of JSON. scripts/bench.sh runs it
// against every kind of server.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/gsoultan/gio/engine"
	"github.com/gsoultan/gio/engine/enginetest"
	"github.com/gsoultan/gio/engine/remote"
)

// target is what is measured. Slots are numbered from 0; put replaces what a
// slot holds.
type target interface {
	put(ctx context.Context, slot int, data []byte) error
	get(ctx context.Context, slot int, size int64) error
}

type result struct {
	Label       string  `json:"label"`
	Op          string  `json:"op"`
	Size        int64   `json:"size,omitempty"`
	Concurrency int     `json:"concurrency,omitempty"`
	Seconds     float64 `json:"seconds,omitempty"`
	Ops         int     `json:"ops,omitempty"`
	OpsPerSec   float64 `json:"ops_per_s,omitempty"`
	MiBPerSec   float64 `json:"mib_per_s,omitempty"`
	P50         float64 `json:"p50_ms,omitempty"`
	P99         float64 `json:"p99_ms,omitempty"`
	Max         float64 `json:"max_ms,omitempty"`
	// Of all server processes together.
	PeakRSS   float64 `json:"peak_rss_mib,omitempty"`
	CPUPerGiB float64 `json:"cpu_s_per_gib,omitempty"`
	CPUPerOp  float64 `json:"cpu_us_per_op,omitempty"`
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "gio-bench:", err)
		os.Exit(1)
	}
}

func run() error {
	s3URL := flag.String("s3", "", "S3 endpoint to measure")
	engineAddr := flag.String("engine", "", "blob engine to measure: http://host:port or unix:/path")
	secretFile := flag.String("secret-file", "", "file with the blob engine's secret")
	label := flag.String("label", "gio", "name for the results")
	sizes := flag.String("sizes", "4KiB,1MiB,64MiB", "object sizes")
	concurrency := flag.Int("concurrency", 32, "requests at once; at most 8 for objects of 16 MiB or more")
	duration := flag.Duration("duration", 5*time.Second, "time per cell")
	pids := flag.String("pids", "", "comma-separated ids of the server's processes, to measure what they use")
	idle := flag.Bool("idle", false, "only print the memory the processes use now")
	flag.Parse()

	var procs []int
	for _, p := range strings.FieldsFunc(*pids, func(r rune) bool { return r == ',' }) {
		n, err := strconv.Atoi(p)
		if err != nil {
			return fmt.Errorf("--pids: %w", err)
		}
		procs = append(procs, n)
	}
	out := json.NewEncoder(os.Stdout)
	if *idle {
		rss, _, err := usage(procs)
		if err != nil {
			return err
		}
		return out.Encode(result{Label: *label, Op: "idle", PeakRSS: round(mib(rss))})
	}

	ctx := context.Background()
	var t target
	switch {
	case *s3URL != "" && *engineAddr == "":
		s := &s3Target{url: strings.TrimSuffix(*s3URL, "/") + "/gio-bench", http: &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 256, DisableCompression: true}},
			creds: aws.Credentials{AccessKeyID: os.Getenv("AWS_ACCESS_KEY_ID"), SecretAccessKey: os.Getenv("AWS_SECRET_ACCESS_KEY")}}
		if err := s.do(ctx, http.MethodPut, "", nil, -1); err != nil && !strings.Contains(err.Error(), "BucketAlready") {
			return fmt.Errorf("create bucket: %w", err)
		}
		t = s
	case *engineAddr != "" && *s3URL == "":
		secret, err := os.ReadFile(*secretFile)
		if err != nil {
			return err
		}
		c, err := remote.New(*engineAddr, strings.TrimSpace(string(secret)))
		if err != nil {
			return err
		}
		t = &engineTarget{c: c, ids: map[int]engine.BlobID{}}
	default:
		return errors.New("give either --s3 or --engine")
	}

	for _, s := range strings.Split(*sizes, ",") {
		size, err := parseSize(s)
		if err != nil {
			return err
		}
		workers, slots := *concurrency, 2000
		if size >= 16<<20 {
			workers, slots = min(workers, 8), 24
		} else if size > 64<<10 {
			slots = 400
		}
		data := enginetest.Bytes(uint64(size), int(size))
		// Fill every slot, so that reads find something whatever the speed.
		if err := each(slots, workers, func(i int) error { return t.put(ctx, i, data) }); err != nil {
			return fmt.Errorf("fill: %w", err)
		}
		for _, op := range []string{"put", "get"} {
			r, err := measure(procs, workers, *duration, func(n int) error {
				if op == "put" {
					return t.put(ctx, n%slots, data)
				}
				return t.get(ctx, rand.IntN(slots), size)
			})
			if err != nil {
				return fmt.Errorf("%s of %s: %w", op, s, err)
			}
			r.Label, r.Op, r.Size = *label, op, size
			r.MiBPerSec = round(float64(r.Ops) * mib(size) / r.Seconds)
			r.CPUPerGiB = round(r.CPUPerOp / 1e6 / (mib(size) / 1024))
			if err := out.Encode(r); err != nil {
				return err
			}
		}
	}
	return nil
}

// each calls f(0..n-1) from several goroutines and returns the first error.
func each(n, workers int, f func(int) error) error {
	var next atomic.Int64
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			for i := int(next.Add(1)) - 1; i < n; i = int(next.Add(1)) - 1 {
				if errs[w] = f(i); errs[w] != nil {
					return
				}
			}
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

// measure calls f from several goroutines until the time is up. Any error
// ends it: a server that drops requests has no valid result.
func measure(procs []int, workers int, d time.Duration, f func(int) error) (result, error) {
	_, cpuBefore, err := usage(procs)
	if err != nil {
		return result{}, err
	}
	var peak int64
	stop, sampled := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(sampled)
		for {
			if rss, _, err := usage(procs); err == nil {
				peak = max(peak, rss)
			}
			select {
			case <-stop:
				return
			case <-time.After(50 * time.Millisecond):
			}
		}
	}()
	var next atomic.Int64
	times := make([][]time.Duration, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	start := time.Now()
	for w := range workers {
		wg.Go(func() {
			for time.Since(start) < d {
				before := time.Now()
				if errs[w] = f(int(next.Add(1)) - 1); errs[w] != nil {
					return
				}
				times[w] = append(times[w], time.Since(before))
			}
		})
	}
	wg.Wait()
	elapsed := time.Since(start).Seconds()
	close(stop)
	<-sampled
	_, cpuAfter, err := usage(procs)
	if err := errors.Join(append(errs, err)...); err != nil {
		return result{}, err
	}
	all := slices.Concat(times...)
	slices.Sort(all)
	at := func(q float64) float64 {
		return round(float64(all[int(q*float64(len(all)-1))].Microseconds()) / 1000)
	}
	return result{Concurrency: workers, Seconds: round(elapsed), Ops: len(all), OpsPerSec: round(float64(len(all)) / elapsed),
		P50: at(0.5), P99: at(0.99), Max: at(1), PeakRSS: round(mib(peak)),
		CPUPerOp: round(float64((cpuAfter - cpuBefore).Microseconds()) / float64(len(all)))}, nil
}

func round(v float64) float64 { return float64(int64(v*100+0.5)) / 100 }

func mib(n int64) float64 { return float64(n) / (1 << 20) }

func parseSize(s string) (int64, error) {
	unit := int64(1)
	for suffix, u := range map[string]int64{"KiB": 1 << 10, "MiB": 1 << 20, "GiB": 1 << 30} {
		if rest, ok := strings.CutSuffix(s, suffix); ok {
			s, unit = rest, u
		}
	}
	n, err := strconv.ParseInt(s, 10, 32)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("bad size %q", s)
	}
	return n * unit, nil
}

// usage returns the memory and processor time of the processes, from
// Linux's /proc.
func usage(procs []int) (rss int64, cpu time.Duration, err error) {
	for _, pid := range procs {
		raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err != nil {
			return 0, 0, err
		}
		// The second field, the name in parentheses, may hold spaces.
		fields := strings.Fields(string(raw[bytes.LastIndexByte(raw, ')')+1:]))
		number := func(i int) int64 {
			n, _ := strconv.ParseInt(fields[i-3], 10, 64)
			return n
		}
		const tick = time.Second / 100 // USER_HZ, the same on every Linux
		cpu += time.Duration(number(14)+number(15)) * tick
		rss += number(24) * int64(os.Getpagesize())
	}
	return rss, cpu, nil
}

type s3Target struct {
	url   string
	http  *http.Client
	creds aws.Credentials
}

func (s *s3Target) put(ctx context.Context, slot int, data []byte) error {
	return s.do(ctx, http.MethodPut, key(data, slot), data, -1)
}

func (s *s3Target) get(ctx context.Context, slot int, size int64) error {
	return s.do(ctx, http.MethodGet, fmt.Sprintf("/%d/%d", size, slot), nil, size)
}

func key(data []byte, slot int) string { return fmt.Sprintf("/%d/%d", len(data), slot) }

// do sends a request and reads the whole answer, which must have want bytes
// unless want is negative.
func (s *s3Target) do(ctx context.Context, method, path string, body []byte, want int64) error {
	req, err := http.NewRequestWithContext(ctx, method, s.url+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	const unsigned = "UNSIGNED-PAYLOAD"
	req.Header.Set("X-Amz-Content-Sha256", unsigned)
	if err := v4.NewSigner().SignHTTP(ctx, s.creds, req, unsigned, "s3", "us-east-1", time.Now()); err != nil {
		return err
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("%s: %s", resp.Status, msg)
	}
	n, err := io.Copy(io.Discard, resp.Body)
	if err == nil && want >= 0 && n != want {
		err = fmt.Errorf("read %d bytes of %d", n, want)
	}
	return err
}

type engineTarget struct {
	c   *remote.Client
	mu  sync.Mutex
	ids map[int]engine.BlobID
}

// put writes a new blob and deletes the one it replaces, as the gateway does.
func (e *engineTarget) put(ctx context.Context, slot int, data []byte) error {
	id := engine.NewBlobID()
	if _, err := e.c.Put(ctx, id, bytes.NewReader(data)); err != nil {
		return err
	}
	e.mu.Lock()
	old, replaces := e.ids[slot]
	e.ids[slot] = id
	e.mu.Unlock()
	if replaces {
		return e.c.Delete(ctx, old)
	}
	return nil
}

func (e *engineTarget) get(ctx context.Context, slot int, size int64) error {
	e.mu.Lock()
	id := e.ids[slot]
	e.mu.Unlock()
	rc, err := e.c.Get(ctx, id, 0, -1)
	if err != nil {
		return err
	}
	defer rc.Close()
	n, err := io.Copy(io.Discard, rc)
	if err == nil && n != size {
		err = fmt.Errorf("read %d bytes of %d", n, size)
	}
	return err
}
