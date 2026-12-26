# Sundial Online Judge (SOJ) v2 Docker Deployment

The first supported deployment target is Docker Compose. Direct builds require Go 1.26.0 or later,
as specified in `go.mod`. Container builds use the Go builder image pinned in `Dockerfile.v2`.

```bash
docker compose -f deploy/docker-compose.yaml up --build -d
./deploy/smoke.sh
```

The stack starts PostgreSQL, Redis, MinIO, a one-shot [fresh installation](schema-cutover.md), the API, worker, judge agent and Prometheus. The API imports language profiles at startup. Local development defaults to a fake judge. CI queues self-runs to exercise the Redis path.

For a local real-code smoke path, use the development-only process backend:

```bash
SOJ_ENV=local \
SOJ_JUDGE_ENDPOINT=agent://local \
SOJ_JUDGE_SANDBOX_BACKEND=process \
docker compose -f deploy/docker-compose.yaml up --build -d

SMOKE_REAL_JUDGE=1 ./deploy/smoke.sh
```

This mode runs real Go/C++ toolchains in the judge-agent container, but it is not a production sandbox.

## Judge Event Flow

The worker claims queued `judge_attempts`, publishes source and a pinned test archive reference, and persists judge results. The agent consumes requests without a database connection. Self-runs use a dedicated stream and temporary Redis keys. See [worker and recovery](v2-worker.md).

Redis keeps one consumer group per stream. The first consumer group starts at ID `0`. Acknowledging a message removes its payload. Size `redis.stream_max_len` (default 100000) to cover the expected outage backlog. `redis.dead_stream_max_len` defaults to 10000 entries without source payloads.

## Files

- `Dockerfile.v2`: multi-stage image for `soj-api`, `soj-worker`, `soj-judge-agent`, and `soj-migrate`.
- `deploy/config.yaml`: the runtime configuration; the Compose files mount it into every Go service.
- `deploy/languages/`: one directory per language; the directory name is the slug.
- `deploy/docker-compose.yaml`: local v2 stack.
- `deploy/prometheus.yml`: local Prometheus scrape config for API and worker metrics.
- `deploy/env/api.env.example`: the environment values the configuration file references.
- `deploy/smoke.sh`: end-to-end local smoke test against the running stack.

## Configuration

The runtime reads `deploy/config.yaml` (or the file named by `SOJ_CONFIG_FILE`, or
`--config`). Defaults live in `internal/config`; the file overrides them, and
values written as `${NAME}` or `${NAME:-default}` are filled from the environment
when the file is read. Secrets and per-deployment knobs therefore stay out of
the repository while the file remains the single schema. Comments may contain
placeholders freely -- they document, they do not resolve.

Every command accepts `--print-config`, which prints the effective configuration
with secrets masked:

```bash
docker compose -f deploy/docker-compose.yaml exec api /app/soj --print-config
# or from a checkout:
go run ./cmd/soj-api --config deploy/config.yaml --print-config
```

## Languages

`deploy/languages/<slug>/language.yaml` defines a language: its source filename,
the argv that compiles and runs it, and the runner image. The directory is the
source of truth for execution; the API reconciles it into the `languages` table at
startup, so adding a language never needs a schema change or seed SQL.

```yaml
# deploy/languages/python3/language.yaml
name: Python 3
version: "3.12"
source_file: main.py
compile: ["python3", "-m", "py_compile", "{{source}}"]   # empty = no compile step
run: ["python3", "{{source}}"]
image: ${SOJ_RUNNER_REGISTRY:-ghcr.io/sparklyi}/soj-runner-python3:${SOJ_RUNNER_TAG:-main}
```

A `Dockerfile` next to the definition is built and published as
`soj-runner-<slug>` by `.github/workflows/publish-runner-images.yml`; languages
without one reuse an image published elsewhere. See the README for the full key
table and validation rules.

## Required Secrets

Set these through environment variables in real deployments; they fill the
placeholders in `deploy/config.yaml`:

- `SOJ_DATABASE_DSN`
- `SOJ_JWT_SECRET`
- `SOJ_STORAGE_ACCESS_KEY`
- `SOJ_STORAGE_SECRET_KEY`

Do not commit production DSNs, JWT secrets, or object storage credentials.

## Production Compose

Use `deploy/docker-compose.prod.yaml` together with the base Compose file for
a single-node production deployment. The production overlay keeps PostgreSQL,
Redis, and MinIO private, requires real
credentials, and runs the judge-agent with Docker plus gVisor/runsc.

Set these values in a mode `0600` `.env` file outside Git:

