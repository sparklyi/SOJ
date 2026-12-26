# Sundial Online Judge (SOJ) v2 Architecture

Direct builds require Go 1.26.0 or later, as specified in `go.mod`. The backend has four commands.

- `soj-api`: Gin HTTP transport and REST API.
- `soj-worker`: judge attempt dispatch, result consumption, retries and standings publication.
- `soj-judge-agent`: isolated async judge request processor.
- `soj-migrate`: versioned PostgreSQL migration runner.

Gin is kept at the transport boundary. Business services receive `context.Context` plus explicit `auth.Actor`; repositories use PostgreSQL through sqlc/pgx. Redis Stream coordinates judge task delivery, but PostgreSQL remains the source of truth for submissions, runs, and judge tasks.

## Runtime dependencies

- PostgreSQL holds [19 business tables](schema-review.zh-CN.md) including the submission source, queued attempts, verdicts, contest participants and frozen scores.
- Redis Streams deliver formal work and results. The dedicated self-run stream contains only temporary IDs. Bounded self-run data and site aggregate caches also live in Redis.
- MinIO/S3 holds immutable test case archives. The API writes them. The agent verifies their contents at load time.
- The judge agent runs the configured sandbox. A separate run-only agent can serve playground traffic without database access or a test case bucket.

## Module Boundaries

- `internal/auth` owns actors, signed access JWTs and password hashing.
- `internal/user` owns account and admin user use cases.
- `internal/problem` owns problem metadata, statements, testcase sets, and publish rules.
- `internal/submission` owns submissions, Redis self-runs, judge attempts and result persistence.
- `internal/contest` owns ACM contests and scoreboards.
- `internal/httpapi` owns request binding, response envelopes, and Gin route registration conventions.

## Deployment Boundary

The supported local deployment is `deploy/docker-compose.yaml`. It runs the fresh installation migration before API and worker startup. At startup the API synchronizes language profiles, then validates the core workflow through `deploy/smoke.sh`.

## Observability Boundary

API, worker, and judge-agent processes expose Prometheus metrics at `/metrics`. The API records HTTP request counts and latency by method, normalized route, and status. The worker records judge task dispatch counts, result-consumer counts and latency, queue depth, pending age and reconciliation activity. The judge-agent records slot capacity/usage, sandbox phase latency, sandbox backend errors, and cleanup failures.

Prometheus alert rules are checked in under `deploy/prometheus-rules/soj-alerts.yml` and loaded by the local Prometheus configuration. Dashboard queries are documented in `docs/observability-trial-loop.md` instead of requiring a default Grafana service.

Distributed tracing uses OpenTelemetry and OTLP/HTTP export when explicitly enabled with `tracing.enabled: true`. It remains disabled by default even if generic `OTEL_*` variables are present. Trace context is carried across HTTP, worker dispatch, Redis judge request/result events, judge-agent execution, sandbox phases, result consumption, and final persistence. Existing API `request_id` values and persisted judge attempt `trace_id` values remain the operator pivots.
