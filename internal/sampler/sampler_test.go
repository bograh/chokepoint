package sampler

import (
	"context"
	"errors"
	"math"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

func near(t *testing.T, name string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-6 {
		t.Errorf("%s = %v, want %v", name, got, want)
	}
}

func TestCounterRate(t *testing.T) {
	var c counter
	t0 := time.Unix(0, 0)
	if _, ok := c.rate(100, t0); ok {
		t.Error("first sample should not produce a rate")
	}
	r, ok := c.rate(150, t0.Add(2*time.Second))
	if !ok {
		t.Fatal("expected rate")
	}
	near(t, "rate", r, 25)
	if _, ok := c.rate(10, t0.Add(3*time.Second)); ok {
		t.Error("counter reset should not produce a rate")
	}
	if r, ok := c.rate(20, t0.Add(4*time.Second)); !ok || r != 10 {
		t.Errorf("after reset rate = %v, %v", r, ok)
	}
}

const info1 = `# Clients
connected_clients:12
blocked_clients:1

# Memory
used_memory:104857600
maxmemory:209715200
mem_fragmentation_ratio:1.25
maxmemory_policy:allkeys-lru

# Stats
total_commands_processed:1000
instantaneous_ops_per_sec:480
rejected_connections:0
evicted_keys:5
keyspace_hits:90
keyspace_misses:10

# CPU
used_cpu_sys:10.0
used_cpu_user:20.0
used_cpu_sys_main_thread:4.0
used_cpu_user_main_thread:6.0
`

const info2 = `connected_clients:20
used_memory:104857600
maxmemory:209715200
total_commands_processed:3000
rejected_connections:4
evicted_keys:25
keyspace_hits:150
keyspace_misses:50
used_cpu_sys_main_thread:4.5
used_cpu_user_main_thread:7.1
`

func TestParseInfo(t *testing.T) {
	m := ParseInfo(info1)
	if m["connected_clients"] != 12 || m["mem_fragmentation_ratio"] != 1.25 {
		t.Errorf("parsed = %v", m)
	}
	if _, ok := m["maxmemory_policy"]; ok {
		t.Error("non-numeric field should be skipped")
	}
}

func TestRedisFromInfo(t *testing.T) {
	r := &Redis{}
	t0 := time.Unix(100, 0)
	v1 := r.fromInfo(ParseInfo(info1), t0)
	near(t, "used_memory_mb", v1["used_memory_mb"], 100)
	near(t, "memory_used_pct", v1["memory_used_pct"], 50)
	if _, ok := v1["ops_per_sec"]; ok {
		t.Error("first sample should not include rates")
	}

	v2 := r.fromInfo(ParseInfo(info2), t0.Add(2*time.Second))
	near(t, "ops_per_sec", v2["ops_per_sec"], 1000)
	near(t, "evictions_per_sec", v2["evictions_per_sec"], 10)
	near(t, "rejected_conns_per_sec", v2["rejected_conns_per_sec"], 2)
	// main thread cpu: (4.5+7.1) - (4+6) = 1.6s over 2s = 80%
	near(t, "cpu_main_pct", v2["cpu_main_pct"], 80)
	// hits +60, misses +40 => 60%
	near(t, "hit_pct", v2["hit_pct"], 60)
	near(t, "connected_clients", v2["connected_clients"], 20)
}

type fakeSampler struct {
	n      atomic.Int64
	fail   bool
	closed atomic.Bool
}

func (f *fakeSampler) Name() string { return "fake" }
func (f *fakeSampler) Sample(context.Context) (map[string]float64, error) {
	n := f.n.Add(1)
	if f.fail {
		return nil, errors.New("denied")
	}
	return map[string]float64{"n": float64(n)}, nil
}
func (f *fakeSampler) Close() error { f.closed.Store(true); return nil }

func TestCollector(t *testing.T) {
	good, bad := &fakeSampler{}, &fakeSampler{fail: true}
	c := NewCollector([]Sampler{good, bad}, time.Now(), 20*time.Millisecond)
	c.Start(context.Background())
	time.Sleep(110 * time.Millisecond)
	series := c.Stop()
	if !good.closed.Load() || !bad.closed.Load() {
		t.Error("samplers should be closed")
	}
	if len(series[0].Points) < 4 {
		t.Errorf("good sampler points = %d", len(series[0].Points))
	}
	ts, vs := series[0].Values("n")
	if len(ts) != len(series[0].Points) || vs[0] != 1 {
		t.Errorf("Values = %v %v", ts, vs)
	}
	for i := 1; i < len(ts); i++ {
		if ts[i] <= ts[i-1] {
			t.Error("timestamps not increasing")
		}
	}
	if series[1].Errors < 4 || series[1].LastError != "denied" || len(series[1].Points) != 0 {
		t.Errorf("bad sampler series = %+v", series[1])
	}
}

func TestPostgresSampler(t *testing.T) {
	dsn := os.Getenv("CHOKEPOINT_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("CHOKEPOINT_TEST_PG_DSN not set")
	}
	p, err := NewPostgres(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	ctx := context.Background()
	if _, err := p.Sample(ctx); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	v, err := p.Sample(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"connections", "active", "lock_waits", "max_connections", "connections_used_pct", "tps"} {
		if _, ok := v[k]; !ok {
			t.Errorf("missing %s in %v", k, v)
		}
	}
	if v["max_connections"] <= 0 {
		t.Errorf("max_connections = %v", v["max_connections"])
	}
}

func TestRedisSampler(t *testing.T) {
	addr := os.Getenv("CHOKEPOINT_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("CHOKEPOINT_TEST_REDIS_ADDR not set")
	}
	r := NewRedis(RedisOptions{Addr: addr})
	defer r.Close()
	ctx := context.Background()
	if _, err := r.Sample(ctx); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	v, err := r.Sample(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"connected_clients", "used_memory_mb", "ops_per_sec", "cpu_main_pct"} {
		if _, ok := v[k]; !ok {
			t.Errorf("missing %s in %v", k, v)
		}
	}
}

func TestAggregate(t *testing.T) {
	s := Series{Points: []Point{
		{T: 0.5, V: map[string]float64{"x": 1}},
		{T: 1.5, V: map[string]float64{"x": 3}},
		{T: 2.5, V: map[string]float64{"x": 5, "y": 1}},
		{T: 3.5, V: map[string]float64{"x": 100}},
	}}
	a := s.Aggregate("x", 1, 3)
	if a.N != 2 || a.Mean != 4 || a.Max != 5 {
		t.Errorf("agg = %+v", a)
	}
	if a := s.Aggregate("y", 0, 10); a.N != 1 || a.Max != 1 {
		t.Errorf("sparse agg = %+v", a)
	}
	if a := s.Aggregate("missing", 0, 10); a.N != 0 {
		t.Errorf("missing agg = %+v", a)
	}
}
