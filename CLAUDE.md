# chokepoint

Go CLI load tester: drives concurrent HTTP, SQL (Postgres/MySQL) and Redis load in a
staircase of stages, correlates per-layer latency, and gives a verdict on whether the
bottleneck is the app, the database, or the cache.

## Layout
- `cmd/chokepoint` — entrypoint (thin; calls `internal/cli`).
- `internal/cli` — cobra commands (`run`, `validate`, `init`, `version`).
- `internal/config` — scenario YAML schema, defaults, validation. `${VAR}` / `${VAR:-default}`
  env expansion only; bare `$1` is left alone for SQL placeholders.
- `examples/` — example scenarios, embedded for `chokepoint init`. Must always validate (tested).

## Conventions
- `make check` (gofmt, vet, race tests, build) must pass before a PR.
- Every package gets table-driven tests. Integration tests that need live Postgres/Redis
  are guarded by env vars (`CHOKEPOINT_TEST_PG_DSN`, `CHOKEPOINT_TEST_REDIS_ADDR`) and skip otherwise.
- Layer modes: `load` (driven by stage concurrency/rate) and `canary` (fixed low-rate probe that
  measures backend health independently). Canary probes are the core correlation signal.
- Keep dependencies few; prefer the standard library.
- Work lands via feature branch → PR → squash merge into `main`.
