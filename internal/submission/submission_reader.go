package submission

import (
	"context"
	"fmt"
	"math"
	"time"

	"SOJ/internal/apperror"
	"SOJ/internal/auth"
)

type submissionReaderStore interface {
	GetSubmission(context.Context, int64) (SubmissionRecord, error)
	GetAuthorizedSubmissionSource(context.Context, int64, int64) (SubmissionSource, error)
	ListSubmissions(context.Context, ListSubmissionsInput) ([]SubmissionRecord, int64, error)
	ListSubmissionsByCursor(context.Context, ListSubmissionsInput) ([]SubmissionRecord, error)
	ListSubmissionSummaries(context.Context, []int64) (map[int64]SubmissionListSummary, error)
	ListJudgeCaseResults(context.Context, int64) ([]JudgeCaseResultRecord, error)
}

type SubmissionReader struct {
	store         submissionReaderStore
	contestPolicy ContestResultVisibilityPolicy
}

func NewSubmissionReader(store submissionReaderStore, contestPolicy ContestResultVisibilityPolicy) *SubmissionReader {
	if store == nil {
		panic("submission reader store is required")
	}
	return &SubmissionReader{store: store, contestPolicy: contestPolicy}
}

func (s *SubmissionReader) GetSubmission(ctx context.Context, actor auth.Actor, id int64) (SubmissionView, error) {
	if !actor.Authenticated() {
		return SubmissionView{}, apperror.Unauthorized("auth_required", "authentication required")
	}
	record, err := s.store.GetSubmission(ctx, id)
	if err != nil {
		return SubmissionView{}, err
	}
	if !canInspectSubmissions(actor) && actor.UserID != record.UserID {
		return SubmissionView{}, apperror.Forbidden("submission.not_allowed", "submission access denied")
	}
	views, err := s.submissionViews(ctx, actor, []SubmissionRecord{record}, true)
	if err != nil {
		return SubmissionView{}, err
	}
	return views[0], nil
}

// Authorize against source-free metadata. The SQL read independently verifies
// the account and its current, correctly scoped grants.
func (s *SubmissionReader) GetSubmissionSource(ctx context.Context, actor auth.Actor, id int64) (SubmissionSource, error) {
	if !actor.Authenticated() {
		return SubmissionSource{}, apperror.Unauthorized("auth_required", "authentication required")
	}
	record, err := s.store.GetSubmission(ctx, id)
	if err != nil {
		return SubmissionSource{}, err
	}
	if !canInspectSubmissions(actor) && actor.UserID != record.UserID {
		policy, ok := s.contestPolicy.(ContestSourcePolicy)
		if record.ContestID == nil || !ok {
			return SubmissionSource{}, sourceDenied()
		}
		allowed, err := policy.CanReadSubmissionSource(ctx, actor, contestSubmissionVisibility(record))
		if err != nil {
			return SubmissionSource{}, err
		}
		if !allowed {
			return SubmissionSource{}, sourceDenied()
		}
	}
	return s.store.GetAuthorizedSubmissionSource(ctx, actor.UserID, id)
}

func sourceDenied() error {
	return apperror.Forbidden("submission.source_not_allowed", "submission source access denied")
}

func scopeSubmissionList(actor auth.Actor, input *ListSubmissionsInput, defaultLimit int32) error {
	if !actor.Authenticated() {
		return apperror.Unauthorized("auth_required", "authentication required")
	}
	input.viewerID = actor.UserID
	if !canInspectSubmissions(actor) {
		input.UserID = &actor.UserID
	}
	if input.Limit <= 0 || input.Limit > 100 {
		input.Limit = defaultLimit
	}
	input.Offset = max(0, input.Offset)
	if input.Status != nil && *input.Status != StatusQueued && *input.Status != StatusRunning &&
		*input.Status != StatusFrozen && !terminalStatus(*input.Status) {
		return apperror.BadRequest("invalid_status", "invalid submission status")
	}
	return nil
}

func (s *SubmissionReader) ListSubmissions(ctx context.Context, actor auth.Actor, input ListSubmissionsInput) ([]SubmissionView, int64, error) {
	if err := scopeSubmissionList(actor, &input, 50); err != nil {
		return nil, 0, err
	}
	records, total, err := s.store.ListSubmissions(ctx, input)
	if err != nil {
		return nil, 0, err
	}
	views, err := s.submissionViews(ctx, actor, records, false)
	return views, total, err
}

func (s *SubmissionReader) ListOwnSubmissionsByCursor(ctx context.Context, actor auth.Actor, input ListOwnSubmissionsCursorInput) (SubmissionCursorPage, error) {
	return s.ListSubmissionsByCursor(ctx, actor, ListSubmissionsInput{UserID: &actor.UserID, Cursor: input.Cursor, Limit: input.Limit})
}

