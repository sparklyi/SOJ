package contest

import (
	"context"
	"errors"
	"time"

	"SOJ/internal/apperror"
	"SOJ/internal/audit"
	"SOJ/internal/auth"
	"SOJ/internal/authz"
	"SOJ/internal/postgres"
	"SOJ/internal/postgres/db"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

type PostgresRepository struct {
	pool *pgxpool.Pool
	contestQueries
}

type contestQueries struct {
	queries *db.Queries
}

type txRepository struct {
	tx pgx.Tx
	contestQueries
}

func NewPostgresRepository(pool *pgxpool.Pool) *PostgresRepository {
	return &PostgresRepository{pool: pool, contestQueries: contestQueries{db.New(pool)}}
}

func (r contestQueries) ContestTime(ctx context.Context) (time.Time, error) {
	clock, err := r.queries.ContestClock(ctx)
	return clock.Time.UTC(), err
}

func (r *PostgresRepository) WithTx(ctx context.Context, fn func(context.Context, contestTransaction) error) error {
	return postgres.WithPoolTx(ctx, r.pool, func(tx pgx.Tx) error {
		return fn(ctx, &txRepository{tx: tx, contestQueries: contestQueries{db.New(tx)}})
	})
}

func (r *txRepository) RecordAudit(ctx context.Context, event audit.Event) error {
	return audit.Insert(ctx, r.tx, event)
}

func (r *txRepository) CreateContest(ctx context.Context, input ContestRecord) (ContestRecord, error) {
	row, err := r.queries.CreateContest(ctx, db.CreateContestParams{
		OwnerUserID:    input.OwnerUserID,
		Title:          input.Title,
		Description:    textPtr(input.Description),
		Visibility:     visibilityCode(input.Visibility),
		InviteCodeHash: textValuePtr(input.InviteCodeHash),
		Status:         statusCode(input.Status),
		StartAt:        timestamptz(input.StartAt),
		FreezeAt:       timestamptz(input.FreezeAt),
		EndAt:          timestamptz(input.EndAt),
	})
	return contestFromDB(row), mapDBErr(err)
}

func (r contestQueries) GetContest(ctx context.Context, id int64) (ContestRecord, error) {
	row, err := r.queries.GetContestByID(ctx, id)
	return contestFromDB(row), mapDBErr(err)
}

func (r *PostgresRepository) GetContestForResultVisibility(ctx context.Context, id int64) (ContestRecord, error) {
	row, err := r.queries.GetContestForResultVisibility(ctx, id)
	return contestFromDB(row), mapDBErr(err)
}

func (r *txRepository) LockContest(ctx context.Context, id int64) (ContestRecord, error) {
	row, err := r.queries.LockContestByID(ctx, id)
	return contestFromDB(row), mapDBErr(err)
}

func (r *PostgresRepository) ListContests(ctx context.Context, filter ListContestFilter) ([]ContestRecord, int64, error) {
	params := db.ListContestsParams{
		Status:              textValuePtr(filter.Status),
		AsOf:                timestamptz(filter.asOf),
		Visibility:          pgtype.Int2{Int16: visibilityCode(filter.Visibility), Valid: filter.Visibility != ""},
		Keyword:             textValuePtr(filter.Keyword),
		IncludePrivate:      filter.IncludePrivate,
		VisibleToUserID:     int8ValuePtr(filter.VisibleToUserID),
		VisibleToContestIds: filter.VisibleToContestIDs,
		Offset:              filter.Offset,
		Limit:               filter.Limit,
	}
	rows, err := r.queries.ListContests(ctx, params)
	if err != nil {
		return nil, 0, mapDBErr(err)
	}
	total, err := r.queries.CountContests(ctx, db.CountContestsParams{
		Status: params.Status, AsOf: params.AsOf, Visibility: params.Visibility, Keyword: params.Keyword,
		IncludePrivate: params.IncludePrivate, VisibleToUserID: params.VisibleToUserID,
		VisibleToContestIds: params.VisibleToContestIds,
	})
	if err != nil {
		return nil, 0, mapDBErr(err)
	}
	return contestsFromDB(rows), total, nil
}

func (r *PostgresRepository) ListContestsByCursor(ctx context.Context, filter ListContestFilter) ([]ContestRecord, error) {
	rows, err := r.queries.ListContestsByCursor(ctx, db.ListContestsByCursorParams{
		AsOf:                timestamptz(filter.asOf),
		Status:              textValuePtr(filter.Status),
		Visibility:          textValuePtr(filter.Visibility),
		Keyword:             textValuePtr(filter.Keyword),
		IncludePrivate:      filter.IncludePrivate,
		VisibleToUserID:     int8ValuePtr(filter.VisibleToUserID),
		VisibleToContestIDs: filter.VisibleToContestIDs,
		BeforeStartAt:       timestamptz(filter.Cursor.StartAt),
		BeforeID:            filter.Cursor.ID,
		Limit:               filter.Limit,
	})
	if err != nil {
		return nil, mapDBErr(err)
	}
	return contestsFromDB(rows), nil
}

func (r *txRepository) UpdateContest(ctx context.Context, input ContestRecord) (ContestRecord, error) {
	row, err := r.queries.UpdateContest(ctx, db.UpdateContestParams{
		ID:             input.ID,
		Title:          input.Title,
		Description:    textPtr(input.Description),
		Visibility:     visibilityCode(input.Visibility),
		InviteCodeHash: textValuePtr(input.InviteCodeHash),
		Status:         statusCode(input.Status),
		StartAt:        timestamptz(input.StartAt),
		FreezeAt:       timestamptz(input.FreezeAt),
		EndAt:          timestamptz(input.EndAt),
	})
	return contestFromDB(row), mapDBErr(err)
}

func (r *txRepository) SoftDeleteContest(ctx context.Context, id int64) (ContestRecord, error) {
	row, err := r.queries.SoftDeleteContest(ctx, id)
	return contestFromDB(row), mapDBErr(err)
}

func (r *txRepository) ReplaceContestProblems(ctx context.Context, actor auth.Actor, contestID int64, problems []ContestProblem) error {
	// The contest is locked. Only membership removed by this replacement can
	// authorize a relabel or reorder by an editor who does not own the problem.
	previous, err := r.queries.DeleteContestProblems(ctx, contestID)
	if err != nil {
		return mapDBErr(err)
	}
	retained := make(map[int64]bool, len(previous))
	for _, id := range previous {
		retained[id] = true
	}
	manageAll := authz.Authorize(authz.NewSubject(actor), authz.PermissionProblemManageAll) == nil
	for _, problem := range problems {
		n, err := r.queries.AddContestProblem(ctx, db.AddContestProblemParams{
			ContestID: contestID, ProblemID: problem.ProblemID, Label: problem.Label, DisplayOrder: problem.DisplayOrder,
			ActorUserID: actor.UserID, ManageAllProblems: manageAll, Retained: retained[problem.ProblemID],
		})
		if err != nil {
			return mapDBErr(err)
		}
		if n != 1 {
			return apperror.NotFound("contest.problem_not_found", "problem not found")
		}
	}
	return nil
}

func (r contestQueries) HasContestProblem(ctx context.Context, contestID, problemID int64) (bool, error) {
	return r.queries.HasContestProblem(ctx, db.HasContestProblemParams{ContestID: contestID, ProblemID: problemID})
}

func (r contestQueries) ListContestProblems(ctx context.Context, contestID int64) ([]ContestProblem, error) {
	rows, err := r.queries.ListContestProblems(ctx, contestID)
	if err != nil {
		return nil, mapDBErr(err)
	}
	out := make([]ContestProblem, 0, len(rows))
	for _, row := range rows {
		out = append(out, ContestProblem(row))
	}
	return out, nil
}

func (r *txRepository) CreateRegistration(ctx context.Context, input ContestRegistration) (ContestRegistration, error) {
	row, err := r.queries.CreateContestParticipant(ctx, db.CreateContestParticipantParams{
		ContestID: input.ContestID, UserID: input.UserID, DisplayName: input.DisplayName, RegisteredAt: timestamptz(input.RegisteredAt),
	})
	return registrationFromDB(row), mapDBErr(err)
}

func (r *txRepository) DeleteRegistration(ctx context.Context, contestID, userID int64) error {
	n, err := r.queries.DeleteContestParticipant(ctx, db.DeleteContestParticipantParams{ContestID: contestID, UserID: userID})
	if err != nil {
		return mapDBErr(err)
	}
	if n == 0 {
		return registrationNotFound()
	}
	return nil
}

func (r contestQueries) GetRegistration(ctx context.Context, contestID, userID int64) (ContestRegistration, error) {
	row, err := r.queries.GetContestParticipant(ctx, db.GetContestParticipantParams{ContestID: contestID, UserID: userID})
	if errors.Is(err, pgx.ErrNoRows) {
		return ContestRegistration{}, registrationNotFound()
	}
	return registrationFromDB(row), mapDBErr(err)
}

func registrationNotFound() error {
	return apperror.NotFound("contest.registration_not_found", "contest registration not found")
}

func visibilityCode(visibility string) int16 {
	if visibility == VisibilityPublic {
		return 1
	}
	return 0
}

func statusCode(status string) int16 {
	if status == StatusPublished {
		return 1
	}
	return 0
}

func contestsFromDB(rows []db.Contest) []ContestRecord {
	out := make([]ContestRecord, 0, len(rows))
	for _, row := range rows {
		out = append(out, contestFromDB(row))
	}
	return out
}

func contestFromDB(row db.Contest) ContestRecord {
	visibility, status := VisibilityPrivate, StatusDraft
	if row.Visibility == 1 {
		visibility = VisibilityPublic
	}
	if row.Status == 1 {
		status = StatusPublished
	}
	return ContestRecord{
		ID: row.ID, OwnerUserID: row.OwnerUserID, Title: row.Title, Description: textFromDB(row.Description),
		Visibility: visibility, Status: status, InviteCodeHash: row.InviteCodeHash.String,
		StartAt: row.StartAt.Time, FreezeAt: row.FreezeAt.Time, EndAt: row.EndAt.Time,
		FrozenStandingsPublishedAt: timeFromDB(row.FrozenStandingsPublishedAt),
		StandingsFinalizedAt:       timeFromDB(row.StandingsFinalizedAt),
		CreatedAt:                  row.CreatedAt.Time, UpdatedAt: row.UpdatedAt.Time, DeletedAt: timeFromDB(row.DeletedAt),
	}
}

func registrationFromDB(row db.ContestParticipant) ContestRegistration {
	return ContestRegistration{
		ContestID: row.ContestID, UserID: row.UserID, DisplayName: row.DisplayName, RegisteredAt: row.RegisteredAt.Time,
		SolvedCount: row.SolvedCount, PenaltyMinutes: row.PenaltyMinutes,
	}
}

func mapDBErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return apperror.NotFound("contest.not_found", "contest not found")
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "23505":
			switch pgErr.ConstraintName {
			case "contest_participants_pkey":
				return apperror.Conflict("contest.registration_exists", "contest registration already exists")
			case "contest_problems_contest_id_label_key":
				return apperror.Conflict("contest.problem_label_conflict", "contest problem label must be unique")
			}
			return apperror.Conflict("contest.conflict", "contest conflict")
		case "23503":
			return apperror.NotFound("contest.reference_not_found", "contest reference not found")
		}
	}
	return err
}

func textPtr(value *string) pgtype.Text {
	if value == nil {
		return pgtype.Text{}
	}
	return pgtype.Text{String: *value, Valid: true}
}

func textValuePtr(value string) pgtype.Text {
	return pgtype.Text{String: value, Valid: value != ""}
}

func textFromDB(value pgtype.Text) *string {
	if !value.Valid {
		return nil
	}
	return &value.String
}

func timestamptz(value time.Time) pgtype.Timestamptz {
	return pgtype.Timestamptz{Time: value.UTC(), Valid: true}
}

func timeFromDB(value pgtype.Timestamptz) *time.Time {
	if !value.Valid {
		return nil
	}
	return &value.Time
}

func int8ValuePtr(value int64) pgtype.Int8 {
	return pgtype.Int8{Int64: value, Valid: value > 0}
}

func int8FromDB(value pgtype.Int8) *int64 {
	if !value.Valid {
		return nil
	}
	return &value.Int64
}
