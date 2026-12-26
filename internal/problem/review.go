package problem

import (
	"context"
	"math"
	"strings"
	"time"

	"SOJ/internal/apperror"
	"SOJ/internal/auth"
)

const (
	StatusInReview         = "in_review"
	StatusChangesRequested = "changes_requested"

	ReviewDecisionSubmit         = "submit"
	ReviewDecisionApprove        = "approve"
	ReviewDecisionRequestChanges = "request_changes"
)

type ProblemReviewEvent struct {
	ID          int64     `json:"id"`
	ProblemID   int64     `json:"problem_id"`
	ActorUserID int64     `json:"actor_user_id"`
	FromStatus  string    `json:"from_status"`
	ToStatus    string    `json:"to_status"`
	Decision    string    `json:"decision"`
	Comment     string    `json:"comment,omitempty"`
	CreatedAt   time.Time `json:"created_at,omitempty"`
}

type ProblemReviewDecisionInput struct {
	Decision string `json:"decision"`
	Comment  string `json:"comment"`
}

type ProblemReviewQueueFilter struct {
	Page     int32
	PageSize int32
}

type ProblemReviewQueue struct {
	Items    []ProblemResponse `json:"items"`
	Total    int64             `json:"total"`
	Page     int32             `json:"page"`
	PageSize int32             `json:"page_size"`
}

type problemReviewStore interface {
	problemCheckStore
	problemProjectionStore
	ListProblemsForReview(context.Context, ProblemReviewQueueFilter) ([]ProblemRecord, int64, error)
	ListProblemReviewEvents(context.Context, int64) ([]ProblemReviewEvent, error)
	WithProblemReviewTx(context.Context, func(context.Context, problemReviewTx) error) error
}

type problemReviewTx interface {
	testcaseSetStore
	LockProblemForReview(context.Context, int64) (ProblemRecord, error)
	SetProblemStatus(context.Context, int64, string) (ProblemRecord, error)
	CreateProblemReviewEvent(context.Context, ProblemReviewEvent) error
}

type ProblemReviewPolicy interface {
	CanSubmitReview(auth.Actor, ProblemRecord) error
	CanDecideReview(auth.Actor, ProblemRecord) error
	CanViewReviewQueue(auth.Actor) error
	CanViewReviewEvents(auth.Actor, ProblemRecord) error
}

type ProblemReviewService struct {
	store    problemReviewStore
	archives testcaseArchiveReader
	policy   ProblemReviewPolicy
	stats    statsRefresher
}

// statsRefresher 让题目发布后刷新站级聚合缓存；接口留在本包，
// 不引入 stats 包的依赖（依赖方向是「领域服务通知缓存」）。
type statsRefresher interface {
	Refresh(context.Context)
}

// ProblemReviewOption adjusts optional collaborators.
type ProblemReviewOption func(*ProblemReviewService)

// WithStatsRefresher wires the site-aggregate cache refresher.
func WithStatsRefresher(refresher statsRefresher) ProblemReviewOption {
	return func(s *ProblemReviewService) { s.stats = refresher }
}

func NewProblemReviewService(store problemReviewStore, archives testcaseArchiveReader, policy ProblemReviewPolicy, options ...ProblemReviewOption) *ProblemReviewService {
	if store == nil {
		panic("problem review store is required")
	}
	if policy == nil {
		panic("problem review policy is required")
	}
	service := &ProblemReviewService{store: store, archives: archives, policy: policy}
	for _, option := range options {
		option(service)
	}
	return service
}

func (s *ProblemReviewService) Submit(ctx context.Context, actor auth.Actor, problemID int64) (ProblemRecord, error) {
	var updated ProblemRecord
	err := s.store.WithProblemReviewTx(ctx, func(ctx context.Context, tx problemReviewTx) error {
		p, err := tx.LockProblemForReview(ctx, problemID)
		if err != nil {
			return err
		}
		if !p.DeletedAt.IsZero() {
			return problemNotFound()
		}
		if err := s.policy.CanSubmitReview(actor, p); err != nil {
			return err
		}
		if p.Status != StatusDraft && p.Status != StatusChangesRequested {
			return apperror.Conflict("problem.review_invalid_state", "only draft or changes-requested problems can be submitted for review")
		}
		if _, err := requireReady(ctx, tx, p); err != nil {
			return err
		}
		updated, err = recordReview(ctx, tx, actor, p, ReviewDecisionSubmit, "")
		return err
	})
	if err != nil {
		return ProblemRecord{}, err
	}
	return updated, nil
}

