// Package engine runs a scenario: it drives load layers through the stage
// staircase, fires canary probes at a fixed rate, and records everything.
package engine

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/bograh/chokepoint/internal/config"
	"github.com/bograh/chokepoint/internal/driver"
	"github.com/bograh/chokepoint/internal/metrics"
	"github.com/bograh/chokepoint/internal/sampler"
)

// Layers in reporting order.
var Layers = []metrics.Layer{metrics.HTTP, metrics.SQL, metrics.Redis}

// Progress is delivered roughly once per window while a run is active.
type Progress struct {
	Elapsed     time.Duration
	Total       time.Duration
	Stage       string
	Concurrency int
	Snapshot    metrics.Snapshot
}

// Options tune a run.
type Options struct {
	// Window is the metrics window width (default 1s).
	Window time.Duration
	// OnProgress, if set, is called from a single goroutine about once per window.
	OnProgress func(Progress)
	// Drivers overrides driver construction (tests). Keys are layers.
	Drivers map[metrics.Layer]driver.Driver
	// PingTimeout bounds preflight connectivity checks (default 10s).
	PingTimeout time.Duration
	// Now is the clock (tests); default time.Now.
	Now func() time.Time
	// Samplers overrides server-side sampler construction (tests). nil means
	// build from the scenario; an empty non-nil slice disables sampling.
	Samplers []sampler.Sampler
}

// Result is the outcome of a run.
type Result struct {
	Scenario *config.Scenario
	Snapshot metrics.Snapshot
	// Server holds server-side samples (Postgres activity, Redis INFO) with
	// times as offsets from the snapshot origin.
	Server      []sampler.Series
	Started     time.Time
	Finished    time.Time
	Interrupted bool
}

type layerRun struct {
	layer  metrics.Layer
	common config.LayerCommon
	drv    driver.Driver
	picker *driver.Picker
}

// Run executes the scenario. Cancelling ctx stops the run early and returns
// the partial result with Interrupted set.
func Run(ctx context.Context, sc *config.Scenario, opts Options) (*Result, error) {
	if opts.Window <= 0 {
		opts.Window = time.Second
	}
	if opts.PingTimeout <= 0 {
		opts.PingTimeout = 10 * time.Second
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}

	layers, err := buildLayers(sc, opts.Drivers)
	defer func() {
		for _, l := range layers {
			l.drv.Close()
		}
	}()
	if err != nil {
		return nil, err
	}
	if err := preflight(ctx, layers, opts.PingTimeout); err != nil {
		return nil, err
	}

	samplers := opts.Samplers
	if samplers == nil {
		if samplers, err = sampler.FromScenario(sc); err != nil {
			return nil, err
		}
	}

	started := now()
	rec := metrics.NewRecorder(started, opts.Window)
	collector := sampler.NewCollector(samplers, started, sc.Samplers.Interval.D())
	collector.Start(context.Background())

	// opCtx bounds in-flight operations; it is cancelled once the last stage
	// ends so stragglers don't hold the run open.
	opCtx, cancelOps := context.WithCancel(context.Background())
	defer cancelOps()

	canaryCtx, cancelCanaries := context.WithCancel(ctx)
	defer cancelCanaries()

	var wg sync.WaitGroup
	pools := map[metrics.Layer]*pool{}
	for _, l := range layers {
		switch l.common.Mode {
		case config.ModeLoad:
			pools[l.layer] = newPool(l, rec, opCtx, now)
		case config.ModeCanary:
			wg.Add(1)
			go func(l *layerRun) {
				defer wg.Done()
				runCanary(canaryCtx, opCtx, l, rec, now)
			}(l)
		}
	}

	// Progress reporter.
	stageName := make(chan stageInfo, 1)
	progressDone := make(chan struct{})
	total := sc.TotalDuration()
	go func() {
		defer close(progressDone)
		if opts.OnProgress == nil {
			for range stageName {
			}
			return
		}
		t := time.NewTicker(opts.Window)
		defer t.Stop()
		var cur stageInfo
		for {
			select {
			case s, ok := <-stageName:
				if !ok {
					return
				}
				cur = s
			case <-t.C:
				n := now()
				opts.OnProgress(Progress{
					Elapsed: n.Sub(started), Total: total,
					Stage: cur.name, Concurrency: cur.concurrency,
					Snapshot: rec.Snapshot(n),
				})
			}
		}
	}()

	interrupted := false
	type step struct {
		stage  config.Stage
		warmup bool
	}
	var steps []step
	if sc.Warmup > 0 && len(sc.Stages) > 0 {
		w := sc.Stages[0]
		w.Name, w.Duration = "warmup", sc.Warmup
		steps = append(steps, step{w, true})
	}
	for _, st := range sc.Stages {
		steps = append(steps, step{st, false})
	}

	for _, s := range steps {
		rec.BeginStage(s.stage.Name, s.warmup, now())
		stageName <- stageInfo{s.stage.Name, s.stage.Concurrency}
		for _, p := range pools {
			p.apply(s.stage)
		}
		timer := time.NewTimer(s.stage.Duration.D())
		select {
		case <-ctx.Done():
			interrupted = true
		case <-timer.C:
		}
		timer.Stop()
		if interrupted {
			break
		}
	}
	finished := now()
	rec.End(finished)
	server := collector.Stop()
	close(stageName)
	<-progressDone

	for _, p := range pools {
		p.stopAll()
	}
	cancelCanaries()
	cancelOps()
	for _, p := range pools {
		p.wait()
	}
	wg.Wait()

	return &Result{
		Scenario:    sc,
		Snapshot:    rec.Snapshot(finished),
		Server:      server,
		Started:     started,
		Finished:    finished,
		Interrupted: interrupted,
	}, nil
}

