package analyze

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/bograh/chokepoint/internal/config"
	"github.com/bograh/chokepoint/internal/engine"
	"github.com/bograh/chokepoint/internal/metrics"
	"github.com/bograh/chokepoint/internal/sampler"
)

const stageSecs = 10

// lvl describes one stage of a synthetic series.
type lvl struct {
	tput, p50, p95 float64
	errRate        float64
}

// run is a synthetic run builder.
type run struct {
	conc   []int
	series []metrics.SeriesSnapshot
	server []sampler.Series
}

func newRun(conc ...int) *run { return &run{conc: conc} }

func (r *run) add(layer metrics.Layer, kind metrics.Kind, levels ...lvl) *run {
	ss := metrics.SeriesSnapshot{Key: metrics.Key{Layer: layer, Kind: kind}}
	ss.Stages = make([]metrics.Stats, len(levels)+1) // index 0 = warmup
	for i, l := range levels {
		count := int64(l.tput * stageSecs)
		st := metrics.Stats{
			Count: count, Errors: int64(float64(count) * l.errRate), Throughput: l.tput,
			Mean: l.p50, P50: l.p50, P90: l.p95 * 0.9, P95: l.p95, P99: l.p95 * 1.3, Max: l.p95 * 2,
		}
		ss.Stages[i+1] = st
		for w := 0; w < stageSecs; w++ {
			ws := st
			ws.Count = int64(l.tput)
			ws.Errors = int64(l.tput * l.errRate)
			// small deterministic wobble so ranks within a stage are not all tied
			ws.Mean = l.p50 * (1 + 0.01*float64((w*7)%5))
			ss.Windows = append(ss.Windows, ws)
		}
	}
	// prepend warmup windows
	warm := make([]metrics.Stats, stageSecs)
	ss.Windows = append(warm, ss.Windows...)
	r.series = append(r.series, ss)
	return r
}

// gauge adds a server metric with a constant value per stage.
func (r *run) gauge(name, metric string, perStage ...float64) *run {
	var s *sampler.Series
	for i := range r.server {
		if r.server[i].Name == name {
			s = &r.server[i]
		}
	}
	if s == nil {
		r.server = append(r.server, sampler.Series{Name: name})
		s = &r.server[len(r.server)-1]
	}
	for i, v := range perStage {
		for sec := 0; sec < stageSecs; sec++ {
			t := float64((i+1)*stageSecs+sec) + 0.5
			placed := false
			for j := range s.Points {
				if s.Points[j].T == t {
					s.Points[j].V[metric] = v
					placed = true
				}
			}
			if !placed {
				s.Points = append(s.Points, sampler.Point{T: t, V: map[string]float64{metric: v}})
			}
		}
	}
	return r
}

func (r *run) result() *engine.Result {
	sc := &config.Scenario{Targets: config.Targets{
		HTTP:  &config.HTTPTarget{LayerCommon: config.LayerCommon{ConcurrencyScale: 1}},
		SQL:   &config.SQLTarget{LayerCommon: config.LayerCommon{ConcurrencyScale: 1}},
		Redis: &config.RedisTarget{LayerCommon: config.LayerCommon{ConcurrencyScale: 1}},
	}}
	snap := metrics.Snapshot{Origin: time.Unix(0, 0), WindowMS: 1000}
	snap.Stages = append(snap.Stages, metrics.StageInfo{Name: "warmup", Warmup: true, Start: 0, End: stageSecs})
	for i, c := range r.conc {
		sc.Stages = append(sc.Stages, config.Stage{Concurrency: c, Duration: config.Duration(stageSecs * time.Second)})
		snap.Stages = append(snap.Stages, metrics.StageInfo{
			Name: "c" + itoa(c), Start: float64((i + 1) * stageSecs), End: float64((i + 2) * stageSecs),
		})
	}
	snap.Series = r.series
	return &engine.Result{Scenario: sc, Snapshot: snap, Server: r.server}
}

func itoa(i int) string {
	return strings.TrimSpace(strings.Replace(time.Duration(i).String(), "ns", "", 1))
}

func expect(t *testing.T, a Analysis, v Verdict, minConf Confidence) {
	t.Helper()
	rank := map[Confidence]int{Low: 0, Medium: 1, High: 2}
	if a.Verdict != v || rank[a.Confidence] < rank[minConf] {
		t.Fatalf("verdict = %s (%s), want %s (≥%s)\nheadline: %s\nscores: %v\nevidence: %v\nwarnings: %v",
			a.Verdict, a.Confidence, v, minConf, a.Headline, a.Scores, a.Evidence, a.Warnings)
	}
}

