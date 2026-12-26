package problem

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"SOJ/internal/apperror"
	"SOJ/internal/audit"
	"SOJ/internal/postgres"
	"SOJ/internal/postgres/db"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

type PostgresRepository struct {
	pool    *pgxpool.Pool
	queries *db.Queries
}

func NewPostgresRepository(pool *pgxpool.Pool) *PostgresRepository {
	return &PostgresRepository{pool: pool, queries: db.New(pool)}
}

type txRepository struct {
	tx      pgx.Tx
	queries *db.Queries
}

func (r *PostgresRepository) withTx(ctx context.Context, fn func(*txRepository) error) error {
	return postgres.WithPoolTx(ctx, r.pool, func(tx pgx.Tx) error {
		return fn(&txRepository{tx: tx, queries: r.queries.WithTx(tx)})
	})
}

func (r *PostgresRepository) WithProblemAuthoringTx(ctx context.Context, fn func(context.Context, problemAuthoringTx) error) error {
	return r.withTx(ctx, func(tx *txRepository) error { return fn(ctx, tx) })
}

func (r *PostgresRepository) WithProblemReviewTx(ctx context.Context, fn func(context.Context, problemReviewTx) error) error {
	return r.withTx(ctx, func(tx *txRepository) error { return fn(ctx, tx) })
}

func (r *txRepository) RecordAudit(ctx context.Context, event audit.Event) error {
	return audit.Insert(ctx, r.tx, event)
}

func (r *PostgresRepository) GetProblem(ctx context.Context, id int64) (ProblemRecord, error) {
	return getProblem(ctx, r.queries, id)
}

func getProblem(ctx context.Context, q *db.Queries, id int64) (ProblemRecord, error) {
	row, err := q.GetProblemByID(ctx, id)
	p, err := problemFromDB(row.Problem, err)
	if err != nil {
		return ProblemRecord{}, err
	}
	p.CurrentTestcaseSetID = row.CurrentTestcaseSetID
	p.PendingReviewID = row.PendingReviewID
	return p, nil
}

func (r *txRepository) LockProblemForUpdate(ctx context.Context, id int64) (ProblemRecord, error) {
	return problemFromDB(r.queries.LockProblemForUpdate(ctx, id))
}

func (r *txRepository) LockProblemForReview(ctx context.Context, id int64) (ProblemRecord, error) {
	if _, err := r.queries.LockProblemForUpdate(ctx, id); err != nil {
		return ProblemRecord{}, mapDBErr(err)
	}
	// A locking SELECT can wait for another author. A separate statement
	// sees that transaction's committed package switch and review event.
	return getProblem(ctx, r.queries, id)
}

func (r *txRepository) CreateProblem(ctx context.Context, ownerUserID int64, input CreateProblemInput) (ProblemRecord, error) {
	return problemFromDB(r.queries.CreateProblem(ctx, db.CreateProblemParams{
		OwnerUserID:   ownerUserID,
		Title:         input.Title,
		Difficulty:    enumCode(difficulties, input.Difficulty),
		Visibility:    enumCode(visibilities, input.Visibility),
		TimeLimitMs:   input.TimeLimitMS,
		MemoryLimitKb: input.MemoryLimitKB,
	}))
}

func (r *txRepository) UpdateProblem(ctx context.Context, id int64, input UpdateProblemInput, status string) (ProblemRecord, error) {
	params := db.UpdateProblemParams{ID: id, Status: enumCode(problemStatuses, status)}
	if input.Title != nil {
		params.Title = textArg(*input.Title)
	}
	if input.Difficulty != nil {
		params.Difficulty = enumArg(difficulties, *input.Difficulty)
	}
	if input.Visibility != nil {
		params.Visibility = enumArg(visibilities, *input.Visibility)
	}
	if input.TimeLimitMS != nil {
		params.TimeLimitMs = pgtype.Int4{Int32: *input.TimeLimitMS, Valid: true}
	}
	if input.MemoryLimitKB != nil {
		params.MemoryLimitKb = pgtype.Int4{Int32: *input.MemoryLimitKB, Valid: true}
	}
	return problemFromDB(r.queries.UpdateProblem(ctx, params))
}

