package problem

import (
	"context"
	crand "crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"SOJ/internal/apperror"
	"SOJ/internal/auth"
	"SOJ/internal/authz"
)

const (
	DifficultyEasy   = "easy"
	DifficultyMedium = "medium"
	DifficultyHard   = "hard"

	VisibilityPrivate     = "private"
	VisibilityPublic      = "public"
	VisibilityContestOnly = "contest_only"

	StatusDraft     = "draft"
	StatusPublished = "published"

	ProblemCheckSeverityInfo    = "info"
	ProblemCheckSeverityWarning = "warning"
	ProblemCheckSeverityError   = "error"
)

// ProblemRecord contains the current statement only for single-row reads.
// Catalog and queue queries deliberately omit the Markdown and sample data.
type ProblemRecord struct {
	ID                   int64
	OwnerUserID          int64
	Title                string
	Difficulty           string
	Visibility           string
	Status               string
	TimeLimitMS          int32
	MemoryLimitKB        int32
	Statement            *Statement
	CurrentTestcaseSetID int64
	PendingReviewID      int64
	CreatedAt            time.Time
	UpdatedAt            time.Time
	DeletedAt            time.Time
}

type Statement struct {
	ProblemID int64  `json:"problem_id"`
	Title     string `json:"title"`
	CreateStatementInput
}

type Tag struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

type TestcaseSetRecord struct {
	TestcaseSetResponse
	StorageKey string `json:"-"`
}

type TestcaseSetResponse struct {
	ID               int64     `json:"id"`
	ProblemID        int64     `json:"problem_id"`
	CaseCount        int32     `json:"case_count"`
	SizeBytes        int64     `json:"size_bytes"`
	ChecksumSHA256   string    `json:"checksum_sha256"`
	IsCurrent        bool      `json:"is_current"`
	UploadedByUserID int64     `json:"uploaded_by_user_id"`
	UploadedAt       time.Time `json:"uploaded_at"`
	Warnings         []Finding `json:"warnings,omitempty"`
}

type ProblemStats struct {
	ProblemID           int64            `json:"problem_id"`
	TotalSubmissions    int64            `json:"total_submissions"`
	AcceptedSubmissions int64            `json:"accepted_submissions"`
	StatusCounts        map[string]int64 `json:"status_counts"`
	AcceptanceRate      float64          `json:"acceptance_rate"`
}

// ProblemSubmissionCounts is one row of the batched submission projection for a
// page of problems. The reader keys them by problem id, so a list view pays for
// one counts query per page instead of one per problem.
type ProblemSubmissionCounts struct {
	PublishedAt     time.Time
	ProblemID       int64
	SubmissionCount int64
	AcceptedCount   int64
}

type ProblemLimits struct {
	TimeLimitMS   int32 `json:"time_limit_ms"`
	MemoryLimitKB int32 `json:"memory_limit_kb"`
}

type ProblemResponse struct {
	ID         int64         `json:"id"`
	Title      string        `json:"title"`
	Difficulty string        `json:"difficulty"`
	Visibility string        `json:"visibility"`
	Status     string        `json:"status"`
	Tags       []Tag         `json:"tags"`
	Limits     ProblemLimits `json:"limits"`
	// SubmissionCount and AcceptedCount come from the batched submission
	// projection, not from the problem row itself.
	SubmissionCount int64     `json:"submission_count"`
	AcceptedCount   int64     `json:"accepted_count"`
	OwnerUserID     int64     `json:"owner_user_id"`
	CreatedAt       time.Time `json:"created_at,omitempty"`
	UpdatedAt       time.Time `json:"updated_at,omitempty"`
	PublishedAt     time.Time `json:"published_at,omitzero"`
	DeletedAt       time.Time `json:"deleted_at,omitzero"`
}

type CreateProblemInput struct {
	Title         string   `json:"title"`
	Difficulty    string   `json:"difficulty"`
	Visibility    string   `json:"visibility"`
	TimeLimitMS   int32    `json:"time_limit_ms"`
	MemoryLimitKB int32    `json:"memory_limit_kb"`
	Tags          []string `json:"tags"`
}

type UpdateProblemInput struct {
	Title         *string  `json:"title"`
	Difficulty    *string  `json:"difficulty"`
	Visibility    *string  `json:"visibility"`
	Status        *string  `json:"status"`
	TimeLimitMS   *int32   `json:"time_limit_ms"`
	MemoryLimitKB *int32   `json:"memory_limit_kb"`
	Tags          []string `json:"tags"`
}

type ListProblemsFilter struct {
	Difficulty   string
	Status       string
	Visibility   string
	TagID        int64
	Keyword      string
	Owner        string
	Page         int32
	PageSize     int32
	Limit        int32
	Offset       int32
	ViewerUserID int64
	OwnerUserID  int64
	IncludeAll   bool
	Mine         bool
	Cursor       *ProblemCursor
}