func TestAppBottleneck(t *testing.T) {
	res := newRun(10, 50, 100).
		add(metrics.HTTP, metrics.Load, lvl{1000, 10, 20, 0}, lvl{1250, 40, 90, 0}, lvl{1250, 80, 200, 0}).
		add(metrics.SQL, metrics.Canary, lvl{5, 1, 2, 0}, lvl{5, 1.05, 2.1, 0}, lvl{5, 1.1, 2.2, 0}).
		add(metrics.Redis, metrics.Canary, lvl{5, 0.4, 0.8, 0}, lvl{5, 0.4, 0.9, 0}, lvl{5, 0.45, 0.9, 0}).
		gauge("postgres", "lock_waits", 0, 0, 0).
		gauge("redis", "cpu_main_pct", 5, 6, 6).
		result()
	a := Analyze(res)
	expect(t, a, App, High)
	h, _ := a.Layer(metrics.HTTP)
	if h.KneeStage != "c50" {
		t.Errorf("knee = %q, want c50", h.KneeStage)
	}
	if h.Efficiency > 0.3 {
		t.Errorf("efficiency = %.2f, should reflect plateau", h.Efficiency)
	}
	if !strings.Contains(a.Headline, "app is the bottleneck") {
		t.Errorf("headline = %q", a.Headline)
	}
	if len(a.Recommendations) == 0 || !strings.Contains(a.Recommendations[0], "Profile") {
		t.Errorf("recommendations = %v", a.Recommendations)
	}
}

func TestDatabaseBottleneckFromCanaryAndLocks(t *testing.T) {
	res := newRun(10, 50, 100).
		add(metrics.HTTP, metrics.Load, lvl{1000, 10, 20, 0}, lvl{1100, 45, 100, 0}, lvl{1100, 90, 210, 0.01}).
		add(metrics.SQL, metrics.Canary, lvl{5, 1, 2, 0}, lvl{5, 5, 15, 0}, lvl{5, 12, 40, 0}).
		add(metrics.Redis, metrics.Canary, lvl{5, 0.4, 0.8, 0}, lvl{5, 0.4, 0.8, 0}, lvl{5, 0.4, 0.85, 0}).
		gauge("postgres", "lock_waits", 0, 2, 6).
		gauge("redis", "cpu_main_pct", 5, 5, 6).
		result()
	a := Analyze(res)
	expect(t, a, Database, High)
	db, _ := a.Layer(metrics.SQL)
	if db.CorrelationWithHTTP == nil || *db.CorrelationWithHTTP < 0.8 {
		t.Errorf("correlation = %v", db.CorrelationWithHTTP)
	}
	joined := strings.Join(a.Recommendations, " ")
	if !strings.Contains(joined, "Lock contention") {
		t.Errorf("expected lock recommendation, got %v", a.Recommendations)
	}
}

func TestDatabaseBottleneckFromServerSignalOnly(t *testing.T) {
	// SELECT 1 canary stays fast, but sessions pile up on row locks.
	res := newRun(10, 50, 100).
		add(metrics.HTTP, metrics.Load, lvl{1000, 10, 20, 0}, lvl{1000, 50, 110, 0}, lvl{1000, 100, 220, 0}).
		add(metrics.SQL, metrics.Canary, lvl{5, 1, 2, 0}, lvl{5, 1, 2.1, 0}, lvl{5, 1.1, 2.2, 0}).
		gauge("postgres", "lock_waits", 0, 8, 40).
		gauge("postgres", "connections_used_pct", 10, 50, 60).
		result()
	a := Analyze(res)
	expect(t, a, Database, Medium)
	if !strings.Contains(a.Headline, "waiting on locks") {
		t.Errorf("headline = %q", a.Headline)
	}
}

func TestCacheBottleneck(t *testing.T) {
	res := newRun(10, 50, 100).
		add(metrics.HTTP, metrics.Load, lvl{1000, 10, 20, 0}, lvl{1200, 40, 80, 0}, lvl{1200, 80, 170, 0}).
		add(metrics.SQL, metrics.Canary, lvl{5, 1, 2, 0}, lvl{5, 1, 2, 0}, lvl{5, 1.05, 2.1, 0}).
		add(metrics.Redis, metrics.Canary, lvl{5, 0.3, 0.6, 0}, lvl{5, 2, 6, 0}, lvl{5, 4, 14, 0}).
		gauge("redis", "cpu_main_pct", 30, 85, 99).
		gauge("postgres", "lock_waits", 0, 0, 0).
		result()
	a := Analyze(res)
	expect(t, a, Cache, High)
	if !strings.Contains(strings.Join(a.Recommendations, " "), "main thread is saturated") {
		t.Errorf("recommendations = %v", a.Recommendations)
	}
}

