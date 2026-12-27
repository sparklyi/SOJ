# Sundial Online Judge API guide

All application routes use `/api/v1`. The [OpenAPI document](../api/openapi.yaml) lists the request and response schemas for each operation. Send JSON unless the operation calls for a multipart upload. Resource IDs are positive integers. Timestamps use RFC 3339.

## Responses and pagination

Every JSON response has `data`, `error` and `request_id`. The server echoes or generates `X-Request-ID`. A `202` includes the accepted resource. A `204` has an empty body.

For example, `GET /api/v1/stats/site` is public. It counts published, public, undeleted problems, all formal submissions and enabled languages.

```json
{
  "data": {"problems": 12, "submissions": 74, "languages": 3},
  "error": null,
  "request_id": "example-request"
}
```

On failure, use the HTTP status and `error.code`. Some errors also include `error.details`. For example, a malformed list cursor returns `400`.

```json
{
  "data": null,
  "error": {"code": "invalid_cursor", "message": "cursor is invalid"},
  "request_id": "example-request"
}
```

- Numbered lists accept `page` (default 1) and `page_size` (default 20, range 1–100). The response contains `items`, `page`, `page_size` and `total`. Submissions, rejudge batches and language lists cap `page` at 1,000,000.
- Cursor lists accept `page_size` and an optional `cursor`. Start without a cursor. Pass the opaque `next_cursor` back with the same filters until the field is absent. These lists return `items` without totals. Scoreboards paginate `rows`.

## Sign-in and accounts

| Operation | Contract |
| --- | --- |
| `POST /api/v1/auth/register` | Send `email`, `username` and `password`. A new account returns `201`. A duplicate email returns `409 user.email_conflict`. |
| `POST /api/v1/auth/login` | Send `email` and `password`. Success returns `200`. Invalid credentials and inactive accounts return `401 auth.invalid_credentials`. |
| `GET /api/v1/me` | Returns the active account with current global `roles` and `permissions`. |

Registration accepts a trimmed username of 1–64 characters and a password of at least 8 characters and at most 72 UTF-8 bytes. Registration and login put `user`, `access_token` and `expires_in` (seconds) directly in `data`.

Use the access JWT with the `Bearer` scheme in the `Authorization` header. Authentication is stateless. Discard the token locally to sign out and sign in again after expiry. The server resolves account status and global grants on every request. Invalid tokens and inactive accounts are treated as anonymous. Permission checks can return `403`.

## Problems

### Browse the catalog

| Operation | Contract |
| --- | --- |
| `GET /api/v1/problems` | Numbered list of visible problems. |
| `GET /api/v1/problems/cursor` | Same filters, newest first, with cursor pagination. |
| `GET /api/v1/problems/{id}` | Metadata, `tags`, `limits`, `submission_count` and `accepted_count`. |
| `GET /api/v1/problems/{id}/statement` | Current statement with `problem_id` and the problem title. |
| `GET /api/v1/problems/{id}/stats` | `problem_id`, `total_submissions`, `accepted_submissions`, `status_counts` and `acceptance_rate`. The rate is a fraction from 0 to 1, or 0 for no submissions. |

Inside a running contest append `?contest_id=4` to both detail and statement requests. The API checks the same registration or staff permissions, scheduled window and problem list as submission. It returns only published, active public or contest-only problems. Outside the contest omit the parameter to use normal catalog access.

Both lists accept `difficulty`, `visibility`, `status`, `tag_id`, `keyword`, `owner` and `mine`. Use a positive 64-bit `tag_id`. The `keyword` filter matches titles and `owner` matches usernames. Use `mine=true` to restrict results to your own work. It requires `problem.create`, `problem.review` or `problem.manage_all`.

Anonymous readers see public, published problems. Authors can also see their own undeleted problems. Reviewers can read pending problems directly and find them in the review queue. Holders of `problem.manage_all` can see archived problems. Inaccessible detail reads return `404`.

### Create and edit

