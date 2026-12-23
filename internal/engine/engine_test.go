package engine

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bograh/chokepoint/internal/config"
	"github.com/bograh/chokepoint/internal/driver"
	"github.com/bograh/chokepoint/internal/metrics"
)

// fakeDriver sleeps for a fixed latency and tracks peak concurrency.
type fakeDriver struct {
	layer   metrics.Layer
	latency time.Duration
	pingErr error
	failAll bool

	inflight atomic.Int64
	mu       sync.Mutex
	peak     int64
	calls    atomic.Int64
	closed   atomic.Bool
}

func (f *fakeDriver) Layer() metrics.Layer { return f.layer }
func (f *fakeDriver) Ping(context.Context) error {
	return f.pingErr
}
func (f *fakeDriver) Close() error { f.closed.Store(true); return nil }
func (f *fakeDriver) Ops() []driver.Op {
	return []driver.Op{{Name: "op", Weight: 1, Exec: func(ctx context.Context) error {
		n := f.inflight.Add(1)
		defer f.inflight.Add(-1)
		f.mu.Lock()
		if n > f.peak {
			f.peak = n
		}
		f.mu.Unlock()
		f.calls.Add(1)
		select {
		case <-time.After(f.latency):
		case <-ctx.Done():
			return ctx.Err()
		}
		if f.failAll {
			return &driver.KindError{Kind: "boom", Err: errors.New("boom")}
		}
		return nil
	}}}
}

func (f *fakeDriver) peakConcurrency() int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.peak
}

func scenario(stages ...config.Stage) *config.Scenario {
	sc := &config.Scenario{
		Stages: stages,
		Targets: config.Targets{
			HTTP:  &config.HTTPTarget{LayerCommon: config.LayerCommon{Mode: config.ModeLoad}, Requests: []config.HTTPRequest{{URL: "http://fake/"}}},
			SQL:   &config.SQLTarget{LayerCommon: config.LayerCommon{Mode: config.ModeCanary, CanaryRate: 20}, DSN: "x", Queries: []config.SQLQuery{{Query: "SELECT 1"}}},
			Redis: &config.RedisTarget{LayerCommon: config.LayerCommon{Mode: config.ModeOff}},
		},
	}
	sc.ApplyDefaults()
	return sc
}

func stage(d time.Duration, c int, rate float64) config.Stage {
	return config.Stage{Duration: config.Duration(d), Concurrency: c, Rate: rate}
}

