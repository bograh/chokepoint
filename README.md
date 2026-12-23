# chokepoint

[![ci](https://github.com/bograh/chokepoint/actions/workflows/ci.yml/badge.svg)](https://github.com/bograh/chokepoint/actions/workflows/ci.yml)

chokepoint is a command-line load tester for backend developers and SREs who need to know
whether a slow service is held back by the app itself, its database, or its Redis cache.

- **Loads your app over HTTP** in steps of increasing concurrency or request rate.
- **Probes Postgres/MySQL and Redis directly** at a light, steady rate during the test, so
  their health is measured independently of the app.
- **Reads server-side stats** while it runs: Postgres sessions, lock waits and connection
  use; Redis main-thread CPU, clients, evictions and hit rate.
- **Names the bottleneck**: app, database, cache, or none, with a confidence level, the
  evidence behind it and suggested next steps.
- **Writes reports**: a live terminal view, a JSON file with credentials removed, and a
  single-file HTML report with charts.
- **Re-analyses saved runs** with `chokepoint report`, no re-test needed.
- **Ships a demo stack** with one deliberately broken mode per layer, so you can watch it
  find each kind of bottleneck.

Example verdict:

```text
VERDICT: DATABASE (high confidence)
The database is the bottleneck (high confidence): database canary p95 rose 727.0× (1.03ms → 750ms)
and p50 267.4× (0.74ms → 199ms) by stage-4.

Evidence
  • Active Postgres sessions grew from 1.0 to 44.6 (stage-4).
  • The longest running Postgres query reached 4.6s at stage-4.
  • Its latency tracked HTTP latency window by window (rank correlation 0.96).
  • HTTP load p95 rose 117.6× (44.3ms → 5210ms) and p50 55.9× (25.2ms → 1409ms) by stage-4.
  • HTTP load throughput stopped scaling: 22 ops/s at stage-4 is 1% of what stage-1's rate would predict.

Next steps
  • Find the expensive queries (pg_stat_statements; EXPLAIN ANALYZE) and add indexes or cache their results.
  • Check database CPU and I/O saturation; consider read replicas for read-heavy paths.

Scores: app 0.01 · cache 0.12 · database 0.99
```

<sub>Real output from `demo/scenarios/database.yaml`: the demo app runs a CPU-heavy query on a 1-CPU Postgres.</sub>

![HTML report for a database-bound run](docs/report-database.png)

## How it works

A slow endpoint under load tells you *something* saturated, not *what*. The usual
approach is to load the app and squint at three dashboards. chokepoint measures all three
layers in the same run, on the same clock, and does the squinting for you:

- **Staircase load.** Concurrency (or rate) steps up stage by stage, so you see *where*
  each layer's latency starts to inflate and its throughput stops scaling (the knee).
- **Canary probes.** While the app takes the load, chokepoint sends a light, fixed-rate
  probe straight to the database and Redis. Canary latency reflects the backend's own
  health, independent of the app. If it climbs as app load climbs, the backend is
  saturating. If it stays flat while the app degrades, the time is being spent in the app.
- **Server-side samplers.** Postgres `pg_stat_activity`/`pg_stat_database` (active
  sessions, lock waits, connection usage, idle-in-transaction, TPS) and Redis `INFO`
  (main-thread CPU, clients, rejected connections, evictions, hit rate). These catch
  what a `SELECT 1` can't, such as row-lock contention.
- **Correlation.** Each backend's per-second latency is rank-correlated with the app's.

## Quick start

After [installing](#install):

```sh
chokepoint init                 # writes chokepoint.yaml
$EDITOR chokepoint.yaml         # point it at your app, database and Redis
chokepoint validate             # prints the load plan
chokepoint run --html report.html --json report.json
```

`run` shows a live line per second, then a per-stage table, server-side gauges and the
verdict. `chokepoint report report.json --html again.html` re-analyses and re-renders a
saved run.

To see it work end to end, use the [demo stack](demo/README.md). It has one scenario per
bottleneck, and each gets the right verdict. From a checkout:

```sh
make build
docker compose -f demo/docker-compose.yml up -d --build --wait
./bin/chokepoint run -f demo/scenarios/cache.yaml
```

## Scenario file

```yaml
name: checkout
warmup: 10s                       # load before stage 1; excluded from analysis

stages:                           # the staircase: aim for 4+ steps, the last past your expected peak
  - {duration: 30s, concurrency: 10}
  - {duration: 30s, concurrency: 50}
  - {duration: 30s, concurrency: 100}
  - {duration: 30s, concurrency: 200, rate: 2000}   # optional ops/s cap per load layer

targets:
  http:
    mode: load                    # load | canary | off
    timeout: 10s
    requests:
      - name: product
        url: ${APP_URL:-http://localhost:8080}/products/{{rand 1 10000}}
        weight: 4
      - name: checkout
        method: POST
        url: ${APP_URL}/checkout
        headers: {Content-Type: application/json, Authorization: "Bearer ${TOKEN}"}
        body: '{"sku": {{rand 1 500}}, "qty": 1}'
        expect_status: [200, 201]

  sql:
    mode: canary                  # probe the DB directly at a fixed rate
    canary_rate: 10               # probes/s; more samples, steadier percentiles
    driver: postgres              # postgres | mysql
    dsn: ${DATABASE_URL}
    max_conns: 10
    queries:
      - {name: trivial, query: SELECT 1}
      - name: representative      # a cheap query that touches your real tables
        query: SELECT id FROM orders WHERE customer_id = $1 LIMIT 10
        args: ["{{rand 1 100000}}"]

  redis:
    mode: canary
    canary_rate: 10
    addr: ${REDIS_ADDR:-localhost:6379}
    password: ${REDIS_PASSWORD}
    commands:
      - args: [GET, "product:{{rand 1 10000}}"]

samplers:
  interval: 1s
  postgres: true                  # needs pg_monitor (or superuser) to see other sessions
  redis: true

output:
  json: chokepoint-report.json
  html: chokepoint-report.html
```

- **Modes.** `load` gives a layer `ceil(stage.concurrency × concurrency_scale)` workers
  (plus the stage's `rate` cap). `canary` sends `canary_rate` probes/s no matter what
  stage is running. `off` skips the layer. The usual setup is HTTP `load` with both
  backends on `canary`. Put a backend on `load` to stress it directly; with no HTTP
  target, chokepoint tells you which backend saturates first.
- **Environment.** `${VAR}` and `${VAR:-default}` are expanded. A bare `$1` is left alone,
  so SQL placeholders work.
- **Templates** in URLs, bodies, headers, SQL args and Redis args: `{{rand 1 100}}`,
  `{{seq}}`, `{{uuid}}`, `{{randstr 8}}`, `{{pick "a" "b"}}`, `{{now}}`. Spread keys and
  rows so you measure real behaviour, not one hot cached value.
- **Weights** pick operations proportionally within a layer.

## How the verdict is reached

For each layer's series (load if driven, otherwise canary), each stage is compared with
the first:

| Signal | Counts when |
|---|---|
| Latency inflation | p50 rises 1.3→3× or p95 1.5→4×, past absolute floors (0.5 ms / 1 ms). A canary's p95 only counts once its p50 also moves, since tail-only canary jitter is usually load-generator noise. |
| Errors | error rate grows 0.5%→5% over baseline (timeouts, `http_503`, `pg_53300`, `redis_LOADING`…) |
| Scaling efficiency (load layers) | throughput falls short of baseline per-worker throughput × workers, or of the stage's `rate` (Little's law caps the expectation) |
| Postgres | lock waits, connections near `max_connections`, idle-in-transaction sessions, long queries, active-session growth |
| Redis | main-thread CPU 60→90%+, rejected connections, blocked clients, evictions |

Each backend's score is its strongest signal, weighted by how closely its latency tracks
HTTP latency (Spearman). **The app's score is the HTTP degradation the backends can't
explain.** The highest score wins. Confidence comes from the score and its margin over the
runner-up. If HTTP never degrades, the verdict is `none`, with a warning for any backend
already showing stress.

## Reports

- **Terminal.** Live progress, a per-stage table, mean/peak server gauges per stage, the
  verdict, evidence, next steps and caveats.
- **JSON.** Versioned schema: scenario, per-second windows, per-stage and per-op stats,
  server samples, analysis. Credentials (DSN passwords, Redis password, auth headers) are
  redacted.
- **HTML.** One self-contained file with no external assets: the verdict, a
  *latency relative to baseline* chart for all layers on one axis, per-layer latency and
  throughput, server gauges, and stage and operation tables. Light and dark themes.

## Caveats

- **Run chokepoint near your app**, but not on a machine it starves. If the load
  generator runs out of CPU, its own latency shows up everywhere. Check its host.
- **Canaries see the backend, not your app's connection pool.** If your app's DB pool is
  too small, the app queues waiting for a connection while the database looks healthy.
  chokepoint calls that an **app** bottleneck, which is where the fix (pool size) lives.
  Rising Postgres `active` sessions pinned at one number is the tell.
- **N+1 amplification.** A 2 ms rise in a backend can be 200 ms per request if the app
  makes 100 sequential calls. Correlation still points at the backend; the fix may be in
  the app's access pattern.
- **Closed-loop load** (no `rate`) measures service time and slows down as the system
  slows (coordinated omission). Use `rate` stages to hold the offered load fixed.
- **Shared hosts.** If the app, database and cache share CPUs (as on a laptop), one
  layer's saturation can bleed into another's latency. The verdict still names the layer
  that degraded most; confirm on the real topology.

## Development

```sh
make check   # gofmt, vet, race tests, build
make e2e     # demo stack + one run per injected bottleneck; asserts every verdict
```

Integration tests for the Postgres/Redis drivers and samplers run when
`CHOKEPOINT_TEST_PG_DSN` / `CHOKEPOINT_TEST_REDIS_ADDR` are set (CI provides both). See
[CLAUDE.md](CLAUDE.md) for the code layout.

## Install

1. Install the [requirements](#requirements) below.
2. Install the `chokepoint` binary, either with Go:

   ```sh
   go install github.com/bograh/chokepoint/cmd/chokepoint@latest
   ```

   This puts `chokepoint` in `$(go env GOPATH)/bin`; make sure that directory is on your `PATH`.

   or from a checkout:

   ```sh
   git clone https://github.com/bograh/chokepoint.git
   cd chokepoint
   make build   # → bin/chokepoint
   ```

3. Check it runs: `chokepoint version` (or `./bin/chokepoint version` from a checkout).

### Requirements

| Requirement | Needed for | Notes |
|---|---|---|
| Go 1.27.1 or later | Installing or building | Version set in `go.mod` |
| Git | Building from a checkout | |
| `make` | Building from a checkout, `make check`, `make e2e` | |
| An HTTP app, Postgres or MySQL, and/or Redis to test | Running a scenario | At least one target; CI tests against Postgres 17 and Redis 7. Server-side stats are read for Postgres and Redis only. |
| Postgres `pg_monitor` role (or superuser) | `samplers.postgres: true` | Without it, other sessions' activity is hidden |
| Docker with Compose | The demo stack and `make e2e` | |
| `CHOKEPOINT_TEST_PG_DSN`, `CHOKEPOINT_TEST_REDIS_ADDR` | Postgres/Redis integration tests (development only) | Tests skip when unset |
