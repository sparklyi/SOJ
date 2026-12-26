package submission

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"SOJ/internal/apperror"
	"SOJ/internal/audit"
	"SOJ/internal/language"
	"SOJ/internal/postgres"
	"SOJ/internal/postgres/db"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// SubmissionRecord is the source-free projection used for metadata and access
// control. Status describes the latest execution, JudgedAt the effective one.
type SubmissionRecord struct {
	ID                 int64
	UserID             int64
	ProblemID          int64
	ContestID          *int64
	LanguageID         int64
	Status             string
	LatestAttemptID    int64
	EffectiveAttemptID *int64
	SubmittedAt        time.Time
	JudgedAt           *time.Time
	UpdatedAt          time.Time
}

type LanguageRecord struct {
	ID        int64
	Slug      string
	Name      string
	TimeLimit time.Duration
	MemoryKB  int64
	Enabled   bool
}

type JudgeAttemptRecord struct {
	ID              int64      `json:"attempt_id"`
	Status          string     `json:"status"`
	LanguageRuntime *string    `json:"language_runtime,omitempty"`
	TraceID         *string    `json:"trace_id,omitempty"`
	CompileOutput   *string    `json:"compile_output,omitempty"`
	ErrorMessage    *string    `json:"error_message,omitempty"`
	DispatchedAt    *time.Time `json:"dispatched_at,omitempty"`
	FinishedAt      *time.Time `json:"finished_at,omitempty"`
	UpdatedAt       time.Time  `json:"-"`
}

type JudgeCaseResultRecord struct {
	CaseIndex      int32  `json:"case_index"`
	Status         string `json:"status"`
	TimeMS         int32  `json:"time_ms"`
	MemoryKB       *int32 `json:"memory_kb,omitempty"`
	CheckerMessage string `json:"checker_message,omitempty"`
}

type SubmissionResultRecord struct {
	AttemptID            int64     `json:"attempt_id"`
	Status               string    `json:"status"`
	TimeMS               *int32    `json:"time_ms,omitempty"`
	MemoryKB             *int32    `json:"memory_kb,omitempty"`
	FirstFailedCaseIndex *int32    `json:"first_failed_case_index,omitempty"`
	CompileOutput        *string   `json:"compile_output,omitempty"`
	UpdatedAt            time.Time `json:"updated_at"`
}

type ListSubmissionsInput struct {
	UserID    *int64
	ProblemID *int64
	ContestID *int64
	Status    *string
	Offset    int32
	Limit     int32
	Cursor    *SubmissionCursor
	viewerID  int64
}

type SubmissionCursor struct {
	SubmittedAt time.Time
	ID          int64
}

type SubmissionListSummary struct {
	SubmissionID int64
	Result       *SubmissionResultRecord
	Attempt      JudgeAttemptRecord
}

type SQLRepository struct {
	q        *db.Queries
	txRunner postgres.TxRunner
}

func NewSQLRepositoryWithTxRunner(q *db.Queries, txRunner postgres.TxRunner) *SQLRepository {
	return &SQLRepository{q: q, txRunner: txRunner}
}

func (r *SQLRepository) withTx(ctx context.Context, fn func(*db.Queries, pgx.Tx) error) error {
	if r.txRunner == nil {
		return errors.New("submission: transaction runner is required")
	}
	return postgres.WithTx(ctx, r.txRunner, func(tx pgx.Tx) error {
		return fn(r.q.WithTx(tx), tx)
	})
}

// Reads that assemble one response across multiple statements must observe
// the same committed attempts, grants and catalog entries throughout.
func (r *SQLRepository) withReadSnapshot(ctx context.Context, fn func(*db.Queries) error) error {
	if r.txRunner == nil {
		return errors.New("submission: transaction runner is required")
	}
	opts := pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
	return pgx.BeginTxFunc(ctx, r.txRunner, opts, func(tx pgx.Tx) error {
		return fn(r.q.WithTx(tx))
	})
}

func (r *SQLRepository) GetLanguage(ctx context.Context, id int64) (LanguageRecord, error) {
	row, err := r.q.GetLanguageByID(ctx, id)
	return languageRecord(row), mapNotFound(err, "submission.language_not_found", "language not found")
}

func (r *SQLRepository) ListLanguages(ctx context.Context, arg ListLanguagesInput) ([]LanguageRecord, int64, error) {
	params := db.ListLanguagesParams{Enabled: boolPtr(arg.Enabled), Offset: arg.Offset, Limit: arg.Limit}
	var rows []db.Language
	var total int64
	err := r.withReadSnapshot(ctx, func(q *db.Queries) error {
		var err error
		rows, err = q.ListLanguages(ctx, params)
		if err != nil {
			return err
		}
		total, err = q.CountLanguages(ctx, params.Enabled)
		return err
	})
	if err != nil {
		return nil, 0, err
	}
	out := make([]LanguageRecord, 0, len(rows))
	for _, row := range rows {
		out = append(out, languageRecord(row))
	}
	return out, total, nil
}