func TestNoBottleneck(t *testing.T) {
	res := newRun(10, 20, 40).
		add(metrics.HTTP, metrics.Load, lvl{1000, 10, 20, 0}, lvl{2000, 10.2, 21, 0}, lvl{3950, 10.5, 22, 0}).
		add(metrics.SQL, metrics.Canary, lvl{5, 1, 2, 0}, lvl{5, 1, 2, 0}, lvl{5, 1, 2, 0}).
		result()
	a := Analyze(res)
	expect(t, a, None, Medium)
	if !strings.Contains(a.Headline, "No bottleneck reached") || !strings.Contains(a.Headline, "concurrency 40") {
		t.Errorf("headline = %q", a.Headline)
	}
}

func TestNoBottleneckButBackendStressWarns(t *testing.T) {
	res := newRun(10, 20, 40).
		add(metrics.HTTP, metrics.Load, lvl{1000, 10, 20, 0}, lvl{2000, 10.2, 21, 0}, lvl{3950, 10.5, 22, 0}).
		add(metrics.Redis, metrics.Canary, lvl{5, 0.3, 0.6, 0}, lvl{5, 0.3, 0.6, 0}, lvl{5, 0.35, 0.7, 0}).
		gauge("redis", "cpu_main_pct", 40, 70, 92).
		result()
	a := Analyze(res)
	expect(t, a, None, Low)
	if len(a.Warnings) == 0 || !strings.Contains(a.Warnings[0], "cache shows stress") {
		t.Errorf("warnings = %v", a.Warnings)
	}
}

func TestSubMillisecondNoiseIgnored(t *testing.T) {
	// Redis canary triples but only by 0.2ms: below the floor, not a culprit.
	res := newRun(10, 50, 100).
		add(metrics.HTTP, metrics.Load, lvl{1000, 10, 20, 0}, lvl{1250, 40, 90, 0}, lvl{1250, 80, 200, 0}).
		add(metrics.Redis, metrics.Canary, lvl{5, 0.1, 0.2, 0}, lvl{5, 0.2, 0.3, 0}, lvl{5, 0.3, 0.4, 0}).
		result()
	a := Analyze(res)
	expect(t, a, App, High)
}

func TestBackendErrorsAttributed(t *testing.T) {
	res := newRun(10, 50, 100).
		add(metrics.HTTP, metrics.Load, lvl{1000, 10, 20, 0}, lvl{900, 20, 60, 0.05}, lvl{700, 30, 90, 0.2}).
		add(metrics.SQL, metrics.Canary, lvl{5, 1, 2, 0}, lvl{5, 1.2, 2.5, 0.1}, lvl{5, 1.2, 2.5, 0.4}).
		result()
	a := Analyze(res)
	expect(t, a, Database, Medium)
}

func TestBackendOnlyStress(t *testing.T) {
	res := newRun(10, 50, 100).
		add(metrics.SQL, metrics.Load, lvl{2000, 5, 10, 0}, lvl{2600, 19, 40, 0}, lvl{2600, 38, 90, 0}).
		add(metrics.Redis, metrics.Load, lvl{20000, 0.5, 1, 0}, lvl{95000, 0.52, 1.1, 0}, lvl{190000, 0.53, 1.2, 0}).
		result()
	a := Analyze(res)
	expect(t, a, Database, High)
	if _, ok := a.Scores["app"]; ok {
		t.Error("no HTTP layer: app should not be scored")
	}
}

func TestRateLimitedStagesUseRateForEfficiency(t *testing.T) {
	r := newRun(50, 50, 50).
		add(metrics.HTTP, metrics.Load, lvl{100, 10, 20, 0}, lvl{200, 10, 20, 0}, lvl{300, 10.5, 21, 0})
	res := r.result()
	for i, rate := range []float64{100, 200, 300} {
		res.Scenario.Stages[i].Rate = rate
	}
	a := Analyze(res)
	h, _ := a.Layer(metrics.HTTP)
	if h.Efficiency < 0.95 {
		t.Errorf("efficiency = %.2f; rates were met", h.Efficiency)
	}
	expect(t, a, None, Medium)

	// Now the third stage misses its rate badly.
	res.Snapshot.Series[0].Stages[3].Throughput = 120
	a = Analyze(res)
	h, _ = a.Layer(metrics.HTTP)
	if h.Efficiency > 0.5 || a.Verdict != App {
		t.Errorf("efficiency = %.2f verdict = %s; missed rate should count as degradation", h.Efficiency, a.Verdict)
	}
}