`POST /api/v1/problems` requires `problem.create` and returns a draft with `201`. Only `title` is required. The defaults are `medium`, `private`, 1,000 ms and 262,144 KiB.

```json
{
  "title": "A+B",
  "difficulty": "easy",
  "visibility": "public",
  "tags": ["中文", "C++"],
  "time_limit_ms": 1000,
  "memory_limit_kb": 262144
}
```

`PATCH /api/v1/problems/{id}` accepts the same fields individually. Difficulty is `easy`, `medium` or `hard`. Visibility is `private`, `public` or `contest_only`. Write tag names as strings, each 1–64 characters after trimming. Case-insensitive duplicates are rejected. Omit `tags` to keep the set or send `[]` to clear it. Responses nest the two limits under `limits` and return tags as objects such as `{"id":7,"name":"C++"}`.

Editing, authoring checks and archiving require ownership with `problem.edit_own` or the global `problem.manage_all` permission.

`POST /api/v1/problems/{id}/statement` replaces the statement and returns `201`. Supply nonblank Markdown `content`. The optional `source` is limited to 255 characters. Omitted `samples` become `[]`. Each sample needs nonblank input and output, with a 64 KiB limit per field.

```json
{
  "content": "## Sum\nRead two integers and print their sum.",
  "samples": [{"input": "1 2", "output": "3", "explanation": "1 + 2 = 3"}],
  "source": "Practice set"
}
```

`POST /api/v1/problems/{id}/testcase-sets` takes a ZIP in the multipart field `archive`. Pair each `.in` with a matching `.ans` or `.out`. Limits are 128 MiB compressed, 129 MiB for the request, 16 MiB per entry, 128 MiB total expanded, 2,048 files and a 200:1 compression ratio per file. An oversized upload returns `413`. Validation failures return `422 testcase.archive_invalid` with `error.details.findings`.

A successful upload returns `201` with `id`, `problem_id`, `case_count`, `size_bytes`, `checksum_sha256`, `is_current`, `uploaded_by_user_id`, `uploaded_at` and optional `warnings`.

### Check and review

`GET /api/v1/problems/{id}/authoring` returns `problem`, `statement`, `testcase_set`, `flow`, `publishable` and `blockers`. Missing statement or package values are `null`. The four steps are `create`, `statement`, `testcase` and `review`. Each step is `done` or `todo`. The first pending step is `flow.current_step`, which becomes an empty string when all are done. `publishable` means the structural requirements are met.

`POST /api/v1/problems/{id}/checks` runs an optional, synchronous check. It returns `200` even when findings include errors. Inspect `summary.valid`. With no current package, `testcase_set_id` is omitted. Findings and upload warnings use `severity`, `code`, `message` and optional `file`. The service does not store the check. A successful check can return this `data` object.

```json
{
  "problem_id": 12,
  "testcase_set_id": 21,
  "summary": {
    "valid": true,
    "case_count": 1,
    "finding_count": 0,
    "error_count": 0,
    "warning_count": 0,
    "info_count": 0,
    "storage_readable": true,
    "zip_readable": true
  },
  "findings": []
}
```

| Operation | Effect |
| --- | --- |
| `POST /api/v1/problems/{id}/review` | A ready `draft` or `changes_requested` problem enters `in_review`. Requires the owner with `problem.submit_review` or a manager. |
| `GET /api/v1/problems/review-queue` | Numbered list for reviewers and managers. |
| `POST /api/v1/problems/{id}/review/decision` | Send `{"decision":"approve"}` to verify the current archive and publish, or `{"decision":"request_changes","comment":"Add a boundary case."}` to return it to the author. |
| `GET /api/v1/problems/{id}/review/events` | Returns `items` newest first. Each event includes `decision`, `from_status` and `to_status`. |
| `DELETE /api/v1/problems/{id}` | Soft-deletes the problem and returns `204`, preserving its review status. |
| `POST /api/v1/problems/{id}/restore` | Requires `problem.manage_all`. Clears `deleted_at` and returns the problem with `200`. |

