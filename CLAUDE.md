# chokepoint

Go CLI load tester: drives concurrent HTTP, SQL (Postgres/MySQL) and Redis load in a
staircase of stages, correlates per-layer latency, and gives a verdict on whether the
bottleneck is the app, the database, or the cache.

## Layout
- `cmd/chokepoint` — entrypoint (thin; calls `internal/cli`).
- `internal/cli` — cobra commands (`run`, `validate`, `init`, `version`).
- `internal/config` — scenario YAML schema, defaults, validation. `${VAR}` / `${VAR:-default}`
  env expansion only; bare `$1` is left alone for SQL placeholders.
- `internal/metrics` — HDR-histogram recorder: per (layer, kind) series aggregated into 1s windows,
  stages and per-op totals. Latency = successful ops only; errors counted/classified separately.
- `internal/tmpl` — `{{rand a b}}`, `{{seq}}`, `{{uuid}}`, `{{randstr n}}`, `{{pick ...}}`, `{{now}}` op templates.
- `internal/driver` — HTTP / SQL (pgx, mysql) / Redis drivers exposing weighted `Op`s, plus `Classify(err)`
  error labels (`timeout`, `http_503`, `pg_57014`, `redis_ERR`, ...).
- `internal/engine` — runs stages: resizable worker pools per load layer (+ per-stage rate limiter),
  fixed-rate canary probers, progress callback, graceful interrupt.
- `examples/` — example scenarios, embedded for `chokepoint init`. Must always validate (tested).

## Conventions
- `make check` (gofmt, vet, race tests, build) must pass before a PR.
- Every package gets table-driven tests. Integration tests that need live Postgres/Redis
  are guarded by env vars (`CHOKEPOINT_TEST_PG_DSN`, `CHOKEPOINT_TEST_REDIS_ADDR`) and skip otherwise.
- Layer modes: `load` (driven by stage concurrency/rate) and `canary` (fixed low-rate probe that
  measures backend health independently). Canary probes are the core correlation signal.
- Keep dependencies few; prefer the standard library.
- Work lands via feature branch → PR → squash merge into `main`.
