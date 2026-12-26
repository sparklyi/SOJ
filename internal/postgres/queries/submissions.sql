-- Lock the schedule before the problem and read membership after any lock wait.
-- Registration, authoring, rejudging and finalizing also lock the contest.
-- name: LockSubmissionContest :one
SELECT id, owner_user_id, status, start_at, end_at
FROM contests WHERE id = $1 AND deleted_at IS NULL FOR SHARE;

-- name: LockSubmissionProblem :one
SELECT id, owner_user_id, visibility, time_limit_ms, memory_limit_kb
FROM problems
WHERE id = $1 AND deleted_at IS NULL AND status = 3 AND content ~ '[^[:space:]]'
FOR SHARE;

-- The global actor never carries scoped permissions. Resolve only grants in
-- this contest, from the current role matrix, at the point of admission.
-- name: LockSubmissionAccount :one
SELECT u.id, ARRAY(
    SELECT rp.permission_code
    FROM role_assignments ra
    JOIN roles r ON r.id = ra.role_id
    JOIN role_permissions rp ON rp.role_id = r.id
    WHERE ra.user_id = u.id AND (
        (r.scope = 1 AND ra.contest_id IS NULL AND rp.permission_code IN
            ('problem.manage_all', 'submission.rejudge', 'contest.manage_all'))
        OR (r.scope = 2 AND ra.contest_id = sqlc.narg(contest_id)::bigint
            AND EXISTS (SELECT 1 FROM contests c WHERE c.id = ra.contest_id AND c.deleted_at IS NULL)
            AND rp.permission_code IN ('contest.read', 'contest.manage', 'contest.judge'))
    )
)::text[] AS permissions
FROM users u
WHERE u.id = sqlc.arg(user_id) AND u.status = 1 AND u.deleted_at IS NULL
FOR SHARE OF u;

-- name: GetContestSubmissionEligibility :one
SELECT EXISTS (
    SELECT 1 FROM contest_problems cp
    WHERE cp.contest_id = sqlc.arg(contest_id) AND cp.problem_id = sqlc.arg(problem_id)
) AS has_problem, EXISTS (
    SELECT 1 FROM contest_participants p
    WHERE p.contest_id = sqlc.arg(contest_id) AND p.user_id = sqlc.arg(user_id)
) AS registered;

-- name: SubmissionClock :one
SELECT clock_timestamp()::timestamptz AS submitted_at;

-- name: CreateSubmission :one
INSERT INTO submissions (user_id, problem_id, contest_id, language_id, source_code, submitted_at)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING id, user_id, problem_id, contest_id, language_id, submitted_at;

-- Read the current set in a fresh statement after acquiring the problem lock.
-- name: CreateInitialJudgeAttempt :one
INSERT INTO judge_attempts (
    submission_id, problem_id, test_case_set_id, time_limit_ms, memory_limit_kb, created_at, updated_at
)
SELECT sqlc.arg(submission_id), t.problem_id, t.id, sqlc.arg(time_limit_ms), sqlc.arg(memory_limit_kb),
       sqlc.arg(submitted_at)::timestamptz, sqlc.arg(submitted_at)::timestamptz
FROM test_case_sets t
WHERE t.problem_id = sqlc.arg(problem_id) AND t.is_current AND t.case_count > 0
RETURNING id;

