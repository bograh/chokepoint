package sampler

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib" // registers "pgx"
)

// pgQuery reads activity and database counters in one round trip. Seeing
// other sessions' state requires superuser or the pg_monitor role.
const pgQuery = `
WITH a AS (
  SELECT
    count(*)                                                        AS connections,
    count(*) FILTER (WHERE state = 'active')                        AS active,
    count(*) FILTER (WHERE state = 'idle in transaction')           AS idle_in_tx,
    count(*) FILTER (WHERE state = 'active' AND wait_event_type = 'Lock')   AS lock_waits,
    count(*) FILTER (WHERE state = 'active' AND wait_event_type = 'LWLock') AS lwlock_waits,
    count(*) FILTER (WHERE state = 'active' AND wait_event_type = 'IO')     AS io_waits,
    greatest(coalesce(max(extract(epoch FROM now() - query_start)) FILTER (WHERE state = 'active'), 0), 0) AS longest_query_s,
    greatest(coalesce(avg(extract(epoch FROM now() - query_start)) FILTER (WHERE state = 'active'), 0), 0) * 1000 AS avg_active_query_ms
  FROM pg_stat_activity
  WHERE backend_type = 'client backend' AND pid <> pg_backend_pid()
)
SELECT a.connections, a.active, a.idle_in_tx, a.lock_waits, a.lwlock_waits, a.io_waits,
       a.longest_query_s::float8, a.avg_active_query_ms::float8,
       current_setting('max_connections')::float8,
       (d.xact_commit + d.xact_rollback)::float8, d.blks_hit::float8, d.blks_read::float8,
       d.deadlocks::float8
FROM a, pg_stat_database d
WHERE d.datname = current_database()`

// Postgres samples pg_stat_activity and pg_stat_database.
type Postgres struct {
	db                *sql.DB
	xacts, deadlocks  counter
	lastHit, lastRead float64
	haveBlocks        bool
	now               func() time.Time
}

// NewPostgres opens a dedicated single-connection pool so sampling is never
// starved by the load pool it is observing.
func NewPostgres(dsn string) (*Postgres, error) {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("postgres sampler: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	return &Postgres{db: db, now: time.Now}, nil
}

// Name implements Sampler.
func (p *Postgres) Name() string { return "postgres" }

// Sample implements Sampler.
func (p *Postgres) Sample(ctx context.Context) (map[string]float64, error) {
	var conns, active, idleTx, lockW, lwlockW, ioW int64
	var longest, avgActive, maxConns, xacts, hit, read, deadlocks float64
	err := p.db.QueryRowContext(ctx, pgQuery).Scan(
		&conns, &active, &idleTx, &lockW, &lwlockW, &ioW,
		&longest, &avgActive, &maxConns, &xacts, &hit, &read, &deadlocks)
	if err != nil {
		return nil, fmt.Errorf("postgres sampler: %w", err)
	}
	now := p.now()
	v := map[string]float64{
		"connections":     float64(conns),
		"active":          float64(active),
		"idle_in_tx":      float64(idleTx),
		"lock_waits":      float64(lockW),
		"lwlock_waits":    float64(lwlockW),
		"io_waits":        float64(ioW),
		"longest_query_s": longest,
		// Mean elapsed time of in-flight queries: roughly half the typical
		// query duration, observable without pg_stat_statements.
		"avg_active_query_ms": avgActive,
		"max_connections":     maxConns,
	}
	if maxConns > 0 {
		v["connections_used_pct"] = 100 * float64(conns) / maxConns
	}
	if r, ok := p.xacts.rate(xacts, now); ok {
		v["tps"] = r
	}
	if r, ok := p.deadlocks.rate(deadlocks, now); ok {
		v["deadlocks_per_s"] = r
	}
	if p.haveBlocks {
		dh, dr := hit-p.lastHit, read-p.lastRead
		if dh >= 0 && dr >= 0 && dh+dr > 0 {
			v["cache_hit_pct"] = 100 * dh / (dh + dr)
		}
	}
	p.lastHit, p.lastRead, p.haveBlocks = hit, read, true
	return v, nil
}

// Close implements Sampler.
func (p *Postgres) Close() error { return p.db.Close() }