type ProblemCursor struct {
	CreatedAt time.Time `json:"created_at"`
	ID        int64     `json:"id"`
}

type ProblemList struct {
	Items    []ProblemResponse `json:"items"`
	Total    int64             `json:"total"`
	Page     int32             `json:"page"`
	PageSize int32             `json:"page_size"`
}

type ProblemCursorPage struct {
	Items      []ProblemResponse `json:"items"`
	NextCursor *ProblemCursor    `json:"next_cursor,omitempty"`
}

type CreateStatementInput struct {
	Content string        `json:"content"`
	Samples []SampleInput `json:"samples"`
	Source  string        `json:"source,omitempty"`
}

// SampleInput is one typed statement sample. The write boundary rejects empty
// input/output fields and oversized single fields.
type SampleInput struct {
	Input       string `json:"input"`
	Output      string `json:"output"`
	Explanation string `json:"explanation,omitempty"`
}

type UploadTestcaseInput struct {
	Source io.ReaderAt
	Size   int64
}

type ProblemCheckSummary struct {
	FindingCount    int  `json:"finding_count"`
	ErrorCount      int  `json:"error_count"`
	WarningCount    int  `json:"warning_count"`
	InfoCount       int  `json:"info_count"`
	CaseCount       int  `json:"case_count"`
	StorageReadable bool `json:"storage_readable"`
	ZipReadable     bool `json:"zip_readable"`
	Valid           bool `json:"valid"`
}

type ProblemCheckResult struct {
	ProblemID     int64               `json:"problem_id"`
	TestcaseSetID int64               `json:"testcase_set_id,omitempty"`
	Summary       ProblemCheckSummary `json:"summary"`
	Findings      []Finding           `json:"findings"`
}

type ProblemAuthoringBlocker struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Step    string `json:"step"`
}

type ProblemAuthoringState struct {
	Problem     ProblemResponse           `json:"problem"`
	Statement   *Statement                `json:"statement"`
	TestcaseSet *TestcaseSetResponse      `json:"testcase_set"`
	Flow        ProblemAuthoringFlow      `json:"flow"`
	Publishable bool                      `json:"publishable"`
	Blockers    []ProblemAuthoringBlocker `json:"blockers"`
}

// Service is the public problem API composed from focused collaborators.
type Service struct {
	reader    *ProblemReader
	authoring *ProblemAuthoring
	checks    *ProblemCheckService
	review    *ProblemReviewService
}

// NewService composes the public problem API.
// It panics if a collaborator is nil.
func NewService(reader *ProblemReader, authoring *ProblemAuthoring, checks *ProblemCheckService, review ...*ProblemReviewService) *Service {
	if reader == nil {
		panic("problem reader is required")
	}
	if authoring == nil {
		panic("problem authoring is required")
	}
	if checks == nil {
		panic("problem check service is required")
	}
	var reviewService *ProblemReviewService
	if len(review) > 0 {
		reviewService = review[0]
	}
	return &Service{reader: reader, authoring: authoring, checks: checks, review: reviewService}
}

func (s *Service) CreateProblem(ctx context.Context, actor auth.Actor, input CreateProblemInput) (ProblemRecord, error) {
	return s.authoring.CreateProblem(ctx, actor, input)
}

func (s *Service) GetProblem(ctx context.Context, actor auth.Actor, id, contestID int64) (ProblemRecord, error) {
	return s.reader.GetProblem(ctx, actor, id, contestID)
}

func (s *Service) ListProblems(ctx context.Context, actor auth.Actor, filter ListProblemsFilter) (ProblemList, error) {
	return s.reader.ListProblems(ctx, actor, filter)
}

func (s *Service) ListProblemsByCursor(ctx context.Context, actor auth.Actor, filter ListProblemsFilter) (ProblemCursorPage, error) {
	return s.reader.ListProblemsByCursor(ctx, actor, filter)
}

func (s *Service) GetProblemAuthoringState(ctx context.Context, actor auth.Actor, id int64) (ProblemAuthoringState, error) {
	return s.reader.GetProblemAuthoringState(ctx, actor, id)
}

func (s *Service) UpdateProblem(ctx context.Context, actor auth.Actor, id int64, input UpdateProblemInput) (ProblemRecord, error) {
	return s.authoring.UpdateProblem(ctx, actor, id, input)
}

func (s *Service) ArchiveProblem(ctx context.Context, actor auth.Actor, id int64) (ProblemRecord, error) {
	return s.authoring.ArchiveProblem(ctx, actor, id)
}

func (s *Service) RestoreProblem(ctx context.Context, actor auth.Actor, id int64) (ProblemRecord, error) {
	return s.authoring.RestoreProblem(ctx, actor, id)
}

