package sampler

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// Redis samples INFO. Redis executes commands on one main thread, so
// cpu_main_pct approaching 100 means the cache itself is saturated.
type Redis struct {
	client                       *redis.Client
	cmds, evicted, rejected, cpu counter
	lastHits, lastMisses         float64
	haveKeyspace                 bool
	now                          func() time.Time
}

// RedisOptions configures the sampler connection.
type RedisOptions struct {
	Addr, Username, Password string
	DB                       int
}

// NewRedis creates a dedicated single-connection client.
func NewRedis(o RedisOptions) *Redis {
	return &Redis{
		client: redis.NewClient(&redis.Options{
			Addr: o.Addr, Username: o.Username, Password: o.Password, DB: o.DB,
			PoolSize: 1, MaxRetries: -1, ContextTimeoutEnabled: true,
		}),
		now: time.Now,
	}
}

// Name implements Sampler.
func (r *Redis) Name() string { return "redis" }

// Sample implements Sampler.
func (r *Redis) Sample(ctx context.Context) (map[string]float64, error) {
	raw, err := r.client.Info(ctx, "clients", "memory", "stats", "cpu").Result()
	if err != nil {
		return nil, fmt.Errorf("redis sampler: %w", err)
	}
	return r.fromInfo(ParseInfo(raw), r.now()), nil
}

func (r *Redis) fromInfo(info map[string]float64, now time.Time) map[string]float64 {
	v := map[string]float64{}
	copyIf := func(dst, src string) {
		if x, ok := info[src]; ok {
			v[dst] = x
		}
	}
	copyIf("connected_clients", "connected_clients")
	copyIf("blocked_clients", "blocked_clients")
	copyIf("used_memory_mb", "used_memory")
	copyIf("fragmentation_ratio", "mem_fragmentation_ratio")
	copyIf("instantaneous_ops_per_sec", "instantaneous_ops_per_sec")
	if x, ok := v["used_memory_mb"]; ok {
		v["used_memory_mb"] = x / (1 << 20)
	}
	if mm, ok := info["maxmemory"]; ok && mm > 0 {
		v["memory_used_pct"] = 100 * info["used_memory"] / mm
	}
	if x, ok := info["total_commands_processed"]; ok {
		if rt, ok := r.cmds.rate(x, now); ok {
			v["ops_per_sec"] = rt
		}
	}
	if x, ok := info["evicted_keys"]; ok {
		if rt, ok := r.evicted.rate(x, now); ok {
			v["evictions_per_sec"] = rt
		}
	}
	if x, ok := info["rejected_connections"]; ok {
		if rt, ok := r.rejected.rate(x, now); ok {
			v["rejected_conns_per_sec"] = rt
		}
	}
	// Prefer main-thread CPU (Redis 6+); fall back to whole-process CPU.
	cpuSys, cpuUser := "used_cpu_sys_main_thread", "used_cpu_user_main_thread"
	if _, ok := info[cpuSys]; !ok {
		cpuSys, cpuUser = "used_cpu_sys", "used_cpu_user"
	}
	if s, ok := info[cpuSys]; ok {
		if rt, ok := r.cpu.rate(s+info[cpuUser], now); ok {
			v["cpu_main_pct"] = 100 * rt
		}
	}
	hits, hok := info["keyspace_hits"]
	misses, mok := info["keyspace_misses"]
	if hok && mok {
		if r.haveKeyspace {
			dh, dm := hits-r.lastHits, misses-r.lastMisses
			if dh >= 0 && dm >= 0 && dh+dm > 0 {
				v["hit_pct"] = 100 * dh / (dh + dm)
			}
		}
		r.lastHits, r.lastMisses, r.haveKeyspace = hits, misses, true
	}
	return v
}

// Close implements Sampler.
func (r *Redis) Close() error { return r.client.Close() }

// ParseInfo extracts numeric fields from an INFO reply.
func ParseInfo(raw string) map[string]float64 {
	out := map[string]float64{}
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' {
			continue
		}
		k, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		if f, err := strconv.ParseFloat(val, 64); err == nil {
			out[k] = f
		}
	}
	return out
}
