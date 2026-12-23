# Demo stack

A tiny app with switchable bottlenecks, plus Postgres and Redis, for trying chokepoint
and for the end-to-end verdict tests.

```sh
docker compose -f demo/docker-compose.yml up -d --build --wait
make build
./bin/chokepoint run -f demo/scenarios/database.yaml --html database.html
```

| Scenario | What the app does per request | Expected verdict |
|---|---|---|
| `fast.yaml` | one Redis GET + one indexed query, at a fixed 100→400 req/s | `none` |
| `app.yaml` | burns CPU in the handler (app has 1 CPU) | `app` |
| `database.yaml` | CPU-heavy `generate_series` aggregate (Postgres has 1 CPU) | `database` |
| `lock.yaml` | updates one hot row inside a transaction | `database` (lock waits) |
| `cache.yaml` | `SORT` over a 20k-element list (saturates Redis's main thread) | `cache` |

Each scenario drives HTTP load in a staircase (concurrency 1 → 48) while canary-probing
Postgres and Redis directly and sampling their server-side stats.

Ports: app `18080`, Postgres `15432`, Redis `16379`. Tunables (env on the `app` service):
`BURN_ROUNDS`, `SQL_ROWS`, `SORT_SIZE`, `DB_POOL`, `REDIS_POOL`.

`make e2e` brings the stack up, runs every scenario, asserts the verdicts, writes reports
to `e2e/out/`, and tears the stack down (`CHOKEPOINT_E2E_KEEP=1` keeps it).
