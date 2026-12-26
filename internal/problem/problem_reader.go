package problem

import (
	"context"
	"math"
	"slices"
	"strings"
	"time"

	"SOJ/internal/apperror"
	"SOJ/internal/auth"
)

type problemProjectionStore interface {
	ListProblemTagsByProblemIDs(context.Context, []int64) (map[int64][]Tag, error)
	ListProblemSubmissionCounts(context.Context, []int64) (map[int64]ProblemSubmissionCounts, error)
}

type problemReaderStore interface {
	problemProjectionStore
	problemCheckStore
	ListProblems(context.Context, ListProblemsFilter) ([]ProblemRecord, error)
	ListProblemsByCursor(context.Context, ListProblemsFilter) ([]ProblemRecord, error)
	CountProblems(context.Context, ListProblemsFilter) (int64, error)
	GetProblemStats(context.Context, int64) (ProblemStats, error)
}

// ContestAdmission applies the same roster, problem list, and schedule
// rules to a contest workspace as to a submission in that contest.
type ContestAdmission interface {
	ValidateSubmission(ctx context.Context, actor auth.Actor, problemID, contestID int64) error
}

// ProblemReader serves all non-mutating problem workflows.
type ProblemReader struct {
	store    problemReaderStore
	archives testcaseArchiveReader
	contests ContestAdmission
}

// NewProblemReader builds a reader with its query store and testcase archive source.
// It panics if store is nil.
func NewProblemReader(store problemReaderStore, archives testcaseArchiveReader, contests ContestAdmission) *ProblemReader {
	if store == nil {
		panic("problem reader store is required")
	}
	return &ProblemReader{store: store, archives: archives, contests: contests}
}

func (r *ProblemReader) GetProblem(ctx context.Context, actor auth.Actor, id, contestID int64) (ProblemRecord, error) {
	if contestID != 0 {
		if r.contests == nil {
			return ProblemRecord{}, problemNotFound()
		}
		if err := r.contests.ValidateSubmission(ctx, actor, id, contestID); err != nil {
			return ProblemRecord{}, err
		}
	}
	p, err := r.store.GetProblem(ctx, id)
	if err != nil {
		return ProblemRecord{}, err
	}
	if contestID != 0 {
		// An association must never publish an archived or unfinished problem.
		if !p.DeletedAt.IsZero() || p.Status != StatusPublished || (p.Visibility != VisibilityPublic && p.Visibility != VisibilityContestOnly) {
			return ProblemRecord{}, problemNotFound()
		}
		return p, nil
	}
	if err := canReadProblem(actor, p); err != nil {
		return ProblemRecord{}, err
	}
	return p, nil
}

func validateListFilter(actor auth.Actor, filter ListProblemsFilter) error {
	if filter.Mine {
		if err := (RBACProblemPolicy{}).CanAccessAuthoring(actor); err != nil {
			return err
		}
	}
	if filter.Difficulty != "" && !validDifficulty(filter.Difficulty) {
		return apperror.BadRequest("problem.difficulty_invalid", "difficulty is invalid")
	}
	if filter.Status != "" && !slices.Contains(problemStatuses, filter.Status) {
		return apperror.BadRequest("problem.status_invalid", "status is invalid")
	}
	if filter.Visibility != "" && !validVisibility(filter.Visibility) {
		return apperror.BadRequest("problem.visibility_invalid", "visibility is invalid")
	}
	if filter.TagID < 0 || !validText(filter.Keyword, 0) || !validText(filter.Owner, 0) {
		return apperror.BadRequest("request.invalid", "invalid problem filter")
	}
	return nil
}

func (r *ProblemReader) ListProblems(ctx context.Context, actor auth.Actor, filter ListProblemsFilter) (ProblemList, error) {
	if err := validateListFilter(actor, filter); err != nil {
		return ProblemList{}, err
	}
	filter = normalizeListFilter(actor, filter)
	if int64(filter.Page-1)*int64(filter.PageSize) > math.MaxInt32 {
		return ProblemList{}, apperror.BadRequest("request.invalid", "page is too large for the requested page size")
	}
	filter.Offset = (filter.Page - 1) * filter.PageSize
	items, err := r.store.ListProblems(ctx, filter)
	if err != nil {
		return ProblemList{}, err
	}
	total, err := r.store.CountProblems(ctx, filter)
	if err != nil {
		return ProblemList{}, err
	}
	responses, err := problemResponses(ctx, r.store, items)
	if err != nil {
		return ProblemList{}, err
	}
	return ProblemList{Items: responses, Total: total, Page: filter.Page, PageSize: filter.PageSize}, nil
}

