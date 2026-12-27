-- name: CreateProblem :one
INSERT INTO problems (owner_user_id, title, difficulty, visibility, time_limit_ms, memory_limit_kb)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING *;

-- name: GetProblemByID :one
-- Read content, current package and review identity from the same snapshot.
SELECT sqlc.embed(p),
       coalesce(ts.id, 0)::bigint AS current_testcase_set_id,
       coalesce(review.submit_id, 0)::bigint AS pending_review_id
FROM problems p
LEFT JOIN test_case_sets ts ON ts.problem_id = p.id AND ts.is_current
LEFT JOIN LATERAL (
    SELECT CASE WHEN e.action = 1 THEN e.id ELSE 0 END AS submit_id
    FROM problem_review_events e
    WHERE e.problem_id = p.id
    ORDER BY e.created_at DESC, e.id DESC
    LIMIT 1
) review ON p.status = 1
WHERE p.id = $1;

-- name: LockProblemForUpdate :one
SELECT * FROM problems WHERE id = $1 FOR UPDATE;

-- name: ListProblems :many
SELECT p.id, p.owner_user_id, p.title, p.difficulty, p.visibility, p.status,
       p.time_limit_ms, p.memory_limit_kb, p.created_at, p.updated_at, p.deleted_at
FROM problems p
WHERE (sqlc.narg('difficulty')::smallint IS NULL OR p.difficulty = sqlc.narg('difficulty')::smallint)
  AND (sqlc.narg('status')::smallint IS NULL OR p.status = sqlc.narg('status')::smallint)
  AND (sqlc.narg('visibility')::smallint IS NULL OR p.visibility = sqlc.narg('visibility')::smallint)
  AND (sqlc.narg('tag_id')::bigint IS NULL OR EXISTS (
      SELECT 1 FROM problem_tags pt WHERE pt.problem_id = p.id AND pt.tag_id = sqlc.narg('tag_id')::bigint
  ))
  AND (sqlc.narg('keyword')::text IS NULL OR p.title ILIKE '%' || sqlc.narg('keyword')::text || '%')
  AND (sqlc.narg('owner')::text IS NULL OR EXISTS (
      SELECT 1 FROM users u WHERE u.id = p.owner_user_id AND u.username ILIKE '%' || sqlc.narg('owner')::text || '%'
  ))
  AND (sqlc.arg('owner_user_id')::bigint = 0 OR p.owner_user_id = sqlc.arg('owner_user_id')::bigint)
  AND (sqlc.arg('include_all')::boolean OR (p.deleted_at IS NULL AND (
      (p.status = 3 AND p.visibility = 1)
      OR (sqlc.arg('viewer_user_id')::bigint > 0 AND p.owner_user_id = sqlc.arg('viewer_user_id')::bigint)
  )))
ORDER BY p.created_at DESC, p.id DESC
LIMIT sqlc.arg('limit') OFFSET sqlc.arg('offset');

-- name: CountProblems :one
SELECT count(*)::bigint
FROM problems p
WHERE (sqlc.narg('difficulty')::smallint IS NULL OR p.difficulty = sqlc.narg('difficulty')::smallint)
  AND (sqlc.narg('status')::smallint IS NULL OR p.status = sqlc.narg('status')::smallint)
  AND (sqlc.narg('visibility')::smallint IS NULL OR p.visibility = sqlc.narg('visibility')::smallint)
  AND (sqlc.narg('tag_id')::bigint IS NULL OR EXISTS (
      SELECT 1 FROM problem_tags pt WHERE pt.problem_id = p.id AND pt.tag_id = sqlc.narg('tag_id')::bigint
  ))
  AND (sqlc.narg('keyword')::text IS NULL OR p.title ILIKE '%' || sqlc.narg('keyword')::text || '%')
  AND (sqlc.narg('owner')::text IS NULL OR EXISTS (
      SELECT 1 FROM users u WHERE u.id = p.owner_user_id AND u.username ILIKE '%' || sqlc.narg('owner')::text || '%'
  ))
  AND (sqlc.arg('owner_user_id')::bigint = 0 OR p.owner_user_id = sqlc.arg('owner_user_id')::bigint)
  AND (sqlc.arg('include_all')::boolean OR (p.deleted_at IS NULL AND (
      (p.status = 3 AND p.visibility = 1)
      OR (sqlc.arg('viewer_user_id')::bigint > 0 AND p.owner_user_id = sqlc.arg('viewer_user_id')::bigint)
  )));

-- name: UpdateProblem :one
UPDATE problems
SET title = coalesce(sqlc.narg('title'), title),
    difficulty = coalesce(sqlc.narg('difficulty'), difficulty),
    visibility = coalesce(sqlc.narg('visibility'), visibility),
    time_limit_ms = coalesce(sqlc.narg('time_limit_ms'), time_limit_ms),
    memory_limit_kb = coalesce(sqlc.narg('memory_limit_kb'), memory_limit_kb),
    status = sqlc.arg('status'),
    updated_at = clock_timestamp()
WHERE id = sqlc.arg('id') AND deleted_at IS NULL
RETURNING *;

-- name: SaveProblemStatement :one
UPDATE problems
SET content = $2, samples = $3, source = $4, status = $5, updated_at = clock_timestamp()
WHERE id = $1 AND deleted_at IS NULL
RETURNING *;

