// Package metrics records per-layer operation latency and aggregates it into
// fixed time windows (for correlation) and stages (for the staircase analysis).
//
// Latency histograms contain successful operations only: a fast-failing
// connection-refused error would otherwise make a broken layer look fast.
// Errors are counted (and classified) separately and included in throughput.
package metrics

import (
	"sort"
	"sync"
	"time"

	"github.com/HdrHistogram/hdrhistogram-go"
)

// Layer is the part of the stack an operation exercises.
type Layer string

// The three layers chokepoint compares.
const (
	HTTP  Layer = "http"
	SQL   Layer = "sql"
	Redis Layer = "redis"
)

// Kind distinguishes driven load from independent canary probes.
type Kind string

// Operation kinds.
const (
	Load   Kind = "load"
	Canary Kind = "canary"
)

// Key identifies one latency series.
type Key struct {
	Layer Layer `json:"layer"`
	Kind  Kind  `json:"kind"`
}

func (k Key) String() string { return string(k.Layer) + "/" + string(k.Kind) }

const (
	minLatencyMicros = 1
	maxLatencyMicros = 120_000_000 // 2 minutes
	// 2 significant figures = 1% value precision, plenty for bottleneck
	// analysis, and ~8x smaller/faster than 3.
	sigFigs = 2
	// openWindows is how many trailing windows stay open for late samples
	// before being summarised and freed.
	openWindows = 3
)

func newHist() *hdrhistogram.Histogram {
	return hdrhistogram.New(minLatencyMicros, maxLatencyMicros, sigFigs)
}

// acc accumulates one bucket of samples.
type acc struct {
	hist   *hdrhistogram.Histogram
	count  int64
	errors int64
	kinds  map[string]int64
}

func newAcc() *acc { return &acc{hist: newHist()} }

// clone returns an independent copy, so stats can be computed without holding
// the series lock (which would stall every worker recording into it).
func (a *acc) clone() *acc {
	c := &acc{hist: a.hist.Clone(), count: a.count, errors: a.errors}
	if len(a.kinds) > 0 {
		c.kinds = make(map[string]int64, len(a.kinds))
		for k, v := range a.kinds {
			c.kinds[k] = v
		}
	}
	return c
}

func (a *acc) add(latency time.Duration, errKind string) {
	a.count++
	if errKind != "" {
		a.errors++
		if a.kinds == nil {
			a.kinds = make(map[string]int64)
		}
		a.kinds[errKind]++
		return
	}
	us := latency.Microseconds()
	if us < minLatencyMicros {
		us = minLatencyMicros
	}
	if us > maxLatencyMicros {
		us = maxLatencyMicros
	}
	_ = a.hist.RecordValue(us) // in range by construction
}

func (a *acc) stats(span time.Duration) Stats {
	s := Stats{Count: a.count, Errors: a.errors}
	if span > 0 {
		s.Throughput = float64(a.count) / span.Seconds()
	}
	if len(a.kinds) > 0 {
		s.ErrorKinds = make(map[string]int64, len(a.kinds))
		for k, v := range a.kinds {
			s.ErrorKinds[k] = v
		}
	}
	if a.hist.TotalCount() > 0 {
		s.Mean = a.hist.Mean() / 1000
		s.P50 = ms(a.hist.ValueAtQuantile(50))
		s.P90 = ms(a.hist.ValueAtQuantile(90))
		s.P95 = ms(a.hist.ValueAtQuantile(95))
		s.P99 = ms(a.hist.ValueAtQuantile(99))
		s.Max = ms(a.hist.Max())
	}
	return s
}

func ms(us int64) float64 { return float64(us) / 1000 }

// Stats summarises a bucket of operations. Latencies are in milliseconds and
// cover successful operations only.
type Stats struct {
	Count      int64            `json:"count"`
	Errors     int64            `json:"errors"`
	Throughput float64          `json:"throughput"`
	Mean       float64          `json:"mean_ms"`
	P50        float64          `json:"p50_ms"`
	P90        float64          `json:"p90_ms"`
	P95        float64          `json:"p95_ms"`
	P99        float64          `json:"p99_ms"`
	Max        float64          `json:"max_ms"`
	ErrorKinds map[string]int64 `json:"error_kinds,omitempty"`
}