func (r *ProblemReader) ListProblemsByCursor(ctx context.Context, actor auth.Actor, filter ListProblemsFilter) (ProblemCursorPage, error) {
	if err := validateListFilter(actor, filter); err != nil {
		return ProblemCursorPage{}, err
	}
	filter = normalizeListFilter(actor, filter)
	limit := filter.PageSize
	cursor := ProblemCursor{
		CreatedAt: time.Date(9999, time.December, 31, 23, 59, 59, 999999999, time.UTC),
		ID:        1<<63 - 1,
	}
	if filter.Cursor != nil {
		if filter.Cursor.ID <= 0 || filter.Cursor.CreatedAt.IsZero() {
			return ProblemCursorPage{}, apperror.BadRequest("invalid_cursor", "cursor is invalid")
		}
		cursor = ProblemCursor{CreatedAt: filter.Cursor.CreatedAt.UTC(), ID: filter.Cursor.ID}
	}
	filter.Cursor = &cursor
	filter.Limit = limit + 1
	filter.Offset = 0
	items, err := r.store.ListProblemsByCursor(ctx, filter)
	if err != nil {
		return ProblemCursorPage{}, err
	}
	hasMore := len(items) > int(limit)
	if hasMore {
		items = items[:limit]
	}
	responses, err := problemResponses(ctx, r.store, items)
	if err != nil {
		return ProblemCursorPage{}, err
	}
	page := ProblemCursorPage{Items: responses}
	if hasMore {
		last := items[len(items)-1]
		page.NextCursor = &ProblemCursor{CreatedAt: last.CreatedAt, ID: last.ID}
	}
	return page, nil
}

func (r *ProblemReader) GetProblemAuthoringState(ctx context.Context, actor auth.Actor, id int64) (ProblemAuthoringState, error) {
	p, err := r.store.GetProblem(ctx, id)
	if err != nil {
		return ProblemAuthoringState{}, err
	}
	if err := canWriteProblem(actor, p); err != nil {
		return ProblemAuthoringState{}, err
	}
	response, err := r.ProblemResponse(ctx, p)
	if err != nil {
		return ProblemAuthoringState{}, err
	}
	state, err := loadReadiness(ctx, r.store, p)
	if err != nil {
		return ProblemAuthoringState{}, err
	}
	var set *TestcaseSetResponse
	if state.set != nil {
		set = &state.set.TestcaseSetResponse
	}
	return ProblemAuthoringState{
		Problem: response, Statement: p.Statement, TestcaseSet: set,
		Flow:        buildProblemAuthoringFlow(p.Status, state.blockers),
		Publishable: len(state.blockers) == 0, Blockers: state.blockers,
	}, nil
}

func (r *ProblemReader) CurrentStatement(ctx context.Context, actor auth.Actor, id, contestID int64) (Statement, error) {
	p, err := r.GetProblem(ctx, actor, id, contestID)
	if err != nil {
		return Statement{}, err
	}
	if p.Statement == nil {
		return Statement{}, apperror.NotFound("statement.not_found", "problem statement not found")
	}
	return *p.Statement, nil
}