func TestSingleStageAndEmpty(t *testing.T) {
	a := Analyze(newRun(10).add(metrics.HTTP, metrics.Load, lvl{1000, 10, 20, 0}).result())
	if len(a.Warnings) == 0 || !strings.Contains(a.Warnings[0], "Only one stage") {
		t.Errorf("warnings = %v", a.Warnings)
	}
	a = Analyze(&engine.Result{Snapshot: metrics.Snapshot{}})
	if a.Verdict != Inconclusive {
		t.Errorf("empty verdict = %s", a.Verdict)
	}
}

func TestLowSampleWarning(t *testing.T) {
	res := newRun(10, 50).
		add(metrics.HTTP, metrics.Load, lvl{1000, 10, 20, 0}, lvl{1000, 10, 20, 0}).
		add(metrics.SQL, metrics.Canary, lvl{0.5, 1, 2, 0}, lvl{0.5, 1, 2, 0}).
		result()
	a := Analyze(res)
	if !strings.Contains(strings.Join(a.Warnings, " "), "only 5 samples") {
		t.Errorf("warnings = %v", a.Warnings)
	}
}

func TestSpearman(t *testing.T) {
	if r := Spearman([]float64{1, 2, 3, 4}, []float64{10, 100, 1000, 10000}); math.Abs(r-1) > 1e-9 {
		t.Errorf("monotonic = %v", r)
	}
	if r := Spearman([]float64{1, 2, 3, 4}, []float64{4, 3, 2, 1}); math.Abs(r+1) > 1e-9 {
		t.Errorf("inverse = %v", r)
	}
	if r := Spearman([]float64{1, 2, 2, 3}, []float64{1, 2, 2, 3}); math.Abs(r-1) > 1e-9 {
		t.Errorf("ties = %v", r)
	}
	if !math.IsNaN(Spearman([]float64{1, 1, 1}, []float64{1, 2, 3})) {
		t.Error("constant series should be NaN")
	}
	if !math.IsNaN(Spearman([]float64{1, 2}, []float64{1, 2})) {
		t.Error("too few points should be NaN")
	}
}

func TestCanaryTailNoiseIgnored(t *testing.T) {
	// From a real run: the app (1 CPU) plateaus; canary p95s jump from host
	// jitter while their p50s stay flat. That is not a saturated backend.
	res := newRun(1, 4, 16, 48).
		add(metrics.HTTP, metrics.Load, lvl{520, 1.63, 3.31, 0}, lvl{1637, 1.69, 5.95, 0}, lvl{2712, 4.93, 12.4, 0}, lvl{3090, 14, 28.2, 0}).
		add(metrics.SQL, metrics.Canary, lvl{20, 0.87, 2.22, 0}, lvl{20, 0.99, 4.13, 0}, lvl{20, 1.07, 4.70, 0}, lvl{20, 0.82, 2.62, 0}).
		add(metrics.Redis, metrics.Canary, lvl{20, 0.71, 2.17, 0}, lvl{20, 0.83, 8.96, 0}, lvl{20, 1.01, 4.0, 0}, lvl{20, 0.80, 5.82, 0}).
		gauge("redis", "cpu_main_pct", 9, 15, 21, 22).
		result()
	a := Analyze(res)
	expect(t, a, App, High)
	h, _ := a.Layer(metrics.HTTP)
	if !strings.Contains(h.Signals[0].Detail, "8.5× (3.31ms → 28.2ms)") {
		t.Errorf("detail should describe the worst stage: %q", h.Signals[0].Detail)
	}
}

func TestScalingDetailUsesThatStagesEfficiency(t *testing.T) {
	// stage c4: 19/(35×4) ≈ 14%; stage c48: 22/(35×48) ≈ 1%. Both score 1; the
	// detail must quote the stage it names.
	res := newRun(1, 4, 48).
		add(metrics.HTTP, metrics.Load, lvl{35, 25, 44, 0}, lvl{19, 200, 300, 0}, lvl{22, 1400, 5200, 0}).
		result()
	a := Analyze(res)
	h, _ := a.Layer(metrics.HTTP)
	var detail string
	for _, s := range h.Signals {
		if s.Name == "scaling" {
			detail = s.Detail
		}
	}
	if !strings.Contains(detail, "at c48 is 1%") {
		t.Errorf("scaling detail = %q", detail)
	}
}