// ErrorRate is errors / count, or 0 for an empty bucket.
func (s Stats) ErrorRate() float64 {
	if s.Count == 0 {
		return 0
	}
	return float64(s.Errors) / float64(s.Count)
}

type series struct {
	mu        sync.Mutex
	open      map[int]*acc  // window index -> live accumulator
	closed    map[int]Stats // window index -> finalised summary
	maxWindow int
	stages    map[int]*acc // stage index -> accumulator
	total     *acc         // all non-warmup stages
	ops       map[string]*acc
}

func newSeries() *series {
	return &series{
		open:      make(map[int]*acc),
		closed:    make(map[int]Stats),
		maxWindow: -1,
		stages:    make(map[int]*acc),
		total:     newAcc(),
		ops:       make(map[string]*acc),
	}
}

type stageMark struct {
	name   string
	warmup bool
	start  time.Time
}

// Recorder is safe for concurrent use.
type Recorder struct {
	origin time.Time
	window time.Duration

	mu     sync.RWMutex
	series map[Key]*series
	stages []stageMark
	end    time.Time
}

// NewRecorder creates a recorder whose windows are aligned to origin.
func NewRecorder(origin time.Time, window time.Duration) *Recorder {
	if window <= 0 {
		window = time.Second
	}
	return &Recorder{origin: origin, window: window, series: make(map[Key]*series)}
}

// Origin is the time windows are aligned to.
func (r *Recorder) Origin() time.Time { return r.origin }

// Window is the window width.
func (r *Recorder) Window() time.Duration { return r.window }

// BeginStage marks the start of a stage. Samples completing at or after `at`
// (and before the next stage) are attributed to it. Warmup stages are tracked
// but excluded from totals.
func (r *Recorder) BeginStage(name string, warmup bool, at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stages = append(r.stages, stageMark{name: name, warmup: warmup, start: at})
}

// End marks the end of the final stage.
func (r *Recorder) End(at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.end = at
}

// stageAt returns the stage index containing t, or -1. Caller holds r.mu.
func (r *Recorder) stageAt(t time.Time) int {
	if !r.end.IsZero() && !t.Before(r.end) {
		return -1
	}
	i := sort.Search(len(r.stages), func(i int) bool { return r.stages[i].start.After(t) })
	return i - 1
}

// Record adds one completed operation. done is the completion time; errKind is
// empty for success, otherwise a short classification such as "timeout".
func (r *Recorder) Record(k Key, op string, done time.Time, latency time.Duration, errKind string) {
	r.mu.RLock()
	s := r.series[k]
	stage := r.stageAt(done)
	warmup := stage >= 0 && r.stages[stage].warmup
	r.mu.RUnlock()
	if s == nil {
		r.mu.Lock()
		if s = r.series[k]; s == nil {
			s = newSeries()
			r.series[k] = s
		}
		r.mu.Unlock()
	}

	w := int(done.Sub(r.origin) / r.window)
	if done.Before(r.origin) {
		w = 0
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if _, finalized := s.closed[w]; finalized {
		// Extremely late sample for an already-finalised window: fold it into
		// the oldest open window instead of dropping it.
		for w2 := w + 1; w2 <= s.maxWindow; w2++ {
			if _, ok := s.open[w2]; ok {
				w = w2
				break
			}
		}
	}
	a := s.open[w]
	if a == nil {
		a = newAcc()
		s.open[w] = a
	}
	a.add(latency, errKind)
	if w > s.maxWindow {
		s.maxWindow = w
		for idx, old := range s.open {
			if idx <= w-openWindows {
				s.closed[idx] = old.stats(r.window)
				delete(s.open, idx)
			}
		}
	}

	if stage >= 0 {
		sa := s.stages[stage]
		if sa == nil {
			sa = newAcc()
			s.stages[stage] = sa
		}
		sa.add(latency, errKind)
		if !warmup {
			s.total.add(latency, errKind)
			oa := s.ops[op]
			if oa == nil {
				oa = newAcc()
				s.ops[op] = oa
			}
			oa.add(latency, errKind)
		}
	}
}
