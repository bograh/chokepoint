package driver

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
	_ "github.com/jackc/pgx/v5/stdlib" // registers "pgx"

	"github.com/bograh/chokepoint/internal/config"
	"github.com/bograh/chokepoint/internal/metrics"
	"github.com/bograh/chokepoint/internal/tmpl"
)

// SQLDriver runs weighted queries over a database/sql pool.
type SQLDriver struct {
	db  *sql.DB
	ops []Op
}

// NewSQL opens (lazily) a connection pool for the configured database.
func NewSQL(cfg *config.SQLTarget) (*SQLDriver, error) {
	driverName := map[string]string{"postgres": "pgx", "mysql": "mysql"}[cfg.Driver]
	if driverName == "" {
		return nil, fmt.Errorf("sql: unsupported driver %q", cfg.Driver)
	}
	db, err := sql.Open(driverName, cfg.DSN)
	if err != nil {
		return nil, fmt.Errorf("sql: open: %w", err)
	}
	db.SetMaxOpenConns(cfg.MaxConns)
	db.SetMaxIdleConns(cfg.MaxConns)
	db.SetConnMaxIdleTime(0)

	d := &SQLDriver{db: db}
	for i, q := range cfg.Queries {
		args := make([]any, len(q.Args))
		tmpls := make([]*tmpl.T, len(q.Args))
		for j, a := range q.Args {
			args[j] = a
			if s, ok := a.(string); ok {
				t, err := tmpl.Parse(s)
				if err != nil {
					db.Close()
					return nil, fmt.Errorf("sql query %d arg %d: %w", i, j, err)
				}
				if !t.Static() {
					tmpls[j] = t
				}
			}
		}
		d.ops = append(d.ops, Op{Name: q.Name, Weight: q.Weight, Exec: d.exec(q.Query, args, tmpls)})
	}
	return d, nil
}

func (d *SQLDriver) exec(query string, static []any, tmpls []*tmpl.T) func(context.Context) error {
	return func(ctx context.Context) error {
		args := static
		if hasDynamic(tmpls) {
			args = make([]any, len(static))
			copy(args, static)
			for i, t := range tmpls {
				if t == nil {
					continue
				}
				s, err := t.Render()
				if err != nil {
					return &KindError{Kind: "template", Err: err}
				}
				args[i] = s
			}
		}
		rows, err := d.db.QueryContext(ctx, query, args...)
		if err != nil {
			return classifySQL(err)
		}
		// Consume every row so the measured latency includes result transfer.
		for rows.Next() {
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return classifySQL(err)
		}
		return classifySQL(rows.Close())
	}
}

func hasDynamic(ts []*tmpl.T) bool {
	for _, t := range ts {
		if t != nil {
			return true
		}
	}
	return false
}

func classifySQL(err error) error {
	if err == nil {
		return nil
	}
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		return &KindError{Kind: "pg_" + pg.Code, Err: err}
	}
	var my *mysql.MySQLError
	if errors.As(err, &my) {
		return &KindError{Kind: "mysql_" + strconv.Itoa(int(my.Number)), Err: err}
	}
	return err
}

// Layer implements Driver.
func (d *SQLDriver) Layer() metrics.Layer { return metrics.SQL }

// Ops implements Driver.
func (d *SQLDriver) Ops() []Op { return d.ops }

// Ping implements Driver.
func (d *SQLDriver) Ping(ctx context.Context) error {
	if err := d.db.PingContext(ctx); err != nil {
		return fmt.Errorf("sql: ping: %w", err)
	}
	return nil
}

// DB exposes the pool (used by server-side samplers).
func (d *SQLDriver) DB() *sql.DB { return d.db }

// Close implements Driver.
func (d *SQLDriver) Close() error { return d.db.Close() }