func (s *Service) CreateStatement(ctx context.Context, actor auth.Actor, problemID int64, input CreateStatementInput) (Statement, error) {
	return s.authoring.CreateStatement(ctx, actor, problemID, input)
}

func (s *Service) CurrentStatement(ctx context.Context, actor auth.Actor, problemID, contestID int64) (Statement, error) {
	return s.reader.CurrentStatement(ctx, actor, problemID, contestID)
}

func (s *Service) UploadTestcaseArchive(ctx context.Context, actor auth.Actor, problemID int64, input UploadTestcaseInput) (TestcaseSetRecord, []Finding, error) {
	return s.authoring.UploadTestcaseArchive(ctx, actor, problemID, input)
}

func (s *Service) RunProblemCheck(ctx context.Context, actor auth.Actor, problemID int64) (ProblemCheckResult, error) {
	return s.checks.RunProblemCheck(ctx, actor, problemID)
}

func (s *Service) SubmitProblemReview(ctx context.Context, actor auth.Actor, problemID int64) (ProblemResponse, error) {
	if s.review == nil {
		return ProblemResponse{}, apperror.ServiceUnavailable("problem review service unavailable")
	}
	problem, err := s.review.Submit(ctx, actor, problemID)
	if err != nil {
		return ProblemResponse{}, err
	}
	return s.reader.ProblemResponse(ctx, problem)
}

func (s *Service) ListProblemReviewQueue(ctx context.Context, actor auth.Actor, filter ProblemReviewQueueFilter) (ProblemReviewQueue, error) {
	if s.review == nil {
		return ProblemReviewQueue{}, apperror.ServiceUnavailable("problem review service unavailable")
	}
	return s.review.Queue(ctx, actor, filter)
}

func (s *Service) DecideProblemReview(ctx context.Context, actor auth.Actor, problemID int64, input ProblemReviewDecisionInput) (ProblemResponse, error) {
	if s.review == nil {
		return ProblemResponse{}, apperror.ServiceUnavailable("problem review service unavailable")
	}
	problem, err := s.review.Decide(ctx, actor, problemID, input)
	if err != nil {
		return ProblemResponse{}, err
	}
	return s.reader.ProblemResponse(ctx, problem)
}

func (s *Service) ListProblemReviewEvents(ctx context.Context, actor auth.Actor, problemID int64) ([]ProblemReviewEvent, error) {
	if s.review == nil {
		return nil, apperror.ServiceUnavailable("problem review service unavailable")
	}
	return s.review.Events(ctx, actor, problemID)
}

func (s *Service) ProblemResponse(ctx context.Context, p ProblemRecord) (ProblemResponse, error) {
	return s.reader.ProblemResponse(ctx, p)
}

func (s *Service) GetCurrentTestcaseSet(ctx context.Context, problemID int64) (TestcaseSet, error) {
	return s.reader.GetCurrentTestcaseSet(ctx, problemID)
}

func (s *Service) AuthorizeProblemRejudge(ctx context.Context, actor auth.Actor, id int64) error {
	return s.reader.AuthorizeProblemRejudge(ctx, actor, id)
}

func (s *Service) Stats(ctx context.Context, actor auth.Actor, problemID int64) (ProblemStats, error) {
	return s.reader.Stats(ctx, actor, problemID)
}

func canWriteProblem(actor auth.Actor, p ProblemRecord) error {
	if !p.DeletedAt.IsZero() {
		return problemNotFound()
	}
	return (RBACProblemPolicy{}).CanEdit(actor, p)
}

func problemNotFound() error {
	return apperror.NotFound("problem.not_found", "problem not found")
}

func canReadProblem(actor auth.Actor, p ProblemRecord) error {
	if hasProblemPermission(actor, authz.PermissionProblemManageAll) {
		return nil
	}
	if !p.DeletedAt.IsZero() {
		return problemNotFound()
	}
	if p.Status == StatusPublished && p.Visibility == VisibilityPublic ||
		actor.Authenticated() && actor.UserID == p.OwnerUserID ||
		p.Status == StatusInReview && hasProblemPermission(actor, authz.PermissionProblemReview) {
		return nil
	}
	return problemNotFound()
}

func validText(value string, maxRunes int) bool {
	return utf8.ValidString(value) && !strings.ContainsRune(value, 0) &&
		(maxRunes == 0 || utf8.RuneCountInString(value) <= maxRunes)
}

func validateTitle(title string) error {
	if strings.TrimSpace(title) == "" {
		return apperror.BadRequest("problem.title_required", "title is required")
	}
	if !validText(title, 255) {
		return apperror.BadRequest("problem.title_invalid", "title must be at most 255 characters")
	}
	return nil
}