To decide a review, a reviewer needs both `problem.review` and `problem.publish` and cannot be the author. `problem.manage_all` bypasses those restrictions. Comments are trimmed, limited to 1,000 characters and required for `request_changes`. Approval records the first `published_at`. A failed archive verification returns `422 problem.check_failed`.

Editing metadata invalidates a pending review. Replacing a statement or ZIP returns a pending or published problem to `draft`. A stale decision returns `409 problem.review_invalid_state`. Setting `status` through PATCH returns `409 problem.status_managed_by_review`.

## Languages and self-runs

`GET /api/v1/languages` is a public numbered list of enabled languages. Each entry has `id`, `slug`, `name`, `enabled`, `time_limit_ms` and `memory_limit_kb`. Use the numeric `id` as `language_id`.

Self-runs and formal submissions require sign-in and nonempty `source_code` containing at most 1 MiB of UTF-8 text without NUL. Both endpoints also limit the encoded request size. An unknown language returns `404 submission.language_not_found` and a disabled one returns `409 submission.language_disabled`. Oversized decoded source returns `422 run.source_too_large` or `422 submission.source_too_large`.

`POST /api/v1/runs` executes `source_code` with the selected `language_id` and optional `stdin`. Omit `problem_id` for a playground run. If supplied, the practice problem must be readable by the caller and ready for judging. For example, if language 3 is Go, the following request prints a line.

```json
{"language_id": 3, "source_code": "package main\nimport \"fmt\"\nfunc main() { fmt.Println(42) }"}
```

- A terminal run returns `200`. A queued or running one returns `202` after the short wait (3 seconds by default). Poll `GET /api/v1/runs/{id}` as the owner or with `judge.inspect`. A playground response has `problem_id: null`. The response omits the input and source.
- The default stdin limit is 64 KiB (`422 run.stdin_too_large`). `stdout` and `stderr` share a 1 MiB budget. Compilation diagnostics are capped at 4,096 bytes and error messages at 500 bytes. Output exceeding the execution limit can yield `output_limit`.
- The default per-user limit is two active runs. `429 run.user_limit_exceeded` means the caller has reached that limit. `503` indicates unavailable execution capacity or storage. Results expire 10 minutes after completion by default. Polling does not extend retention. An expired run returns `404 run.not_found`.
- Self-runs do not create submissions or affect standings.

## Formal submissions

`POST /api/v1/submissions` accepts `problem_id`, `language_id`, `source_code` and an optional `contest_id`. It returns `202` with the queued submission. Missing or empty source returns `400 source_required`. A NUL in the source returns `400 invalid_source`. The problem must be published, undeleted and ready for judging. Practice submissions require a public problem, ownership or `problem.manage_all`. Contest submissions require a linked problem, an eligible caller and `start_at <= submitted_at < end_at`.

| Operation | Result |
| --- | --- |
| `GET /api/v1/submissions` | Numbered history filtered by `problem_id`, `contest_id`, `status` and `user_id`. |
| `GET /api/v1/submissions/cursor` | Same filters using cursor pagination. |
| `GET /api/v1/submissions/mine` | The caller's own history. Accepts only `cursor` and `page_size`. |
| `GET /api/v1/submissions/{id}` | Submission detail including visible case results when available. |
| `GET /api/v1/submissions/{id}/source` | Separate source read returning `source_code` and `language_id`. |

Lists are scoped to the caller unless they hold `judge.inspect`. Detail requires ownership or `judge.inspect`. Contest visibility rules also apply. After losing access to a private contest, former staff retain their own submission history under normal freeze rules. This personal access grants no staff privileges.

The submitter, holders of `judge.inspect`, the contest owner and holders of `contest.manage_all` can read source. Scoped `contest.manage` or `contest.judge` also permits source reads when the caller can read that contest. A denied source read returns `403 submission.source_not_allowed`. Lists and detail never include source text.

