# Judge Runtime Readiness

This document is the operational checklist for running the Sundial Online Judge (SOJ) judge runtime in a trial deployment. It covers readiness probes, attempt recovery, runtime metrics, and the local validation environment used for this stage.

## Readiness Probes

All services keep `GET /healthz` as liveness and `GET /readyz` as dependency readiness.

| Process | Readiness dependencies |
| --- | --- |
| `soj-api` | PostgreSQL |
| `soj-worker` | PostgreSQL and Redis request and result streams |
| `soj-judge-agent` | Selected Redis streams and sandbox probe. Formal judging also checks the result stream and test archive bucket. |

Readiness failures return HTTP 503 with a generic response. Dependency names and failure counts are exposed through metrics rather than HTTP response bodies, so secrets, DSNs, bucket names, and internal addresses are not leaked.

Local checks:

```bash
curl -fsS http://localhost:8080/readyz
curl -fsS http://localhost:8081/readyz
curl -fsS http://localhost:8082/readyz
```

## Attempt recovery

The worker retries failed dispatches under the same `judge_attempts.id`. After the retry budget is exhausted, the attempt ends with `status = 4` and no verdict. Fix the underlying problem and use the [rejudge API](v2-worker.md#rejudge-batches) to schedule a new attempt. The previous valid verdict remains effective until a new verdict is committed. Redis dead letters carry only diagnostic identifiers and a reason.

An expired scratch run returns 404. The user can submit another run. No recovery or deletion job is needed.

## Metrics

Runtime readiness and recovery metrics:

- `soj_readiness_checks_total{service,dependency,result}`
- `soj_readiness_check_duration_seconds{service,dependency,result}`
- `soj_worker_reconciliation_total{service,action,result}`

Existing judge runtime metrics to keep on dashboards:

- `soj_worker_judge_task_dispatch_total{result}`
- `soj_worker_result_consumer_messages_total{queue,result}`
- `soj_worker_result_consumer_duration_seconds{queue,result}`
- `soj_queue_depth{queue}`
- `soj_queue_pending_messages{queue}`
- `soj_queue_oldest_pending_age_seconds{queue}`
- `soj_judge_agent_slots_used{scope,language}`
- `soj_judge_agent_slots_capacity{scope,language}`
- `soj_sandbox_phase_duration_seconds{backend,phase,result}`
- `soj_sandbox_backend_errors_total{backend,phase,class}`
- `soj_sandbox_cleanup_failures_total{backend,resource}`
- `soj_sandbox_cleanup_timeouts_total{backend,resource}`

Local Prometheus is available at `http://localhost:9090` when the Compose stack is running.

The [alert rules](../deploy/prometheus-rules/soj-alerts.yml) cover readiness, request errors and latency, queue and sandbox pressure, dispatch failures, stale attempts and reconciliation errors.

See `docs/observability-trial-loop.md` for dashboard queries, alert interpretation, and trace pivot workflow. Tracing is optional; set `tracing.enabled: true` (or the `SOJ_TRACING_ENABLED` placeholder) plus the standard `OTEL_*` exporter variables only in environments that provide an OTLP collector or tracing backend. The default local stack does not require one.

## Local Validation Environment

The 2026-07-06 validation used:

- macOS Darwin 25.5.0 arm64
- Apple M5, 10 CPU cores, 24 GiB memory
- Docker context: `orbstack`
- Docker client/server: `29.4.0`
- Docker runtimes: `runc`; `runsc` was not registered
- Runner images:
  - `ghcr.io/sparklyi/soj-runner-go:main@sha256:148de7dcab3eada409f7a590a998d2b3123cd955a59029b2dadcdce238902e11`
  - `ghcr.io/sparklyi/soj-runner-cpp17:main@sha256:60025cca9d106bc45b7c02cdb899b56a2a5561be58497746471f9f0b0f786c31`

Validation commands:

```bash
go test ./...
go vet ./...
docker compose -f deploy/docker-compose.yaml config
RUNNER_IMAGES_PREPARE=pull make smoke-real-docker
```

## Troubleshooting

- `/readyz` fails for worker: check PostgreSQL connectivity, Redis stream/group creation, and `soj_readiness_checks_total`.
- `/readyz` fails for judge-agent: check Redis streams, object storage credentials, sandbox backend probe, runner images, and Docker/runtime registration.
- Queue grows but no results arrive: check `soj_queue_depth`, `soj_queue_oldest_pending_age_seconds`, judge-agent readiness, `soj_judge_agent_slots_used`, Redis request/result streams, and sandbox backend errors.
- Result queue grows but submissions do not finish: check `soj_worker_result_consumer_messages_total{result="error"}`, PostgreSQL readiness, and result-consumer logs.
- System failures increase. Check `judge_attempts.error_message`, the agent, and the dispatch and reconciliation counters.
- A specific submission is slow or stuck: use the admin diagnostics `trace_id`; when tracing is enabled, search the tracing backend for that ID, otherwise pivot through judge attempts, Redis stream state, and the queue metrics above.
- Tracing is enabled but no spans appear: confirm `tracing.enabled: true`, `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`, collector reachability from each process, and the service name used in the tracing backend.