func (s *SubmissionReader) ListSubmissionsByCursor(ctx context.Context, actor auth.Actor, input ListSubmissionsInput) (SubmissionCursorPage, error) {
	if err := scopeSubmissionList(actor, &input, 20); err != nil {
		return SubmissionCursorPage{}, err
	}
	if input.Cursor == nil {
		input.Cursor = &SubmissionCursor{
			SubmittedAt: time.Date(9999, time.December, 31, 23, 59, 59, 999999000, time.UTC), ID: math.MaxInt64,
		}
	} else if input.Cursor.ID <= 0 || input.Cursor.SubmittedAt.IsZero() {
		return SubmissionCursorPage{}, apperror.BadRequest("invalid_cursor", "cursor is invalid")
	}
	limit := input.Limit
	input.Limit++
	records, err := s.store.ListSubmissionsByCursor(ctx, input)
	if err != nil {
		return SubmissionCursorPage{}, err
	}
	var page SubmissionCursorPage
	if len(records) > int(limit) {
		records = records[:limit]
		last := records[len(records)-1]
		page.NextCursor = &SubmissionCursor{SubmittedAt: last.SubmittedAt, ID: last.ID}
	}
	page.Items, err = s.submissionViews(ctx, actor, records, false)
	return page, err
}

func (s *SubmissionReader) submissionViews(ctx context.Context, actor auth.Actor, records []SubmissionRecord, detail bool) ([]SubmissionView, error) {
	visibility, err := s.submissionVisibilities(ctx, actor, records)
	if err != nil {
		return nil, err
	}
	ids := make([]int64, 0, len(records))
	for _, record := range records {
		v := visibility[record.ID]
		if !v.ShowResult {
			continue
		}
		if record.EffectiveAttemptID != nil {
			ids = append(ids, *record.EffectiveAttemptID)
		}
		if v.ShowAdminDiagnostics && (record.EffectiveAttemptID == nil || *record.EffectiveAttemptID != record.LatestAttemptID) {
			ids = append(ids, record.LatestAttemptID)
		}
	}
	var summaries map[int64]SubmissionListSummary
	if len(ids) != 0 {
		summaries, err = s.store.ListSubmissionSummaries(ctx, ids)
		if err != nil {
			return nil, err
		}
	}
	views := make([]SubmissionView, len(records))
	for i, record := range records {
		v := visibility[record.ID]
		views[i] = projectSubmission(record, v, summaries)
		if detail && v.ShowCases && views[i].Result != nil {
			views[i].Cases, err = s.store.ListJudgeCaseResults(ctx, views[i].Result.AttemptID)
			if err != nil {
				return nil, err
			}
		}
	}
	return views, nil
}

func projectSubmission(record SubmissionRecord, v SubmissionResultVisibility, summaries map[int64]SubmissionListSummary) SubmissionView {
	if !v.ShowResult {
		record.Status = StatusFrozen
		record.LatestAttemptID, record.EffectiveAttemptID = 0, nil
		record.JudgedAt, record.UpdatedAt = nil, record.SubmittedAt
		return SubmissionView{Submission: record, Visibility: v.Visibility}
	}
	view := SubmissionView{Submission: record, Visibility: v.Visibility}
	if record.EffectiveAttemptID != nil {
		summary := summaries[*record.EffectiveAttemptID]
		if summary.SubmissionID == record.ID {
			view.Result = summary.Result
		}
	}
	if v.ShowAdminDiagnostics {
		latest := summaries[record.LatestAttemptID]
		// A result arriving between the two reads must not put new diagnostic
		// information on a row whose visible state is still queued/running.
		if latest.SubmissionID == record.ID && latest.Attempt.UpdatedAt.Equal(record.UpdatedAt) {
			view.AdminDiagnostics = &latest.Attempt
		}
	}
	return view
}

func (s *SubmissionReader) submissionVisibilities(ctx context.Context, actor auth.Actor, records []SubmissionRecord) (map[int64]SubmissionResultVisibility, error) {
	inspect := canInspectSubmissions(actor)
	visible := SubmissionResultVisibility{ShowResult: true, ShowCases: true, ShowAdminDiagnostics: inspect, Visibility: "visible"}
	out := make(map[int64]SubmissionResultVisibility, len(records))
	contests := make([]ContestSubmissionVisibility, 0, len(records))
	for _, record := range records {
		if record.ContestID == nil {
			out[record.ID] = visible
			continue
		}
		contests = append(contests, contestSubmissionVisibility(record))
	}
	if len(contests) == 0 {
		return out, nil
	}
	var batch map[int64]SubmissionResultVisibility
	policy, batched := s.contestPolicy.(ContestResultVisibilityBatchPolicy)
	if batched {
		var err error
		batch, err = policy.SubmissionResultVisibilities(ctx, actor, contests)
		if err != nil {
			return nil, err
		}
	}
	for _, c := range contests {
		var v SubmissionResultVisibility
		switch {
		case batched:
			var ok bool
			v, ok = batch[c.ID]
			if !ok {
				return nil, fmt.Errorf("missing contest visibility for submission %d", c.ID)
			}
		case s.contestPolicy != nil:
			var err error
			v, err = s.contestPolicy.SubmissionResultVisibility(ctx, actor, c)
			if err != nil {
				return nil, err
			}
		case inspect:
			v = visible
		default:
			v.Visibility = StatusFrozen
		}
		v.ShowAdminDiagnostics = v.ShowAdminDiagnostics || inspect
		out[c.ID] = v
	}
	return out, nil
}