**Track execution with `status` and use `result.status` for the effective verdict.** The latest attempt may be `queued`, `running`, `system_error`, `canceled` or a verdict. Verdicts are `accepted`, `wrong_answer`, `compile_error`, `runtime_error`, `time_limit`, `memory_limit` and `output_limit`. An unfinished, failed or canceled rejudge leaves the previous valid verdict in effect. The next completed verdict replaces it, even if the verdict is `wrong_answer`.

For example, this list item shows a submission being rejudged. Its previous `accepted` result still counts.

```json
{
  "id": 81,
  "user_id": 5,
  "problem_id": 12,
  "language_id": 3,
  "status": "running",
  "visibility": "visible",
  "time_ms": 18,
  "memory_kb": 2048,
  "submitted_at": "2026-07-05T10:00:00Z",
  "judged_at": "2026-07-05T10:00:02Z",
  "updated_at": "2026-07-05T11:00:00Z",
  "result": {
    "attempt_id": 91,
    "status": "accepted",
    "time_ms": 18,
    "memory_kb": 2048,
    "updated_at": "2026-07-05T10:00:02Z"
  }
}
```

- `result` can include `time_ms`, `memory_kb`, `first_failed_case_index` and `compile_output`. A detail read may include `cases` for that effective attempt. Each case has a one-based `case_index`, `status` and `time_ms`, with optional `memory_kb` and a generated `checker_message`.
- Authorized readers may see `admin_diagnostics` for the latest attempt. It includes `attempt_id` and `status`, with optional `trace_id`, `language_runtime`, `compile_output`, `error_message`, `dispatched_at` and `finished_at`.
- During the freeze window, ordinary readers see `status` and `visibility` both set to `frozen` for submissions made at or after freeze or whose effective verdict arrived after freeze. Those reads omit `judged_at`, usage, `result`, `cases` and diagnostics. Filtering respects the same visibility. This restriction ends at `end_at`.

## Rejudge batches

| Operation | Contract |
| --- | --- |
| `POST /api/v1/rejudge-batches` | Supply a reason and exactly one of `problem_id` or `contest_id`. Returns `202`. An empty selection returns `422 rejudge.no_submissions`. |
| `GET /api/v1/rejudge-batches` | Numbered list filtered by `problem_id`, `contest_id` and `status`. The list and total include only targets the caller can currently rejudge or manage in history. |
| `GET /api/v1/rejudge-batches/{id}` | Returns `batch` and its fixed set of `items`. |
| `POST /api/v1/rejudge-batches/{id}/cancel` | Send `reason`. Returns the batch with `200`. Unsent attempts are canceled. Already dispatched work may finish, even if the delivery receipt was lost. |

Both reasons must contain 1–500 characters after trimming. A problem batch requires `submission.rejudge` and selects eligible terminal practice submissions for a published problem. Contest batches require an ended contest and its owner, `contest.manage_all` or scoped `contest.manage` or `contest.judge`. Starting a contest rejudge makes the final scoreboard unavailable until the results are finalized again. After contest deletion, only its owner or a caller with `contest.manage_all` can read or cancel an existing batch. New batches are blocked.

A batch includes its `id`, target, `requested_by_user_id`, `request_reason`, `requested_at`, `status`, `total_count`, `completed_count`, `failed_count` and `canceled_count`. Cancellation adds `canceled_by_user_id`, `cancel_reason` and `canceled_at`. `finished_at` appears once all attempts finish.

Each item has `attempt_id`, `batch_id`, `submission_id`, `status`, `created_at` and `updated_at`, with optional `dispatched_at` and `finished_at`. Both batch and item states are `queued`, `running`, `completed`, `failed` or `canceled`.

## Contests

### Schedule and problems

Contest lists and detail require sign-in. Published public contests are visible to signed-in users. Participants can see their private published contests. The owner, callers with `contest.manage_all` and readers with scoped `contest.read` also have access to private contests and drafts.

