# chokepoint

Go CLI load tester: drives concurrent HTTP, SQL (Postgres/MySQL) and Redis load in a
staircase of stages, correlates per-layer latency, and gives a verdict on whether the
bottleneck is the app, the database, or the cache.

## Layout
- `cmd/chokepoint` — entrypoint (thin; calls `internal/cli`).
- `internal/cli` — cobra commands (`run`, `report`, `validate`, `init`, `version`).
- `internal/config` — scenario YAML schema, defaults, validation. `${VAR}` / `${VAR:-default}`
  env expansion only; bare `$1` is left alone for SQL placeholders.
- `internal/metrics` — HDR-histogram recorder: per (layer, kind) series aggregated into 1s windows,
  stages and per-op totals. Latency = successful ops only; errors counted/classified separately.
- `internal/tmpl` — `{{rand a b}}`, `{{seq}}`, `{{uuid}}`, `{{randstr n}}`, `{{pick ...}}`, `{{now}}` op templates.
- `internal/driver` — HTTP / SQL (pgx, mysql) / Redis drivers exposing weighted `Op`s, plus `Classify(err)`
  error labels (`timeout`, `http_503`, `pg_57014`, `redis_ERR`, ...).
- `internal/engine` — runs stages: resizable worker pools per load layer (+ per-stage rate limiter),
  fixed-rate canary probers, progress callback, graceful interrupt.
- `internal/sampler` — server-side gauges on a dedicated 1-conn client: Postgres (pg_stat_activity /
  pg_stat_database; needs pg_monitor to see other sessions) and Redis INFO (`cpu_main_pct` ≈ 100 = saturated).
- `internal/analyze` — verdict (app | database | cache | none). Per layer: latency inflation vs first stage
  (with absolute floors), error growth, scaling efficiency; backend server signals; Spearman correlation
  with HTTP. Unexplained HTTP degradation → app. Tests use synthetic runs; keep them as the spec.
- `internal/report` — versioned JSON report (credentials redacted) + self-contained HTML (Go template,
  inline CSS/JS from `report.html.tmpl` / `report.js`, no CDN). Layer colors are fixed per entity:
  HTTP blue, database orange, cache aqua (validated palette; light orange/aqua need direct labels).
- `demo/` — demo app (`?mode=fast|app|database|lock|cache` injects a bottleneck), compose stack
  (ports 18080/15432/16379), one scenario per mode. `e2e/` (build tag `e2e`, `make e2e`) asserts every
  verdict against it — any analyzer change must keep `make e2e` green.
- `examples/` — example scenarios, embedded for `chokepoint init`. Must always validate (tested).

## Conventions
- `make check` (gofmt, vet, race tests, build) must pass before a PR.
- Every package gets table-driven tests. Integration tests that need live Postgres/Redis
  are guarded by env vars (`CHOKEPOINT_TEST_PG_DSN`, `CHOKEPOINT_TEST_REDIS_ADDR`) and skip otherwise.
- Layer modes: `load` (driven by stage concurrency/rate) and `canary` (fixed low-rate probe that
  measures backend health independently). Canary probes are the core correlation signal.
- Never compute stats while holding a series lock: workers record inline, so lock hold time = lost load.
- Keep dependencies few; prefer the standard library.
- Work lands via feature branch → PR → squash merge into `main`.