```dotenv
SOJ_ENV=prod
SOJ_POSTGRES_PASSWORD=<random-password>
SOJ_DATABASE_DSN=postgres://soj:<random-password>@postgres:5432/soj?sslmode=disable
SOJ_STORAGE_ACCESS_KEY=<random-access-key>
SOJ_STORAGE_SECRET_KEY=<random-secret-key>
SOJ_JWT_SECRET=<random-jwt-secret>
SOJ_RUNNER_REGISTRY=ghcr.io/sparklyi
SOJ_RUNNER_TAG=<release-or-sha-tag>
```

Validate and start the stack with:

```bash
docker compose --env-file .env \
  -f deploy/docker-compose.yaml \
  -f deploy/docker-compose.prod.yaml config
docker compose --env-file .env \
  -f deploy/docker-compose.yaml \
  -f deploy/docker-compose.prod.yaml up --build -d
```

After gVisor is installed and registered with Docker, run the real-code smoke
flow from the backend checkout:

```bash
COMPOSE_FILES=deploy/docker-compose.yaml:deploy/docker-compose.prod.yaml \
SMOKE_REAL_JUDGE=1 ./deploy/smoke.sh
```

For a host-managed Next.js frontend, install Node.js 22 and Nginx, copy
`deploy/frontend/nginx.conf` to the active Nginx site, and install
`deploy/frontend/soj-web.service` as a systemd unit. Set the frontend
environment to `NEXT_PUBLIC_SOJ_API_MODE=http` and
`SOJ_API_INTERNAL_BASE_URL=http://127.0.0.1:8080` before running `npm run build`.

## Judge Agent Credential Boundary

Only the API and formal judge agent need object storage credentials. Only the API, worker and migrator use PostgreSQL. Keep the signing key in the API. Redis handles private source in transit and requires restricted network access.

## Health Checks

- API liveness: `GET /healthz`
- API readiness: `GET /readyz`
- Worker liveness: `GET /healthz`
- Worker readiness: `GET /readyz`
- Judge agent liveness: `GET /healthz`
- Judge agent readiness: `GET /readyz`

Current readiness checks:

- API readiness checks PostgreSQL.
- Worker readiness checks PostgreSQL, Redis request stream and Redis result stream.
- Judge-agent readiness checks configured streams and the sandbox probe. Only agents processing formal submissions need the result stream and object storage.

See `docs/judge-runtime-readiness.md` for the operational checklist, recovery procedure, metrics, and local validation environment.

## Metrics

- API metrics: `GET http://localhost:8080/metrics`
- Worker metrics: `GET http://localhost:8081/metrics`
- Judge agent metrics: `GET http://localhost:8082/metrics`
- Prometheus UI: `http://localhost:9090`

The local Prometheus service scrapes `api:8080`, `worker:8081` and `judge-agent:8082`.

Prometheus loads [alert rules](../deploy/prometheus-rules/soj-alerts.yml) for service health, stalled attempts, agent capacity and sandbox failures.

Judge-agent runner metrics to watch during Docker/gVisor rollout:

- `soj_judge_agent_slots_used` and `soj_judge_agent_slots_capacity`
- `soj_queue_depth`, `soj_queue_pending_messages`, and `soj_queue_oldest_pending_age_seconds`
- `soj_worker_result_consumer_messages_total` and `soj_worker_result_consumer_duration_seconds`
- `soj_sandbox_phase_duration_seconds`
- `soj_sandbox_backend_errors_total`
- `soj_sandbox_cleanup_failures_total`

Dashboard queries and alert interpretation are documented in `docs/observability-trial-loop.md`.

Distributed tracing is optional and disabled by default. Generic `OTEL_*` variables alone do not enable tracing; set `tracing.enabled: true` for each process that should export spans. The OTLP/HTTP exporter follows standard OpenTelemetry variables such as `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`, `OTEL_EXPORTER_OTLP_ENDPOINT`, `OTEL_SERVICE_NAME`, and `OTEL_RESOURCE_ATTRIBUTES`. The default Compose stack does not include or require a collector, Jaeger, Tempo, Grafana, or Alertmanager service.

## Judge Sandbox

Local Docker uses `SOJ_JUDGE_ENDPOINT=fake://accepted` and `SOJ_JUDGE_SANDBOX_BACKEND=fake` for the fastest deterministic smoke path.

Real local Docker runner validation:

```bash
make smoke-real-docker
```

The smoke target pulls published GHCR runner images by default. Use `RUNNER_IMAGES_PREPARE=build make smoke-real-docker` only when developing runner Dockerfiles locally.