| Operation | Contract |
| --- | --- |
| `GET /api/v1/contests` | Numbered list filtered by `status`, `visibility` and title `keyword`. |
| `GET /api/v1/contests/cursor` | Same filters with cursor pagination, ordered by descending start time and ID. |
| `GET /api/v1/contests/{id}` | Contest details, caller registration and scoped grants. |
| `POST /api/v1/contests` | Requires `contest.create` or `contest.manage_all`. Returns `201`. |
| `PATCH /api/v1/contests/{id}` | Update individual fields. Supplying `problems` replaces the ordered list. |
| `DELETE /api/v1/contests/{id}` | Soft-deletes the contest and returns `204`. |

Create or update with `status` set to `draft` or `published`. Creation defaults to `draft`. Reads and filters use `draft`, `published` (upcoming), `running` or `ended`. Use `public` or `private` visibility. Creating a private contest or switching to private requires `invite_code`. Switching to public clears it.

```json
{
  "title": "Practice round",
  "visibility": "public",
  "status": "published",
  "start_at": "2027-05-08T10:00:00Z",
  "freeze_at": "2027-05-08T11:30:00Z",
  "end_at": "2027-05-08T12:00:00Z",
  "problems": [{"problem_id": 12, "label": "A"}]
}
```

The start must precede the end, with `freeze_at` between them inclusive. Once a published contest starts, its start, publication state and problem list are locked. Shortening a running contest cannot retroactively end it. A later freeze moves to the new end if `freeze_at` is omitted.

Link published public problems or published `contest_only` problems that you own or can administer with `problem.manage_all`. An editor can reorder or relabel existing eligible problems in that contest. Before the start, only the owner, global contest managers and scoped staff can see problem identities and titles. Other viewers receive empty problem lists and no scoreboard cells.

Problem IDs and labels must each be unique. Labels are trimmed and limited to 1–16 characters. A duplicate label returns `409 contest.problem_label_conflict`. The server assigns a one-based `display_order` from the input order. A returned problem can include a title.

```json
{"contest_id": 4, "problem_id": 12, "label": "A", "display_order": 1, "title": "A+B"}
```

Each contest includes `registered`, `current_user_roles` and `current_user_permissions`. Both arrays contain sorted, distinct codes from the caller's assignments in that contest only. They are `[]` without assignments, even for the owner or a global manager. The `problems` field is omitted when empty.

### Registration and contest roles

- `POST /api/v1/contests/{id}/registrations` takes a trimmed `display_name` of 1–64 characters and, for a private contest, `invite_code`. It returns `201` with `contest_id`, `user_id`, `display_name` and `registered_at`.
- `DELETE /api/v1/contests/{id}/registrations` cancels the caller's registration and returns `204`. A missing registration returns `404`. Both changes require a published contest before its start. Outside this window the server returns `409 contest.registration_closed`.
- Registered participants, the owner, global contest managers and staff with scoped `contest.read`, `contest.manage` or `contest.judge` may submit during the contest. Only participants appear in the standings.

The owner, a global contest manager or a caller with scoped `contest.manage` can edit or delete the contest and manage roles.

| Operation | Contract |
| --- | --- |
| `GET /api/v1/contests/{id}/roles` | Returns `items`, `total` and `available_roles`. The catalog lists all contest role codes and display names, including custom roles, without requiring global matrix access. |
| `POST /api/v1/contests/{id}/roles` | Send `user_id`, `role` and `reason`. Returns the assignment with `200`. |
| `DELETE /api/v1/contests/{id}/roles/{role}/users/{user_id}` | Send a JSON body containing `reason`. Returns `204`. |

### Scoreboard

`GET /api/v1/contests/{id}/scoreboard` accepts `view`, `page_size` and `cursor`. Published public contests allow anonymous scoreboard reads. The default view follows the clock.

