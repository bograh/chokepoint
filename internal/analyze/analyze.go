// Package analyze turns a run's measurements into a verdict: is the bottleneck
// the app, the database, or the cache?
//
// The method, per layer:
//
//  1. Staircase degradation. Compare each stage to the first (baseline): latency
//     inflation (p50 and p95, with absolute floors so sub-millisecond noise
//     can't count), error-rate growth, and for load-mode layers scaling
//     efficiency (did throughput grow with concurrency / meet the target rate?).
//  2. Server-side evidence for backends: Postgres lock waits, connection
//     exhaustion, idle-in-transaction sessions; Redis main-thread CPU,
//     rejected connections, blocked clients, evictions.
//  3. Cross-layer correlation: rank correlation between the HTTP latency series
//     and each backend's latency series, window by window.
//
// A backend's score is its strongest degradation signal, weighted by how well
// it tracks HTTP latency. Whatever HTTP degradation the backends cannot
// explain is attributed to the app.
package analyze

import (
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/bograh/chokepoint/internal/config"
	"github.com/bograh/chokepoint/internal/engine"
	"github.com/bograh/chokepoint/internal/metrics"
	"github.com/bograh/chokepoint/internal/sampler"
)

// Verdict names the bottleneck.
type Verdict string

// Possible verdicts.
const (
	App          Verdict = "app"
	Database     Verdict = "database"
	Cache        Verdict = "cache"
	None         Verdict = "none"
	Inconclusive Verdict = "inconclusive"
)

// Confidence grades a verdict.
type Confidence string

// Confidence levels.
const (
	High   Confidence = "high"
	Medium Confidence = "medium"
	Low    Confidence = "low"
)

// Tunables. Exported so reports can explain them.
const (
	// DegradedThreshold is the score above which a layer counts as degraded.
	DegradedThreshold = 0.3
	// KneeThreshold is the per-stage score marking where saturation began.
	KneeThreshold = 0.5
	floorP50MS    = 0.5
	floorP95MS    = 1.0
)

// Signal is one piece of evidence with a 0..1 strength.
type Signal struct {
	Name   string  `json:"name"`
	Score  float64 `json:"score"`
	Detail string  `json:"detail"`
}

// StagePoint is one layer's measurements for one stage.
type StagePoint struct {
	Name        string  `json:"name"`
	Concurrency int     `json:"concurrency"`
	Rate        float64 `json:"rate,omitempty"`
	Count       int64   `json:"count"`
	Throughput  float64 `json:"throughput"`
	P50         float64 `json:"p50_ms"`
	P95         float64 `json:"p95_ms"`
	P99         float64 `json:"p99_ms"`
	ErrorRate   float64 `json:"error_rate"`
	// Degradation is this stage's score versus the baseline stage.
	Degradation float64 `json:"degradation"`
}

// LayerReport is the per-layer analysis.
type LayerReport struct {
	Layer          metrics.Layer `json:"layer"`
	Kind           metrics.Kind  `json:"kind"`
	Stages         []StagePoint  `json:"stages"`
	InflationP50   float64       `json:"inflation_p50"`
	InflationP95   float64       `json:"inflation_p95"`
	Efficiency     float64       `json:"efficiency,omitempty"`
	PeakThroughput float64       `json:"peak_throughput"`
	KneeStage      string        `json:"knee_stage,omitempty"`
	// Degradation is the layer's own client-side score (latency, errors, scaling).
	Degradation float64 `json:"degradation"`
	// Server is the strongest server-side signal (backends only).
	Server float64 `json:"server"`
	// CorrelationWithHTTP is the rank correlation of window latencies (NaN → omitted).
	CorrelationWithHTTP *float64 `json:"correlation_with_http,omitempty"`
	Signals             []Signal `json:"signals"`
}

// Analysis is the full result.
type Analysis struct {
	Verdict         Verdict            `json:"verdict"`
	Confidence      Confidence         `json:"confidence"`
	Headline        string             `json:"headline"`
	Scores          map[string]float64 `json:"scores"`
	Layers          []LayerReport      `json:"layers"`
	Evidence        []string           `json:"evidence"`
	Recommendations []string           `json:"recommendations"`
	Warnings        []string           `json:"warnings,omitempty"`
}

