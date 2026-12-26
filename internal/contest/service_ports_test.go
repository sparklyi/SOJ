package contest

import (
	"context"
	"testing"
	"time"

	"SOJ/internal/audit"
	"SOJ/internal/auth"
)

type contestReaderStoreStub struct{}

func (contestReaderStoreStub) GetContest(context.Context, int64) (ContestRecord, error) {
	return ContestRecord{ID: 1, OwnerUserID: 7, Visibility: VisibilityPublic, Status: StatusPublished}, nil
}

func (s contestReaderStoreStub) GetContestForResultVisibility(ctx context.Context, id int64) (ContestRecord, error) {
	return s.GetContest(ctx, id)
}

func (contestReaderStoreStub) ListContests(context.Context, ListContestFilter) ([]ContestRecord, int64, error) {
	return nil, 0, nil
}

func (contestReaderStoreStub) ListContestsByCursor(context.Context, ListContestFilter) ([]ContestRecord, error) {
	return nil, nil
}

func (contestReaderStoreStub) HasContestProblem(_ context.Context, _ int64, problemID int64) (bool, error) {
	return problemID == 101, nil
}

func (contestReaderStoreStub) ListContestProblems(context.Context, int64) ([]ContestProblem, error) {
	return []ContestProblem{{ProblemID: 101, Label: "A"}}, nil
}

func (contestReaderStoreStub) GetRegistration(context.Context, int64, int64) (ContestRegistration, error) {
	return ContestRegistration{}, nil
}

type contestAuthoringStoreStub struct{}

func (contestAuthoringStoreStub) WithTx(ctx context.Context, fn func(context.Context, contestTransaction) error) error {
	return fn(ctx, contestTransactionStub{})
}

type scoreboardStoreStub struct{}

func (scoreboardStoreStub) ReadScoreboard(_ context.Context, fn func(scoreboardReader) error) error {
	return fn(newMemoryRepository())
}

func (scoreboardStoreStub) WriteStandings(_ context.Context, fn func(standingsWriter) error) error {
	return fn(newMemoryRepository())
}

func (scoreboardStoreStub) ListContestsDueForStandings(context.Context, time.Time, int32) ([]int64, error) {
	return nil, nil
}

type contestTransactionStub struct{}

func (contestTransactionStub) ContestTime(context.Context) (time.Time, error) {
	return time.Now(), nil
}

func (contestTransactionStub) LockContest(_ context.Context, id int64) (ContestRecord, error) {
	return ContestRecord{ID: id, OwnerUserID: 7, Status: StatusPublished, Visibility: VisibilityPublic, StartAt: time.Now().Add(time.Hour)}, nil
}

func (contestTransactionStub) CreateRegistration(_ context.Context, registration ContestRegistration) (ContestRegistration, error) {
	return registration, nil
}

func (contestTransactionStub) DeleteRegistration(context.Context, int64, int64) error {
	return nil
}

func (contestTransactionStub) CreateContest(context.Context, ContestRecord) (ContestRecord, error) {
	return ContestRecord{ID: 1}, nil
}

func (contestTransactionStub) UpdateContest(context.Context, ContestRecord) (ContestRecord, error) {
	return ContestRecord{ID: 1}, nil
}

func (contestTransactionStub) SoftDeleteContest(context.Context, int64) (ContestRecord, error) {
	return ContestRecord{ID: 1}, nil
}

func (contestTransactionStub) RecordAudit(context.Context, audit.Event) error {
	return nil
}

func (contestTransactionStub) ReplaceContestProblems(context.Context, auth.Actor, int64, []ContestProblem) error {
	return nil
}

func TestContestComponentsUseFocusedPorts(t *testing.T) {
	reader := NewContestReader(contestReaderStoreStub{}, nil)
	authoring := NewContestAuthoring(contestAuthoringStoreStub{}, reader)
	policy := NewContestPolicy(reader, contestAuthoringStoreStub{})
	scoreboard := NewScoreboardService(reader, scoreboardStoreStub{})

	if _, err := reader.GetContest(t.Context(), auth.Actor{UserID: 8, Roles: []auth.Role{auth.RoleUser}}, 1); err != nil {
		t.Fatalf("ContestReader.GetContest() error = %v", err)
	}
	if _, err := authoring.DeleteContest(t.Context(), auth.Actor{UserID: 99, Roles: []auth.Role{"admin"}, Permissions: seededPermissions("admin")}, 1); err != nil {
		t.Fatalf("ContestAuthoring.DeleteContest() error = %v", err)
	}
	if _, err := policy.Register(t.Context(), auth.Actor{UserID: 8, Roles: []auth.Role{auth.RoleUser}}, 1, RegistrationInput{DisplayName: "alice"}); err != nil {
		t.Fatalf("ContestPolicy.Register() error = %v", err)
	}
	if _, err := scoreboard.GenerateDueScoreSnapshots(t.Context(), 1); err != nil {
		t.Fatalf("ScoreboardService.GenerateDueScoreSnapshots() error = %v", err)
	}
}

func TestServiceAuthorizeContestRejudgeUsesReaderComponent(t *testing.T) {
	reader := NewContestReader(contestReaderStoreStub{}, nil)
	service := NewService(
		reader,
		NewContestAuthoring(contestAuthoringStoreStub{}, reader),
		NewContestPolicy(reader, contestAuthoringStoreStub{}),
		NewScoreboardService(reader, scoreboardStoreStub{}),
	)

	if err := service.AuthorizeContestRejudge(t.Context(), auth.Actor{UserID: 99, Roles: []auth.Role{"admin"}, Permissions: seededPermissions("admin")}, 1); err != nil {
		t.Fatalf("AuthorizeContestRejudge() error = %v", err)
	}
}

func TestContestConstructorsRejectMissingDependencies(t *testing.T) {
	reader := NewContestReader(contestReaderStoreStub{}, nil)
	tests := []struct {
		name string
		new  func()
	}{
		{name: "reader store", new: func() { NewContestReader(nil, nil) }},
		{name: "authoring store", new: func() { NewContestAuthoring(nil, reader) }},
		{name: "authoring reader", new: func() { NewContestAuthoring(contestAuthoringStoreStub{}, nil) }},
		{name: "policy reader", new: func() { NewContestPolicy(nil, contestAuthoringStoreStub{}) }},
		{name: "policy writer", new: func() { NewContestPolicy(reader, nil) }},
		{name: "scoreboard reader", new: func() { NewScoreboardService(nil, scoreboardStoreStub{}) }},
		{name: "scoreboard store", new: func() { NewScoreboardService(reader, nil) }},
		{name: "service reader", new: func() {
			NewService(nil, NewContestAuthoring(contestAuthoringStoreStub{}, reader), NewContestPolicy(reader, contestAuthoringStoreStub{}), NewScoreboardService(reader, scoreboardStoreStub{}))
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatal("constructor did not panic")
				}
			}()
			tt.new()
		})
	}
}