| View | Availability |
| --- | --- |
| `live` | Default before freeze. From freeze onward, only the owner and authorized managers or judges can request live standings. |
| `frozen` | Default from freeze until end. Counts submissions made strictly before freeze with an effective verdict recorded by the cutoff. |
| `final` | Default after the contest ends. Uses the finalized standings. |

The response includes `contest_id`, `view`, `generated_at`, `problems`, `rows` and optional `next_cursor`. Each row contains `rank`, `user_id`, `display_name`, `solved_count`, `penalty_minutes` and `cells`. A cell's `alias` comes from the problem `label`. Its state is `none`, `attempted`, `accepted` or `frozen`. Hidden attempts are computed per page and reported as `frozen_attempts` when present.

A premature frozen request returns `400`. A premature final request or an unauthorized live request after freeze returns `403 contest.scoreboard_hidden`. If frozen or final standings are pending, retry after `503 contest.scoreboard_not_ready`. A cursor belongs to the contest and view that issued it. A change to the live ranking position, tie rank, view or final publication can invalidate a cursor. On `400 invalid_cursor`, restart without the cursor.

## Administration

Role codes match `^[a-z][a-z0-9_]{0,63}$` and can be custom. Use global roles on user assignments and contest roles on the matching contest. A grant or revocation requires a trimmed `reason` of 1–500 characters, including on DELETE. Assignments contain `id`, `user_id`, `role`, `granted_at` and optional `granted_by_user_id`. Contest assignments add `contest_id` and may include `username`.

| Operation | Permission and contract |
| --- | --- |
| `GET /api/v1/admin/users` | `user.manage`. Numbered list filtered by `status` and `keyword` (email or username). |
| `GET /api/v1/admin/users/cursor` | `user.manage`. Same filters with cursor pagination. |
| `PATCH /api/v1/admin/users/{id}` | `user.manage`. Change `username`, `bio` or `status`. An empty string clears the bio. |
| `POST /api/v1/admin/users/{id}/roles` | `role.grant`. Send `role` and `reason` to receive the global assignment. |
| `DELETE /api/v1/admin/users/{id}/roles/{role}` | `role.revoke`. Send `reason` in the JSON body. Returns `204`. |
| `GET /api/v1/admin/roles` | `role.permission.manage`. Returns the `permissions` catalog and `roles` matrix across both scopes. |
| `PUT /api/v1/admin/roles/{role}/permissions` | `role.permission.manage`. Supply the complete `permissions` array and a `reason` of 1–500 characters. Returns the role with its updated grants. |
| `GET /api/v1/admin/languages` | `system.manage`. Numbered list with optional boolean `enabled` filter. |
| `PATCH /api/v1/admin/languages/{id}` | `system.manage`. Set at least one of `enabled`, `time_limit_ms` and `memory_limit_kb`. Both limits must be positive. |
| `GET /api/v1/admin/audit-events` | `audit.read`. Numbered list filtered by `object_type`, `object_id`, `actor_id` and `action`. |

User states are `active`, `disabled` and `deleted`. Setting a deleted user to `active` restores the saved state. An account previously disabled needs a second update to enable it. Setting a deleted account directly to `disabled` returns `409 user.deleted`.

Both user lists include `available_roles`. Callers with `role.grant` receive global roles as `{code, display_name}` entries, including custom roles. Other callers receive an empty array. Granting roles does not require reading or editing the permission matrix.

The matrix describes each permission with `code`, `scope`, `delegable` and `consumer`. Each role has `id`, `code`, `display_name`, `scope`, `is_system`, `locked` and `permissions`. Replacement accepts delegable codes matching the role's `global` or `contest` scope. Send `[]` to clear all grants. Missing or null permissions return `400`. Any existing non-delegable grant locks the row (`409 role.locked`).

Audit events always identify the target with a string `object_type` and a positive numeric `object_id`. Profile edits and restores use `user.updated` and `user.restored`. A `role.permissions.updated` event includes `metadata.role` and two arrays, `metadata.added` and `metadata.removed`.