// Tags, counts and first publication use the same batched projection for
// offset pages, cursor pages, the review queue and single problem responses.
func problemResponses(ctx context.Context, store problemProjectionStore, items []ProblemRecord) ([]ProblemResponse, error) {
	responses := make([]ProblemResponse, 0, len(items))
	if len(items) == 0 {
		return responses, nil
	}
	ids := make([]int64, len(items))
	for i, item := range items {
		ids[i] = item.ID
	}
	counts, err := store.ListProblemSubmissionCounts(ctx, ids)
	if err != nil {
		return nil, err
	}
	tags, err := store.ListProblemTagsByProblemIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	for _, p := range items {
		count := counts[p.ID]
		itemTags := tags[p.ID]
		if itemTags == nil {
			itemTags = []Tag{}
		}
		responses = append(responses, ProblemResponse{
			ID: p.ID, OwnerUserID: p.OwnerUserID, Title: p.Title, Difficulty: p.Difficulty,
			Status: p.Status, Visibility: p.Visibility, Tags: itemTags,
			Limits:          ProblemLimits{TimeLimitMS: p.TimeLimitMS, MemoryLimitKB: p.MemoryLimitKB},
			SubmissionCount: count.SubmissionCount, AcceptedCount: count.AcceptedCount,
			CreatedAt: p.CreatedAt, UpdatedAt: p.UpdatedAt, PublishedAt: count.PublishedAt, DeletedAt: p.DeletedAt,
		})
	}
	return responses, nil
}

func (r *ProblemReader) ProblemResponse(ctx context.Context, p ProblemRecord) (ProblemResponse, error) {
	rows, err := problemResponses(ctx, r.store, []ProblemRecord{p})
	if err != nil {
		return ProblemResponse{}, err
	}
	return rows[0], nil
}

func (r *ProblemReader) GetCurrentTestcaseSet(ctx context.Context, id int64) (TestcaseSet, error) {
	p, err := r.store.GetProblem(ctx, id)
	if err != nil {
		return TestcaseSet{}, err
	}
	if !p.DeletedAt.IsZero() {
		return TestcaseSet{}, problemNotFound()
	}
	if r.archives == nil {
		return TestcaseSet{}, apperror.ServiceUnavailable("testcase object storage unavailable")
	}
	set, err := requireReady(ctx, r.store, p)
	if err != nil {
		return TestcaseSet{}, err
	}
	archive := verifyStoredArchive(ctx, r.archives, set, ArchiveOptions{
		KeepContents: true, TimeLimit: time.Duration(p.TimeLimitMS) * time.Millisecond, MemoryKB: int64(p.MemoryLimitKB),
	})
	if err := ArchiveFindingsError(archive.findings); err != nil {
		return TestcaseSet{}, err
	}
	return TestcaseSet{ID: set.ID, ProblemID: set.ProblemID, Cases: archive.testcases}, nil
}

// ValidateRunProblem checks the optional practice context. A self-run only
// uses the supplied stdin and language limits, never the hidden test archive.
func (r *ProblemReader) ValidateRunProblem(ctx context.Context, actor auth.Actor, id int64) error {
	p, err := r.store.GetProblem(ctx, id)
	if err != nil {
		return err
	}
	if err := canReadProblem(actor, p); err != nil {
		return err
	}
	if !p.DeletedAt.IsZero() || p.Status != StatusPublished || p.Statement == nil ||
		strings.TrimSpace(p.Statement.Content) == "" || p.CurrentTestcaseSetID <= 0 || p.TimeLimitMS <= 0 || p.MemoryLimitKB <= 0 {
		return apperror.NotFound("problem.not_ready", "problem is not ready for judge")
	}
	return nil
}

func (r *ProblemReader) AuthorizeProblemRejudge(ctx context.Context, actor auth.Actor, id int64) error {
	p, err := r.store.GetProblem(ctx, id)
	if err != nil {
		return err
	}
	if err := (RBACProblemPolicy{}).CanRejudge(actor); err != nil {
		return err
	}
	if !p.DeletedAt.IsZero() {
		return problemNotFound()
	}
	if p.Status != StatusPublished {
		return apperror.Conflict("problem.not_published", "only published problems can be rejudged")
	}
	return nil
}

func (r *ProblemReader) Stats(ctx context.Context, actor auth.Actor, problemID int64) (ProblemStats, error) {
	p, err := r.store.GetProblem(ctx, problemID)
	if err != nil {
		return ProblemStats{}, err
	}
	if err := canReadProblem(actor, p); err != nil {
		return ProblemStats{}, err
	}
	stats, err := r.store.GetProblemStats(ctx, problemID)
	if err != nil {
		return ProblemStats{}, err
	}
	if stats.TotalSubmissions > 0 {
		stats.AcceptanceRate = float64(stats.AcceptedSubmissions) / float64(stats.TotalSubmissions)
	}
	return stats, nil
}