// Layer returns the report for a layer, if present.
func (a *Analysis) Layer(l metrics.Layer) (*LayerReport, bool) {
	for i := range a.Layers {
		if a.Layers[i].Layer == l {
			return &a.Layers[i], true
		}
	}
	return nil, false
}

var layerNoun = map[metrics.Layer]string{metrics.HTTP: "HTTP", metrics.SQL: "database", metrics.Redis: "cache"}

// Analyze produces the verdict for a run.
func Analyze(res *engine.Result) Analysis {
	a := Analysis{Scores: map[string]float64{}}
	snap := res.Snapshot

	// Non-warmup stages, aligned with the scenario's stages.
	var stageIdx []int
	for i, st := range snap.Stages {
		if !st.Warmup {
			stageIdx = append(stageIdx, i)
		}
	}
	if len(stageIdx) == 0 {
		a.Verdict, a.Confidence = Inconclusive, Low
		a.Headline = "No completed stages: nothing to analyse."
		return a
	}
	if len(stageIdx) < 2 {
		a.Warnings = append(a.Warnings, "Only one stage ran: degradation is judged against itself, so only errors and server-side signals count. Use a staircase of 3+ stages.")
	}
	if res.Interrupted {
		a.Warnings = append(a.Warnings, "The run was interrupted; later stages may be missing or partial.")
	}

	servers := map[string]sampler.Series{}
	for _, s := range res.Server {
		servers[s.Name] = s
		if len(s.Points) == 0 && s.Errors > 0 {
			a.Warnings = append(a.Warnings, fmt.Sprintf("%s sampler collected nothing (%d errors; last: %s).", s.Name, s.Errors, s.LastError))
		}
	}

	for _, layer := range engine.Layers {
		ss := primarySeries(&snap, layer)
		if ss == nil {
			continue
		}
		lr := analyzeLayer(res.Scenario, &snap, ss, stageIdx)
		switch layer {
		case metrics.SQL:
			if pg, ok := servers["postgres"]; ok {
				addPostgresSignals(&lr, pg, &snap, stageIdx)
			}
		case metrics.Redis:
			if rd, ok := servers["redis"]; ok {
				addRedisSignals(&lr, rd, &snap, stageIdx)
			}
		}
		for _, sp := range lr.Stages {
			if sp.Count > 0 && sp.Count < 20 {
				a.Warnings = append(a.Warnings, fmt.Sprintf("%s/%s stage %s has only %d samples; percentiles are noisy (raise canary_rate or stage duration).", layer, ss.Kind, sp.Name, sp.Count))
				break
			}
		}
		a.Layers = append(a.Layers, lr)
	}
	if len(a.Layers) == 0 {
		a.Verdict, a.Confidence = Inconclusive, Low
		a.Headline = "No operations were recorded."
		return a
	}

	httpRep, hasHTTP := a.Layer(metrics.HTTP)
	if hasHTTP {
		for i := range a.Layers {
			if a.Layers[i].Layer == metrics.HTTP {
				continue
			}
			if c := correlate(&snap, metrics.HTTP, a.Layers[i].Layer, stageIdx); !math.IsNaN(c) {
				a.Layers[i].CorrelationWithHTTP = &c
			}
		}
	}

	decide(&a, httpRep, hasHTTP)
	return a
}

// primarySeries picks the series that represents a layer: load if driven,
// otherwise canary.
func primarySeries(snap *metrics.Snapshot, l metrics.Layer) *metrics.SeriesSnapshot {
	if s, ok := snap.Find(metrics.Key{Layer: l, Kind: metrics.Load}); ok {
		return s
	}
	if s, ok := snap.Find(metrics.Key{Layer: l, Kind: metrics.Canary}); ok {
		return s
	}
	return nil
}