func (s *ProblemReviewService) Decide(ctx context.Context, actor auth.Actor, problemID int64, input ProblemReviewDecisionInput) (ProblemRecord, error) {
	input.Decision = strings.TrimSpace(input.Decision)
	input.Comment = strings.TrimSpace(input.Comment)
	if input.Decision != ReviewDecisionApprove && input.Decision != ReviewDecisionRequestChanges {
		return ProblemRecord{}, apperror.BadRequest("problem.review_decision_invalid", "decision must be approve or request_changes")
	}
	if input.Decision == ReviewDecisionRequestChanges && input.Comment == "" {
		return ProblemRecord{}, apperror.BadRequest("problem.review_comment_required", "comment is required when requesting changes")
	}
	if !validText(input.Comment, 1000) {
		return ProblemRecord{}, apperror.BadRequest("problem.review_comment_invalid", "comment must be at most 1000 characters")
	}
	pending, err := s.store.GetProblem(ctx, problemID)
	if err != nil {
		return ProblemRecord{}, err
	}
	if !pending.DeletedAt.IsZero() {
		return ProblemRecord{}, problemNotFound()
	}
	if err := s.policy.CanDecideReview(actor, pending); err != nil {
		return ProblemRecord{}, err
	}
	if pending.Status != StatusInReview || pending.PendingReviewID <= 0 {
		return ProblemRecord{}, apperror.Conflict("problem.review_invalid_state", "a pending review submission is required")
	}
	if input.Decision == ReviewDecisionApprove {
		set, err := requireReady(ctx, s.store, pending)
		if err != nil {
			return ProblemRecord{}, err
		}
		archive := verifyStoredArchive(ctx, s.archives, set, ArchiveOptions{})
		if HasErrorFindings(archive.findings) {
			return ProblemRecord{}, apperror.Unprocessable("problem.check_failed", "the current testcase archive failed verification").
				WithDetails(map[string]any{"findings": archive.findings})
		}
	}

	var updated ProblemRecord
	err = s.store.WithProblemReviewTx(ctx, func(ctx context.Context, tx problemReviewTx) error {
		current, err := tx.LockProblemForReview(ctx, problemID)
		if err != nil {
			return err
		}
		if !current.DeletedAt.IsZero() {
			return problemNotFound()
		}
		if err := s.policy.CanDecideReview(actor, current); err != nil {
			return err
		}
		// An edit and resubmission can leave the status and even the
		// package unchanged while the reviewed statement has changed.
		if current.Status != StatusInReview || current.PendingReviewID != pending.PendingReviewID ||
			current.CurrentTestcaseSetID != pending.CurrentTestcaseSetID || !current.UpdatedAt.Equal(pending.UpdatedAt) {
			return apperror.Conflict("problem.review_invalid_state", "the review submission changed before the decision completed")
		}
		updated, err = recordReview(ctx, tx, actor, current, input.Decision, input.Comment)
		return err
	})
	if err != nil {
		return ProblemRecord{}, err
	}
	if isPublicProblem(updated) && s.stats != nil {
		s.stats.Refresh(ctx)
	}
	return updated, nil
}

func reviewTarget(action string) string {
	switch action {
	case ReviewDecisionSubmit:
		return StatusInReview
	case ReviewDecisionApprove:
		return StatusPublished
	case ReviewDecisionRequestChanges:
		return StatusChangesRequested
	default:
		return ""
	}
}

func recordReview(ctx context.Context, tx problemReviewTx, actor auth.Actor, p ProblemRecord, action, comment string) (ProblemRecord, error) {
	target := reviewTarget(action)
	updated, err := tx.SetProblemStatus(ctx, p.ID, target)
	if err != nil {
		return ProblemRecord{}, err
	}
	err = tx.CreateProblemReviewEvent(ctx, ProblemReviewEvent{
		ProblemID: p.ID, ActorUserID: actor.UserID, FromStatus: p.Status, ToStatus: target, Decision: action, Comment: comment,
	})
	return updated, err
}

func (s *ProblemReviewService) Queue(ctx context.Context, actor auth.Actor, filter ProblemReviewQueueFilter) (ProblemReviewQueue, error) {
	if err := s.policy.CanViewReviewQueue(actor); err != nil {
		return ProblemReviewQueue{}, err
	}
	if filter.Page <= 0 {
		filter.Page = 1
	}
	if filter.PageSize <= 0 || filter.PageSize > 100 {
		filter.PageSize = 20
	}
	if int64(filter.Page-1)*int64(filter.PageSize) > math.MaxInt32 {
		return ProblemReviewQueue{}, apperror.BadRequest("request.invalid", "page is too large for the requested page size")
	}
	items, total, err := s.store.ListProblemsForReview(ctx, filter)
	if err != nil {
		return ProblemReviewQueue{}, err
	}
	responses, err := problemResponses(ctx, s.store, items)
	if err != nil {
		return ProblemReviewQueue{}, err
	}
	return ProblemReviewQueue{Items: responses, Total: total, Page: filter.Page, PageSize: filter.PageSize}, nil
}

func (s *ProblemReviewService) Events(ctx context.Context, actor auth.Actor, problemID int64) ([]ProblemReviewEvent, error) {
	problem, err := s.store.GetProblem(ctx, problemID)
	if err != nil {
		return nil, err
	}
	if err := s.policy.CanViewReviewEvents(actor, problem); err != nil {
		return nil, err
	}
	return s.store.ListProblemReviewEvents(ctx, problemID)
}
