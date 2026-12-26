package problem

import (
	"context"
	"io"
	"testing"

	"SOJ/internal/audit"
	"SOJ/internal/auth"
	"SOJ/internal/storage"
)

type testcaseArchiveReaderStub struct{}

func (testcaseArchiveReaderStub) Get(context.Context, string) (io.ReadCloser, storage.ObjectInfo, error) {
	return nil, storage.ObjectInfo{}, nil
}

type testcaseArchiveWriterStub struct{}

func (testcaseArchiveWriterStub) Put(context.Context, storage.Object) (storage.ObjectInfo, error) {
	return storage.ObjectInfo{}, nil
}

func (testcaseArchiveWriterStub) Delete(context.Context, string) error {
	return nil
}

type problemReaderStoreStub struct{}

func (problemReaderStoreStub) GetProblem(context.Context, int64) (ProblemRecord, error) {
	return ProblemRecord{ID: 7, OwnerUserID: 3, Status: StatusPublished, Visibility: VisibilityPublic}, nil
}

func (problemReaderStoreStub) ListProblems(context.Context, ListProblemsFilter) ([]ProblemRecord, error) {
	return nil, nil
}

func (problemReaderStoreStub) ListProblemsByCursor(context.Context, ListProblemsFilter) ([]ProblemRecord, error) {
	return nil, nil
}

func (problemReaderStoreStub) CountProblems(context.Context, ListProblemsFilter) (int64, error) {
	return 0, nil
}

func (problemReaderStoreStub) GetCurrentTestcaseSet(context.Context, int64) (TestcaseSetRecord, error) {
	return TestcaseSetRecord{}, nil
}

func (problemReaderStoreStub) ListProblemTagsByProblemIDs(context.Context, []int64) (map[int64][]Tag, error) {
	return map[int64][]Tag{}, nil
}

func (problemReaderStoreStub) GetProblemStats(context.Context, int64) (ProblemStats, error) {
	return ProblemStats{}, nil
}

func (problemReaderStoreStub) ListProblemSubmissionCounts(context.Context, []int64) (map[int64]ProblemSubmissionCounts, error) {
	return map[int64]ProblemSubmissionCounts{}, nil
}

func TestProblemReaderUsesOnlyReadStore(t *testing.T) {
	reader := NewProblemReader(problemReaderStoreStub{}, testcaseArchiveReaderStub{}, nil)

	got, err := reader.GetProblem(t.Context(), auth.Actor{UserID: 8, Roles: []auth.Role{auth.RoleUser}}, 7, 0)
	if err != nil {
		t.Fatalf("GetProblem() error = %v", err)
	}
	if got.ID != 7 {
		t.Fatalf("GetProblem().ID = %d, want 7", got.ID)
	}
}

type problemAuthoringStoreStub struct {
	tx problemAuthoringTxStub
}

func (s *problemAuthoringStoreStub) GetProblem(context.Context, int64) (ProblemRecord, error) {
	return ProblemRecord{ID: 7, OwnerUserID: 3, Status: StatusDraft}, nil
}

func (s *problemAuthoringStoreStub) WithProblemAuthoringTx(ctx context.Context, fn func(context.Context, problemAuthoringTx) error) error {
	return fn(ctx, &s.tx)
}

type problemAuthoringTxStub struct {
	nextID int64
}

func (s *problemAuthoringTxStub) CreateProblem(_ context.Context, ownerUserID int64, input CreateProblemInput) (ProblemRecord, error) {
	s.nextID++
	return ProblemRecord{ID: s.nextID, OwnerUserID: ownerUserID, Title: input.Title, Status: StatusDraft}, nil
}

func (*problemAuthoringTxStub) LockProblemForUpdate(context.Context, int64) (ProblemRecord, error) {
	return ProblemRecord{ID: 7, OwnerUserID: 3, Status: StatusDraft}, nil
}

func (*problemAuthoringTxStub) UpdateProblem(_ context.Context, id int64, _ UpdateProblemInput, _ string) (ProblemRecord, error) {
	return ProblemRecord{ID: id, OwnerUserID: 3, Status: StatusDraft}, nil
}

func (*problemAuthoringTxStub) SetProblemStatus(_ context.Context, id int64, status string) (ProblemRecord, error) {
	return ProblemRecord{ID: id, OwnerUserID: 3, Status: status}, nil
}