func analyzeLayer(sc *config.Scenario, snap *metrics.Snapshot, ss *metrics.SeriesSnapshot, stageIdx []int) LayerReport {
	lr := LayerReport{Layer: ss.Layer, Kind: ss.Kind, InflationP50: 1, InflationP95: 1}
	for n, i := range stageIdx {
		st := ss.Stages[i]
		sp := StagePoint{
			Name: snap.Stages[i].Name, Count: st.Count, Throughput: st.Throughput,
			P50: st.P50, P95: st.P95, P99: st.P99, ErrorRate: st.ErrorRate(),
		}
		if sc != nil && n < len(sc.Stages) {
			sp.Concurrency, sp.Rate = sc.Stages[n].Concurrency, sc.Stages[n].Rate
		}
		lr.Stages = append(lr.Stages, sp)
		lr.PeakThroughput = math.Max(lr.PeakThroughput, st.Throughput)
	}
	scale := 1.0
	if sc != nil {
		scale = layerScale(sc, ss.Layer)
	}

	base := lr.Stages[0]
	var worstLat, worstLatI95, worstErr, worstEff, worstEffValue float64
	var worstLatStage, worstErrStage, worstEffStage int
	minEff := math.Inf(1)
	for i := range lr.Stages {
		sp := &lr.Stages[i]
		lat, i50, i95 := latencySignal(base, *sp, ss.Kind == metrics.Canary)
		if i > 0 {
			lr.InflationP50 = math.Max(lr.InflationP50, i50)
			lr.InflationP95 = math.Max(lr.InflationP95, i95)
		}
		errS := ramp(sp.ErrorRate-base.ErrorRate, 0.005, 0.05)
		if i == 0 {
			errS = ramp(sp.ErrorRate, 0.02, 0.10) // a broken baseline still counts
		}
		effS, eff := 0.0, 1.0
		if ss.Kind == metrics.Load {
			if e, ok := efficiency(base, *sp, scale); ok {
				eff = e
				minEff = math.Min(minEff, eff)
				effS = ramp(1-eff, 0.25, 0.7)
			}
		}
		sp.Degradation = math.Max(lat, math.Max(errS, effS))
		// Scores saturate at 1, so break ties by the larger p95 ratio: the
		// detail line should describe the worst stage.
		if lat > worstLat || (lat > 0 && lat == worstLat && i95 > worstLatI95) {
			worstLat, worstLatI95, worstLatStage = lat, i95, i
		}
		if errS > worstErr {
			worstErr, worstErrStage = errS, i
		}
		if effS > worstEff || (effS > 0 && effS == worstEff && eff < worstEffValue) {
			worstEff, worstEffValue, worstEffStage = effS, eff, i
		}
		if lr.KneeStage == "" && i > 0 && sp.Degradation >= KneeThreshold {
			lr.KneeStage = sp.Name
		}
	}
	if !math.IsInf(minEff, 1) {
		lr.Efficiency = minEff
	}

	noun := layerNoun[ss.Layer] + " " + string(ss.Kind)
	if worstLat > 0 {
		w := lr.Stages[worstLatStage]
		_, w50, w95 := latencySignal(base, w, false)
		lr.Signals = append(lr.Signals, Signal{"latency", worstLat, fmt.Sprintf(
			"%s p95 rose %.1f× (%s → %s) and p50 %.1f× (%s → %s) by %s",
			noun, w95, fmtMS(base.P95), fmtMS(w.P95), w50, fmtMS(base.P50), fmtMS(w.P50), w.Name)})
	}
	if worstErr > 0 {
		w := lr.Stages[worstErrStage]
		lr.Signals = append(lr.Signals, Signal{"errors", worstErr, fmt.Sprintf(
			"%s error rate reached %.1f%% at %s", noun, 100*w.ErrorRate, w.Name)})
	}
	if worstEff > 0 {
		w := lr.Stages[worstEffStage]
		lr.Signals = append(lr.Signals, Signal{"scaling", worstEff, fmt.Sprintf(
			"%s throughput stopped scaling: %.0f ops/s at %s is %.0f%% of what %s's rate would predict",
			noun, w.Throughput, w.Name, 100*worstEffValue, base.Name)})
	}
	lr.Degradation = math.Max(worstLat, math.Max(worstErr, worstEff))
	return lr
}

func layerScale(sc *config.Scenario, l metrics.Layer) float64 {
	var c *config.LayerCommon
	switch l {
	case metrics.HTTP:
		if sc.Targets.HTTP != nil {
			c = &sc.Targets.HTTP.LayerCommon
		}
	case metrics.SQL:
		if sc.Targets.SQL != nil {
			c = &sc.Targets.SQL.LayerCommon
		}
	case metrics.Redis:
		if sc.Targets.Redis != nil {
			c = &sc.Targets.Redis.LayerCommon
		}
	}
	if c == nil || c.ConcurrencyScale <= 0 {
		return 1
	}
	return c.ConcurrencyScale
}