func TestRunStaircaseAndCanary(t *testing.T) {
	sc := scenario(stage(300*time.Millisecond, 2, 0), stage(300*time.Millisecond, 8, 0))
	sc.Warmup = config.Duration(100 * time.Millisecond)
	sc.Stages[0].Name, sc.Stages[1].Name = "low", "high"

	httpD := &fakeDriver{layer: metrics.HTTP, latency: 20 * time.Millisecond}
	sqlD := &fakeDriver{layer: metrics.SQL, latency: time.Millisecond}
	var progress atomic.Int64
	res, err := Run(context.Background(), sc, Options{
		Window:     100 * time.Millisecond,
		Drivers:    map[metrics.Layer]driver.Driver{metrics.HTTP: httpD, metrics.SQL: sqlD},
		OnProgress: func(p Progress) { progress.Add(1) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Interrupted {
		t.Error("should not be interrupted")
	}
	if !httpD.closed.Load() || !sqlD.closed.Load() {
		t.Error("drivers not closed")
	}
	if p := httpD.peakConcurrency(); p != 8 {
		t.Errorf("peak http concurrency = %d, want 8", p)
	}
	if p := sqlD.peakConcurrency(); p > 2 {
		t.Errorf("canary should not pile up, peak = %d", p)
	}
	if progress.Load() < 3 {
		t.Errorf("progress called %d times", progress.Load())
	}

	snap := res.Snapshot
	if len(snap.Stages) != 3 || !snap.Stages[0].Warmup || snap.Stages[2].Name != "high" {
		t.Fatalf("stages = %+v", snap.Stages)
	}
	h, ok := snap.Find(metrics.Key{Layer: metrics.HTTP, Kind: metrics.Load})
	if !ok {
		t.Fatal("no http/load series")
	}
	low, high := h.Stages[1], h.Stages[2]
	// 2 workers at ~20ms ≈ 100/s; 8 workers ≈ 400/s. Allow generous slack for CI.
	if high.Throughput < 2*low.Throughput {
		t.Errorf("throughput should scale with concurrency: low=%.0f/s high=%.0f/s", low.Throughput, high.Throughput)
	}
	if low.P50 < 19 {
		t.Errorf("p50 = %.2fms, expected >= 20ms", low.P50)
	}

	c, ok := snap.Find(metrics.Key{Layer: metrics.SQL, Kind: metrics.Canary})
	if !ok {
		t.Fatal("no sql/canary series")
	}
	// 20/s over 0.6s of stages ≈ 12 probes.
	if c.Total.Count < 8 || c.Total.Count > 16 {
		t.Errorf("canary probes = %d, want ~12", c.Total.Count)
	}
	if _, ok := snap.Find(metrics.Key{Layer: metrics.Redis, Kind: metrics.Load}); ok {
		t.Error("redis is off but has a series")
	}
}

func TestRunRateLimit(t *testing.T) {
	sc := scenario(stage(500*time.Millisecond, 10, 100))
	sc.Targets.SQL.Mode = config.ModeOff
	httpD := &fakeDriver{layer: metrics.HTTP, latency: time.Millisecond}
	res, err := Run(context.Background(), sc, Options{Drivers: map[metrics.Layer]driver.Driver{metrics.HTTP: httpD}})
	if err != nil {
		t.Fatal(err)
	}
	h, _ := res.Snapshot.Find(metrics.Key{Layer: metrics.HTTP, Kind: metrics.Load})
	if h.Total.Throughput < 70 || h.Total.Throughput > 130 {
		t.Errorf("throughput = %.1f/s, want ~100/s", h.Total.Throughput)
	}
}

func TestRunErrorsAreRecorded(t *testing.T) {
	sc := scenario(stage(200*time.Millisecond, 2, 0))
	sc.Targets.SQL.Mode = config.ModeOff
	httpD := &fakeDriver{layer: metrics.HTTP, latency: time.Millisecond, failAll: true}
	res, err := Run(context.Background(), sc, Options{Drivers: map[metrics.Layer]driver.Driver{metrics.HTTP: httpD}})
	if err != nil {
		t.Fatal(err)
	}
	h, _ := res.Snapshot.Find(metrics.Key{Layer: metrics.HTTP, Kind: metrics.Load})
	if h.Total.Errors == 0 || h.Total.Errors != h.Total.Count || h.Total.ErrorKinds["boom"] != h.Total.Errors {
		t.Errorf("errors = %d/%d kinds=%v", h.Total.Errors, h.Total.Count, h.Total.ErrorKinds)
	}
}

func TestRunInterrupt(t *testing.T) {
	sc := scenario(stage(10*time.Second, 2, 0))
	httpD := &fakeDriver{layer: metrics.HTTP, latency: 50 * time.Millisecond}
	sqlD := &fakeDriver{layer: metrics.SQL, latency: time.Millisecond}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	res, err := Run(ctx, sc, Options{Drivers: map[metrics.Layer]driver.Driver{metrics.HTTP: httpD, metrics.SQL: sqlD}})
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("interrupt took %v", elapsed)
	}
	if !res.Interrupted {
		t.Error("expected Interrupted")
	}
	h, _ := res.Snapshot.Find(metrics.Key{Layer: metrics.HTTP, Kind: metrics.Load})
	if h.Total.ErrorKinds["canceled"] != 0 {
		t.Error("shutdown cancellations should not be recorded as errors")
	}
}

func TestRunPreflightFailure(t *testing.T) {
	sc := scenario(stage(time.Second, 1, 0))
	httpD := &fakeDriver{layer: metrics.HTTP, pingErr: errors.New("nope")}
	sqlD := &fakeDriver{layer: metrics.SQL}
	_, err := Run(context.Background(), sc, Options{Drivers: map[metrics.Layer]driver.Driver{metrics.HTTP: httpD, metrics.SQL: sqlD}})
	if err == nil || !strings.Contains(err.Error(), "preflight http") {
		t.Fatalf("err = %v", err)
	}
	if !httpD.closed.Load() || !sqlD.closed.Load() {
		t.Error("drivers should be closed after preflight failure")
	}
}

func TestConcurrencyScale(t *testing.T) {
	sc := scenario(stage(150*time.Millisecond, 4, 0))
	sc.Targets.SQL.Mode = config.ModeLoad
	sc.Targets.SQL.ConcurrencyScale = 0.5
	httpD := &fakeDriver{layer: metrics.HTTP, latency: 5 * time.Millisecond}
	sqlD := &fakeDriver{layer: metrics.SQL, latency: 5 * time.Millisecond}
	if _, err := Run(context.Background(), sc, Options{Drivers: map[metrics.Layer]driver.Driver{metrics.HTTP: httpD, metrics.SQL: sqlD}}); err != nil {
		t.Fatal(err)
	}
	if p := sqlD.peakConcurrency(); p != 2 {
		t.Errorf("sql peak = %d, want 2 (4 × 0.5)", p)
	}
	if p := httpD.peakConcurrency(); p != 4 {
		t.Errorf("http peak = %d, want 4", p)
	}
}