type stageInfo struct {
	name        string
	concurrency int
}

func buildLayers(sc *config.Scenario, overrides map[metrics.Layer]driver.Driver) ([]*layerRun, error) {
	var out []*layerRun
	commons := map[metrics.Layer]*config.LayerCommon{}
	if t := sc.Targets.HTTP; t != nil {
		commons[metrics.HTTP] = &t.LayerCommon
	}
	if t := sc.Targets.SQL; t != nil {
		commons[metrics.SQL] = &t.LayerCommon
	}
	if t := sc.Targets.Redis; t != nil {
		commons[metrics.Redis] = &t.LayerCommon
	}
	for _, layer := range Layers {
		c := commons[layer]
		if c == nil || c.Mode == config.ModeOff {
			continue
		}
		d, ok := overrides[layer]
		if !ok {
			var err error
			if d, err = driver.New(layer, sc); err != nil {
				return out, err
			}
		}
		p, err := driver.NewPicker(d.Ops())
		if err != nil {
			d.Close()
			return out, fmt.Errorf("%s: %w", layer, err)
		}
		out = append(out, &layerRun{layer: layer, common: *c, drv: d, picker: p})
	}
	return out, nil
}

func preflight(ctx context.Context, layers []*layerRun, timeout time.Duration) error {
	var errs []error
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, l := range layers {
		wg.Add(1)
		go func(l *layerRun) {
			defer wg.Done()
			pctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			if err := l.drv.Ping(pctx); err != nil {
				mu.Lock()
				errs = append(errs, fmt.Errorf("preflight %s: %w", l.layer, err))
				mu.Unlock()
			}
		}(l)
	}
	wg.Wait()
	return errors.Join(errs...)
}

// --- load pool -------------------------------------------------------------

type pool struct {
	l       *layerRun
	rec     *metrics.Recorder
	opCtx   context.Context
	now     func() time.Time
	limiter *rate.Limiter

	mu      sync.Mutex
	workers []context.CancelFunc
	wg      sync.WaitGroup
}

func newPool(l *layerRun, rec *metrics.Recorder, opCtx context.Context, now func() time.Time) *pool {
	return &pool{l: l, rec: rec, opCtx: opCtx, now: now, limiter: rate.NewLimiter(rate.Inf, 1)}
}

// apply resizes the worker set and updates the rate limit for a stage.
func (p *pool) apply(st config.Stage) {
	target := int(math.Ceil(float64(st.Concurrency) * p.l.common.ConcurrencyScale))
	if target < 1 {
		target = 1
	}
	if st.Rate > 0 {
		p.limiter.SetLimit(rate.Limit(st.Rate))
		p.limiter.SetBurst(burstFor(st.Rate))
	} else {
		p.limiter.SetLimit(rate.Inf)
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	for len(p.workers) < target {
		wctx, cancel := context.WithCancel(p.opCtx)
		p.workers = append(p.workers, cancel)
		p.wg.Add(1)
		go p.work(wctx)
	}
	for len(p.workers) > target {
		last := len(p.workers) - 1
		p.workers[last]()
		p.workers = p.workers[:last]
	}
}

func burstFor(r float64) int {
	// Allow ~10ms of tokens to absorb scheduler jitter at high rates.
	b := int(r / 100)
	if b < 1 {
		b = 1
	}
	return b
}

func (p *pool) stopAll() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.workers {
		c()
	}
	p.workers = nil
}

func (p *pool) wait() { p.wg.Wait() }

func (p *pool) work(wctx context.Context) {
	defer p.wg.Done()
	key := metrics.Key{Layer: p.l.layer, Kind: metrics.Load}
	for wctx.Err() == nil {
		if err := p.limiter.Wait(wctx); err != nil {
			return
		}
		execute(p.opCtx, p.l, key, p.rec, p.now)
	}
}

// execute runs one picked op with the layer timeout and records it. Ops
// aborted because the run is shutting down are not recorded.
func execute(parent context.Context, l *layerRun, key metrics.Key, rec *metrics.Recorder, now func() time.Time) {
	op := l.picker.Pick()
	ctx, cancel := context.WithTimeout(parent, l.common.Timeout.D())
	start := now()
	err := op.Exec(ctx)
	done := now()
	cancel()
	if err != nil && parent.Err() != nil {
		return
	}
	rec.Record(key, op.Name, done, done.Sub(start), driver.Classify(err))
}

// --- canaries --------------------------------------------------------------

// maxCanaryInFlight bounds outstanding probes so a wedged backend cannot
// accumulate unbounded goroutines; skipped probes are recorded as errors.
const maxCanaryInFlight = 64

func runCanary(ctx, opCtx context.Context, l *layerRun, rec *metrics.Recorder, now func() time.Time) {
	if l.common.CanaryRate <= 0 {
		return
	}
	key := metrics.Key{Layer: l.layer, Kind: metrics.Canary}
	interval := time.Duration(float64(time.Second) / l.common.CanaryRate)
	t := time.NewTicker(interval)
	defer t.Stop()

	sem := make(chan struct{}, maxCanaryInFlight)
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		select {
		case sem <- struct{}{}:
			wg.Add(1)
			go func() {
				defer func() { <-sem; wg.Done() }()
				execute(opCtx, l, key, rec, now)
			}()
		default:
			rec.Record(key, "backlog", now(), 0, "canary_backlog")
		}
	}
}