// latencySignal scores latency inflation of s versus base. Inflation only
// counts once the absolute increase clears a floor.
//
// For canaries (a few probes per second), tail-only inflation is mostly
// noise from the load generator's own host; a genuinely saturated backend
// shifts the whole distribution. So a canary's p95 only counts in proportion
// to how far its p50 also rose.
func latencySignal(base, s StagePoint, canary bool) (score, i50, i95 float64) {
	i50, i95 = 1, 1
	if base.P50 > 0 && s.P50 > 0 {
		i50 = s.P50 / base.P50
	}
	if base.P95 > 0 && s.P95 > 0 {
		i95 = s.P95 / base.P95
	}
	var s50, s95 float64
	if s.P50-base.P50 >= floorP50MS {
		s50 = ramp(i50, 1.3, 3)
	}
	if s.P95-base.P95 >= floorP95MS {
		s95 = ramp(i95, 1.5, 4)
		if canary {
			s95 *= ramp(i50, 1.1, 1.5)
		}
	}
	return math.Max(s50, s95), i50, i95
}

// efficiency is achieved/expected throughput. Expected is the stage's rate
// cap if set, otherwise the baseline per-worker throughput times the stage's
// worker count (closed-loop scaling).
func efficiency(base, s StagePoint, scale float64) (float64, bool) {
	workers := func(c int) float64 { return math.Max(1, math.Ceil(float64(c)*scale)) }
	var expected float64
	switch {
	case s.Rate > 0:
		expected = s.Rate
		if s.Concurrency > 0 && base.P50 > 0 {
			// The rate may be unreachable at this concurrency even when
			// healthy. Little's law gives each worker ~1/latency ops/s at
			// baseline latency (baseline throughput can't be used: rate-limited
			// workers sit idle).
			expected = math.Min(expected, workers(s.Concurrency)*1000/base.P50)
		}
	case base.Concurrency > 0 && s.Concurrency > 0 && base.Throughput > 0:
		expected = base.Throughput / workers(base.Concurrency) * workers(s.Concurrency)
	default:
		return 0, false
	}
	if expected <= 0 {
		return 0, false
	}
	return math.Min(1, s.Throughput/expected), true
}

// stageAggs aggregates a server metric over each analysed stage.
func stageAggs(srv sampler.Series, metric string, snap *metrics.Snapshot, stageIdx []int) []sampler.Agg {
	out := make([]sampler.Agg, len(stageIdx))
	for n, i := range stageIdx {
		st := snap.Stages[i]
		out[n] = srv.Aggregate(metric, st.Start, st.End)
	}
	return out
}

// worst returns the stage (by position) with the highest mean, and that agg.
func worst(aggs []sampler.Agg) (int, sampler.Agg) {
	bi := -1
	var best sampler.Agg
	for i, a := range aggs {
		if a.N > 0 && (bi < 0 || a.Mean > best.Mean) {
			bi, best = i, a
		}
	}
	return bi, best
}

func addPostgresSignals(lr *LayerReport, pg sampler.Series, snap *metrics.Snapshot, stageIdx []int) {
	add := func(s Signal) {
		if s.Score > 0 {
			lr.Signals = append(lr.Signals, s)
			lr.Server = math.Max(lr.Server, s.Score)
		}
	}
	name := func(i int) string { return lr.Stages[i].Name }

	if i, w := worst(stageAggs(pg, "lock_waits", snap, stageIdx)); i >= 0 {
		add(Signal{"pg_lock_waits", ramp(w.Mean, 0.2, 2), fmt.Sprintf(
			"on average %.1f Postgres sessions were waiting on locks at %s (peak %.0f)", w.Mean, name(i), w.Max)})
	}
	if i, w := worst(stageAggs(pg, "connections_used_pct", snap, stageIdx)); i >= 0 {
		add(Signal{"pg_connections", ramp(w.Max, 80, 95), fmt.Sprintf(
			"Postgres connections peaked at %.0f%% of max_connections at %s", w.Max, name(i))})
	}
	if i, w := worst(stageAggs(pg, "idle_in_tx", snap, stageIdx)); i >= 0 {
		add(Signal{"pg_idle_in_tx", 0.6 * ramp(w.Mean, 1, 5), fmt.Sprintf(
			"%.1f sessions on average sat idle inside open transactions at %s (holding locks and connections)", w.Mean, name(i))})
	}
	if i, w := worst(stageAggs(pg, "longest_query_s", snap, stageIdx)); i >= 0 {
		add(Signal{"pg_long_queries", 0.5 * ramp(w.Max, 1, 5), fmt.Sprintf(
			"the longest running Postgres query reached %.1fs at %s", w.Max, name(i))})
	}
	active := stageAggs(pg, "active", snap, stageIdx)
	if len(active) >= 2 && active[0].N > 0 {
		if i, w := worst(active); i > 0 && w.Mean >= 4 {
			growth := w.Mean / math.Max(active[0].Mean, 1)
			add(Signal{"pg_active", 0.5 * ramp(growth, 2, 6), fmt.Sprintf(
				"active Postgres sessions grew from %.1f to %.1f (%s)", active[0].Mean, w.Mean, name(i))})
		}
	}
}