func (r *txRepository) SetProblemStatus(ctx context.Context, id int64, status string) (ProblemRecord, error) {
	return problemFromDB(r.queries.SetProblemStatus(ctx, db.SetProblemStatusParams{ID: id, Status: enumCode(problemStatuses, status)}))
}

func (r *txRepository) ArchiveProblem(ctx context.Context, id int64) (ProblemRecord, error) {
	return problemFromDB(r.queries.ArchiveProblem(ctx, id))
}

func (r *txRepository) RestoreProblem(ctx context.Context, id int64) (ProblemRecord, error) {
	return problemFromDB(r.queries.RestoreProblem(ctx, id))
}

func (r *txRepository) SaveProblemStatement(ctx context.Context, id int64, input CreateStatementInput, status string) (Statement, error) {
	samples, err := json.Marshal(input.Samples)
	if err != nil {
		return Statement{}, err
	}
	row, err := r.queries.SaveProblemStatement(ctx, db.SaveProblemStatementParams{
		ID: id, Content: pgtype.Text{String: input.Content, Valid: true}, Samples: samples,
		Source: textArg(input.Source), Status: enumCode(problemStatuses, status),
	})
	if err != nil {
		return Statement{}, mapDBErr(err)
	}
	return Statement{ProblemID: row.ID, Title: row.Title, CreateStatementInput: input}, nil
}

func (r *txRepository) ReplaceProblemTags(ctx context.Context, id int64, names []string) error {
	if err := r.queries.ClearProblemTags(ctx, id); err != nil {
		return err
	}
	if len(names) == 0 {
		return nil
	}
	if err := r.queries.EnsureProblemTags(ctx, names); err != nil {
		return err
	}
	return r.queries.LinkProblemTags(ctx, db.LinkProblemTagsParams{ProblemID: id, Names: names})
}

func (r *txRepository) ClearCurrentTestcaseSet(ctx context.Context, id int64) error {
	return r.queries.ClearCurrentTestcaseSet(ctx, id)
}

func (r *txRepository) CreateTestcaseSet(ctx context.Context, set TestcaseSetRecord) (TestcaseSetRecord, error) {
	return testcaseSetFromDB(r.queries.CreateTestcaseSet(ctx, db.CreateTestcaseSetParams{
		ProblemID: set.ProblemID, StorageKey: set.StorageKey, ChecksumSha256: set.ChecksumSHA256,
		SizeBytes: set.SizeBytes, CaseCount: set.CaseCount, UploadedByUserID: set.UploadedByUserID,
	}))
}

func (r *PostgresRepository) GetCurrentTestcaseSet(ctx context.Context, id int64) (TestcaseSetRecord, error) {
	return testcaseSetFromDB(r.queries.GetCurrentTestcaseSet(ctx, id))
}

func (r *txRepository) GetCurrentTestcaseSet(ctx context.Context, id int64) (TestcaseSetRecord, error) {
	return testcaseSetFromDB(r.queries.GetCurrentTestcaseSet(ctx, id))
}

func testcaseSetFromDB(row db.TestCaseSet, err error) (TestcaseSetRecord, error) {
	if errors.Is(err, pgx.ErrNoRows) {
		return TestcaseSetRecord{}, apperror.NotFound("testcase.not_found", "testcase set not found")
	}
	if err != nil {
		return TestcaseSetRecord{}, err
	}
	return TestcaseSetRecord{
		StorageKey: row.StorageKey,
		TestcaseSetResponse: TestcaseSetResponse{
			ID: row.ID, ProblemID: row.ProblemID, CaseCount: row.CaseCount, SizeBytes: row.SizeBytes,
			ChecksumSHA256: row.ChecksumSha256, IsCurrent: row.IsCurrent,
			UploadedByUserID: row.UploadedByUserID, UploadedAt: row.UploadedAt.Time,
		},
	}, nil
}

func (r *txRepository) CreateProblemReviewEvent(ctx context.Context, event ProblemReviewEvent) error {
	_, err := r.queries.CreateProblemReviewEvent(ctx, db.CreateProblemReviewEventParams{
		ProblemID: event.ProblemID, ActorUserID: event.ActorUserID,
		Action: enumCode(reviewActions, event.Decision), FromStatus: enumCode(problemStatuses, event.FromStatus),
		Comment: textArg(event.Comment),
	})
	return err
}

