package driver

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/redis/go-redis/v9"

	"github.com/bograh/chokepoint/internal/config"
	"github.com/bograh/chokepoint/internal/metrics"
	"github.com/bograh/chokepoint/internal/tmpl"
)

// RedisDriver sends weighted, templated commands.
type RedisDriver struct {
	client *redis.Client
	ops    []Op
}

// NewRedis builds a Redis client. Per-op deadlines come from the context.
func NewRedis(cfg *config.RedisTarget) (*RedisDriver, error) {
	client := redis.NewClient(&redis.Options{
		Addr:                  cfg.Addr,
		Username:              cfg.Username,
		Password:              cfg.Password,
		DB:                    cfg.DB,
		PoolSize:              cfg.PoolSize,
		MaxRetries:            -1, // retries would hide latency and errors
		ContextTimeoutEnabled: true,
	})
	d := &RedisDriver{client: client}
	for i, c := range cfg.Commands {
		ts := make([]*tmpl.T, len(c.Args))
		for j, a := range c.Args {
			t, err := tmpl.Parse(a)
			if err != nil {
				client.Close()
				return nil, fmt.Errorf("redis command %d arg %d: %w", i, j, err)
			}
			ts[j] = t
		}
		d.ops = append(d.ops, Op{Name: c.Name, Weight: c.Weight, Exec: d.exec(ts)})
	}
	return d, nil
}

func (d *RedisDriver) exec(ts []*tmpl.T) func(context.Context) error {
	return func(ctx context.Context) error {
		args := make([]any, len(ts))
		for i, t := range ts {
			s, err := t.Render()
			if err != nil {
				return &KindError{Kind: "template", Err: err}
			}
			args[i] = s
		}
		err := d.client.Do(ctx, args...).Err()
		if err == nil || errors.Is(err, redis.Nil) {
			return nil
		}
		return classifyRedis(err)
	}
}

func classifyRedis(err error) error {
	if errors.Is(err, redis.ErrPoolTimeout) {
		return &KindError{Kind: "pool_timeout", Err: err}
	}
	var re redis.Error
	if errors.As(err, &re) {
		prefix, _, _ := strings.Cut(re.Error(), " ")
		return &KindError{Kind: "redis_" + prefix, Err: err}
	}
	return err
}

// Layer implements Driver.
func (d *RedisDriver) Layer() metrics.Layer { return metrics.Redis }

// Ops implements Driver.
func (d *RedisDriver) Ops() []Op { return d.ops }

// Ping implements Driver.
func (d *RedisDriver) Ping(ctx context.Context) error {
	if err := d.client.Ping(ctx).Err(); err != nil {
		return fmt.Errorf("redis: ping: %w", err)
	}
	return nil
}

// Client exposes the client (used by server-side samplers).
func (d *RedisDriver) Client() *redis.Client { return d.client }

// Close implements Driver.
func (d *RedisDriver) Close() error { return d.client.Close() }
