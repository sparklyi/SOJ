-- name: CreateUser :one
INSERT INTO users (email, password_hash, username)
VALUES ($1, $2, $3)
RETURNING id, email, username, bio, status, created_at, updated_at, deleted_at;

-- name: GetUserByID :one
SELECT id, email, username, bio, status, created_at, updated_at, deleted_at
FROM users
WHERE id = $1;

-- name: GetUserByEmail :one
SELECT *
FROM users
WHERE lower(email) = lower($1) AND status = 1 AND deleted_at IS NULL;

-- name: ListUsers :many
SELECT id, email, username, bio, status, created_at, updated_at, deleted_at
FROM users
WHERE (sqlc.narg('status')::text IS NULL
       OR (sqlc.narg('status')::text = 'active' AND status = 1 AND deleted_at IS NULL)
       OR (sqlc.narg('status')::text = 'disabled' AND status = 0 AND deleted_at IS NULL)
       OR (sqlc.narg('status')::text = 'deleted' AND deleted_at IS NOT NULL))
  AND (sqlc.narg('keyword')::text IS NULL
       OR email ILIKE '%' || sqlc.narg('keyword')::text || '%'
       OR username ILIKE '%' || sqlc.narg('keyword')::text || '%')
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg('limit') OFFSET sqlc.arg('offset')::bigint;

-- name: CountUsers :one
SELECT count(*)::bigint
FROM users
WHERE (sqlc.narg('status')::text IS NULL
       OR (sqlc.narg('status')::text = 'active' AND status = 1 AND deleted_at IS NULL)
       OR (sqlc.narg('status')::text = 'disabled' AND status = 0 AND deleted_at IS NULL)
       OR (sqlc.narg('status')::text = 'deleted' AND deleted_at IS NOT NULL))
  AND (sqlc.narg('keyword')::text IS NULL
       OR email ILIKE '%' || sqlc.narg('keyword')::text || '%'
       OR username ILIKE '%' || sqlc.narg('keyword')::text || '%');

-- name: LockUserAccount :one
SELECT id, email, username, bio, status, created_at, updated_at, deleted_at
FROM users
WHERE id = $1
FOR NO KEY UPDATE;

-- name: UpdateUserAdminFields :one
UPDATE users
SET username = $2,
    bio = $3,
    status = $4,
    deleted_at = CASE WHEN sqlc.arg('deleted')::boolean THEN coalesce(deleted_at, now()) ELSE NULL END,
    updated_at = now()
WHERE id = $1
RETURNING id, email, username, bio, status, created_at, updated_at, deleted_at;

-- name: ListGlobalUserAccess :many
SELECT u.id, u.status, u.deleted_at, r.code AS role_code, rp.permission_code
FROM users AS u
LEFT JOIN role_assignments AS a ON a.user_id = u.id AND a.contest_id IS NULL
LEFT JOIN roles AS r ON r.id = a.role_id AND r.scope = 1
LEFT JOIN role_permissions AS rp ON rp.role_id = r.id
WHERE u.id = ANY(sqlc.arg('user_ids')::bigint[])
ORDER BY u.id, r.code, rp.permission_code;

-- name: LockUserRoleByCode :one
SELECT * FROM roles WHERE code = $1 FOR UPDATE;

-- name: GrantGlobalRole :one
INSERT INTO role_assignments (user_id, role_id, granted_by_user_id)
VALUES ($1, $2, $3)
RETURNING *;

-- name: RevokeGlobalRole :execrows
DELETE FROM role_assignments
WHERE user_id = $1 AND role_id = $2 AND contest_id IS NULL;

-- name: IsOnlyActiveRoleHolder :one
SELECT count(*) = 1 AND count(*) FILTER (WHERE u.id = sqlc.arg('user_id')) = 1 AS only_holder
FROM role_assignments AS a
JOIN users AS u ON a.user_id = u.id
WHERE a.role_id = sqlc.arg('role_id') AND a.contest_id IS NULL
  AND u.status = 1 AND u.deleted_at IS NULL;

-- name: ListRolesWithPermissions :many
SELECT sqlc.embed(r), rp.permission_code
FROM roles AS r
LEFT JOIN role_permissions AS rp ON rp.role_id = r.id
ORDER BY r.code, rp.permission_code;

-- name: ListRolePermissionCodes :many
SELECT permission_code
FROM role_permissions
WHERE role_id = $1
ORDER BY permission_code;

-- name: ClearRolePermissions :exec
DELETE FROM role_permissions WHERE role_id = $1;

-- name: AddRolePermissions :exec
INSERT INTO role_permissions (role_id, permission_code)
SELECT sqlc.arg('role_id')::bigint, unnest(sqlc.arg('codes')::text[]);
