# SOJ worker

## Dispatch and persistence

The API commits each submission and its initial `judge_attempts` row together. A worker claims due attempts with `FOR UPDATE SKIP LOCKED`, reads the source and pinned test case metadata, and sends each request to Redis. The judge agent can read test archives without access to PostgreSQL.

The result consumer locks the attempt. It writes the verdict, test case measurements and any change to a participant's score in one transaction. It acknowledges Redis after commit. Duplicate deliveries leave completed attempts unchanged. A failed or canceled rejudge preserves the most recent valid verdict.

| Stream | Default consumer group | Payload |
| --- | --- | --- |
| `soj:judge:tasks` | `judge-agents` | Formal source, language, limits and test archive reference |
| `soj:judge:results` | `judge-result-consumers` | Formal result and attempt ID |
| `soj:judge:runs` | `judge-run-agents` | Temporary self-run ID |

Each stream has one consumer group, which may contain many consumers. Consumers reclaim abandoned messages and remove acknowledged payloads. Keep Redis private and restrict backups since unacknowledged requests contain source. A malformed request or result is isolated in a dead-letter stream with only its identifiers and a fixed reason. It cannot overwrite the last valid result. Redis and database failures leave pending deliveries available for retry.

The API writes self-run inputs and enqueues the ID atomically. The agent saves the result directly in Redis, discards the source and input, and releases the user's concurrency slot. The in-flight deadline comes from `judge.timeout`. Finished runs default to ten minutes of retention, controlled by `judge.run_result_ttl`. Expired runs return HTTP 404.

## Recovery

A failed dispatch retries with the same attempt ID and an incremented retry count. The reconciler allows at least 30 minutes for a missing result. For a long test set, it extends that budget using the number of cases and the time limit pinned at dispatch. The judge agent refreshes its Redis delivery while the sandbox is running. Exhaustion records a system failure. Inspect the trace and error summary, fix the dependency, then use the rejudge API to start a new attempt.

## Local Judge

The API synchronizes mounted language profiles on startup. Local Compose uses a deterministic fake judge. The real-code smoke test expects the `go` profile to be enabled.

To run the local real-code path, start Compose with:

```bash
SOJ_ENV=local \
SOJ_JUDGE_ENDPOINT=agent://local \
SOJ_JUDGE_SANDBOX_BACKEND=process \
docker compose -f deploy/docker-compose.yaml up --build -d

SMOKE_REAL_JUDGE=1 ./deploy/smoke.sh
```

The `process` backend is only for `dev`, `test`, and `local`; it is not a production sandbox.

## Metrics

The worker exposes Prometheus metrics on its health server at `GET /metrics`.

- `soj_worker_judge_task_dispatch_total`: dispatch attempts from PostgreSQL to Redis Stream, labeled by result.
- `soj_worker_result_consumer_messages_total` and `soj_worker_result_consumer_duration_seconds` measure result processing.
- `soj_worker_reconciliation_total` counts stale attempts handled and reconciliation errors.

## Contest standings

The worker publishes one row per participant in `contest_frozen_standings` and the publication time on `contests` in the same transaction. The cutoff uses submission and judge completion times. The final board uses current participant scores after the contest ends and all judging completes. A new contest rejudge clears `standings_finalized_at` until the next settlement. A requested board that is not ready returns HTTP 503.

## Rejudge Batches

Use the rejudge API instead of mutating submission or task rows directly:

```bash
curl -sS -X POST "$SOJ_API_URL/api/v1/rejudge-batches" \
  -H "Authorization: Bearer $SOJ_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"problem_id":123,"reason":"testcase correction"}'
```

A batch targets practice submissions for one problem or submissions in one ended contest. It pins the current limits and test case set on new attempts. Its progress is aggregated from `judge_attempts.rejudge_batch_id`. Cancellation stops only queued attempts that have never been dispatched. In-flight attempts finish normally.

Correlate `rejudge_batches.id`, `judge_attempts.id`, `submission_id` and `trace_id` for diagnostics.