-- Source is fetched separately, only for an active account. Recheck grants
-- here so a caller cannot read a source merely by knowing a submission ID.
-- name: GetAuthorizedSubmissionSource :one
SELECT s.source_code, s.language_id
FROM submissions s
JOIN users u ON u.id = sqlc.arg(viewer_id) AND u.status = 1 AND u.deleted_at IS NULL
LEFT JOIN contests c ON c.id = s.contest_id AND c.deleted_at IS NULL
WHERE s.id = sqlc.arg(submission_id) AND (
    s.user_id = u.id OR c.owner_user_id = u.id OR EXISTS (
        SELECT 1 FROM role_assignments ra
        JOIN roles r ON r.id = ra.role_id
        JOIN role_permissions rp ON rp.role_id = r.id
        WHERE ra.user_id = u.id AND (
            (r.scope = 1 AND ra.contest_id IS NULL)
            OR (r.scope = 2 AND ra.contest_id = c.id)
        )
        HAVING bool_or(r.scope = 1 AND (rp.permission_code = 'judge.inspect'
                 OR (c.id IS NOT NULL AND rp.permission_code = 'contest.manage_all')))
            OR (bool_or(r.scope = 2 AND rp.permission_code IN ('contest.manage', 'contest.judge'))
                AND (bool_or(r.scope = 2 AND rp.permission_code = 'contest.read')
                     OR (c.status = 1 AND (c.visibility = 1 OR EXISTS (
                         SELECT 1 FROM contest_participants cp WHERE cp.contest_id = c.id AND cp.user_id = u.id
                     )))))
    )
);

-- Page and detail reads pin attempt IDs before visibility checks. Aggregate
-- only those visible IDs and never select source, stderr or case contents.
-- name: ListSubmissionOutcomesByAttemptIDs :many
SELECT a.id, a.submission_id, a.status, a.verdict, a.language_runtime, a.trace_id,
       a.compile_output, a.error_message, a.dispatched_at, a.finished_at, a.updated_at,
       coalesce(max(t.time_ms), -1)::integer AS max_time_ms,
       coalesce(max(t.memory_kb), -1)::integer AS max_memory_kb,
       coalesce(min(t.case_index) FILTER (WHERE t.verdict <> 1), 0)::integer AS first_failed_case_index
FROM judge_attempts a
LEFT JOIN test_case_results t ON t.judge_attempt_id = a.id
WHERE a.id = ANY(sqlc.arg(attempt_ids)::bigint[])
GROUP BY a.id;

-- name: ListJudgeCaseResultsByAttemptID :many
SELECT * FROM test_case_results WHERE judge_attempt_id = $1 ORDER BY case_index;

-- Claim, change state and fetch the immutable request in one statement. Only
-- the worker dispatch path reads source. The queue publish happens afterwards.
-- name: ClaimPendingJudgeAttempts :many
WITH pending AS (
    SELECT a.id, coalesce(a.retry_at, a.created_at) AS due_at
    FROM judge_attempts a
    WHERE ((a.status = 0 AND coalesce(a.retry_at, a.created_at) <= statement_timestamp())
           OR (a.status = 1 AND a.retry_at <= statement_timestamp()))
      AND NOT EXISTS (
          SELECT 1 FROM rejudge_batches b WHERE b.id = a.rejudge_batch_id AND b.canceled_at IS NOT NULL
      )
    ORDER BY coalesce(a.retry_at, a.created_at), a.id
    LIMIT sqlc.arg('limit')
    FOR UPDATE SKIP LOCKED
), claimed AS (
    UPDATE judge_attempts a
    SET status = 1, retry_at = NULL, updated_at = statement_timestamp()
    FROM pending p
    WHERE a.id = p.id
    RETURNING a.id, a.submission_id, a.retry_count, a.test_case_set_id, a.time_limit_ms,
              a.memory_limit_kb, a.created_at
)
SELECT a.id, a.submission_id, a.retry_count, a.created_at, s.source_code, l.slug,
       l.time_limit_ms AS language_time_ms, l.memory_limit_kb AS language_memory_kb,
       a.test_case_set_id, a.time_limit_ms, a.memory_limit_kb,
       t.checksum_sha256, t.storage_key, t.case_count
FROM claimed a
JOIN pending p ON p.id = a.id
JOIN submissions s ON s.id = a.submission_id
JOIN languages l ON l.id = s.language_id
JOIN test_case_sets t ON t.id = a.test_case_set_id
ORDER BY p.due_at, a.id;

