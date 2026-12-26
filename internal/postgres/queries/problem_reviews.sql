-- name: CreateProblemReviewEvent :one
-- Use event time after taking the row lock, even if the transaction waited.
INSERT INTO problem_review_events (problem_id, actor_user_id, action, from_status, comment, created_at)
VALUES ($1, $2, $3, $4, $5, clock_timestamp())
RETURNING *;

-- name: ListProblemReviewEvents :many
SELECT * FROM problem_review_events
WHERE problem_id = $1
ORDER BY created_at DESC, id DESC;

-- name: ListProblemsForReview :many
SELECT p.id, p.owner_user_id, p.title, p.difficulty, p.visibility, p.status,
       p.time_limit_ms, p.memory_limit_kb, p.created_at, p.updated_at, p.deleted_at
FROM problems p
WHERE p.status = 1 AND p.deleted_at IS NULL
ORDER BY p.updated_at, p.id
LIMIT $1 OFFSET $2;

-- name: CountProblemsForReview :one
SELECT count(*)::bigint
FROM problems
WHERE status = 1 AND deleted_at IS NULL;
