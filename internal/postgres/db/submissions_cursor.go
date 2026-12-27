package db

import (
	"context"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

type ListSubmissionsByCursorParams struct {
	ViewerID          int64              `db:"viewer_id" json:"viewer_id"`
	UserID            pgtype.Int8        `db:"user_id" json:"user_id"`
	ProblemID         pgtype.Int8        `db:"problem_id" json:"problem_id"`
	ContestID         pgtype.Int8        `db:"contest_id" json:"contest_id"`
	Status            pgtype.Text        `db:"status" json:"status"`
	BeforeSubmittedAt pgtype.Timestamptz `db:"before_submitted_at" json:"before_submitted_at"`
	BeforeID          int64              `db:"before_id" json:"before_id"`
	Limit             int32              `db:"limit" json:"limit"`
}

// Latest execution and last valid verdict can belong to different attempts.
// A failed, canceled or pending rejudge leaves the effective ID untouched.
const submissionOutcomeStatus = `CASE a.status
    WHEN 0 THEN 'queued'
    WHEN 1 THEN 'running'
    WHEN 2 THEN 'running'
    WHEN 3 THEN CASE a.verdict
        WHEN 1 THEN 'accepted' WHEN 2 THEN 'wrong_answer' WHEN 3 THEN 'compile_error'
        WHEN 4 THEN 'runtime_error' WHEN 5 THEN 'time_limit' WHEN 6 THEN 'memory_limit'
        WHEN 7 THEN 'output_limit' END
    WHEN 4 THEN 'system_error'
    WHEN 5 THEN 'canceled'
END`

const submissionAttempts = `
JOIN LATERAL (
    SELECT id, status, verdict, updated_at FROM judge_attempts
    WHERE submission_id = s.id ORDER BY id DESC LIMIT 1
) a ON true
LEFT JOIN LATERAL (
    SELECT id, finished_at FROM judge_attempts
    WHERE submission_id = s.id AND status = 3 AND verdict IS NOT NULL
    ORDER BY finished_at DESC, id DESC LIMIT 1
) effective ON true`

const submissionSelect = `SELECT s.id, s.user_id, s.problem_id, s.contest_id, s.language_id, s.submitted_at,
       a.id AS latest_id, a.updated_at, effective.id AS effective_id, effective.finished_at, ` + submissionOutcomeStatus + ` AS outcome_status
FROM submissions s` + submissionAttempts

// Mask before filtering or a contestant could infer a hidden verdict by
// comparing result counts. Use the same scoped grants as the contest reader.
func visibleSubmissionStatus(viewer string) string {
	return `CASE WHEN EXISTS (
    SELECT 1 FROM contests c WHERE c.id = s.contest_id
      AND c.freeze_at <= statement_timestamp() AND statement_timestamp() < c.end_at
      AND (s.submitted_at >= c.freeze_at OR effective.finished_at > c.freeze_at)
      AND c.owner_user_id <> ` + viewer + `
      AND NOT EXISTS (
          SELECT 1 FROM role_assignments ra
          JOIN roles r ON r.id = ra.role_id
          JOIN role_permissions rp ON rp.role_id = r.id
          WHERE ra.user_id = ` + viewer + ` AND (
              (r.scope = 1 AND ra.contest_id IS NULL)
              OR (c.deleted_at IS NULL AND r.scope = 2 AND ra.contest_id = c.id)
          )
          HAVING bool_or(r.scope = 1 AND rp.permission_code = 'contest.manage_all')
              OR (bool_or(r.scope = 2 AND rp.permission_code IN ('contest.manage','contest.judge'))
                  AND (bool_or(r.scope = 2 AND rp.permission_code = 'contest.read')
                       OR (c.status = 1 AND (c.visibility = 1 OR EXISTS (
                           SELECT 1 FROM contest_participants cp
                           WHERE cp.contest_id = c.id AND cp.user_id = ` + viewer + `
                       )))))
      )
) THEN 'frozen' ELSE ` + submissionOutcomeStatus + ` END`
}

func submissionFilters(arg ListSubmissionsByCursorParams) cursorQueryBuilder {
	builder := cursorQueryBuilder{}
	if arg.UserID.Valid {
		builder.add("s.user_id = " + builder.bind(arg.UserID.Int64, "::bigint"))
	}
	if arg.ProblemID.Valid {
		builder.add("s.problem_id = " + builder.bind(arg.ProblemID.Int64, "::bigint"))
	}
	if arg.ContestID.Valid {
		builder.add("s.contest_id = " + builder.bind(arg.ContestID.Int64, "::bigint"))
	}
	if arg.Status.Valid {
		status := submissionOutcomeStatus
		if arg.ViewerID > 0 {
			status = visibleSubmissionStatus(builder.bind(arg.ViewerID, "::bigint"))
		}
		builder.add("(" + status + ") = " + builder.bind(arg.Status.String, "::text"))
	}
	return builder
}

const submissionOrder = "s.submitted_at DESC, s.id DESC"

func buildListSubmissionsByCursorQuery(arg ListSubmissionsByCursorParams) (string, []any) {
	builder := submissionFilters(arg)
	beforeArg := builder.bind(arg.BeforeSubmittedAt.Time, "::timestamptz")
	beforeIDArg := builder.bind(arg.BeforeID, "::bigint")
	builder.add("(s.submitted_at, s.id) < (" + beforeArg + ", " + beforeIDArg + ")")
	return builder.finish(submissionSelect, submissionOrder, arg.Limit)
}

type ListSubmissionsByCursorRow struct {
	Submission         CreateSubmissionRow
	LatestAttemptID    int64
	UpdatedAt          pgtype.Timestamptz
	EffectiveAttemptID pgtype.Int8
	JudgedAt           pgtype.Timestamptz
	OutcomeStatus      string
}

func scanSubmission(row pgx.Row) (ListSubmissionsByCursorRow, error) {
	var result ListSubmissionsByCursorRow
	s := &result.Submission
	err := row.Scan(&s.ID, &s.UserID, &s.ProblemID, &s.ContestID, &s.LanguageID, &s.SubmittedAt,
		&result.LatestAttemptID, &result.UpdatedAt, &result.EffectiveAttemptID,
		&result.JudgedAt, &result.OutcomeStatus)
	return result, err
}

func (q *Queries) GetSubmissionByID(ctx context.Context, id int64) (ListSubmissionsByCursorRow, error) {
	return scanSubmission(q.db.QueryRow(ctx, submissionSelect+" WHERE s.id = $1", id))
}

func scanSubmissionRows(rows pgx.Rows) (ListSubmissionsByCursorRow, error) {
	return scanSubmission(rows)
}

func (q *Queries) ListSubmissionsByCursor(ctx context.Context, arg ListSubmissionsByCursorParams) ([]ListSubmissionsByCursorRow, error) {
	query, args := buildListSubmissionsByCursorQuery(arg)
	return listCursorRows(ctx, q, query, args, scanSubmissionRows)
}

// Page-number pagination uses the same predicates as seek pagination. Only a
// status filter needs to inspect attempts when counting matching submissions.
func (q *Queries) ListSubmissionsPage(ctx context.Context, arg ListSubmissionsByCursorParams, offset int32) ([]ListSubmissionsByCursorRow, int64, error) {
	builder := submissionFilters(arg)
	where := ""
	if len(builder.clauses) > 0 {
		where = " WHERE " + strings.Join(builder.clauses, " AND ")
	}
	count := "SELECT count(*) FROM submissions s"
	if arg.Status.Valid {
		count += submissionAttempts
	}
	// The two branches share one PostgreSQL statement snapshot and clock.
	// LEFT JOIN keeps the total even when offset is past the last row.
	page := submissionSelect + where + " ORDER BY " + submissionOrder +
		" LIMIT " + builder.bind(arg.Limit, "") + " OFFSET " + builder.bind(offset, "")
	query := "SELECT totals.n, page.* FROM (" + count + where + ") totals(n)" +
		" LEFT JOIN (" + page + ") page ON true ORDER BY page.submitted_at DESC, page.id DESC"
	rows, err := q.db.Query(ctx, query, builder.args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var total int64
	var items []ListSubmissionsByCursorRow
	for rows.Next() {
		var row ListSubmissionsByCursorRow
		var id, userID, problemID, languageID, latestID pgtype.Int8
		var status pgtype.Text
		s := &row.Submission
		if err := rows.Scan(&total, &id, &userID, &problemID, &s.ContestID, &languageID, &s.SubmittedAt,
			&latestID, &row.UpdatedAt, &row.EffectiveAttemptID, &row.JudgedAt, &status); err != nil {
			return nil, 0, err
		}
		if id.Valid {
			s.ID, s.UserID, s.ProblemID, s.LanguageID = id.Int64, userID.Int64, problemID.Int64, languageID.Int64
			row.LatestAttemptID, row.OutcomeStatus = latestID.Int64, status.String
			items = append(items, row)
		}
	}
	return items, total, rows.Err()
}
