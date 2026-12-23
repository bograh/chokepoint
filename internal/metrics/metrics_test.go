package metrics

import (
	"encoding/json"
	"math"
	"sync"
	"testing"
	"time"
)

var t0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func at(sec float64) time.Time { return t0.Add(time.Duration(sec * float64(time.Second))) }

func approx(t *testing.T, name string, got, want, tol float64) {
	t.Helper()
	if math.Abs(got-want) > tol {
		t.Errorf("%s = %v, want %v ±%v", name, got, want, tol)
	}
}

func TestStagesWindowsAndTotals(t *testing.T) {
	r := NewRecorder(t0, time.Second)
	httpLoad := Key{HTTP, Load}

	r.BeginStage("warmup", true, at(0))
	r.BeginStage("s1", false, at(2))
	r.BeginStage("s2", false, at(4))
	r.End(at(6))

	// warmup: 10 ops at 100ms (excluded from totals)
	for i := 0; i < 10; i++ {
		r.Record(httpLoad, "get", at(0.5), 100*time.Millisecond, "")
	}
	// s1: 100 ops at 10ms over 2s
	for i := 0; i < 100; i++ {
		r.Record(httpLoad, "get", at(2+float64(i)/50), 10*time.Millisecond, "")
	}
	// s2: 50 ops at 50ms + 10 errors
	for i := 0; i < 50; i++ {
		r.Record(httpLoad, "post", at(4+float64(i)/25), 50*time.Millisecond, "")
	}
	for i := 0; i < 10; i++ {
		r.Record(httpLoad, "post", at(5.5), time.Millisecond, "status_500")
	}
	// after End: excluded from stages/totals but still windowed
	r.Record(httpLoad, "get", at(6.5), time.Millisecond, "")

	snap := r.Snapshot(at(7))
	if len(snap.Stages) != 3 {
		t.Fatalf("stages = %d", len(snap.Stages))
	}
	approx(t, "s2.start", snap.Stages[2].Start, 4, 1e-9)
	approx(t, "s2.end", snap.Stages[2].End, 6, 1e-9)

	s, ok := snap.Find(httpLoad)
	if !ok {
		t.Fatal("series missing")
	}
	if s.Total.Count != 160 || s.Total.Errors != 10 {
		t.Errorf("total count/errors = %d/%d", s.Total.Count, s.Total.Errors)
	}
	approx(t, "total throughput", s.Total.Throughput, 160.0/4, 1e-9)
	approx(t, "total error rate", s.Total.ErrorRate(), 10.0/160, 1e-9)

	if s.Stages[0].Count != 10 {
		t.Errorf("warmup stage count = %d", s.Stages[0].Count)
	}
	approx(t, "s1 p50", s.Stages[1].P50, 10, 0.05)
	approx(t, "s1 throughput", s.Stages[1].Throughput, 50, 1e-9)
	approx(t, "s2 p99", s.Stages[2].P99, 50, 0.1)
	if s.Stages[2].ErrorKinds["status_500"] != 10 {
		t.Errorf("error kinds = %v", s.Stages[2].ErrorKinds)
	}
	// errors must not pull latency down
	approx(t, "s2 p50", s.Stages[2].P50, 50, 0.1)

	if len(s.Windows) != 7 {
		t.Fatalf("windows = %d, want 7", len(s.Windows))
	}
	if s.Windows[1].Count != 0 {
		t.Errorf("window 1 should be empty, got %d", s.Windows[1].Count)
	}
	if s.Windows[2].Count != 50 || s.Windows[6].Count != 1 {
		t.Errorf("window counts = %d, %d", s.Windows[2].Count, s.Windows[6].Count)
	}
	approx(t, "window 2 throughput", s.Windows[2].Throughput, 50, 1e-9)

	if len(s.Ops) != 2 || s.Ops[0].Name != "get" || s.Ops[0].Count != 100 || s.Ops[1].Count != 60 {
		t.Errorf("ops = %+v", s.Ops)
	}
}