func (r *PostgresRepository) ListProblemReviewEvents(ctx context.Context, id int64) ([]ProblemReviewEvent, error) {
	rows, err := r.queries.ListProblemReviewEvents(ctx, id)
	if err != nil {
		return nil, err
	}
	events := make([]ProblemReviewEvent, 0, len(rows))
	for _, row := range rows {
		action := enumName(reviewActions, row.Action)
		from := enumName(problemStatuses, row.FromStatus)
		to := reviewTarget(action)
		if from == "" || to == "" {
			return nil, fmt.Errorf("invalid problem review event %d", row.ID)
		}
		events = append(events, ProblemReviewEvent{
			ID: row.ID, ProblemID: row.ProblemID, ActorUserID: row.ActorUserID,
			FromStatus: from, ToStatus: to, Decision: action, Comment: row.Comment.String, CreatedAt: row.CreatedAt.Time,
		})
	}
	return events, nil
}

func problemFilters(f ListProblemsFilter) db.CountProblemsParams {
	return db.CountProblemsParams{
		Difficulty: enumArg(difficulties, f.Difficulty), Status: enumArg(problemStatuses, f.Status),
		Visibility: enumArg(visibilities, f.Visibility), TagID: pgtype.Int8{Int64: f.TagID, Valid: f.TagID > 0},
		Keyword: textArg(f.Keyword), Owner: textArg(f.Owner), OwnerUserID: f.OwnerUserID,
		ViewerUserID: f.ViewerUserID, IncludeAll: f.IncludeAll,
	}
}

func (r *PostgresRepository) CountProblems(ctx context.Context, f ListProblemsFilter) (int64, error) {
	return r.queries.CountProblems(ctx, problemFilters(f))
}

func (r *PostgresRepository) ListProblems(ctx context.Context, f ListProblemsFilter) ([]ProblemRecord, error) {
	a := problemFilters(f)
	return problemSummaries(r.queries.ListProblems(ctx, db.ListProblemsParams{
		Difficulty: a.Difficulty, Status: a.Status, Visibility: a.Visibility, TagID: a.TagID,
		Keyword: a.Keyword, Owner: a.Owner, OwnerUserID: a.OwnerUserID, IncludeAll: a.IncludeAll, ViewerUserID: a.ViewerUserID,
		Limit: f.Limit, Offset: f.Offset,
	}))
}

func (r *PostgresRepository) ListProblemsByCursor(ctx context.Context, f ListProblemsFilter) ([]ProblemRecord, error) {
	a := problemFilters(f)
	return problemSummaries(r.queries.ListProblemsByCursor(ctx, db.ListProblemsByCursorParams{
		Difficulty: a.Difficulty, Status: a.Status, Visibility: a.Visibility, TagID: a.TagID,
		Keyword: a.Keyword, Owner: a.Owner, OwnerUserID: a.OwnerUserID, IncludeAll: a.IncludeAll, ViewerUserID: a.ViewerUserID,
		BeforeCreatedAt: pgtype.Timestamptz{Time: f.Cursor.CreatedAt.UTC(), Valid: true}, BeforeID: f.Cursor.ID, Limit: f.Limit,
	}))
}

func (r *PostgresRepository) ListProblemsForReview(ctx context.Context, f ProblemReviewQueueFilter) ([]ProblemRecord, int64, error) {
	rows, err := r.queries.ListProblemsForReview(ctx, db.ListProblemsForReviewParams{Limit: f.PageSize, Offset: (f.Page - 1) * f.PageSize})
	if err != nil {
		return nil, 0, err
	}
	items := make([]ProblemRecord, 0, len(rows))
	for _, row := range rows {
		p, err := problemSummary(db.ListProblemsRow(row))
		if err != nil {
			return nil, 0, err
		}
		items = append(items, p)
	}
	total, err := r.queries.CountProblemsForReview(ctx)
	return items, total, err
}

func problemSummaries(rows []db.ListProblemsRow, err error) ([]ProblemRecord, error) {
	if err != nil {
		return nil, err
	}
	items := make([]ProblemRecord, 0, len(rows))
	for _, row := range rows {
		p, err := problemSummary(row)
		if err != nil {
			return nil, err
		}
		items = append(items, p)
	}
	return items, nil
}

