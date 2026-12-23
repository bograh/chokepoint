// Command demoapp is a tiny HTTP service with switchable, deliberately
// injected bottlenecks, used to demonstrate and test chokepoint's verdicts.
//
//	GET /work?mode=fast      cheap handler (one Redis GET + one indexed query)
//	GET /work?mode=app       CPU burn in the handler — the app is the bottleneck
//	GET /work?mode=database  CPU-heavy SQL — Postgres is the bottleneck
//	GET /work?mode=lock      every request updates one hot row — lock contention
//	GET /work?mode=cache     SORT over a large Redis list — Redis main thread saturates
//	GET /healthz
//
// Configuration (env): DATABASE_URL, REDIS_ADDR, LISTEN (default :8080),
// DEFAULT_MODE (default fast), BURN_ROUNDS, SQL_ROWS, SORT_SIZE.
package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

type app struct {
	db          *pgxpool.Pool
	rdb         *redis.Client
	defaultMode string
	burnRounds  int
	sqlRows     int
	sortSize    int
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(key)); err == nil && v > 0 {
		return v
	}
	return def
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, err := pgxpool.ParseConfig(env("DATABASE_URL", "postgres://postgres:postgres@localhost:5432/postgres?sslmode=disable"))
	if err != nil {
		log.Fatal(err)
	}
	// A generous pool: the demo's "database" bottleneck must be Postgres
	// itself, not the app's pool.
	cfg.MaxConns = int32(envInt("DB_POOL", 64))
	a := &app{
		rdb:         redis.NewClient(&redis.Options{Addr: env("REDIS_ADDR", "localhost:6379"), PoolSize: envInt("REDIS_POOL", 64)}),
		defaultMode: env("DEFAULT_MODE", "fast"),
		burnRounds:  envInt("BURN_ROUNDS", 150),
		sqlRows:     envInt("SQL_ROWS", 100000),
		sortSize:    envInt("SORT_SIZE", 20000),
	}
	if a.db, err = pgxpool.NewWithConfig(ctx, cfg); err != nil {
		log.Fatal(err)
	}
	if err := retry(ctx, a.setup); err != nil {
		log.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { fmt.Fprintln(w, "ok") })
	mux.HandleFunc("GET /work", a.work)
	srv := &http.Server{Addr: env("LISTEN", ":8080"), Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(sctx)
	}()
	log.Printf("demoapp listening on %s (default mode %s)", srv.Addr, a.defaultMode)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}

func retry(ctx context.Context, f func(context.Context) error) error {
	var err error
	for i := 0; i < 60; i++ {
		if err = f(ctx); err == nil {
			return nil
		}
		log.Printf("setup: %v (retrying)", err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return err
}

func (a *app) setup(ctx context.Context) error {
	for _, q := range []string{
		`CREATE TABLE IF NOT EXISTS products (id int PRIMARY KEY, name text NOT NULL, price int NOT NULL)`,
		`INSERT INTO products SELECT i, 'product-' || i, (i * 37) % 1000 FROM generate_series(1, 1000) i ON CONFLICT DO NOTHING`,
		`CREATE TABLE IF NOT EXISTS hot (id int PRIMARY KEY, n bigint NOT NULL)`,
		`INSERT INTO hot VALUES (1, 0) ON CONFLICT DO NOTHING`,
	} {
		if _, err := a.db.Exec(ctx, q); err != nil {
			return err
		}
	}
	pipe := a.rdb.Pipeline()
	pipe.Del(ctx, "demo:biglist")
	vals := make([]any, a.sortSize)
	for i := range vals {
		vals[i] = rand.IntN(1_000_000)
	}
	for i := 0; i < len(vals); i += 1000 {
		pipe.RPush(ctx, "demo:biglist", vals[i:min(i+1000, len(vals))]...)
	}
	for i := 1; i <= 1000; i++ {
		pipe.Set(ctx, "demo:product:"+strconv.Itoa(i), "product-"+strconv.Itoa(i), 0)
	}
	_, err := pipe.Exec(ctx)
	return err
}

func (a *app) work(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	mode := r.URL.Query().Get("mode")
	if mode == "" {
		mode = a.defaultMode
	}
	var err error
	switch mode {
	case "fast":
		err = a.fast(ctx)
	case "app":
		a.burn()
		err = a.fast(ctx)
	case "database":
		var sum int64
		err = a.db.QueryRow(ctx, `SELECT sum(i * 2 % 7) FROM generate_series(1, $1::int) i`, a.sqlRows).Scan(&sum)
	case "lock":
		err = a.hotRow(ctx)
	case "cache":
		err = a.rdb.SortRO(ctx, "demo:biglist", &redis.Sort{Offset: 0, Count: 10}).Err()
	default:
		http.Error(w, "unknown mode "+mode, http.StatusBadRequest)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	fmt.Fprintln(w, "ok", mode)
}

// fast is a typical cheap request: one cache read and one indexed lookup.
func (a *app) fast(ctx context.Context) error {
	id := 1 + rand.IntN(1000)
	if err := a.rdb.Get(ctx, "demo:product:"+strconv.Itoa(id)).Err(); err != nil && !errors.Is(err, redis.Nil) {
		return err
	}
	var name string
	return a.db.QueryRow(ctx, `SELECT name FROM products WHERE id = $1`, id).Scan(&name)
}

// burn spends CPU in the handler.
func (a *app) burn() {
	buf := make([]byte, 16<<10)
	sum := sha256.Sum256(buf)
	for i := 0; i < a.burnRounds; i++ {
		copy(buf, sum[:])
		sum = sha256.Sum256(buf)
	}
	_ = sum
}

// hotRow serialises every request on one row lock, holding it briefly.
func (a *app) hotRow(ctx context.Context) error {
	tx, err := a.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `UPDATE hot SET n = n + 1 WHERE id = 1`); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `SELECT pg_sleep(0.005)`); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
