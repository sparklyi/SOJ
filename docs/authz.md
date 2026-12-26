# Authorization Model

SOJ uses a flat permission directory plus ownership checks. Roles grant
permissions; some gates additionally require that the actor owns the resource.

## Source of truth

`internal/authz/permissions.go` is the single source of truth for

- the permission constants and the ordered directory (`AllPermissions` / `Catalog`),
- the named permission combinations shared with the web client (`Combos`).

Role definitions, scope and grants come from PostgreSQL. The application validates permission codes, scope and delegation when writing assignments or changing the matrix. See [dynamic role permissions](#dynamic-role-permissions).

`SOJ-web` mirrors the same directory in `lib/auth/gates.ts`. The two copies are
not generated from one another; each repository locks its own copy with a test
(`internal/authz/catalog_test.go` and `internal/authz/consumers_test.go`).

`Catalog()` returns a `PermissionSpec` per permission with its `Scope`, whether
it is `Delegable`, and the production `Consumer` that reads it. `Consumer` must
be non-empty; `consumers_test.go` fails the build if any permission constant is
not referenced by a non-test file under `internal/`.

## Roles

| Role | Seeded permissions (`role_permissions`) |
| --- | --- |
| `user` | none |
| `author` | `problem.create`, `problem.edit_own`, `problem.submit_review` |
| `reviewer` | `problem.review`, `problem.publish` |
| `operator` | `submission.rejudge`, `judge.inspect` |
| `contest_staff` | `contest.read` |
| `contest_manager` | `contest.read`, `contest.manage` |
| `contest_judge` | `contest.read`, `contest.judge` |
| `admin`, `root` | 16 explicit global grants, including `contest.manage_all` |

The [initial migration](../internal/migrations/000001_initial.up.sql) seeds nine system roles. The permission directory contains 16 global and three contest-local codes. Adding a code grants it to nobody until an explicit assignment is made. Registration assigns `user`. Removing the last active `root` is blocked. A system role's identity alone confers no permission.

## Ownership axis

Ownership is separate from permissions and cannot be granted by a role:

- a problem owner may edit and submit their own problem (`problem.edit_own`,
  `problem.submit_review`),
- a submission owner may read their own submission and source,
- a run owner may read their own run,
- a contest owner may manage and read their own contest.

`problem.manage_all` bypasses problem ownership; `judge.inspect` bypasses
submission, source, run, and diagnostics ownership.

## Named combinations

`Combos()` exposes the combinations that are shared with the web client. They
are not permission points; each combination is an "any of" set unless its
consumer documents a stricter rule.

| Name | Permissions |
| --- | --- |
| `problem.authoring.access` | `problem.create`, `problem.review`, `problem.manage_all` |
| `problem.review.queue` | `problem.review`, `problem.manage_all` |
| `problem.review.decide` | `problem.review`, `problem.publish`, `problem.manage_all` |

`CanAccessAuthoring` and `CanViewReviewQueue` accept any member of their
combination. `CanDecideReview` is intentionally stricter than its combination:
`problem.manage_all` is a direct allow, an owner is rejected before any
permission check, and everyone else must hold both `problem.review` and
`problem.publish`.

## Exceptions and public capabilities

These surfaces succeed without a permission point and are therefore absent from
the directory:

- `submission.run`: playground runs only require an authenticated actor; see the
  comment on `RunService.CreateRun`.
- public problem reads: `published` + `public` problems are readable by anyone
  (`problem.canReadProblem`).
- public contest reads: published `public` contests are readable by anyone
  (`contest.ContestReader`).
- `GET /languages`: the public language list (`LanguageService.ListPublicLanguages`).

## Rejudge paths

There are two authorized rejudge paths:

- Global problem rejudge: `problem.RBACProblemPolicy.CanRejudge` requires
  `submission.rejudge`, and the problem must be published.
- Contest rejudge: `contest.AuthorizeContestRejudge` requires `contest.judge`,
  or contest ownership / `contest.manage`, and the contest must be ended.

Both paths converge on `submission.RejudgeService`, whose batch list is
restricted to the actor's own batches unless they hold `submission.rejudge`.

## Permission → real gate

This table matches the `Consumer` field of `Catalog()`.

| Permission | Scope | Delegable | Real gate |
| --- | --- | --- | --- |
| `audit.read` | global | no | `audit.Service.ListEvents` |
| `contest.create` | global | yes | `contest.requireContestCreator` |
| `contest.judge` | contest | yes | `contest.AuthorizeContestRejudge` |
| `contest.manage` | contest | yes | `contest.canManageContest` |
| `contest.manage_all` | global | yes | `contest.requireContestCreator` / `canManageAllContests` |
| `contest.read` | contest | yes | `contest.ContestReader` |
| `judge.inspect` | global | yes | `submission.SubmissionReader` (any submission / diagnostics) + `submission.RunService.GetRun` |
| `problem.create` | global | yes | `problem.RBACProblemPolicy.CanCreate` |
| `problem.edit_own` | global | yes | `problem.RBACProblemPolicy.CanEdit` |
| `problem.manage_all` | global | yes | `problem.RBACProblemPolicy` (bypass) + `problem.canReadProblem` |
| `problem.publish` | global | yes | `problem.RBACProblemPolicy.CanDecideReview` |
| `problem.review` | global | yes | `problem.RBACProblemPolicy.CanViewReviewQueue` / `CanDecideReview` / `CanViewReviewEvents` |
| `problem.submit_review` | global | yes | `problem.RBACProblemPolicy.CanSubmitReview` |
| `role.grant` | global | no | `user.Service.GrantRole` |
| `role.permission.manage` | global | no | `user.Service.RolePermissionMatrix` / `ReplaceRolePermissions` |
| `role.revoke` | global | no | `user.Service.RevokeRole` |
| `submission.rejudge` | global | yes | `problem.RBACProblemPolicy.CanRejudge` + `submission.RejudgeService` |
| `system.manage` | global | no | `submission.LanguageService` (language administration) |
| `user.manage` | global | no | `user.Service.ListUsers` / `ListUsersByCursor` / `UpdateUser` |

## Dynamic role permissions

`roles.scope` is 1 for global roles or 2 for contest roles. A row of `role_assignments` links a user and role with an optional contest ID. Global assignments require an empty contest ID. Contest assignments require the target contest. Revocation removes the row and records the action in `audit_events` in the same transaction.

The request middleware validates an access JWT, then resolves the active account and global grants through `users`, `role_assignments`, `roles` and `role_permissions`. Only active, undeleted users authenticate. Changing permissions or disabling an account takes effect on the next request. The application resolves contest grants separately for the selected contest and never promotes them to global access.

### Matrix API

`GET /api/v1/admin/roles` returns the directory and current role assignments to permission codes. `PUT /api/v1/admin/roles/:role/permissions` requires `role.permission.manage` and replaces the full grant set under a lock on the role. An empty array clears grants. A missing array is invalid. A role holding non-delegable grants is locked. The API requires a reason of 1 to 500 characters.

Each real change appends one `role.permissions.updated` event with the numeric role ID and the added and removed permission codes. Repeating a normalized set is a no-op. Retire permission grants before removing a code from the application directory.