func addRedisSignals(lr *LayerReport, rd sampler.Series, snap *metrics.Snapshot, stageIdx []int) {
	add := func(s Signal) {
		if s.Score > 0 {
			lr.Signals = append(lr.Signals, s)
			lr.Server = math.Max(lr.Server, s.Score)
		}
	}
	name := func(i int) string { return lr.Stages[i].Name }

	if i, w := worst(stageAggs(rd, "cpu_main_pct", snap, stageIdx)); i >= 0 {
		add(Signal{"redis_cpu", ramp(w.Mean, 60, 90), fmt.Sprintf(
			"Redis main-thread CPU averaged %.0f%% at %s (peak %.0f%%); Redis executes commands on one thread", w.Mean, name(i), w.Max)})
	}
	if i, w := worst(stageAggs(rd, "rejected_conns_per_sec", snap, stageIdx)); i >= 0 && w.Max > 0 {
		add(Signal{"redis_rejected", 0.8, fmt.Sprintf("Redis rejected connections (max %.1f/s at %s): maxclients reached", w.Max, name(i))})
	}
	if i, w := worst(stageAggs(rd, "blocked_clients", snap, stageIdx)); i >= 0 {
		add(Signal{"redis_blocked", 0.4 * ramp(w.Mean, 0.5, 5), fmt.Sprintf(
			"%.1f Redis clients on average were blocked on blocking commands at %s", w.Mean, name(i))})
	}
	if i, w := worst(stageAggs(rd, "evictions_per_sec", snap, stageIdx)); i >= 0 && w.Max > 0 {
		add(Signal{"redis_evictions", 0.3, fmt.Sprintf(
			"Redis evicted keys (%.0f/s at %s): memory pressure can cut the hit rate and push load onto the database", w.Mean, name(i))})
	}
}

// correlate computes the Spearman correlation between two layers' mean
// latency per window within the analysed stages.
func correlate(snap *metrics.Snapshot, a, b metrics.Layer, stageIdx []int) float64 {
	sa, sb := primarySeries(snap, a), primarySeries(snap, b)
	if sa == nil || sb == nil {
		return math.NaN()
	}
	w := snap.Window().Seconds()
	first, last := snap.Stages[stageIdx[0]], snap.Stages[stageIdx[len(stageIdx)-1]]
	lo, hi := int(math.Ceil(first.Start/w)), int(last.End/w)
	var xs, ys []float64
	for i := lo; i < hi && i < len(sa.Windows) && i < len(sb.Windows); i++ {
		x, y := sa.Windows[i], sb.Windows[i]
		if x.Count-x.Errors > 0 && y.Count-y.Errors > 0 {
			xs = append(xs, x.Mean)
			ys = append(ys, y.Mean)
		}
	}
	return Spearman(xs, ys)
}

type candidate struct {
	verdict Verdict
	score   float64
}

func backendVerdict(l metrics.Layer) Verdict {
	if l == metrics.Redis {
		return Cache
	}
	return Database
}