func problemSummary(row db.ListProblemsRow) (ProblemRecord, error) {
	p := ProblemRecord{
		ID: row.ID, OwnerUserID: row.OwnerUserID, Title: row.Title,
		Difficulty: enumName(difficulties, row.Difficulty), Visibility: enumName(visibilities, row.Visibility),
		Status: enumName(problemStatuses, row.Status), TimeLimitMS: row.TimeLimitMs, MemoryLimitKB: row.MemoryLimitKb,
		CreatedAt: row.CreatedAt.Time, UpdatedAt: row.UpdatedAt.Time, DeletedAt: row.DeletedAt.Time,
	}
	if p.Difficulty == "" || p.Visibility == "" || p.Status == "" {
		return ProblemRecord{}, fmt.Errorf("invalid problem enum for problem %d", row.ID)
	}
	return p, nil
}

func problemFromDB(row db.Problem, err error) (ProblemRecord, error) {
	if err != nil {
		return ProblemRecord{}, mapDBErr(err)
	}
	p, err := problemSummary(db.ListProblemsRow{
		ID: row.ID, OwnerUserID: row.OwnerUserID, Title: row.Title, Difficulty: row.Difficulty,
		Visibility: row.Visibility, Status: row.Status, TimeLimitMs: row.TimeLimitMs, MemoryLimitKb: row.MemoryLimitKb,
		CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt, DeletedAt: row.DeletedAt,
	})
	if err != nil {
		return ProblemRecord{}, err
	}
	if row.Content.Valid {
		var samples []SampleInput
		if err := json.Unmarshal(row.Samples, &samples); err != nil || samples == nil {
			return ProblemRecord{}, apperror.Unprocessable("statement.samples_invalid", "samples must be an array of input and output pairs")
		}
		p.Statement = &Statement{ProblemID: p.ID, Title: p.Title, CreateStatementInput: CreateStatementInput{
			Content: row.Content.String, Source: row.Source.String, Samples: samples,
		}}
	}
	return p, nil
}

func (r *PostgresRepository) GetProblemStats(ctx context.Context, problemID int64) (ProblemStats, error) {
	row, err := r.queries.GetProblemStats(ctx, problemID)
	if err != nil {
		return ProblemStats{}, mapDBErr(err)
	}
	stats := ProblemStats{
		ProblemID: row.ProblemID, TotalSubmissions: row.TotalSubmissions, AcceptedSubmissions: row.AcceptedSubmissions,
	}
	if err := json.Unmarshal(row.StatusCounts, &stats.StatusCounts); err != nil {
		return ProblemStats{}, err
	}
	return stats, nil
}

func (r *PostgresRepository) ListProblemSubmissionCounts(ctx context.Context, ids []int64) (map[int64]ProblemSubmissionCounts, error) {
	rows, err := r.queries.ListProblemSubmissionCounts(ctx, ids)
	if err != nil {
		return nil, err
	}
	counts := make(map[int64]ProblemSubmissionCounts, len(rows))
	for _, row := range rows {
		counts[row.ProblemID] = ProblemSubmissionCounts{
			ProblemID: row.ProblemID, PublishedAt: row.PublishedAt.Time,
			SubmissionCount: row.SubmissionCount, AcceptedCount: row.AcceptedCount,
		}
	}
	return counts, nil
}

func (r *PostgresRepository) ListProblemTagsByProblemIDs(ctx context.Context, ids []int64) (map[int64][]Tag, error) {
	rows, err := r.queries.ListProblemTagsByProblemIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	grouped := make(map[int64][]Tag, len(ids))
	for _, row := range rows {
		grouped[row.ProblemID] = append(grouped[row.ProblemID], Tag{ID: row.ID, Name: row.Name})
	}
	return grouped, nil
}

func enumCode(names []string, value string) int16 {
	return int16(slices.Index(names, value))
}

func enumArg(names []string, value string) pgtype.Int2 {
	return pgtype.Int2{Int16: enumCode(names, value), Valid: value != ""}
}

func enumName(names []string, code int16) string {
	if code < 0 || int(code) >= len(names) {
		return ""
	}
	return names[code]
}

func textArg(value string) pgtype.Text {
	value = strings.TrimSpace(value)
	return pgtype.Text{String: value, Valid: value != ""}
}

func mapDBErr(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return problemNotFound()
	}
	return err
}
