package submission

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"SOJ/internal/apperror"
	"SOJ/internal/auth"
)

func TestCreateRejudgeBatchValidatesTargetReasonAndAuthorization(t *testing.T) {
	tests := []struct {
		name     string
		actor    auth.Actor
		input    CreateRejudgeBatchInput
		policy   *fakeRejudgePolicy
		wantCode string
	}{
		{name: "anonymous", input: CreateRejudgeBatchInput{ProblemID: int64Ptr(1), Reason: "fixed data"}, policy: &fakeRejudgePolicy{}, wantCode: "auth_required"},
		{name: "missing target", actor: auth.Actor{UserID: 1, Roles: []auth.Role{auth.RoleUser}}, input: CreateRejudgeBatchInput{Reason: "fixed data"}, policy: &fakeRejudgePolicy{}, wantCode: "rejudge.target_invalid"},
		{name: "both targets", actor: auth.Actor{UserID: 1, Roles: []auth.Role{auth.RoleUser}}, input: CreateRejudgeBatchInput{ProblemID: int64Ptr(1), ContestID: int64Ptr(2), Reason: "fixed data"}, policy: &fakeRejudgePolicy{}, wantCode: "rejudge.target_invalid"},
		{name: "missing reason", actor: auth.Actor{UserID: 1, Roles: []auth.Role{auth.RoleUser}}, input: CreateRejudgeBatchInput{ProblemID: int64Ptr(1)}, policy: &fakeRejudgePolicy{}, wantCode: "rejudge.reason_required"},
		{name: "problem forbidden", actor: auth.Actor{UserID: 1, Roles: []auth.Role{auth.RoleUser}}, input: CreateRejudgeBatchInput{ProblemID: int64Ptr(1), Reason: "fixed data"}, policy: &fakeRejudgePolicy{problemErr: apperror.Forbidden("problem.not_allowed", "denied")}, wantCode: "problem.not_allowed"},
		{name: "contest not ended", actor: auth.Actor{UserID: 1, Roles: []auth.Role{auth.RoleUser}}, input: CreateRejudgeBatchInput{ContestID: int64Ptr(2), Reason: "fixed data"}, policy: &fakeRejudgePolicy{contestErr: apperror.Conflict("rejudge.contest_not_ended", "contest must be ended")}, wantCode: "rejudge.contest_not_ended"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			service := NewRejudgeService(&fakeRejudgeRepository{}, tt.policy, time.Now)
			_, err := service.CreateBatch(context.Background(), tt.actor, tt.input)
			assertSubmissionError(t, err, tt.wantCode)
		})
	}
}

func TestCreateRejudgeBatchDelegatesAtomicCreation(t *testing.T) {
	repo := &fakeRejudgeRepository{created: RejudgeBatchRecord{ID: 7, ProblemID: int64Ptr(11), RequestedByUserID: 5, Status: RejudgeBatchStatusQueued, TotalCount: 3}}
	policy := &fakeRejudgePolicy{}
	now := time.Unix(100, 0).UTC()
	service := NewRejudgeService(repo, policy, func() time.Time { return now })

	batch, err := service.CreateBatch(context.Background(), auth.Actor{UserID: 5, Roles: []auth.Role{auth.RoleUser}}, CreateRejudgeBatchInput{ProblemID: int64Ptr(11), Reason: "  testcase correction  "})
	if err != nil {
		t.Fatalf("CreateBatch returned error: %v", err)
	}
	if batch.ID != 7 || repo.createInput.RequestedByUserID != 5 || repo.createInput.Reason != "testcase correction" || !repo.createInput.RequestedAt.Equal(now) {
		t.Fatalf("batch=%+v input=%+v", batch, repo.createInput)
	}
	if policy.problemID != 11 {
		t.Fatalf("authorized problem = %d, want 11", policy.problemID)
	}
}

func TestCreateRejudgeBatchMapsEmptySelection(t *testing.T) {
	repo := &fakeRejudgeRepository{createErr: ErrNoRejudgeSubmissions}
	service := NewRejudgeService(repo, &fakeRejudgePolicy{}, time.Now)

	_, err := service.CreateBatch(context.Background(), auth.Actor{UserID: 5, Roles: []auth.Role{auth.RoleUser}}, CreateRejudgeBatchInput{ProblemID: int64Ptr(11), Reason: "retry"})

	assertSubmissionError(t, err, "rejudge.no_submissions")
}

func TestCancelRejudgeBatchAuthorizesTarget(t *testing.T) {
	repo := &fakeRejudgeRepository{batch: RejudgeBatchRecord{ID: 9, ContestID: int64Ptr(22), RequestedByUserID: 5, Status: RejudgeBatchStatusRunning}}
	policy := &fakeRejudgePolicy{}
	service := NewRejudgeService(repo, policy, time.Now)

	batch, err := service.CancelBatch(context.Background(), auth.Actor{UserID: 5, Roles: []auth.Role{auth.RoleUser}}, 9, "operator canceled")
	if err != nil {
		t.Fatalf("CancelBatch returned error: %v", err)
	}
	if batch.CanceledByUserID == nil || *batch.CanceledByUserID != 5 || batch.Status != RejudgeBatchStatusCanceled || policy.contestID != 22 || repo.cancelReason != "operator canceled" {
		t.Fatalf("batch=%+v contest=%d reason=%q", batch, policy.contestID, repo.cancelReason)
	}
}