func TestWindowsCloseAndLateSamplesAreKept(t *testing.T) {
	r := NewRecorder(t0, time.Second)
	k := Key{SQL, Canary}
	r.Record(k, "q", at(0.1), time.Millisecond, "")
	r.Record(k, "q", at(10.1), time.Millisecond, "") // closes window 0
	r.Record(k, "q", at(0.2), time.Millisecond, "")  // late for a closed window

	r.mu.RLock()
	s := r.series[k]
	r.mu.RUnlock()
	if _, ok := s.closed[0]; !ok {
		t.Fatal("window 0 should be closed")
	}

	snap := r.Snapshot(at(11))
	ss, _ := snap.Find(k)
	var total int64
	for _, w := range ss.Windows {
		total += w.Count
	}
	if total != 3 {
		t.Errorf("windowed samples = %d, want 3 (late sample dropped?)", total)
	}
}

func TestSamplesBeforeFirstStageOnlyWindowed(t *testing.T) {
	r := NewRecorder(t0, time.Second)
	k := Key{Redis, Load}
	r.BeginStage("s1", false, at(1))
	r.Record(k, "GET", at(0.5), time.Millisecond, "")
	snap := r.Snapshot(at(2))
	ss, _ := snap.Find(k)
	if ss.Total.Count != 0 || ss.Stages[0].Count != 0 || ss.Windows[0].Count != 1 {
		t.Errorf("total=%d stage=%d window=%d", ss.Total.Count, ss.Stages[0].Count, ss.Windows[0].Count)
	}
}

func TestLatencyClamping(t *testing.T) {
	r := NewRecorder(t0, time.Second)
	k := Key{HTTP, Load}
	r.BeginStage("s", false, t0)
	r.Record(k, "x", at(0.1), 0, "")
	r.Record(k, "x", at(0.1), 10*time.Minute, "")
	ss, _ := func() (*SeriesSnapshot, bool) { s := r.Snapshot(at(1)); return s.Find(k) }()
	if ss.Total.Count != 2 {
		t.Fatalf("count = %d", ss.Total.Count)
	}
	if ss.Total.Max < 119_000 {
		t.Errorf("max should clamp to ~120s, got %vms", ss.Total.Max)
	}
}

func TestSeriesOrderingAndJSON(t *testing.T) {
	r := NewRecorder(t0, 500*time.Millisecond)
	for _, k := range []Key{{Redis, Canary}, {HTTP, Load}, {SQL, Canary}, {SQL, Load}} {
		r.Record(k, "op", at(0.1), time.Millisecond, "")
	}
	snap := r.Snapshot(at(1))
	want := []Key{{HTTP, Load}, {SQL, Load}, {SQL, Canary}, {Redis, Canary}}
	for i, k := range want {
		if snap.Series[i].Key != k {
			t.Errorf("series[%d] = %v, want %v", i, snap.Series[i].Key, k)
		}
	}
	if snap.Window() != 500*time.Millisecond {
		t.Errorf("window = %v", snap.Window())
	}
	b, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	var back Snapshot
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if len(back.Series) != 4 || back.Series[0].Layer != HTTP || back.Series[0].Kind != Load {
		t.Errorf("round trip lost data: %+v", back.Series[0].Key)
	}
}

func TestConcurrentRecording(t *testing.T) {
	r := NewRecorder(t0, 100*time.Millisecond)
	r.BeginStage("s", false, t0)
	var wg sync.WaitGroup
	const workers, per = 16, 2000
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			k := Key{Layer: []Layer{HTTP, SQL, Redis}[w%3], Kind: Load}
			for i := 0; i < per; i++ {
				r.Record(k, "op", at(float64(i)/1000), time.Duration(i)*time.Microsecond, "")
				if i%500 == 0 {
					_ = r.Snapshot(at(float64(i) / 1000))
				}
			}
		}(w)
	}
	wg.Wait()
	snap := r.Snapshot(at(3))
	var total int64
	for _, s := range snap.Series {
		total += s.Total.Count
		var windowed int64
		for _, w := range s.Windows {
			windowed += w.Count
		}
		if windowed != s.Total.Count {
			t.Errorf("%v: windowed %d != total %d", s.Key, windowed, s.Total.Count)
		}
	}
	if total != workers*per {
		t.Errorf("total = %d, want %d", total, workers*per)
	}
}

func BenchmarkRecord(b *testing.B) {
	r := NewRecorder(time.Now(), time.Second)
	r.BeginStage("s", false, time.Now())
	k := Key{HTTP, Load}
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			r.Record(k, "op", time.Now(), 3*time.Millisecond, "")
		}
	})
}