Runner images are published by `.github/workflows/publish-runner-images.yml` when runner image files change on `main`, on version tags, and by manual workflow dispatch.

Real local gVisor/runsc validation:

```bash
./scripts/dev/install-gvisor.sh
make smoke-real-gvisor
```

Backend safety matrix:

| Backend | Allowed environments | Purpose |
| --- | --- | --- |
| `fake` | local, dev, CI smoke | Deterministic async pipeline validation. It does not execute user code. |
| `process` | `dev`, `test`, `local` only | Development-only real code execution with wall-time and output guards. It is not a security sandbox. |
| `docker` | production target | Docker runner backend with gVisor/runsc in production. Development may explicitly allow the default Docker runtime for local smoke only. |
| `isolate` | future backend | Reserved host sandbox adapter behind the same sandbox contract. It is not the current production mainline. |

For production real code execution:

- set `SOJ_JUDGE_SANDBOX_BACKEND=docker`
- set `SOJ_ENV=prod`
- install and validate Docker plus gVisor/runsc on the judge node
- configure `SOJ_DOCKER_RUNNER_RUNTIME=runsc` for production
- pin `SOJ_DOCKER_RUNNER_IMAGE_GO` and `SOJ_DOCKER_RUNNER_IMAGE_CPP17` to release or `sha-*` tags
- make GHCR runner packages public or run `docker login ghcr.io` on private judge nodes before pulling images
- do not set `SOJ_JUDGE_SANDBOX_BACKEND=process` outside `dev`, `test`, or `local`
- keep judge-agent isolated from business database credentials

Production startup runs a Docker capability probe. It fails if Docker is unavailable, the configured runtime is not `runsc`, the `runsc` runtime is not registered, the runner image is missing, or a no-op runner container cannot start with no network, read-only rootfs, dropped capabilities, `no-new-privileges`, and non-root user.

Single-node deployment can run API, worker, Redis, PostgreSQL, object storage, and one judge-agent on the same host for small installations. The judge-agent still needs a dedicated Docker runner work directory and Docker socket access, and runner containers must not mount the Docker socket.

Multi-node deployment runs additional `soj-judge-agent` processes on dedicated judge nodes. They share Redis request/result streams and object storage with the main stack, use the same language directory, and should set `SOJ_JUDGE_PARALLELISM` and `SOJ_JUDGE_LANGUAGE_SLOTS` according to host CPU and memory.

The process backend exists only for development tests and local real-code smoke. It is rejected in non-development environments.

## Troubleshooting

- Queue backlog: check Redis stream length for `redis.stream`, worker logs, and `soj_worker_judge_task_dispatch_total`.
- Queue backlog in Prometheus: check `soj_queue_depth` (unacknowledged stream entries), `soj_queue_pending_messages` (delivered but unacknowledged entries), and `soj_queue_oldest_pending_age_seconds` (age of the oldest pending entry) by logical queue (`request`, `run_request` for playground self-run backlog, or `result`). None of these is the number of entries still waiting to be delivered.
- No result events: check judge-agent readiness, `redis.stream`, `redis.result_stream`, and object storage credentials.
- Result events not persisted: check `soj_worker_result_consumer_messages_total{result="error"}`, PostgreSQL readiness, and worker logs.
- Agent startup failure: verify `redis.addr`, object storage credentials, Docker socket access, runner images, `judge.sandbox_backend`, and `agent.runner.runtime` safety rules.
- For sandbox anomalies, use `trace_id`, the recorded runtime and the pinned test case set to locate runner logs.
- Traced submission diagnosis: when tracing is enabled, pivot from an alert time window to `request_id`, persisted `trace_id`, and the corresponding API/worker/judge-agent spans.
- Local Docker runner smoke fails with wrong answers on input-reading programs: confirm Docker run uses the current code and `--interactive` is present in the runner args.
- Local real smoke fails with compile errors: confirm the language images exist with `make runner-images-pull`, or use `RUNNER_IMAGES_PREPARE=build` while developing Dockerfiles locally.
- Capacity smoke below target: compare `container_startup_p95_ms`, `p95_attempt_ms`, queue oldest pending age, and `soj_sandbox_backend_errors_total` before raising slots or adding judge-agent nodes.

## Local Reset

`down -v` deletes the local PostgreSQL, Redis, and MinIO volumes and all data they contain.

```bash
docker compose -f deploy/docker-compose.yaml down -v --remove-orphans
docker compose -f deploy/docker-compose.yaml up --build -d
./deploy/smoke.sh
```

See [fresh database setup](schema-cutover.md).