-- name: MarkJudgeAttemptDispatched :execrows
UPDATE judge_attempts
SET status = 2, dispatched_at = coalesce(dispatched_at, statement_timestamp()),
    trace_id = sqlc.arg(trace_id), error_message = NULL, updated_at = statement_timestamp()
WHERE id = sqlc.arg(id) AND status = 1 AND retry_at IS NULL AND retry_count = sqlc.arg(retry_count);

-- A failed XADD response is not proof that no message was delivered. Keep
-- such an attempt dispatching (1) with a retry deadline. Cancellation removes
-- the deadline but still allows a late result. Pre-publish failures are safe
-- to cancel immediately. Lock the batch before its member, as cancellation does.
-- name: RetryJudgeAttemptDispatch :execrows
WITH decision AS (
    SELECT a.id, a.retry_count,
           (b.canceled_at IS NULL AND a.retry_count < sqlc.arg(max_retries)::smallint) AS can_retry,
           CASE
               WHEN sqlc.arg(uncertain)::boolean THEN 1
               WHEN b.canceled_at IS NOT NULL AND a.dispatched_at IS NOT NULL THEN 2
               WHEN b.canceled_at IS NOT NULL THEN 5
               WHEN a.retry_count >= sqlc.arg(max_retries) THEN 4
               ELSE 0
           END AS next_status
    FROM judge_attempts a
    LEFT JOIN LATERAL (
        SELECT rb.canceled_at FROM rejudge_batches rb WHERE rb.id = a.rejudge_batch_id FOR SHARE
    ) b ON true
    WHERE a.id = sqlc.arg(id) AND a.status = 1 AND a.retry_at IS NULL AND a.retry_count = sqlc.arg(retry_count)
    FOR UPDATE OF a
)
UPDATE judge_attempts a
SET status = d.next_status,
    retry_at = CASE WHEN d.can_retry THEN sqlc.arg(retry_at)::timestamptz END,
    finished_at = CASE WHEN d.next_status IN (4, 5) THEN statement_timestamp() END,
    retry_count = d.retry_count + d.can_retry::integer,
    trace_id = sqlc.arg(trace_id), error_message = sqlc.arg(error_message), updated_at = statement_timestamp()
FROM decision d WHERE a.id = d.id;

-- A missing receipt can also mean that the agent is already judging. Apply
-- the larger of the caller's stale budget and 30s compile + 30s setup +
-- every pinned case with 1s startup overhead. Numeric interval comparison
-- avoids both int32 multiplication and overflowing PostgreSQL intervals.
-- name: ResetStaleJudgeAttempts :execrows
WITH stale AS (
    SELECT a.id, a.retry_count,
           CASE
               WHEN b.canceled_at IS NOT NULL AND a.dispatched_at IS NULL THEN 5
               WHEN b.canceled_at IS NOT NULL OR a.retry_count >= sqlc.arg(max_retries)::smallint THEN 4
               ELSE 0
           END AS next_status
    FROM judge_attempts a
    JOIN test_case_sets t ON t.id = a.test_case_set_id
    LEFT JOIN LATERAL (
        SELECT rb.canceled_at FROM rejudge_batches rb WHERE rb.id = a.rejudge_batch_id FOR SHARE
    ) b ON true
    -- Unconfirmed deliveries already scheduled for retry are claimed by the
    -- dispatcher. A delayed worker must not charge for a retry it never sent.
    WHERE a.status IN (1, 2) AND a.retry_at IS NULL
      AND a.updated_at < sqlc.arg(before_time)::timestamptz
      AND extract(epoch FROM (statement_timestamp() - a.updated_at)) * 1000 >=
          60000 + t.case_count::numeric * (a.time_limit_ms::numeric + 1000)
    ORDER BY a.updated_at, a.id
    FOR UPDATE OF a SKIP LOCKED
)
UPDATE judge_attempts a
SET status = stale.next_status,
    retry_at = CASE WHEN stale.next_status = 0 THEN statement_timestamp() END,
    finished_at = CASE WHEN stale.next_status <> 0 THEN statement_timestamp() END,
    retry_count = stale.retry_count + (stale.next_status = 0)::integer,
    error_message = 'judge dispatch or result timed out', updated_at = statement_timestamp()