func decide(a *Analysis, httpRep *LayerReport, hasHTTP bool) {
	backendScore := map[metrics.Layer]float64{}
	for i := range a.Layers {
		lr := &a.Layers[i]
		if lr.Layer == metrics.HTTP {
			continue
		}
		s := math.Max(lr.Degradation, lr.Server)
		if hasHTTP {
			weight := 0.85 // unknown correlation
			if lr.CorrelationWithHTTP != nil {
				weight = 0.7 + 0.3*math.Max(0, *lr.CorrelationWithHTTP)
			}
			s *= weight
		}
		backendScore[lr.Layer] = s
		a.Scores[string(backendVerdict(lr.Layer))] = round3(s)
	}

	var cands []candidate
	for l, s := range backendScore {
		cands = append(cands, candidate{backendVerdict(l), s})
	}

	if hasHTTP {
		maxBackend := 0.0
		for _, s := range backendScore {
			maxBackend = math.Max(maxBackend, s)
		}
		appScore := httpRep.Degradation * (1 - maxBackend)
		a.Scores[string(App)] = round3(appScore)
		cands = append(cands, candidate{App, appScore})

		if httpRep.Degradation < DegradedThreshold {
			a.Verdict, a.Confidence = None, confidenceFor(1-httpRep.Degradation, 1)
			a.Headline = noneHeadline(httpRep)
			for _, lr := range a.Layers {
				if lr.Layer != metrics.HTTP && math.Max(lr.Degradation, lr.Server) >= KneeThreshold {
					a.Warnings = append(a.Warnings, fmt.Sprintf("The %s shows stress (%s) even though app latency held: it may become the bottleneck at higher load.", layerNoun[lr.Layer], topSignal(lr).Detail))
				}
			}
			a.Evidence = append(a.Evidence, signalDetails(*httpRep)...)
			a.Recommendations = recommend(a, None)
			return
		}
	}

	sort.Slice(cands, func(i, j int) bool {
		if cands[i].score != cands[j].score {
			return cands[i].score > cands[j].score
		}
		return cands[i].verdict < cands[j].verdict
	})
	if len(cands) == 0 || cands[0].score < DegradedThreshold {
		a.Verdict = None
		a.Confidence = Medium
		a.Headline = "No layer degraded under the tested load."
		if len(cands) > 0 {
			a.Confidence = confidenceFor(1-cands[0].score, 1)
		}
		a.Recommendations = recommend(a, None)
		return
	}
	top := cands[0]
	second := 0.0
	if len(cands) > 1 {
		second = cands[1].score
	}
	a.Verdict = top.verdict
	a.Confidence = confidenceFor(top.score, top.score-second)
	a.Headline, a.Evidence = explain(a, top.verdict, httpRep)
	if len(cands) > 1 && cands[1].score >= KneeThreshold {
		a.Evidence = append(a.Evidence, fmt.Sprintf("Secondary suspect: %s (score %.2f vs %.2f).", cands[1].verdict, cands[1].score, top.score))
	}
	a.Recommendations = recommend(a, top.verdict)
}

func confidenceFor(score, margin float64) Confidence {
	switch {
	case score >= 0.6 && margin >= 0.25:
		return High
	case score >= 0.35 && margin >= 0.1:
		return Medium
	}
	return Low
}

func topSignal(lr LayerReport) Signal {
	var best Signal
	for _, s := range lr.Signals {
		if s.Score > best.Score {
			best = s
		}
	}
	return best
}

func signalDetails(lr LayerReport) []string {
	sigs := append([]Signal(nil), lr.Signals...)
	sort.SliceStable(sigs, func(i, j int) bool { return sigs[i].Score > sigs[j].Score })
	var out []string
	for _, s := range sigs {
		if s.Score > 0 {
			out = append(out, capitalize(s.Detail)+".")
		}
	}
	return out
}

func noneHeadline(h *LayerReport) string {
	last := h.Stages[len(h.Stages)-1]
	load := fmt.Sprintf("%.0f req/s", h.PeakThroughput)
	switch {
	case last.Rate > 0:
		load = fmt.Sprintf("a target of %g req/s (%.0f req/s achieved)", last.Rate, last.Throughput)
	case last.Concurrency > 0:
		load = fmt.Sprintf("concurrency %d (%.0f req/s peak)", last.Concurrency, h.PeakThroughput)
	}
	return fmt.Sprintf("No bottleneck reached: HTTP p95 stayed within %.1f× of baseline up to %s.", h.InflationP95, load)
}