-- name: SetProblemStatus :one
UPDATE problems
SET status = $2, updated_at = clock_timestamp()
WHERE id = $1 AND deleted_at IS NULL
RETURNING *;

-- name: ArchiveProblem :one
UPDATE problems
SET deleted_at = clock_timestamp(), updated_at = clock_timestamp()
WHERE id = $1 AND deleted_at IS NULL
RETURNING *;

-- name: RestoreProblem :one
UPDATE problems
SET deleted_at = NULL, updated_at = clock_timestamp()
WHERE id = $1 AND deleted_at IS NOT NULL
RETURNING *;

-- name: EnsureProblemTags :exec
-- Insert in a common order. A second statement sees concurrent winners under
-- READ COMMITTED without rewriting their original spelling.
INSERT INTO tags (name)
SELECT n.name FROM unnest(sqlc.arg('names')::text[]) AS n(name)
ORDER BY lower(n.name)
ON CONFLICT (lower(name)) DO NOTHING;

-- name: LinkProblemTags :exec
INSERT INTO problem_tags (problem_id, tag_id)
SELECT sqlc.arg('problem_id'), t.id
FROM tags t
WHERE lower(t.name) IN (
    SELECT lower(n.name) FROM unnest(sqlc.arg('names')::text[]) AS n(name)
);

-- name: ClearProblemTags :exec
DELETE FROM problem_tags WHERE problem_id = $1;

-- name: ListProblemTagsByProblemIDs :many
SELECT pt.problem_id, t.id, t.name
FROM problem_tags pt
JOIN tags t ON t.id = pt.tag_id
WHERE pt.problem_id = ANY(sqlc.arg('problem_ids')::bigint[])
ORDER BY pt.problem_id, t.name, t.id;

-- name: CreateTestcaseSet :one
INSERT INTO test_case_sets (
    problem_id, storage_key, checksum_sha256, size_bytes, case_count, is_current, uploaded_by_user_id
) VALUES ($1, $2, $3, $4, $5, true, $6)
RETURNING *;

-- name: ClearCurrentTestcaseSet :exec
UPDATE test_case_sets SET is_current = false
WHERE problem_id = $1 AND is_current;

-- name: GetCurrentTestcaseSet :one
SELECT * FROM test_case_sets
WHERE problem_id = $1
  AND is_current = true;

-- name: GetProblemStats :one
-- An unfinished or failed rejudge never displaces an effective verdict.
SELECT p.id AS problem_id,
       coalesce(sum(status_counts.count), 0)::bigint AS total_submissions,
       coalesce(sum(status_counts.count) FILTER (WHERE status_counts.status = 'accepted'), 0)::bigint AS accepted_submissions,
       coalesce(jsonb_object_agg(status_counts.status, status_counts.count)
           FILTER (WHERE status_counts.status IS NOT NULL), '{}'::jsonb)::jsonb AS status_counts
FROM problems p
LEFT JOIN (
    SELECT CASE result.verdict
               WHEN 1 THEN 'accepted' WHEN 2 THEN 'wrong_answer'
               WHEN 3 THEN 'compile_error' WHEN 4 THEN 'runtime_error'
               WHEN 5 THEN 'time_limit' WHEN 6 THEN 'memory_limit' WHEN 7 THEN 'output_limit'
               ELSE CASE latest.status
                   WHEN 0 THEN 'queued' WHEN 1 THEN 'running' WHEN 2 THEN 'running'
                   WHEN 5 THEN 'canceled' ELSE 'system_error' END
           END AS status, count(*)::bigint AS count
    FROM submissions s
    LEFT JOIN LATERAL (
        SELECT a.verdict FROM judge_attempts a
        WHERE a.submission_id = s.id AND a.status = 3 AND a.finished_at <= now()
        ORDER BY a.finished_at DESC, a.id DESC LIMIT 1
    ) result ON true
    LEFT JOIN LATERAL (
        SELECT a.status FROM judge_attempts a
        WHERE a.submission_id = s.id ORDER BY a.id DESC LIMIT 1
    ) latest ON result.verdict IS NULL
    WHERE s.problem_id = $1
    GROUP BY 1
) status_counts ON true
WHERE p.id = $1
GROUP BY p.id;

-- name: ListProblemSubmissionCounts :many
-- Batch counts and first publication for the current page only.
SELECT p.id AS problem_id, publication.created_at AS published_at,
       count(s.id)::bigint AS submission_count,
       count(*) FILTER (WHERE result.verdict = 1)::bigint AS accepted_count
FROM problems p
LEFT JOIN LATERAL (
    SELECT e.created_at FROM problem_review_events e
    WHERE e.problem_id = p.id AND e.action = 3
    ORDER BY e.created_at, e.id LIMIT 1
) publication ON true
LEFT JOIN submissions s ON s.problem_id = p.id
LEFT JOIN LATERAL (
    SELECT a.verdict FROM judge_attempts a
    WHERE a.submission_id = s.id AND a.status = 3 AND a.finished_at <= now()
    ORDER BY a.finished_at DESC, a.id DESC LIMIT 1
) result ON true
WHERE p.id = ANY(sqlc.arg('problem_ids')::bigint[])
GROUP BY p.id, publication.created_at;