func TestRejudgeReasonCharacterLimit(t *testing.T) {
	ctx := context.Background()
	actor := auth.Actor{UserID: 5, Roles: []auth.Role{auth.RoleUser}}
	batch := RejudgeBatchRecord{ID: 9, ProblemID: int64Ptr(11), RequestedByUserID: 5, Status: RejudgeBatchStatusRunning}

	exact := strings.Repeat("界", 500)
	over := exact + "字"

	t.Run("create at limit", func(t *testing.T) {
		repo := &fakeRejudgeRepository{}
		service := NewRejudgeService(repo, &fakeRejudgePolicy{}, time.Now)
		_, err := service.CreateBatch(ctx, actor, CreateRejudgeBatchInput{ProblemID: batch.ProblemID, Reason: " " + exact + " "})
		if err != nil {
			t.Fatalf("CreateBatch returned error: %v", err)
		}
		if got := repo.createInput.Reason; got != exact {
			t.Errorf("persisted create reason = %q, want %q", got, exact)
		}
	})

	t.Run("create over limit", func(t *testing.T) {
		repo := &fakeRejudgeRepository{}
		service := NewRejudgeService(repo, &fakeRejudgePolicy{}, time.Now)
		_, err := service.CreateBatch(ctx, actor, CreateRejudgeBatchInput{ProblemID: batch.ProblemID, Reason: over})
		assertSubmissionError(t, err, "rejudge.reason_invalid")
		if repo.createInput != (CreateRejudgeBatchRecordInput{}) {
			t.Errorf("CreateBatch sent an invalid reason to the repository: %+v", repo.createInput)
		}
	})

	t.Run("cancel at limit", func(t *testing.T) {
		repo := &fakeRejudgeRepository{batch: batch}
		service := NewRejudgeService(repo, &fakeRejudgePolicy{}, time.Now)
		_, err := service.CancelBatch(ctx, actor, batch.ID, " "+exact+" ")
		if err != nil {
			t.Fatalf("CancelBatch returned error: %v", err)
		}
		if got := repo.cancelReason; got != exact {
			t.Errorf("persisted cancel reason = %q, want %q", got, exact)
		}
	})

	for _, tt := range []struct {
		name     string
		reason   string
		wantCode string
	}{
		{name: "cancel over limit", reason: over, wantCode: "rejudge.reason_invalid"},
		{name: "cancel whitespace only", reason: " \t\n ", wantCode: "rejudge.cancel_reason_required"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			repo := &fakeRejudgeRepository{batch: batch}
			service := NewRejudgeService(repo, &fakeRejudgePolicy{}, time.Now)
			_, err := service.CancelBatch(ctx, actor, batch.ID, tt.reason)
			assertSubmissionError(t, err, tt.wantCode)
			if repo.batch.Status != RejudgeBatchStatusRunning {
				t.Errorf("CancelBatch sent an invalid reason to the repository: %q", repo.cancelReason)
			}
		})
	}
}

func assertSubmissionError(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("error = nil, want code %q", want)
	}
	appErr, ok := apperror.From(err)
	if !ok || appErr.Code != want {
		t.Fatalf("error = %v, want code %q", err, want)
	}
}

type fakeRejudgePolicy struct {
	problemID      int64
	contestID      int64
	problemErr     error
	contestAuthErr error
	contestErr     error
}

func (p *fakeRejudgePolicy) AuthorizeProblemRejudge(ctx context.Context, actor auth.Actor, problemID int64) error {
	p.problemID = problemID
	return p.problemErr
}

func (p *fakeRejudgePolicy) AuthorizeContestRejudge(ctx context.Context, actor auth.Actor, contestID int64) error {
	p.contestID = contestID
	return p.contestAuthErr
}

func (p *fakeRejudgePolicy) ValidateContestRejudgeTarget(ctx context.Context, contestID int64) error {
	return p.contestErr
}

type fakeRejudgeRepository struct {
	created      RejudgeBatchRecord
	batch        RejudgeBatchRecord
	createInput  CreateRejudgeBatchRecordInput
	createErr    error
	cancelReason string
}

func (r *fakeRejudgeRepository) CreateRejudgeBatchWithItems(ctx context.Context, input CreateRejudgeBatchRecordInput) (RejudgeBatchRecord, error) {
	r.createInput = input
	return r.created, r.createErr
}

func (r *fakeRejudgeRepository) GetRejudgeTarget(context.Context, int64) (RejudgeBatchTarget, error) {
	if r.batch.ID == 0 {
		return RejudgeBatchTarget{}, errors.New("not found")
	}
	return RejudgeBatchTarget{ProblemID: r.batch.ProblemID, ContestID: r.batch.ContestID}, nil
}

func (r *fakeRejudgeRepository) ListRejudgeBatches(ctx context.Context, input ListRejudgeBatchesInput) ([]RejudgeBatchRecord, int64, error) {
	return nil, 0, nil
}

func (r *fakeRejudgeRepository) GetRejudgeBatchDetail(context.Context, int64) (RejudgeBatchDetail, error) {
	return RejudgeBatchDetail{Batch: r.batch}, nil
}

func (r *fakeRejudgeRepository) CancelRejudgeBatch(ctx context.Context, id, actorID int64, reason string) (RejudgeBatchRecord, error) {
	r.cancelReason = reason
	r.batch.CanceledByUserID = &actorID
	r.batch.Status = RejudgeBatchStatusCanceled
	return r.batch, nil
}