var catalogSlug = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// ReconcileLanguages imports the catalog atomically. Only a new slug receives
// the directory's initial limits. Administrators own subsequent changes.
func (r *SQLRepository) ReconcileLanguages(ctx context.Context, profiles []language.Profile) error {
	slugs := make([]string, len(profiles))
	for i, profile := range profiles {
		if !catalogSlug.MatchString(profile.Slug) || strings.TrimSpace(profile.Name) == "" ||
			!validText(profile.Name, 64) || profile.TimeLimitMS <= 0 || profile.TimeLimitMS > math.MaxInt32 ||
			profile.MemoryLimitKB <= 0 || profile.MemoryLimitKB > math.MaxInt32 {
			return fmt.Errorf("invalid language catalog entry at index %d", i)
		}
		slugs[i] = profile.Slug
	}
	return r.withTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		for _, profile := range profiles {
			if err := q.UpsertCatalogLanguage(ctx, db.UpsertCatalogLanguageParams{
				Slug: profile.Slug, Name: strings.TrimSpace(profile.Name),
				TimeLimitMs: int32(profile.TimeLimitMS), MemoryLimitKb: int32(profile.MemoryLimitKB),
			}); err != nil {
				return fmt.Errorf("upsert language %s: %w", profile.Slug, err)
			}
		}
		return q.DisableLanguagesNotListed(ctx, slugs)
	})
}

func validText(value string, maxRunes int) bool {
	return utf8.ValidString(value) && !strings.ContainsRune(value, 0) && utf8.RuneCountInString(value) <= maxRunes
}

// UpdateLanguage commits the catalog update and enablement audit together.
func (r *SQLRepository) UpdateLanguage(ctx context.Context, id int64, arg UpdateLanguageInput, actorID int64) (LanguageRecord, error) {
	var updated LanguageRecord
	err := r.withTx(ctx, func(q *db.Queries, tx pgx.Tx) error {
		row, err := q.UpdateLanguageAdminFields(ctx, db.UpdateLanguageAdminFieldsParams{
			ID: id, Enabled: boolPtr(arg.Enabled),
			TimeLimitMs: int4Ptr(arg.TimeLimitMS), MemoryLimitKb: int4Ptr(arg.MemoryLimitKB),
		})
		if err != nil {
			return mapNotFound(err, "language.not_found", "language not found")
		}
		updated = languageRecord(row)
		if arg.Enabled == nil {
			return nil
		}
		action := audit.ActionLanguageDisabled
		if *arg.Enabled {
			action = audit.ActionLanguageEnabled
		}
		return audit.Insert(ctx, tx, audit.Event{
			ActorUserID: actorID, Action: action, ObjectType: audit.ObjectLanguage, ObjectID: id,
		})
	})
	if err != nil {
		return LanguageRecord{}, err
	}
	return updated, nil
}

func languageRecord(row db.Language) LanguageRecord {
	return LanguageRecord{ID: row.ID, Slug: row.Slug, Name: row.Name, TimeLimit: time.Duration(row.TimeLimitMs) * time.Millisecond, MemoryKB: int64(row.MemoryLimitKb), Enabled: row.IsEnabled}
}

func text(value string) pgtype.Text {
	return pgtype.Text{String: value, Valid: value != ""}
}

func textPtr(value *string) pgtype.Text {
	if value == nil {
		return pgtype.Text{}
	}
	return pgtype.Text{String: *value, Valid: true}
}

func boolPtr(value *bool) pgtype.Bool {
	if value == nil {
		return pgtype.Bool{}
	}
	return pgtype.Bool{Bool: *value, Valid: true}
}

func int4Ptr(value *int32) pgtype.Int4 {
	if value == nil {
		return pgtype.Int4{}
	}
	return pgtype.Int4{Int32: *value, Valid: true}
}

func int8Ptr(value *int64) pgtype.Int8 {
	if value == nil {
		return pgtype.Int8{}
	}
	return pgtype.Int8{Int64: *value, Valid: true}
}

func timestamptz(value time.Time) pgtype.Timestamptz {
	return pgtype.Timestamptz{Time: value, Valid: true}
}

func int4Value(value pgtype.Int4) *int32 {
	if !value.Valid {
		return nil
	}
	return &value.Int32
}

func int8Value(value pgtype.Int8) *int64 {
	if !value.Valid {
		return nil
	}
	return &value.Int64
}

func textValue(value pgtype.Text) *string {
	if !value.Valid {
		return nil
	}
	return &value.String
}

func timeValue(value pgtype.Timestamptz) *time.Time {
	if !value.Valid {
		return nil
	}
	return &value.Time
}

func mapNotFound(err error, code, message string) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return apperror.NotFound(code, message)
	}
	return err
}
