package submission

import (
	"context"
	"errors"
	"slices"
	"time"

	"SOJ/internal/apperror"
	"SOJ/internal/authz"
	"SOJ/internal/postgres/db"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

const (
	publishedContest   = 1
	publicProblem      = 1
	contestOnlyProblem = 2
)

// Lock contest before problem. Read the current test set only after the
// problem lock, in a fresh READ COMMITTED snapshot after any package swap.
func (r *SQLRepository) CreateSubmissionWithAttempt(ctx context.Context, userID int64, input CreateSubmissionInput) (SubmissionRecord, error) {
	var record SubmissionRecord
	err := r.withTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		var contest db.LockSubmissionContestRow
		var err error
		if input.ContestID != nil {
			contest, err = q.LockSubmissionContest(ctx, *input.ContestID)
			if err != nil {
				return mapNotFound(err, "contest.not_found", "contest not found")
			}
		}
		problem, err := q.LockSubmissionProblem(ctx, input.ProblemID)
		if err != nil {
			return mapNotFound(err, "problem.not_ready", "problem is not ready for judge")
		}
		if problem.TimeLimitMs <= 0 || problem.MemoryLimitKb <= 0 {
			return apperror.Conflict("problem.invalid_limits", "problem limits must be positive")
		}
		account, err := lockSubmissionAccount(ctx, q, userID, input.ContestID)
		if err != nil {
			return err
		}
		if input.ContestID == nil {
			if problem.Visibility != publicProblem && problem.OwnerUserID != userID &&
				!slices.Contains(account.Permissions, string(authz.PermissionProblemManageAll)) {
				return apperror.NotFound("problem.not_found", "problem not found")
			}
		} else if err := authorizeContestSubmission(ctx, q, account, problem, contest); err != nil {
			return err
		}
		language, err := q.LockSubmissionLanguage(ctx, input.LanguageID)
		if err != nil {
			return mapNotFound(err, "submission.language_not_found", "language not found")
		}
		if err := requireLanguageEnabled(languageRecord(language)); err != nil {
			return err
		}
		// Do not backdate a submission to the start of a transaction that
		// waited for a lock across the end of the contest.
		now, err := q.SubmissionClock(ctx)
		if err != nil {
			return err
		}
		if input.ContestID != nil {
			if err := validateSubmissionWindow(contest, now.Time); err != nil {
				return err
			}
		}
		row, err := q.CreateSubmission(ctx, db.CreateSubmissionParams{
			UserID: userID, ProblemID: problem.ID, ContestID: int8Ptr(input.ContestID),
			LanguageID: language.ID, SourceCode: string(input.Source), SubmittedAt: now,
		})
		if err != nil {
			return err
		}
		id, err := q.CreateInitialJudgeAttempt(ctx, db.CreateInitialJudgeAttemptParams{
			SubmissionID: row.ID, ProblemID: problem.ID, TimeLimitMs: problem.TimeLimitMs,
			MemoryLimitKb: problem.MemoryLimitKb, SubmittedAt: now,
		})
		if err != nil {
			return mapNotFound(err, "problem.not_ready", "problem has no current test cases")
		}
		record = submissionRecord(db.ListSubmissionsByCursorRow{Submission: row, LatestAttemptID: id, UpdatedAt: now, OutcomeStatus: StatusQueued})
		return nil
	})
	if err != nil {
		return SubmissionRecord{}, err
	}
	return record, nil
}

func lockSubmissionAccount(ctx context.Context, q *db.Queries, userID int64, contestID *int64) (db.LockSubmissionAccountRow, error) {
	account, err := q.LockSubmissionAccount(ctx, db.LockSubmissionAccountParams{UserID: userID, ContestID: int8Ptr(contestID)})
	if errors.Is(err, pgx.ErrNoRows) {
		return account, apperror.Forbidden("submission.account_inactive", "active account required")
	}
	return account, err
}

func managesSubmissionContest(account db.LockSubmissionAccountRow, ownerID int64) bool {
	return account.ID == ownerID || slices.Contains(account.Permissions, string(authz.PermissionContestManageAll)) ||
		slices.Contains(account.Permissions, string(authz.PermissionContestManage))
}

func authorizeContestSubmission(ctx context.Context, q *db.Queries, account db.LockSubmissionAccountRow, problem db.LockSubmissionProblemRow, contest db.LockSubmissionContestRow) error {
	eligibility, err := q.GetContestSubmissionEligibility(ctx, db.GetContestSubmissionEligibilityParams{
		ContestID: contest.ID, UserID: account.ID, ProblemID: problem.ID,
	})
	if err != nil {
		return err
	}
	if !eligibility.Registered && !managesSubmissionContest(account, contest.OwnerUserID) &&
		!slices.Contains(account.Permissions, string(authz.PermissionContestJudge)) &&
		!slices.Contains(account.Permissions, string(authz.PermissionContestRead)) {
		return apperror.Forbidden("contest.registration_required", "contest registration required")
	}
	// A contest link survives withdrawal. Use the visibility of the locked
	// problem even when the submitter owns the problem or manages the contest.
	if !eligibility.HasProblem || (problem.Visibility != publicProblem && problem.Visibility != contestOnlyProblem) {
		return apperror.NotFound("contest.problem_not_found", "problem is not in contest")
	}
	return nil
}

func validateSubmissionWindow(contest db.LockSubmissionContestRow, at time.Time) error {
	if contest.Status != publishedContest || at.Before(contest.StartAt.Time) {
		return apperror.Forbidden("contest.not_started", "contest is not accepting submissions")
	}
	if !at.Before(contest.EndAt.Time) {
		return apperror.Forbidden("contest.ended", "contest has ended")
	}
	return nil
}