func (*problemAuthoringTxStub) ArchiveProblem(_ context.Context, id int64) (ProblemRecord, error) {
	return ProblemRecord{ID: id, OwnerUserID: 3, Status: StatusDraft}, nil
}

func (*problemAuthoringTxStub) RestoreProblem(_ context.Context, id int64) (ProblemRecord, error) {
	return ProblemRecord{ID: id, OwnerUserID: 3, Status: StatusPublished}, nil
}

func (*problemAuthoringTxStub) RecordAudit(context.Context, audit.Event) error {
	return nil
}

func (*problemAuthoringTxStub) SaveProblemStatement(_ context.Context, id int64, input CreateStatementInput, _ string) (Statement, error) {
	return Statement{ProblemID: id, CreateStatementInput: input}, nil
}

func (*problemAuthoringTxStub) ReplaceProblemTags(context.Context, int64, []string) error { return nil }
func (*problemAuthoringTxStub) ClearCurrentTestcaseSet(context.Context, int64) error      { return nil }
func (*problemAuthoringTxStub) CreateTestcaseSet(_ context.Context, set TestcaseSetRecord) (TestcaseSetRecord, error) {
	return set, nil
}

func TestProblemAuthoringUsesOnlyAuthoringTransaction(t *testing.T) {
	store := &problemAuthoringStoreStub{}
	authoring := NewProblemAuthoring(store, testcaseArchiveWriterStub{})

	created, err := authoring.CreateProblem(t.Context(), auth.Actor{UserID: 3, Roles: []auth.Role{"author"}, Permissions: seededPermissions("author")}, CreateProblemInput{
		Title:         "Sum",
		Difficulty:    DifficultyEasy,
		Visibility:    VisibilityPrivate,
		TimeLimitMS:   1000,
		MemoryLimitKB: 65536,
	})
	if err != nil {
		t.Fatalf("CreateProblem() error = %v", err)
	}
	if created.ID == 0 || created.OwnerUserID != 3 {
		t.Fatalf("CreateProblem() = %+v", created)
	}
}

type problemCheckStoreStub struct{}

func (problemCheckStoreStub) GetProblem(context.Context, int64) (ProblemRecord, error) {
	return ProblemRecord{ID: 7, OwnerUserID: 3, Status: StatusDraft, TimeLimitMS: 1000, MemoryLimitKB: 262144}, nil
}

func (problemCheckStoreStub) GetCurrentTestcaseSet(context.Context, int64) (TestcaseSetRecord, error) {
	panic("a problem with no package should not try to load one")
}

func TestProblemCheckServiceUsesOnlyReadPorts(t *testing.T) {
	checks := NewProblemCheckService(problemCheckStoreStub{}, testcaseArchiveReaderStub{})
	result, err := checks.RunProblemCheck(t.Context(), testActor(3, "author"), 7)
	if err != nil || result.ProblemID != 7 || result.Summary.Valid {
		t.Fatalf("check=%+v err=%v", result, err)
	}
	assertFindingCodes(t, result.Findings, []string{"problem.statement_required", "problem.testcase_required"})
}

func TestProblemConstructorsRejectMissingRequiredDependencies(t *testing.T) {
	reader := NewProblemReader(problemReaderStoreStub{}, testcaseArchiveReaderStub{}, nil)
	authoring := NewProblemAuthoring(&problemAuthoringStoreStub{}, testcaseArchiveWriterStub{})
	checks := NewProblemCheckService(problemCheckStoreStub{}, testcaseArchiveReaderStub{})

	tests := []struct {
		name string
		new  func()
	}{
		{name: "reader store", new: func() { NewProblemReader(nil, testcaseArchiveReaderStub{}, nil) }},
		{name: "authoring store", new: func() { NewProblemAuthoring(nil, testcaseArchiveWriterStub{}) }},
		{name: "check store", new: func() { NewProblemCheckService(nil, testcaseArchiveReaderStub{}) }},
		{name: "service reader", new: func() { NewService(nil, authoring, checks) }},
		{name: "service authoring", new: func() { NewService(reader, nil, checks) }},
		{name: "service checks", new: func() { NewService(reader, authoring, nil) }},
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
