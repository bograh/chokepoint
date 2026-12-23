package driver

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/bograh/chokepoint/internal/config"
)

// Integration tests run when CHOKEPOINT_TEST_PG_DSN / CHOKEPOINT_TEST_REDIS_ADDR are set.

func TestPostgresDriver(t *testing.T) {
	dsn := os.Getenv("CHOKEPOINT_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("CHOKEPOINT_TEST_PG_DSN not set")
	}
	sc := &config.Scenario{
		Stages: []config.Stage{{Duration: config.Duration(time.Second), Concurrency: 1}},
		Targets: config.Targets{SQL: &config.SQLTarget{DSN: dsn, Queries: []config.SQLQuery{
			{Name: "series", Query: "SELECT generate_series(1, $1::int)", Args: []any{"{{rand 5 10}}"}},
			{Name: "bad", Query: "SELECT * FROM table_that_does_not_exist"},
			{Name: "slow", Query: "SELECT pg_sleep(1)"},
		}}},
	}
	sc.ApplyDefaults()
	d, err := NewSQL(sc.Targets.SQL)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	ctx := context.Background()
	if err := d.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	ops := d.Ops()
	if err := ops[0].Exec(ctx); err != nil {
		t.Errorf("series: %v", err)
	}
	if got := Classify(ops[1].Exec(ctx)); got != "pg_42P01" {
		t.Errorf("missing table classified as %q", got)
	}
	tctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if got := Classify(ops[2].Exec(tctx)); got != "timeout" && got != "pg_57014" {
		t.Errorf("slow query classified as %q", got)
	}
}

func TestRedisDriver(t *testing.T) {
	addr := os.Getenv("CHOKEPOINT_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("CHOKEPOINT_TEST_REDIS_ADDR not set")
	}
	sc := &config.Scenario{
		Stages: []config.Stage{{Duration: config.Duration(time.Second), Concurrency: 1}},
		Targets: config.Targets{Redis: &config.RedisTarget{Addr: addr, Commands: []config.RedisCommand{
			{Args: []string{"SET", "chokepoint:test:{{rand 1 3}}", "{{randstr 16}}"}},
			{Args: []string{"GET", "chokepoint:test:missing:{{uuid}}"}},
			{Args: []string{"INCRBY", "chokepoint:test:1", "notanumber"}},
		}}},
	}
	sc.ApplyDefaults()
	d, err := NewRedis(sc.Targets.Redis)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	ctx := context.Background()
	if err := d.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	ops := d.Ops()
	if err := ops[0].Exec(ctx); err != nil {
		t.Errorf("SET: %v", err)
	}
	if err := ops[1].Exec(ctx); err != nil {
		t.Errorf("GET of missing key should succeed (nil reply), got %v", err)
	}
	if got := Classify(ops[2].Exec(ctx)); got != "redis_ERR" {
		t.Errorf("INCRBY error classified as %q", got)
	}
}
