// Package sampler periodically reads server-side health metrics (Postgres
// activity, Redis INFO) during a run, so client-side latency can be explained
// by what the backend was doing at the time.
package sampler

import (
	"context"
	"sync"
	"time"

	"github.com/bograh/chokepoint/internal/config"
)

// Sampler reads one set of gauges. Counter-derived rates are computed inside
// the sampler from successive calls, so the first call may omit them.
type Sampler interface {
	Name() string
	Sample(ctx context.Context) (map[string]float64, error)
	Close() error
}

// Point is one sample, T seconds after the run origin.
type Point struct {
	T float64            `json:"t"`
	V map[string]float64 `json:"v"`
}

// Series is everything one sampler produced.
type Series struct {
	Name      string  `json:"name"`
	Points    []Point `json:"points"`
	Errors    int     `json:"errors,omitempty"`
	LastError string  `json:"last_error,omitempty"`
}

// Values returns the time series of one metric (points lacking it are skipped).
func (s Series) Values(metric string) (ts, vs []float64) {
	for _, p := range s.Points {
		if v, ok := p.V[metric]; ok {
			ts = append(ts, p.T)
			vs = append(vs, v)
		}
	}
	return ts, vs
}

// Collector runs samplers on a fixed interval until stopped.
type Collector struct {
	samplers []Sampler
	origin   time.Time
	interval time.Duration
	now      func() time.Time

	mu     sync.Mutex
	series []Series
	cancel context.CancelFunc
	done   chan struct{}
}

// NewCollector prepares a collector; call Start to begin sampling.
func NewCollector(samplers []Sampler, origin time.Time, interval time.Duration) *Collector {
	if interval <= 0 {
		interval = time.Second
	}
	c := &Collector{samplers: samplers, origin: origin, interval: interval, now: time.Now}
	for _, s := range samplers {
		c.series = append(c.series, Series{Name: s.Name()})
	}
	return c
}

// Start begins sampling in the background.
func (c *Collector) Start(ctx context.Context) {
	ctx, c.cancel = context.WithCancel(ctx)
	c.done = make(chan struct{})
	go c.loop(ctx)
}

func (c *Collector) loop(ctx context.Context) {
	defer close(c.done)
	t := time.NewTicker(c.interval)
	defer t.Stop()
	c.sampleAll(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			c.sampleAll(ctx)
		}
	}
}

func (c *Collector) sampleAll(ctx context.Context) {
	var wg sync.WaitGroup
	for i, s := range c.samplers {
		wg.Add(1)
		go func(i int, s Sampler) {
			defer wg.Done()
			sctx, cancel := context.WithTimeout(ctx, c.interval)
			defer cancel()
			v, err := s.Sample(sctx)
			at := c.now().Sub(c.origin).Seconds()
			c.mu.Lock()
			defer c.mu.Unlock()
			if err != nil {
				if ctx.Err() != nil {
					return // shutting down
				}
				c.series[i].Errors++
				c.series[i].LastError = err.Error()
				return
			}
			if len(v) > 0 {
				c.series[i].Points = append(c.series[i].Points, Point{T: at, V: v})
			}
		}(i, s)
	}
	wg.Wait()
}

// Stop ends sampling, closes the samplers and returns the collected series.
func (c *Collector) Stop() []Series {
	if c.cancel != nil {
		c.cancel()
		<-c.done
	}
	for _, s := range c.samplers {
		s.Close()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]Series, len(c.series))
	copy(out, c.series)
	return out
}

// counter tracks a monotonically increasing counter and returns its rate.
type counter struct {
	last float64
	at   time.Time
	ok   bool
}

// rate returns (value - last)/elapsed and whether a rate was available.
// Counter resets (value < last) yield no rate.
func (c *counter) rate(value float64, now time.Time) (float64, bool) {
	defer func() { c.last, c.at, c.ok = value, now, true }()
	if !c.ok || value < c.last {
		return 0, false
	}
	dt := now.Sub(c.at).Seconds()
	if dt <= 0 {
		return 0, false
	}
	return (value - c.last) / dt, true
}

// FromScenario builds the samplers a scenario enables.
func FromScenario(sc *config.Scenario) ([]Sampler, error) {
	var out []Sampler
	if sc.Samplers.Postgres && sc.Targets.SQL != nil {
		p, err := NewPostgres(sc.Targets.SQL.DSN)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	if sc.Samplers.Redis && sc.Targets.Redis != nil {
		t := sc.Targets.Redis
		out = append(out, NewRedis(RedisOptions{Addr: t.Addr, Username: t.Username, Password: t.Password, DB: t.DB}))
	}
	return out, nil
}

// Agg summarises one metric over a time range.
type Agg struct {
	Mean float64 `json:"mean"`
	Max  float64 `json:"max"`
	N    int     `json:"n"`
}

// Aggregate summarises metric over points with start <= T < end.
func (s Series) Aggregate(metric string, start, end float64) Agg {
	var a Agg
	var sum float64
	for _, p := range s.Points {
		if p.T < start || p.T >= end {
			continue
		}
		v, ok := p.V[metric]
		if !ok {
			continue
		}
		if a.N == 0 || v > a.Max {
			a.Max = v
		}
		sum += v
		a.N++
	}
	if a.N > 0 {
		a.Mean = sum / float64(a.N)
	}
	return a
}

// KeyMetrics lists, per sampler, the gauges most useful for bottleneck
// attribution, in display order.
var KeyMetrics = map[string][]string{
	"postgres": {"active", "lock_waits", "connections_used_pct", "tps", "longest_query_s"},
	"redis":    {"cpu_main_pct", "ops_per_sec", "connected_clients", "blocked_clients", "hit_pct"},
}