func (r *SQLRepository) GetSubmission(ctx context.Context, id int64) (SubmissionRecord, error) {
	row, err := r.q.GetSubmissionByID(ctx, id)
	return submissionRecord(row), mapNotFound(err, "submission.not_found", "submission not found")
}

func (r *SQLRepository) GetAuthorizedSubmissionSource(ctx context.Context, viewerID, id int64) (SubmissionSource, error) {
	row, err := r.q.GetAuthorizedSubmissionSource(ctx, db.GetAuthorizedSubmissionSourceParams{
		ViewerID: viewerID, SubmissionID: id,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return SubmissionSource{}, sourceDenied()
	}
	return SubmissionSource{SourceCode: row.SourceCode, LanguageID: row.LanguageID}, err
}

func submissionQuery(input ListSubmissionsInput) db.ListSubmissionsByCursorParams {
	arg := db.ListSubmissionsByCursorParams{
		UserID: int8Ptr(input.UserID), ProblemID: int8Ptr(input.ProblemID), ContestID: int8Ptr(input.ContestID),
		Status: textPtr(input.Status), ViewerID: input.viewerID, Limit: input.Limit,
	}
	if input.Cursor != nil {
		arg.BeforeID = input.Cursor.ID
		arg.BeforeSubmittedAt = timestamptz(input.Cursor.SubmittedAt)
	}
	return arg
}

func (r *SQLRepository) ListSubmissions(ctx context.Context, input ListSubmissionsInput) ([]SubmissionRecord, int64, error) {
	rows, total, err := r.q.ListSubmissionsPage(ctx, submissionQuery(input), input.Offset)
	return submissionRecords(rows), total, err
}

func (r *SQLRepository) ListSubmissionsByCursor(ctx context.Context, input ListSubmissionsInput) ([]SubmissionRecord, error) {
	rows, err := r.q.ListSubmissionsByCursor(ctx, submissionQuery(input))
	return submissionRecords(rows), err
}

func submissionRecords(rows []db.ListSubmissionsByCursorRow) []SubmissionRecord {
	records := make([]SubmissionRecord, len(rows))
	for i, row := range rows {
		records[i] = submissionRecord(row)
	}
	return records
}

func submissionRecord(row db.ListSubmissionsByCursorRow) SubmissionRecord {
	s := row.Submission
	return SubmissionRecord{
		ID: s.ID, UserID: s.UserID, ProblemID: s.ProblemID, ContestID: int8Value(s.ContestID), LanguageID: s.LanguageID,
		Status: row.OutcomeStatus, LatestAttemptID: row.LatestAttemptID, EffectiveAttemptID: int8Value(row.EffectiveAttemptID),
		SubmittedAt: s.SubmittedAt.Time, JudgedAt: timeValue(row.JudgedAt), UpdatedAt: row.UpdatedAt.Time,
	}
}

func (r *SQLRepository) ListSubmissionSummaries(ctx context.Context, attemptIDs []int64) (map[int64]SubmissionListSummary, error) {
	rows, err := r.q.ListSubmissionOutcomesByAttemptIDs(ctx, attemptIDs)
	if err != nil {
		return nil, err
	}
	summaries := make(map[int64]SubmissionListSummary, len(rows))
	for _, row := range rows {
		attempt := JudgeAttemptRecord{
			ID: row.ID, Status: attemptStatus(row.Status, row.Verdict.Int16),
			TraceID: textValue(row.TraceID), LanguageRuntime: textValue(row.LanguageRuntime),
			CompileOutput: textValue(row.CompileOutput), ErrorMessage: textValue(row.ErrorMessage),
			DispatchedAt: timeValue(row.DispatchedAt), FinishedAt: timeValue(row.FinishedAt), UpdatedAt: row.UpdatedAt.Time,
		}
		summary := SubmissionListSummary{SubmissionID: row.SubmissionID, Attempt: attempt}
		if row.Status == attemptCompleted && row.Verdict.Valid {
			summary.Result = &SubmissionResultRecord{
				AttemptID: row.ID, Status: attempt.Status, UpdatedAt: row.FinishedAt.Time,
				TimeMS:        int4Value(pgtype.Int4{Int32: row.MaxTimeMs, Valid: row.MaxTimeMs >= 0}),
				MemoryKB:      int4Value(pgtype.Int4{Int32: row.MaxMemoryKb, Valid: row.MaxMemoryKb >= 0}),
				CompileOutput: attempt.CompileOutput,
			}
			if row.FirstFailedCaseIndex > 0 {
				summary.Result.FirstFailedCaseIndex = &row.FirstFailedCaseIndex
			}
		}
		summaries[attempt.ID] = summary
	}
	return summaries, nil
}

func (r *SQLRepository) ListJudgeCaseResults(ctx context.Context, attemptID int64) ([]JudgeCaseResultRecord, error) {
	rows, err := r.q.ListJudgeCaseResultsByAttemptID(ctx, attemptID)
	if err != nil {
		return nil, err
	}
	cases := make([]JudgeCaseResultRecord, len(rows))
	for i, row := range rows {
		status := verdictStatus(row.Verdict)
		cases[i] = JudgeCaseResultRecord{
			CaseIndex: row.CaseIndex, Status: status, TimeMS: row.TimeMs, MemoryKB: int4Value(row.MemoryKb),
			CheckerMessage: caseMessage(status),
		}
	}
	return cases, nil
}