func explain(a *Analysis, v Verdict, httpRep *LayerReport) (string, []string) {
	var evidence []string
	var headline string
	flat := func() string {
		var parts []string
		for _, lr := range a.Layers {
			if lr.Layer == metrics.HTTP {
				continue
			}
			parts = append(parts, fmt.Sprintf("%s %s p95 ≤%.1f×", layerNoun[lr.Layer], lr.Kind, lr.InflationP95))
		}
		return strings.Join(parts, ", ")
	}
	switch v {
	case App:
		knee := ""
		if httpRep.KneeStage != "" {
			knee = " from " + httpRep.KneeStage
		}
		headline = fmt.Sprintf("The app is the bottleneck (%s confidence): HTTP degraded%s while the backends stayed healthy", a.Confidence, knee)
		if f := flat(); f != "" {
			headline += " (" + f + ")"
		}
		headline += "."
		evidence = append(evidence, signalDetails(*httpRep)...)
		for _, lr := range a.Layers {
			if lr.Layer != metrics.HTTP {
				evidence = append(evidence, fmt.Sprintf("The %s stayed healthy: p50 %.1f×, p95 %.1f× of baseline, strongest server signal %.2f.", layerNoun[lr.Layer], lr.InflationP50, lr.InflationP95, lr.Server))
			}
		}
	case Database, Cache:
		layer := metrics.SQL
		if v == Cache {
			layer = metrics.Redis
		}
		lr, _ := a.Layer(layer)
		what := map[Verdict]string{Database: "The database", Cache: "The cache (Redis)"}[v]
		headline = fmt.Sprintf("%s is the bottleneck (%s confidence): %s.", what, a.Confidence, topSignal(*lr).Detail)
		evidence = append(evidence, signalDetails(*lr)...)
		if lr.CorrelationWithHTTP != nil {
			evidence = append(evidence, fmt.Sprintf("Its latency tracked HTTP latency window by window (rank correlation %.2f).", *lr.CorrelationWithHTTP))
		}
		if httpRep != nil {
			evidence = append(evidence, signalDetails(*httpRep)...)
		}
	}
	return headline, evidence
}

func recommend(a *Analysis, v Verdict) []string {
	has := func(l metrics.Layer, sig string) bool {
		lr, ok := a.Layer(l)
		if !ok {
			return false
		}
		for _, s := range lr.Signals {
			if s.Name == sig && s.Score >= DegradedThreshold {
				return true
			}
		}
		return false
	}
	var r []string
	switch v {
	case None:
		r = append(r, "Add stages with higher concurrency (or rate) until a layer degrades; the knee is what you're looking for.")
	case App:
		r = append(r,
			"Profile the app under this load (CPU, GC/allocation, lock contention, blocking I/O).",
			"Check app-side pools and limits: worker/thread pools, DB and Redis client pool sizes, rate limiters, and upstream calls.",
			"If the app is CPU-bound, scale it horizontally and re-run to confirm the knee moves.")
	case Database:
		if has(metrics.SQL, "pg_lock_waits") || has(metrics.SQL, "pg_idle_in_tx") {
			r = append(r, "Lock contention: find hot rows and long transactions (pg_locks, pg_stat_activity); shorten transactions and avoid updating the same rows concurrently.")
		}
		if has(metrics.SQL, "pg_connections") {
			r = append(r, "Connection exhaustion: put a pooler (e.g. PgBouncer) in front of Postgres or lower per-instance app pool sizes.")
		}
		r = append(r,
			"Find the expensive queries (pg_stat_statements; EXPLAIN ANALYZE) and add indexes or cache their results.",
			"Check database CPU and I/O saturation; consider read replicas for read-heavy paths.")
	case Cache:
		if has(metrics.Redis, "redis_cpu") {
			r = append(r, "Redis's main thread is saturated: avoid O(N) commands (KEYS, large LRANGE/SMEMBERS/HGETALL), pipeline small commands, and shard (Redis Cluster) or add read replicas.")
		}
		if has(metrics.Redis, "redis_rejected") {
			r = append(r, "Raise maxclients or reduce per-instance client pool sizes.")
		}
		r = append(r,
			"Check SLOWLOG GET and LATENCY DOCTOR for slow commands and large values.",
			"Look at network round trips: batch multi-key reads (MGET, pipelines) instead of per-key calls.")
	}
	return r
}

func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func fmtMS(v float64) string {
	switch {
	case v >= 100:
		return fmt.Sprintf("%.0fms", v)
	case v >= 10:
		return fmt.Sprintf("%.1fms", v)
	}
	return fmt.Sprintf("%.2fms", v)
}

func round3(v float64) float64 { return math.Round(v*1000) / 1000 }
