package metrics

import (
	"sort"
	"time"
)

// Snapshot is an immutable, JSON-friendly view of everything recorded.
type Snapshot struct {
	Origin   time.Time        `json:"origin"`
	WindowMS int64            `json:"window_ms"`
	Stages   []StageInfo      `json:"stages"`
	Series   []SeriesSnapshot `json:"series"`
}

// StageInfo describes one stage's time span as offsets (seconds) from Origin.
type StageInfo struct {
	Name   string  `json:"name"`
	Warmup bool    `json:"warmup,omitempty"`
	Start  float64 `json:"start_s"`
	End    float64 `json:"end_s"`
}

// Duration is the stage length.
func (s StageInfo) Duration() time.Duration {
	return time.Duration((s.End - s.Start) * float64(time.Second))
}

// SeriesSnapshot holds every aggregation of one (layer, kind) series.
type SeriesSnapshot struct {
	Key
	// Total covers all non-warmup stages.
	Total Stats `json:"total"`
	// Stages is aligned with Snapshot.Stages.
	Stages []Stats `json:"stages"`
	// Windows is dense: index i covers [i*window, (i+1)*window) from Origin.
	// Empty windows have Count == 0.
	Windows []Stats   `json:"windows"`
	Ops     []OpStats `json:"ops"`
}

// OpStats is the non-warmup total for one named operation.
type OpStats struct {
	Name string `json:"name"`
	Stats
}

// Find returns the series for k, if recorded.
func (s *Snapshot) Find(k Key) (*SeriesSnapshot, bool) {
	for i := range s.Series {
		if s.Series[i].Key == k {
			return &s.Series[i], true
		}
	}
	return nil, false
}

// Window is the window width.
func (s *Snapshot) Window() time.Duration { return time.Duration(s.WindowMS) * time.Millisecond }

// Snapshot summarises everything recorded so far. It may be called while
// recording continues; open windows are summarised without being closed.
// now bounds the span of an unfinished final stage.
func (r *Recorder) Snapshot(now time.Time) Snapshot {
	r.mu.RLock()
	defer r.mu.RUnlock()

	end := r.end
	if end.IsZero() {
		end = now
	}
	snap := Snapshot{Origin: r.origin, WindowMS: r.window.Milliseconds()}
	spans := make([]time.Duration, len(r.stages))
	var totalSpan time.Duration
	for i, st := range r.stages {
		stEnd := end
		if i+1 < len(r.stages) {
			stEnd = r.stages[i+1].start
		}
		spans[i] = stEnd.Sub(st.start)
		if !st.warmup {
			totalSpan += spans[i]
		}
		snap.Stages = append(snap.Stages, StageInfo{
			Name:   st.name,
			Warmup: st.warmup,
			Start:  st.start.Sub(r.origin).Seconds(),
			End:    stEnd.Sub(r.origin).Seconds(),
		})
	}

	keys := make([]Key, 0, len(r.series))
	for k := range r.series {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keyOrder(keys[i]) < keyOrder(keys[j]) })

	for _, k := range keys {
		s := r.series[k]
		// Copy under the series lock; compute percentiles after releasing it.
		s.mu.Lock()
		total := s.total.clone()
		stages := make([]*acc, len(r.stages))
		for i := range r.stages {
			if a := s.stages[i]; a != nil {
				stages[i] = a.clone()
			}
		}
		windows := make([]Stats, s.maxWindow+1)
		open := make(map[int]*acc, len(s.open))
		for i := range windows {
			if st, ok := s.closed[i]; ok {
				windows[i] = st
			} else if a, ok := s.open[i]; ok {
				open[i] = a.clone()
			}
		}
		ops := make(map[string]*acc, len(s.ops))
		for name, a := range s.ops {
			ops[name] = a.clone()
		}
		s.mu.Unlock()

		ss := SeriesSnapshot{Key: k, Total: total.stats(totalSpan), Windows: windows}
		ss.Stages = make([]Stats, len(r.stages))
		for i, a := range stages {
			if a != nil {
				ss.Stages[i] = a.stats(spans[i])
			}
		}
		for i, a := range open {
			ss.Windows[i] = a.stats(r.window)
		}
		for name, a := range ops {
			ss.Ops = append(ss.Ops, OpStats{Name: name, Stats: a.stats(totalSpan)})
		}
		sort.Slice(ss.Ops, func(i, j int) bool { return ss.Ops[i].Name < ss.Ops[j].Name })
		snap.Series = append(snap.Series, ss)
	}
	return snap
}

func keyOrder(k Key) int {
	layer := map[Layer]int{HTTP: 0, SQL: 1, Redis: 2}[k.Layer]
	kind := map[Kind]int{Load: 0, Canary: 1}[k.Kind]
	return layer*2 + kind
}