FROM stale WHERE a.id = stale.id;

-- name: LockJudgeAttemptForResult :one
SELECT a.status, s.contest_id, s.user_id, t.case_count
FROM judge_attempts a
JOIN submissions s ON s.id = a.submission_id
JOIN test_case_sets t ON t.id = a.test_case_set_id
WHERE a.id = $1 FOR UPDATE OF a;

-- name: InsertJudgeCaseResults :exec
INSERT INTO test_case_results (judge_attempt_id, case_index, verdict, time_ms, memory_kb)
SELECT sqlc.arg(attempt_id)::bigint, unnest(sqlc.arg(indices)::integer[]),
       unnest(sqlc.arg(verdicts)::smallint[]), unnest(sqlc.arg(times_ms)::integer[]),
       nullif(unnest(sqlc.arg(memories_kb)::integer[]), 0);

-- The database clock, after lock acquisition, determines the freeze cutoff.
-- name: FinishJudgeAttempt :exec
UPDATE judge_attempts
SET status = sqlc.arg(status), verdict = sqlc.narg(verdict), retry_at = NULL,
    compile_output = sqlc.narg(compile_output), error_message = sqlc.narg(error_message),
    language_runtime = sqlc.narg(language_runtime), trace_id = coalesce(sqlc.narg(trace_id), trace_id),
    finished_at = statement_timestamp(), updated_at = statement_timestamp()
WHERE id = sqlc.arg(id);

-- Synchronize with freeze publication and serialize only the affected user's
-- score writes. A staff submission without a participant row has no score.
-- name: LockSubmissionParticipant :one
SELECT c.start_at
FROM contests c
JOIN contest_participants p ON p.contest_id = c.id
WHERE c.id = sqlc.arg(contest_id) AND p.user_id = sqlc.arg(user_id)
FOR SHARE OF c FOR UPDATE OF p;

-- Every effective verdict before the first acceptance is a penalty. Because
-- each submission has at most one selected verdict, retries cannot add points.
-- name: RecomputeSubmissionScore :exec
WITH outcomes AS (
    SELECT s.problem_id, s.submitted_at, s.id, effective.verdict,
           row_number() OVER (PARTITION BY s.problem_id ORDER BY s.submitted_at, s.id) - 1 AS prior
    FROM submissions s
    JOIN LATERAL (
        SELECT a.verdict FROM judge_attempts a
        WHERE a.submission_id = s.id AND a.status = 3 AND a.verdict IS NOT NULL
        ORDER BY a.finished_at DESC, a.id DESC LIMIT 1
    ) effective ON true
    WHERE s.contest_id = sqlc.arg(contest_id)::bigint AND s.user_id = sqlc.arg(user_id)
), solves AS (
    SELECT DISTINCT ON (problem_id) problem_id,
           floor(extract(epoch FROM (submitted_at - sqlc.arg(start_at)::timestamptz)) / 60)::bigint + 20 * prior AS penalty
    FROM outcomes WHERE verdict = 1 ORDER BY problem_id, submitted_at, id
)
UPDATE contest_participants p
SET solved_count = (SELECT count(*) FROM solves),
    penalty_minutes = (SELECT coalesce(sum(penalty), 0) FROM solves)
WHERE p.contest_id = sqlc.arg(contest_id) AND p.user_id = sqlc.arg(user_id);

-- Rejudge creation and final publication take the same contest lock.
-- name: LockRejudgeContest :one
SELECT id, owner_user_id, status, end_at
FROM contests WHERE id = $1 AND deleted_at IS NULL FOR UPDATE;

