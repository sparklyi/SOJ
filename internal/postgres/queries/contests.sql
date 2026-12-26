-- name: CreateContest :one
INSERT INTO contests (
    owner_user_id, title, description, visibility, invite_code_hash, status, start_at, freeze_at, end_at
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
RETURNING *;

-- name: GetContestByID :one
SELECT * FROM contests WHERE id = $1 AND deleted_at IS NULL;

-- A soft-deleted contest still governs its participants' submission history.
-- Catalog, source authorization, admission and rejudging must use active contests.
-- name: GetContestForResultVisibility :one
SELECT * FROM contests WHERE id = $1;

-- name: LockContestByID :one
SELECT * FROM contests WHERE id = $1 AND deleted_at IS NULL FOR UPDATE;

-- name: UpdateContest :one
UPDATE contests
SET title = $2, description = $3, visibility = $4, invite_code_hash = $5,
    status = $6, start_at = $7, freeze_at = $8, end_at = $9, updated_at = clock_timestamp()
WHERE id = $1 AND deleted_at IS NULL
RETURNING *;

-- name: SoftDeleteContest :one
UPDATE contests SET deleted_at = clock_timestamp(), updated_at = clock_timestamp()
WHERE id = $1 AND deleted_at IS NULL
RETURNING *;

-- name: ListContests :many
SELECT c.*
FROM contests c
WHERE c.deleted_at IS NULL
  AND (sqlc.narg('status')::text IS NULL OR sqlc.narg('status')::text =
       CASE WHEN c.status = 0 THEN 'draft'
            WHEN c.start_at > sqlc.arg('as_of')::timestamptz THEN 'published'
            WHEN c.end_at > sqlc.arg('as_of')::timestamptz THEN 'running'
            ELSE 'ended' END)
  AND (sqlc.narg('visibility')::smallint IS NULL OR c.visibility = sqlc.narg('visibility')::smallint)
  AND (sqlc.narg('keyword')::text IS NULL OR c.title ILIKE '%' || sqlc.narg('keyword')::text || '%')
  AND (sqlc.arg('include_private')::boolean
       OR c.owner_user_id = sqlc.narg('visible_to_user_id')::bigint
       OR c.id = ANY(sqlc.narg('visible_to_contest_ids')::bigint[])
       OR (c.status = 1 AND (c.visibility = 1 OR EXISTS (
           SELECT 1 FROM contest_participants p
           WHERE p.contest_id = c.id AND p.user_id = sqlc.narg('visible_to_user_id')::bigint
       ))))
ORDER BY c.start_at DESC, c.id DESC
LIMIT sqlc.arg('limit') OFFSET sqlc.arg('offset');

-- name: CountContests :one
SELECT count(*)
FROM contests c
WHERE c.deleted_at IS NULL
  AND (sqlc.narg('status')::text IS NULL OR sqlc.narg('status')::text =
       CASE WHEN c.status = 0 THEN 'draft'
            WHEN c.start_at > sqlc.arg('as_of')::timestamptz THEN 'published'
            WHEN c.end_at > sqlc.arg('as_of')::timestamptz THEN 'running'
            ELSE 'ended' END)
  AND (sqlc.narg('visibility')::smallint IS NULL OR c.visibility = sqlc.narg('visibility')::smallint)
  AND (sqlc.narg('keyword')::text IS NULL OR c.title ILIKE '%' || sqlc.narg('keyword')::text || '%')
  AND (sqlc.arg('include_private')::boolean
       OR c.owner_user_id = sqlc.narg('visible_to_user_id')::bigint
       OR c.id = ANY(sqlc.narg('visible_to_contest_ids')::bigint[])
       OR (c.status = 1 AND (c.visibility = 1 OR EXISTS (
           SELECT 1 FROM contest_participants p
           WHERE p.contest_id = c.id AND p.user_id = sqlc.narg('visible_to_user_id')::bigint
       ))));

-- Only a contest's own DELETE RETURNING may supply retained membership.
-- The shared problem lock serializes admission with edits and soft deletion.
-- name: AddContestProblem :execrows
INSERT INTO contest_problems (contest_id, problem_id, label, display_order)
SELECT sqlc.arg('contest_id')::bigint, p.id, sqlc.arg('label')::varchar, sqlc.arg('display_order')::integer
FROM problems p
WHERE p.id = sqlc.arg('problem_id') AND p.deleted_at IS NULL AND p.status = 3
  AND (p.visibility = 1 OR (p.visibility = 2 AND (
      p.owner_user_id = sqlc.arg('actor_user_id') OR sqlc.arg('manage_all_problems')::boolean OR sqlc.arg('retained')::boolean
  )))
FOR SHARE OF p;

-- name: DeleteContestProblems :many
DELETE FROM contest_problems WHERE contest_id = $1 RETURNING problem_id;

-- A later withdrawal must neither expose a title nor change historical standings columns.
-- name: ListContestProblems :many
SELECT cp.contest_id, cp.problem_id, cp.label, cp.display_order, coalesce(p.title, '')::text AS title
FROM contest_problems cp
LEFT JOIN problems p ON p.id = cp.problem_id AND p.deleted_at IS NULL AND p.status = 3 AND p.visibility IN (1, 2)
WHERE cp.contest_id = $1
ORDER BY cp.display_order;

-- name: HasContestProblem :one
SELECT EXISTS (
    SELECT 1 FROM contest_problems cp
    JOIN problems p ON p.id = cp.problem_id
    WHERE cp.contest_id = sqlc.arg('contest_id') AND cp.problem_id = sqlc.arg('problem_id')
      AND p.deleted_at IS NULL AND p.status = 3 AND p.visibility IN (1, 2)
);

-- name: CreateContestParticipant :one
INSERT INTO contest_participants (contest_id, user_id, display_name, registered_at)
VALUES ($1, $2, $3, $4)
RETURNING *;

-- name: DeleteContestParticipant :execrows
DELETE FROM contest_participants WHERE contest_id = $1 AND user_id = $2;

-- name: GetContestParticipant :one
SELECT * FROM contest_participants WHERE contest_id = $1 AND user_id = $2;

-- name: ListContestParticipants :many
SELECT * FROM contest_participants WHERE contest_id = $1;

-- Live continuation pages verify the anchor and its strict predecessors.
-- Split mixed-direction ordering into three index ranges. The uncorrelated
-- EXISTS is evaluated once for this page, never once per returned participant.
-- name: ListScoreboardParticipants :many
SELECT p.* FROM contest_participants p
WHERE p.contest_id = sqlc.arg('contest_id')
  AND (NOT sqlc.arg('validate_anchor')::boolean OR EXISTS (
      SELECT 1 FROM contest_participants a
      WHERE a.contest_id = sqlc.arg('contest_id') AND a.user_id = sqlc.arg('after_user_id')
        AND a.solved_count = sqlc.arg('after_solved_count')
        AND a.penalty_minutes = sqlc.arg('after_penalty_minutes')
        AND a.display_name COLLATE "C" = sqlc.arg('after_display_name')::varchar COLLATE "C"
        AND 1 + (SELECT count(*) FROM contest_participants b
                 WHERE b.contest_id = a.contest_id AND b.solved_count > a.solved_count)
              + (SELECT count(*) FROM contest_participants b
                 WHERE b.contest_id = a.contest_id AND b.solved_count = a.solved_count
                   AND b.penalty_minutes < a.penalty_minutes) = sqlc.arg('last_rank')::integer
        AND (SELECT count(*) FROM contest_participants b
             WHERE b.contest_id = a.contest_id AND b.solved_count = a.solved_count
               AND b.penalty_minutes = a.penalty_minutes
               AND (b.display_name COLLATE "C", b.user_id) < (a.display_name COLLATE "C", a.user_id))
            = sqlc.arg('rows_seen')::integer - sqlc.arg('last_rank')::integer
  ))
  AND (NOT sqlc.arg('has_cursor')::boolean
       OR p.solved_count < sqlc.arg('after_solved_count')
       OR (p.solved_count = sqlc.arg('after_solved_count')
           AND (p.penalty_minutes, p.display_name COLLATE "C", p.user_id)
               > (sqlc.arg('after_penalty_minutes')::integer,
                  sqlc.arg('after_display_name')::varchar COLLATE "C",
                  sqlc.arg('after_user_id')::bigint)))
ORDER BY p.solved_count DESC, p.penalty_minutes, p.display_name COLLATE "C", p.user_id
LIMIT sqlc.arg('limit');

-- Freeze uses its historical cutoff. Live/final reads use PostgreSQL time,
-- the same clock as finished_at, inside the ranking transaction's snapshot.
-- The order within each cell determines the first solve and preceding failures.
-- name: ListContestEffectiveSubmissions :many
SELECT s.id, s.user_id, s.problem_id, s.submitted_at, effective.verdict
FROM submissions s
JOIN LATERAL (
    SELECT a.verdict
    FROM judge_attempts a
    WHERE a.submission_id = s.id AND a.status = 3 AND a.verdict IS NOT NULL
      AND a.finished_at <= coalesce(sqlc.narg('as_of')::timestamptz, statement_timestamp())
    ORDER BY a.finished_at DESC, a.id DESC
    LIMIT 1
) effective ON true
WHERE s.contest_id = sqlc.arg('contest_id')::bigint
  AND s.user_id = ANY(sqlc.arg('user_ids')::bigint[])
  AND s.submitted_at < sqlc.arg('submitted_before')::timestamptz
ORDER BY s.user_id, s.problem_id, s.submitted_at, s.id;

-- name: ListFrozenStandings :many
SELECT f.user_id, f.display_order, f.rank, f.solved_count, f.penalty_minutes,
       f.problem_results, p.display_name
FROM contest_frozen_standings f
JOIN contest_participants p ON p.contest_id = f.contest_id AND p.user_id = f.user_id
WHERE f.contest_id = $1 AND f.display_order > $2
ORDER BY f.display_order
LIMIT $3;

-- Hidden attempts are a page-local overlay. Never select hidden verdicts or source.
-- name: CountHiddenContestSubmissions :many
SELECT s.user_id, s.problem_id, count(*)::integer AS hidden_count
FROM submissions s
WHERE s.contest_id = sqlc.arg('contest_id')::bigint
  AND s.user_id = ANY(sqlc.arg('user_ids')::bigint[])
  AND (s.submitted_at >= sqlc.arg('freeze_at')::timestamptz
       OR NOT EXISTS (
           SELECT 1 FROM judge_attempts a
           WHERE a.submission_id = s.id AND a.finished_at <= sqlc.arg('freeze_at')::timestamptz
       ))
GROUP BY s.user_id, s.problem_id;

-- Avoid letting contests with pending judgments starve others in a bounded batch.
-- name: ListContestsDueForStandings :many
SELECT c.id FROM contests c
WHERE c.deleted_at IS NULL AND c.status = 1 AND (
    (c.freeze_at <= least(sqlc.arg('as_of')::timestamptz, statement_timestamp()) AND c.frozen_standings_published_at IS NULL)
    OR (c.end_at <= least(sqlc.arg('as_of')::timestamptz, statement_timestamp()) AND c.standings_finalized_at IS NULL AND NOT EXISTS (
        SELECT 1 FROM submissions s JOIN judge_attempts a ON a.submission_id = s.id
        WHERE s.contest_id = c.id AND a.finished_at IS NULL
    ))
)
ORDER BY c.freeze_at, c.id
LIMIT sqlc.arg('limit');

-- name: MarkFrozenStandingsPublished :execrows
UPDATE contests SET frozen_standings_published_at = clock_timestamp()
WHERE id = $1 AND freeze_at <= statement_timestamp() AND frozen_standings_published_at IS NULL;

-- Run only after taking the contest lock, shared with rejudge batch creation.
-- name: FinalizeContestStandings :execrows
UPDATE contests c SET standings_finalized_at = clock_timestamp()
WHERE c.id = $1 AND c.end_at <= statement_timestamp() AND c.standings_finalized_at IS NULL AND NOT EXISTS (
    SELECT 1 FROM submissions s JOIN judge_attempts a ON a.submission_id = s.id
    WHERE s.contest_id = c.id AND a.finished_at IS NULL
);

-- name: ListReadableContestIDs :many
SELECT DISTINCT a.contest_id::bigint AS contest_id
FROM role_assignments a
JOIN roles r ON r.id = a.role_id AND r.scope = 2
JOIN role_permissions rp ON rp.role_id = r.id AND rp.permission_code = 'contest.read'
WHERE a.user_id = $1 AND a.contest_id IS NOT NULL
ORDER BY contest_id;

-- name: ListContestRolePermissions :many
SELECT r.code, rp.permission_code
FROM role_assignments a
JOIN roles r ON r.id = a.role_id AND r.scope = 2
LEFT JOIN role_permissions rp ON rp.role_id = r.id
WHERE a.contest_id = $1 AND a.user_id = $2
ORDER BY r.code, rp.permission_code;

-- name: ListContestRoleAssignments :many
SELECT a.id, a.contest_id, a.user_id, r.code, a.granted_by_user_id, a.granted_at, u.username
FROM role_assignments a
JOIN roles r ON r.id = a.role_id AND r.scope = 2
JOIN users u ON u.id = a.user_id
WHERE a.contest_id = $1
ORDER BY a.user_id, r.code;

-- name: LockContestRole :one
SELECT id, scope FROM roles WHERE code = $1 FOR UPDATE;

-- name: AssignContestRole :one
INSERT INTO role_assignments (contest_id, user_id, role_id, granted_by_user_id)
SELECT c.id, u.id, sqlc.arg('role_id')::bigint, sqlc.arg('granted_by_user_id')::bigint
FROM contests c, users u
WHERE c.id = sqlc.arg('contest_id') AND c.deleted_at IS NULL
  AND u.id = sqlc.arg('user_id') AND u.deleted_at IS NULL
FOR SHARE OF c, u
RETURNING *;

-- name: RemoveContestRole :execrows
DELETE FROM role_assignments
WHERE contest_id = $1 AND user_id = $2 AND role_id = $3;

-- name: ListAvailableContestRoles :many
SELECT code, display_name FROM roles WHERE scope = 2 ORDER BY code;

-- Read in a separate statement after acquiring the contest lock. The lock
-- statement itself may have waited across a schedule boundary.
-- name: ContestClock :one
SELECT clock_timestamp()::timestamptz AS observed_at;
