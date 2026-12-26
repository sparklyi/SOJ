-- The directory owns the slug and name. Admin changes to limits and enablement
-- survive a resync, including when a removed slug reappears.
-- name: UpsertCatalogLanguage :exec
INSERT INTO languages (slug, name, time_limit_ms, memory_limit_kb)
VALUES ($1, $2, $3, $4)
ON CONFLICT (slug) DO UPDATE SET name = EXCLUDED.name
WHERE languages.name IS DISTINCT FROM EXCLUDED.name;

-- name: DisableLanguagesNotListed :exec
UPDATE languages SET is_enabled = false
WHERE is_enabled AND slug <> ALL(sqlc.arg(slugs)::text[]);

-- name: GetLanguageByID :one
SELECT * FROM languages WHERE id = $1;

-- name: LockSubmissionLanguage :one
SELECT * FROM languages WHERE id = $1 FOR SHARE;

-- name: ListLanguages :many
SELECT * FROM languages
WHERE sqlc.narg('enabled')::boolean IS NULL OR is_enabled = sqlc.narg('enabled')
ORDER BY is_enabled DESC, name, id
LIMIT sqlc.arg('limit') OFFSET sqlc.arg('offset');

-- name: CountLanguages :one
SELECT count(*) FROM languages
WHERE sqlc.narg('enabled')::boolean IS NULL OR is_enabled = sqlc.narg('enabled');

-- name: UpdateLanguageAdminFields :one
UPDATE languages
SET is_enabled = coalesce(sqlc.narg('enabled'), is_enabled),
    time_limit_ms = coalesce(sqlc.narg('time_limit_ms'), time_limit_ms),
    memory_limit_kb = coalesce(sqlc.narg('memory_limit_kb'), memory_limit_kb)
WHERE id = sqlc.arg('id')
RETURNING *;