-- name: ClearRejudgeStandingsFinalization :exec
UPDATE contests SET standings_finalized_at = NULL
WHERE id = $1 AND standings_finalized_at IS NOT NULL;

-- Serialize overlapping practice batches. A contest batch locks its problems
-- by ID as well, so a concurrent package switch cannot split the snapshot.
-- name: LockRejudgeProblem :one
SELECT id FROM problems WHERE id = $1 AND status = 3 AND deleted_at IS NULL FOR UPDATE;

-- name: LockContestRejudgeProblems :exec
SELECT p.id FROM problems p
JOIN contest_problems cp ON cp.problem_id = p.id
WHERE cp.contest_id = $1 ORDER BY p.id FOR SHARE OF p;

-- name: CreateRejudgeBatch :one
INSERT INTO rejudge_batches (problem_id, contest_id, requested_by_user_id, request_reason, requested_at)
VALUES ($1, $2, $3, $4, $5)
RETURNING id;

-- Reuse the original submission (including source and submission time), but
-- pin the current package and limits. A failed initial attempt can be retried
-- by a rejudge. A still-active one cannot be included.
-- name: CreateRejudgeAttempts :execrows
WITH targets AS (
    SELECT s.id, s.problem_id, t.id AS set_id, p.time_limit_ms, p.memory_limit_kb
    FROM submissions s
    JOIN problems p ON p.id = s.problem_id
    JOIN test_case_sets t ON t.problem_id = p.id AND t.is_current
    WHERE ((s.contest_id IS NULL AND s.problem_id = sqlc.narg(problem_id)::bigint)
           OR s.contest_id = sqlc.narg(contest_id)::bigint)
      AND p.deleted_at IS NULL AND p.status = 3 AND p.content ~ '[^[:space:]]'
      AND p.time_limit_ms > 0 AND p.memory_limit_kb > 0 AND t.case_count > 0
      AND EXISTS (SELECT 1 FROM judge_attempts j WHERE j.submission_id = s.id AND j.finished_at IS NOT NULL)
      AND NOT EXISTS (SELECT 1 FROM judge_attempts j WHERE j.submission_id = s.id AND j.finished_at IS NULL)
    ORDER BY s.id FOR UPDATE OF s
)
INSERT INTO judge_attempts (
    submission_id, problem_id, test_case_set_id, rejudge_batch_id,
    time_limit_ms, memory_limit_kb, created_at, updated_at
)
SELECT id, problem_id, set_id, sqlc.arg(batch_id)::bigint,
       time_limit_ms, memory_limit_kb, statement_timestamp(), statement_timestamp()
FROM targets ORDER BY id;

-- The target is immutable. Authorize before loading a potentially large batch.
-- name: GetRejudgeTarget :one
SELECT problem_id, contest_id FROM rejudge_batches WHERE id = $1;

-- name: LockRejudgeBatch :one
SELECT * FROM rejudge_batches WHERE id = $1 FOR UPDATE;

-- name: CancelRejudgeBatch :execrows
UPDATE rejudge_batches b
SET canceled_by_user_id = sqlc.arg(canceled_by_user_id), cancel_reason = sqlc.arg(cancel_reason),
    canceled_at = statement_timestamp()
WHERE b.id = sqlc.arg(id) AND b.canceled_at IS NULL
  AND EXISTS (SELECT 1 FROM judge_attempts a WHERE a.rejudge_batch_id = b.id AND a.finished_at IS NULL);

-- An unconfirmed dispatch may have reached the agent. Disarm its retry
-- without dropping the result. Previously delivered work can also be queued
-- after a timeout, and must not be published again after cancellation.
-- name: CancelPendingRejudgeAttempts :exec
UPDATE judge_attempts
SET status = CASE WHEN dispatched_at IS NOT NULL THEN 2 WHEN status = 1 THEN 1 ELSE 5 END,
    finished_at = CASE WHEN status = 0 AND dispatched_at IS NULL THEN statement_timestamp() END,
    retry_at = NULL, error_message = NULL, updated_at = statement_timestamp()
