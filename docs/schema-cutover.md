# Fresh PostgreSQL installation

Use a new PostgreSQL 16 database and an empty Redis namespace with the matching API, worker, judge agent and web client. The [initial migration](../internal/migrations/000001_initial.up.sql) creates 19 business tables with 142 columns and seeds nine system roles. The runner also maintains the infrastructure table `schema_migrations`. It creates no user accounts.

Compose runs the migration once before starting the API and worker. For a direct installation configure the database connection outside Git and run the following from the repository root.

```sh
go run ./cmd/soj-migrate --config deploy/config.yaml up
```

The migrator takes a transaction-scoped advisory lock. Re-running the same migration is safe. An existing schema without this initial migration is rejected. There is no conversion, deletion or data import. Keep the old database separate.

The API synchronizes languages from the configured directory. Register through the API to create a user. An operator with access to the new database can grant the first emergency role after verifying the registered user's numeric ID. The following `psql` transaction prompts for that ID and records the bootstrap action. Do not use it for routine grants.

```sql
\prompt 'Verified user ID: ' user_id
BEGIN;
WITH granted AS (
    INSERT INTO role_assignments (user_id, role_id)
    SELECT u.id, r.id
    FROM users u CROSS JOIN roles r
    WHERE u.id = :'user_id'::bigint AND u.status = 1 AND u.deleted_at IS NULL
      AND r.code = 'root' AND r.scope = 1 AND r.is_system
    ON CONFLICT DO NOTHING
    RETURNING user_id
)
INSERT INTO audit_events (action, object_type, object_id, reason, metadata)
SELECT 'user.role.granted', 1, user_id, 'Initial operator bootstrap',
       jsonb_build_object('role', 'root')
FROM granted;
COMMIT;
```

An insert count of zero means no grant was made. Use the administrator interface for further [role assignments](authz.md). A role change is visible on the next authenticated request.

[业务表与关系](schema-review.zh-CN.md) · [字段清单](schema-fields.zh-CN.md)