func validateCreateProblem(input CreateProblemInput) error {
	return validateUpdateProblem(UpdateProblemInput{
		Title: &input.Title, Difficulty: &input.Difficulty, Visibility: &input.Visibility,
		TimeLimitMS: &input.TimeLimitMS, MemoryLimitKB: &input.MemoryLimitKB,
	})
}

func validateUpdateProblem(input UpdateProblemInput) error {
	if input.Title != nil {
		if err := validateTitle(*input.Title); err != nil {
			return err
		}
	}
	if input.Difficulty != nil && !validDifficulty(*input.Difficulty) {
		return apperror.BadRequest("problem.difficulty_invalid", "difficulty is invalid")
	}
	if input.Visibility != nil && !validVisibility(*input.Visibility) {
		return apperror.BadRequest("problem.visibility_invalid", "visibility is invalid")
	}
	if input.TimeLimitMS != nil && *input.TimeLimitMS <= 0 {
		return apperror.BadRequest("problem.time_limit_invalid", "time_limit_ms must be positive")
	}
	if input.MemoryLimitKB != nil && *input.MemoryLimitKB <= 0 {
		return apperror.BadRequest("problem.memory_limit_invalid", "memory_limit_kb must be positive")
	}
	return nil
}

const maxSampleFieldBytes = 64 << 10

func validateStatement(input CreateStatementInput) error {
	if strings.TrimSpace(input.Content) == "" || !validText(input.Content, 0) {
		return apperror.BadRequest("statement.content_required", "Markdown content is required")
	}
	if !validText(input.Source, 255) {
		return apperror.BadRequest("statement.source_invalid", "source must be at most 255 characters")
	}
	for _, sample := range input.Samples {
		if strings.TrimSpace(sample.Input) == "" || strings.TrimSpace(sample.Output) == "" {
			return apperror.BadRequest("statement.sample_invalid", "sample input and output are required")
		}
		for _, field := range []string{sample.Input, sample.Output, sample.Explanation} {
			if !validText(field, 0) {
				return apperror.BadRequest("statement.sample_invalid", "sample field is invalid")
			}
			if len(field) > maxSampleFieldBytes {
				return apperror.BadRequest("statement.sample_too_large", "sample field must not exceed 64 KiB")
			}
		}
	}
	return nil
}

func normalizeTags(names []string) ([]string, error) {
	tags := make([]string, 0, len(names))
	seen := make(map[string]bool, len(names))
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" {
			return nil, apperror.BadRequest("tag.name_required", "tag name is required")
		}
		if !validText(name, 64) {
			return nil, apperror.BadRequest("tag.name_invalid", "tag name must be at most 64 characters")
		}
		key := strings.ToLower(name)
		if seen[key] {
			return nil, apperror.BadRequest("tag.duplicate", "duplicate tag name")
		}
		tags = append(tags, name)
		seen[key] = true
	}
	return tags, nil
}

func normalizeListFilter(actor auth.Actor, filter ListProblemsFilter) ListProblemsFilter {
	filter.ViewerUserID, filter.OwnerUserID, filter.IncludeAll = 0, 0, false
	if filter.Page <= 0 {
		filter.Page = 1
	}
	if filter.PageSize <= 0 || filter.PageSize > 100 {
		filter.PageSize = 20
	}
	filter.Limit = filter.PageSize
	filter.Offset = 0
	if filter.Mine && actor.Authenticated() {
		filter.OwnerUserID = actor.UserID
		filter.ViewerUserID = actor.UserID
		filter.IncludeAll = false
		return filter
	}
	if hasProblemPermission(actor, authz.PermissionProblemManageAll) {
		filter.IncludeAll = true
		return filter
	}
	if actor.Authenticated() {
		filter.ViewerUserID = actor.UserID
	}
	return filter
}

// The index is the corresponding smallint value in the fresh schema.
var (
	difficulties    = []string{"", DifficultyEasy, DifficultyMedium, DifficultyHard}
	visibilities    = []string{VisibilityPrivate, VisibilityPublic, VisibilityContestOnly}
	problemStatuses = []string{StatusDraft, StatusInReview, StatusChangesRequested, StatusPublished}
	reviewActions   = []string{"", ReviewDecisionSubmit, ReviewDecisionRequestChanges, ReviewDecisionApprove}
)

func validDifficulty(value string) bool { return value != "" && slices.Contains(difficulties, value) }
func validVisibility(value string) bool { return slices.Contains(visibilities, value) }

func testcaseArchiveKey(problemID int64) (string, error) {
	var random [16]byte
	if _, err := crand.Read(random[:]); err != nil {
		return "", fmt.Errorf("generate testcase object key: %w", err)
	}
	return fmt.Sprintf("problems/%d/testcases/%s.zip", problemID, hex.EncodeToString(random[:])), nil
}