WHERE rejudge_batch_id = $1 AND (status = 0 OR (status = 1 AND retry_at IS NOT NULL));

-- name: ListRejudgeBatchItems :many
SELECT id, submission_id, status, created_at, dispatched_at, finished_at, updated_at
FROM judge_attempts WHERE rejudge_batch_id = $1 ORDER BY submission_id;

-- Filter aggregate status before pagination. The same query handles a single
-- batch, including the read-back within the create/cancel transaction.
-- name: ListRejudgeBatches :many
WITH progress AS (
    SELECT b.id, count(*)::integer AS total_count,
           (count(*) FILTER (WHERE a.status = 3))::integer AS completed_count,
           (count(*) FILTER (WHERE a.status = 4))::integer AS failed_count,
           (count(*) FILTER (WHERE a.status = 5))::integer AS canceled_count,
           CASE WHEN bool_and(a.finished_at IS NOT NULL) THEN max(a.finished_at) END AS finished_at,
           (CASE
               WHEN b.canceled_at IS NOT NULL THEN 'canceled'
               WHEN bool_and(a.status = 0 AND a.dispatched_at IS NULL) THEN 'queued'
               WHEN bool_or(a.finished_at IS NULL) THEN 'running'
               WHEN bool_or(a.status = 4) THEN 'failed'
               WHEN bool_or(a.status = 5) THEN 'canceled'
               ELSE 'completed'
           END)::text AS batch_status
    FROM rejudge_batches b
    JOIN judge_attempts a ON a.rejudge_batch_id = b.id
    LEFT JOIN contests c ON c.id = b.contest_id
    WHERE (sqlc.narg(batch_id)::bigint IS NULL OR b.id = sqlc.narg(batch_id))
      AND (sqlc.narg(problem_id)::bigint IS NULL OR b.problem_id = sqlc.narg(problem_id))
      AND (sqlc.narg(contest_id)::bigint IS NULL OR b.contest_id = sqlc.narg(contest_id))
      AND (sqlc.narg(requested_by_user_id)::bigint IS NULL OR b.requested_by_user_id = sqlc.narg(requested_by_user_id))
      -- ID lookups are authorized by the service/transaction. On list reads,
      -- apply the current target grants before aggregation, count and paging.
      AND (sqlc.narg(batch_id)::bigint IS NOT NULL OR EXISTS (
          SELECT 1 FROM users u
          WHERE u.id = sqlc.arg(viewer_id)::bigint AND u.status = 1 AND u.deleted_at IS NULL
            AND (c.owner_user_id = u.id OR EXISTS (
                SELECT 1 FROM role_assignments ra
                JOIN roles r ON r.id = ra.role_id
                JOIN role_permissions rp ON rp.role_id = r.id
                WHERE ra.user_id = u.id AND (
                    (r.scope = 1 AND ra.contest_id IS NULL AND (
                        (b.problem_id IS NOT NULL AND rp.permission_code = 'submission.rejudge')
                        OR (b.contest_id IS NOT NULL AND rp.permission_code = 'contest.manage_all')
                    ))
                    OR (r.scope = 2 AND ra.contest_id = c.id AND c.deleted_at IS NULL
                        AND rp.permission_code IN ('contest.manage', 'contest.judge'))
                )
            ))
      ))
    GROUP BY b.id
)
SELECT sqlc.embed(b), p.total_count, p.completed_count, p.failed_count, p.canceled_count,
       p.finished_at::timestamptz AS finished_at, p.batch_status, count(*) OVER () AS matching_count
FROM progress p JOIN rejudge_batches b ON b.id = p.id
WHERE sqlc.narg(status)::text IS NULL OR p.batch_status = sqlc.narg(status)
ORDER BY b.requested_at DESC, b.id DESC
LIMIT sqlc.arg('limit') OFFSET sqlc.arg('offset');
