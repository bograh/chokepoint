# chokepoint

> Is the bottleneck your app, your database, or your cache?

`chokepoint` is a load-testing tool that drives concurrent load against three layers at once —
**HTTP** (your app), **SQL databases** (Postgres/MySQL), and **Redis** — records per-operation latency
for each, correlates them over time, and produces a verdict on which layer is saturating first.

Status: early development.
