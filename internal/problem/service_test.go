package problem

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"SOJ/internal/apperror"
	"SOJ/internal/audit"
	"SOJ/internal/auth"
	"SOJ/internal/storage"
)

func TestProblemAuthorizationAllowsOwnerAndAdmin(t *testing.T) {
	repo := newFakeRepository()
	repo.problems[1] = ProblemRecord{ID: 1, OwnerUserID: 10, Status: StatusDraft, Visibility: VisibilityPrivate, TimeLimitMS: 1000, MemoryLimitKB: 262144}
	store := &fakeStorage{}
	service := newProblemService(repo, store)
	title := "Updated"

	_, err := service.UpdateProblem(context.Background(), auth.Actor{UserID: 20, Roles: []auth.Role{auth.RoleUser}}, 1, UpdateProblemInput{Title: &title})
	assertAppCode(t, err, "problem.forbidden")

	if _, err := service.UpdateProblem(context.Background(), auth.Actor{UserID: 10, Roles: []auth.Role{"author"}, Permissions: seededPermissions("author")}, 1, UpdateProblemInput{Title: &title}); err != nil {
		t.Fatalf("owner update failed: %v", err)
	}
	if _, err := service.UpdateProblem(context.Background(), auth.Actor{UserID: 99, Roles: []auth.Role{"admin"}, Permissions: seededPermissions("admin")}, 1, UpdateProblemInput{Title: &title}); err != nil {
		t.Fatalf("admin update failed: %v", err)
	}
}

func newProblemService(repo *fakeRepository, objectStore *fakeStorage) *Service {
	var readerArchives testcaseArchiveReader
	var authoringArchives testcaseArchiveWriter
	if objectStore != nil {
		readerArchives = objectStore
		authoringArchives = objectStore
	}
	return NewService(
		NewProblemReader(repo, readerArchives, nil),
		NewProblemAuthoring(repo, authoringArchives),
		NewProblemCheckService(repo, readerArchives),
	)
}

func TestAuthorizeProblemRejudgeUsesOperatorPermission(t *testing.T) {
	repo := newFakeRepository()
	repo.problems[1] = ProblemRecord{ID: 1, OwnerUserID: 10, Status: StatusPublished, Visibility: VisibilityPublic}
	service := newProblemService(repo, &fakeStorage{})

	if err := service.AuthorizeProblemRejudge(t.Context(), auth.Actor{UserID: 10, Roles: []auth.Role{auth.RoleUser}}, 1); err == nil {
		t.Fatal("ordinary user should not rejudge a problem")
	}
	if err := service.AuthorizeProblemRejudge(t.Context(), auth.Actor{UserID: 10, Roles: []auth.Role{"operator"}, Permissions: seededPermissions("operator")}, 1); err != nil {
		t.Fatalf("operator authorization returned error: %v", err)
	}
	if err := service.AuthorizeProblemRejudge(t.Context(), auth.Actor{UserID: 99, Roles: []auth.Role{"admin"}, Permissions: seededPermissions("admin")}, 1); err != nil {
		t.Fatalf("admin authorization returned error: %v", err)
	}
	err := service.AuthorizeProblemRejudge(t.Context(), auth.Actor{UserID: 20, Roles: []auth.Role{auth.RoleUser}}, 1)
	assertAppCode(t, err, "problem.forbidden")
}

func TestUpdateProblemRejectsStatusMutation(t *testing.T) {
	repo := newFakeRepository()
	seedPublishableProblem(repo)
	service := newProblemService(repo, &fakeStorage{})
	status := StatusPublished

	_, err := service.UpdateProblem(t.Context(), auth.Actor{UserID: 10, Roles: []auth.Role{"author"}, Permissions: seededPermissions("author")}, 1, UpdateProblemInput{Status: &status})
	assertAppCode(t, err, "problem.status_managed_by_review")
}

func TestUpdateProblemTitle(t *testing.T) {
	author := auth.Actor{UserID: 10, Roles: []auth.Role{"author"}, Permissions: seededPermissions("author")}
	for _, blank := range []string{"", "   "} {
		repo := newFakeRepository()
		repo.problems[1] = ProblemRecord{ID: 1, OwnerUserID: 10, Title: "Original", Status: StatusDraft, Visibility: VisibilityPrivate, TimeLimitMS: 1000, MemoryLimitKB: 262144}
		service := newProblemService(repo, &fakeStorage{})
		title := blank

		_, err := service.UpdateProblem(t.Context(), author, 1, UpdateProblemInput{Title: &title})
		assertAppCode(t, err, "problem.title_required")
		if got := repo.problems[1].Title; got != "Original" {
			t.Fatalf("title after rejected blank update = %q, want %q", got, "Original")
		}
	}

	repo := newFakeRepository()
	repo.problems[1] = ProblemRecord{ID: 1, OwnerUserID: 10, Title: "Original", Status: StatusDraft, Visibility: VisibilityPrivate, TimeLimitMS: 1000, MemoryLimitKB: 262144}
	service := newProblemService(repo, &fakeStorage{})
	if _, err := service.UpdateProblem(t.Context(), author, 1, UpdateProblemInput{}); err != nil {
		t.Fatalf("omitted title returned error: %v", err)
	}
	if got := repo.problems[1].Title; got != "Original" {
		t.Fatalf("title after omitted update = %q, want %q", got, "Original")
	}
	renamed := "Renamed"
	if _, err := service.UpdateProblem(t.Context(), author, 1, UpdateProblemInput{Title: &renamed}); err != nil {
		t.Fatalf("valid rename returned error: %v", err)
	}
	if got := repo.problems[1].Title; got != "Renamed" {
		t.Fatalf("title after rename = %q, want %q", got, "Renamed")
	}
}

func TestRestoreProblemRequiresManageAll(t *testing.T) {
	repo := newFakeRepository()
	seedPublishableProblem(repo)
	repo.problems[1] = ProblemRecord{ID: 1, OwnerUserID: 10, Status: StatusPublished, DeletedAt: time.Now(), Visibility: VisibilityPrivate}
	service := newProblemService(repo, &fakeStorage{})

	_, err := service.RestoreProblem(t.Context(), auth.Actor{UserID: 10, Roles: []auth.Role{"author"}, Permissions: seededPermissions("author")}, 1)
	assertAppCode(t, err, "problem.forbidden")
}

func TestRestoreProblemRejectsProblemThatIsNotArchived(t *testing.T) {
	repo := newFakeRepository()
	seedPublishableProblem(repo)
	service := newProblemService(repo, &fakeStorage{})

	_, err := service.RestoreProblem(t.Context(), auth.Actor{UserID: 99, Roles: []auth.Role{"admin"}, Permissions: seededPermissions("admin")}, 1)
	assertAppCode(t, err, "problem.not_archived")
}

func TestRestoreProblemReListsArchivedProblem(t *testing.T) {
	repo := newFakeRepository()
	seedPublishableProblem(repo)
	repo.problems[1] = ProblemRecord{ID: 1, OwnerUserID: 10, Status: StatusPublished, DeletedAt: time.Now(), Visibility: VisibilityPrivate}
	service := newProblemService(repo, &fakeStorage{})

	restored, err := service.RestoreProblem(t.Context(), auth.Actor{UserID: 99, Roles: []auth.Role{"admin"}, Permissions: seededPermissions("admin")}, 1)
	if err != nil {
		t.Fatalf("RestoreProblem() error = %v", err)
	}
	if restored.Status != StatusPublished || !restored.DeletedAt.IsZero() {
		t.Fatalf("RestoreProblem() status = %q, want %q", restored.Status, StatusPublished)
	}
}

func TestArchiveRestoreRefreshesSiteStats(t *testing.T) {
	actor := auth.Actor{UserID: 99, Roles: []auth.Role{"admin"}, Permissions: seededPermissions("admin")}
	commitErr := errors.New("commit failed")
	operations := []struct {
		name    string
		deleted bool
		change  func(*ProblemAuthoring, context.Context, auth.Actor, int64) (ProblemRecord, error)
	}{
		{"archive", false, (*ProblemAuthoring).ArchiveProblem},
		{"restore", true, (*ProblemAuthoring).RestoreProblem},
	}
	for _, op := range operations {
		t.Run(op.name, func(t *testing.T) {
			for _, tt := range []struct {
				name          string
				visibility    string
				commitErr     error
				wantRefreshes int
			}{
				{name: "public", visibility: VisibilityPublic, wantRefreshes: 1},
				{name: "private", visibility: VisibilityPrivate},
				{name: "failed commit", visibility: VisibilityPublic, commitErr: commitErr},
			} {
				t.Run(tt.name, func(t *testing.T) {
					store := &revisionTestStore{fakeRepository: newFakeRepository(), commitErr: tt.commitErr}
					store.problems[1] = ProblemRecord{ID: 1, OwnerUserID: actor.UserID, Status: StatusPublished, Visibility: tt.visibility}
					if op.deleted {
						p := store.problems[1]
						p.DeletedAt = time.Now()
						store.problems[1] = p
					}
					stats := &revisionStatsRecorder{store: store}
					authoring := NewProblemAuthoring(store, nil, WithAuthoringStatsRefresher(stats))

					problem, err := op.change(authoring, t.Context(), actor, 1)
					if !errors.Is(err, tt.commitErr) {
						t.Fatalf("change error = %v, want %v", err, tt.commitErr)
					}
					if err == nil && (problem.Status != StatusPublished || problem.DeletedAt.IsZero() != op.deleted) {
						t.Errorf("unexpected restored/archive status: %+v", problem)
					}
					if stats.beforeCommit || stats.calls != tt.wantRefreshes {
						t.Errorf("refresh calls = %d, before commit = %t, want %d after commit", stats.calls, stats.beforeCommit, tt.wantRefreshes)
					}
				})
			}
		})
	}
}

func TestProblemAuthoringStateReportsPublishBlockers(t *testing.T) {
	repo := newFakeRepository()
	repo.problems[1] = ProblemRecord{ID: 1, OwnerUserID: 10, Status: StatusDraft, Visibility: VisibilityPrivate, TimeLimitMS: 1000, MemoryLimitKB: 262144}
	service := newProblemService(repo, &fakeStorage{})

	state, err := service.GetProblemAuthoringState(t.Context(), auth.Actor{UserID: 10, Roles: []auth.Role{"author"}, Permissions: seededPermissions("author")}, 1)

	if err != nil {
		t.Fatalf("GetProblemAuthoringState returned error: %v", err)
	}
	if state.Publishable || state.Statement != nil || state.TestcaseSet != nil {
		t.Fatalf("unexpected state: %+v", state)
	}
	if got := blockerCodes(state.Blockers); strings.Join(got, ",") != "problem.statement_required,problem.testcase_required" {
		t.Fatalf("blockers = %v", got)
	}
}

func TestAnonymousProblemReadsFollowPublicVisibility(t *testing.T) {
	// 站点策略：题目是公共资产。`canReadProblem` 放行 published+public，
	// 匿名访客因此只读得到公开题；列表/翻页不再有登录墙，可见性由存储层过滤。
	repo := newFakeRepository()
	repo.problems[1] = ProblemRecord{ID: 1, Title: "Public", Status: StatusPublished, Visibility: VisibilityPublic, Statement: &Statement{ProblemID: 1}, CurrentTestcaseSetID: 7}
	repo.problems[2] = ProblemRecord{ID: 2, Title: "Draft", Status: StatusDraft, Visibility: VisibilityPrivate, TimeLimitMS: 1000, MemoryLimitKB: 262144}
	service := newProblemService(repo, &fakeStorage{})
	anonymous := auth.Anonymous("req")

	if _, err := service.ListProblems(t.Context(), anonymous, ListProblemsFilter{}); err != nil {
		t.Fatalf("anonymous ListProblems returned error: %v", err)
	}
	if _, err := service.ListProblemsByCursor(t.Context(), anonymous, ListProblemsFilter{}); err != nil {
		t.Fatalf("anonymous ListProblemsByCursor returned error: %v", err)
	}
	if _, err := service.GetProblem(t.Context(), anonymous, 1, 0); err != nil {
		t.Fatalf("anonymous GetProblem(public) returned error: %v", err)
	}
	if _, err := service.CurrentStatement(t.Context(), anonymous, 1, 0); err != nil {
		t.Fatalf("anonymous CurrentStatement(public) returned error: %v", err)
	}

	_, err := service.GetProblem(t.Context(), anonymous, 2, 0)
	assertAppCode(t, err, "problem.not_found")
}

func TestNormalizeListFilterScopesMineToActor(t *testing.T) {
	filter := normalizeListFilter(auth.Actor{UserID: 10, Roles: []auth.Role{"admin"}, Permissions: seededPermissions("admin")}, ListProblemsFilter{Mine: true})

	if filter.OwnerUserID != 10 || filter.IncludeAll {
		t.Fatalf("mine filter = %+v", filter)
	}
}

func TestListProblemsByCursorReturnsNextCursor(t *testing.T) {
	now := time.Date(2026, 7, 20, 10, 0, 0, 0, time.UTC)
	repo := newFakeRepository()
	repo.problems[2] = ProblemRecord{ID: 2, Title: "Second", Status: StatusPublished, Visibility: VisibilityPublic, CreatedAt: now.Add(-time.Minute)}
	repo.problems[1] = ProblemRecord{ID: 1, Title: "First", Status: StatusPublished, Visibility: VisibilityPublic, CreatedAt: now.Add(-2 * time.Minute)}
	service := newProblemService(repo, &fakeStorage{})

	viewer := auth.Actor{UserID: 30, Roles: []auth.Role{auth.RoleUser}, Permissions: seededPermissions(auth.RoleUser)}
	page, err := service.ListProblemsByCursor(context.Background(), viewer, ListProblemsFilter{PageSize: 1})
	if err != nil {
		t.Fatalf("ListProblemsByCursor returned error: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].ID != 2 {
		t.Fatalf("items = %+v, want problem 2", page.Items)
	}
	if page.NextCursor == nil || page.NextCursor.ID != 2 || !page.NextCursor.CreatedAt.Equal(repo.problems[2].CreatedAt) {
		t.Fatalf("next cursor = %+v, want problem 2 cursor", page.NextCursor)
	}

	second, err := service.ListProblemsByCursor(context.Background(), viewer, ListProblemsFilter{PageSize: 1, Cursor: page.NextCursor})
	if err != nil {
		t.Fatalf("second cursor page: %v", err)
	}
	if len(second.Items) != 1 || second.Items[0].ID != 1 || second.NextCursor != nil {
		t.Fatalf("second cursor page = %+v, want only problem 1 without next cursor", second)
	}
}

func TestStatementReplacesCurrentContent(t *testing.T) {
	repo := newFakeRepository()
	seedPublishableProblem(repo)
	service := newProblemService(repo, nil)
	actor := testActor(10, "author")
	for _, text := range []string{"## A", "    indented code\n"} {
		_, err := service.CreateStatement(t.Context(), actor, 1, CreateStatementInput{Content: text})
		if err != nil {
			t.Fatal(err)
		}
		got, err := service.CurrentStatement(t.Context(), actor, 1, 0)
		if err != nil || got.Content != text || got.Samples == nil {
			t.Fatalf("statement=%+v err=%v", got, err)
		}
	}
}

func uploadArchiveInput(archive []byte) UploadTestcaseInput {
	return UploadTestcaseInput{Source: bytes.NewReader(archive), Size: int64(len(archive))}
}

func TestUploadTestcaseArchiveValidationFailure(t *testing.T) {
	repo := newFakeRepository()
	repo.problems[1] = ProblemRecord{ID: 1, OwnerUserID: 10, Status: StatusDraft, Visibility: VisibilityPrivate, TimeLimitMS: 1000, MemoryLimitKB: 262144}
	store := &fakeStorage{}
	service := newProblemService(repo, store)

	// A lone input can never form a case, so the upload must fail before any
	// object is written.
	archive := zipArchive(t, map[string]string{"1.in": "1\n"})
	_, findings, err := service.UploadTestcaseArchive(context.Background(), auth.Actor{UserID: 10, Roles: []auth.Role{"author"}, Permissions: seededPermissions("author")}, 1, uploadArchiveInput(archive))
	assertAppCode(t, err, "testcase.archive_invalid")
	assertHTTPStatus(t, err, 422)
	if len(findings) == 0 || !hasFindingCode(findings, codeOutputMissing) {
		t.Fatalf("findings = %+v, want output_missing", findings)
	}
	if len(store.puts) != 0 {
		t.Fatalf("invalid archive should not be written to object storage")
	}

	appErr, ok := apperror.From(err)
	if !ok {
		t.Fatalf("expected app error, got %T", err)
	}
	details, ok := appErr.Details.(map[string]any)
	if !ok {
		t.Fatalf("error details = %#v, want findings map", appErr.Details)
	}
	if _, ok := details["findings"].([]Finding); !ok {
		t.Fatalf("error details findings = %#v", details["findings"])
	}
}

func TestUploadTestcaseArchiveRejectsIllegalFileName(t *testing.T) {
	repo := newFakeRepository()
	repo.problems[1] = ProblemRecord{ID: 1, OwnerUserID: 10, Status: StatusDraft, Visibility: VisibilityPrivate, TimeLimitMS: 1000, MemoryLimitKB: 262144}
	service := newProblemService(repo, &fakeStorage{})
	archive := zipArchive(t, map[string]string{
		"1.in":      "1\n",
		"1.ans":     "1\n",
		"README.md": "documentation\n",
	})

	_, findings, err := service.UploadTestcaseArchive(context.Background(), auth.Actor{UserID: 10, Roles: []auth.Role{"author"}, Permissions: seededPermissions("author")}, 1, uploadArchiveInput(archive))
	assertAppCode(t, err, "testcase.archive_invalid")
	assertHTTPStatus(t, err, 422)
	if !hasFindingCode(findings, codeFileNameInvalid) {
		t.Fatalf("findings = %+v, want file_name_invalid", findings)
	}
}

func TestUploadTestcaseArchiveReturnsWarnings(t *testing.T) {
	repo := newFakeRepository()
	repo.problems[1] = ProblemRecord{ID: 1, OwnerUserID: 10, Status: StatusDraft, Visibility: VisibilityPrivate, TimeLimitMS: 1000, MemoryLimitKB: 262144}
	service := newProblemService(repo, &fakeStorage{})
	archive := zipArchive(t, map[string]string{
		"1.in":      "1\n",
		"1.ans":     "1\n",
		".DS_Store": "metadata",
	})

	set, findings, err := service.UploadTestcaseArchive(context.Background(), auth.Actor{UserID: 10, Roles: []auth.Role{"author"}, Permissions: seededPermissions("author")}, 1, uploadArchiveInput(archive))
	if err != nil {
		t.Fatalf("UploadTestcaseArchive returned error: %v", err)
	}
	if set.CaseCount != 1 {
		t.Fatalf("case count = %d, want 1", set.CaseCount)
	}
	if len(findings) != 1 || findings[0].Code != codeFileIgnored || findings[0].Severity != ProblemCheckSeverityWarning {
		t.Fatalf("warnings = %+v, want one file_ignored warning", findings)
	}
}

func TestUploadTestcaseArchiveDeletesObjectWhenTransactionFails(t *testing.T) {
	repo := newFakeRepository()
	repo.failCreateTestcaseSet = true
	repo.problems[1] = ProblemRecord{ID: 1, OwnerUserID: 10, Status: StatusDraft, Visibility: VisibilityPrivate, TimeLimitMS: 1000, MemoryLimitKB: 262144}
	store := &fakeStorage{}
	service := newProblemService(repo, store)
	archive := zipArchive(t, map[string]string{"1.in": "1\n", "1.ans": "1\n"})

	_, _, err := service.UploadTestcaseArchive(context.Background(), auth.Actor{UserID: 10, Roles: []auth.Role{"author"}, Permissions: seededPermissions("author")}, 1, uploadArchiveInput(archive))
	if err == nil {
		t.Fatalf("expected transaction failure")
	}
	if len(store.deletes) != 1 {
		t.Fatalf("expected uploaded object to be deleted after transaction failure, got deletes=%v", store.deletes)
	}
}

func TestProblemRevisionRefreshesSiteStats(t *testing.T) {
	actor := auth.Actor{UserID: 10, Roles: []auth.Role{"author"}, Permissions: seededPermissions("author")}
	archive := zipArchive(t, map[string]string{"1.in": "1\n", "1.ans": "1\n"})
	revisions := []struct {
		name string
		save func(context.Context, *ProblemAuthoring) error
	}{
		{"statement", func(ctx context.Context, authoring *ProblemAuthoring) error {
			_, err := authoring.CreateStatement(ctx, actor, 1, CreateStatementInput{Content: "Revised statement"})
			return err
		}},
		{"testcases", func(ctx context.Context, authoring *ProblemAuthoring) error {
			_, _, err := authoring.UploadTestcaseArchive(ctx, actor, 1, uploadArchiveInput(archive))
			return err
		}},
	}
	commitErr := errors.New("revision commit failed")
	tests := []struct {
		name          string
		status        string
		visibility    string
		commitErr     error
		wantRefreshes int
	}{
		{name: "public published problem", status: StatusPublished, visibility: VisibilityPublic, wantRefreshes: 1},
		{name: "public draft", status: StatusDraft, visibility: VisibilityPublic},
		{name: "private published problem", status: StatusPublished, visibility: VisibilityPrivate},
		{name: "failed commit", status: StatusPublished, visibility: VisibilityPublic, commitErr: commitErr},
	}
	for _, revision := range revisions {
		t.Run(revision.name, func(t *testing.T) {
			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					store := &revisionTestStore{fakeRepository: newFakeRepository(), commitErr: tt.commitErr}
					store.problems[1] = ProblemRecord{ID: 1, OwnerUserID: actor.UserID, Status: tt.status, Visibility: tt.visibility}
					stats := &revisionStatsRecorder{store: store}
					authoring := NewProblemAuthoring(store, &fakeStorage{}, WithAuthoringStatsRefresher(stats))

					if err := revision.save(t.Context(), authoring); !errors.Is(err, tt.commitErr) {
						t.Fatalf("revision error = %v, want %v", err, tt.commitErr)
					}
					if tt.commitErr == nil && store.problems[1].Status != StatusDraft {
						t.Errorf("problem status = %q, want draft", store.problems[1].Status)
					}
					if stats.beforeCommit || stats.calls != tt.wantRefreshes {
						t.Errorf("refresh calls = %d, before commit = %t, want %d after commit", stats.calls, stats.beforeCommit, tt.wantRefreshes)
					}
				})
			}
		})
	}
}

type revisionTestStore struct {
	*fakeRepository
	commitErr error
	committed bool
}

func (s *revisionTestStore) WithProblemAuthoringTx(ctx context.Context, fn func(context.Context, problemAuthoringTx) error) error {
	if err := s.fakeRepository.WithProblemAuthoringTx(ctx, fn); err != nil {
		return err
	}
	s.committed = s.commitErr == nil
	return s.commitErr
}

type revisionStatsRecorder struct {
	store        *revisionTestStore
	calls        int
	beforeCommit bool
}

func (r *revisionStatsRecorder) Refresh(context.Context) {
	r.calls++
	r.beforeCommit = r.beforeCommit || !r.store.committed
}

func TestNormalizeListFilterKeepsOwnerPrivateVisibility(t *testing.T) {
	filter := normalizeListFilter(auth.Actor{UserID: 10, Roles: []auth.Role{auth.RoleUser}}, ListProblemsFilter{Status: StatusDraft, Page: 2, PageSize: 10})

	if filter.Status != StatusDraft {
		t.Fatalf("owner-visible list should preserve requested status, got %q", filter.Status)
	}
	if filter.Visibility != "" {
		t.Fatalf("owner-visible list should not force public visibility, got %q", filter.Visibility)
	}
	if filter.ViewerUserID != 10 || filter.IncludeAll {
		t.Fatalf("unexpected visibility scope: %+v", filter)
	}
	if filter.Limit != 10 || filter.Page != 2 {
		t.Fatalf("unexpected page normalization: limit=%d offset=%d", filter.Limit, filter.Offset)
	}
}

func TestGetCurrentTestcaseSetLoadsCasesFromArchive(t *testing.T) {
	repo := newFakeRepository()
	repo.problems[1] = ProblemRecord{ID: 1, OwnerUserID: 10, Status: StatusPublished, Visibility: VisibilityPublic, TimeLimitMS: 10000, MemoryLimitKB: 262144}
	archive := zipArchive(t, map[string]string{
		"2.in":  "2 3\n",
		"2.ans": "5\n",
		"1.in":  "1 1\n",
		"1.ans": "2\n",
	})
	store := &fakeStorage{}
	seedProblemCheckData(t, repo, store, `[{"input":"1 1","output":"2"}]`, archive, 2)
	service := newProblemService(repo, store)

	got, err := service.GetCurrentTestcaseSet(context.Background(), 1)
	if err != nil {
		t.Fatalf("GetCurrentTestcaseSet returned error: %v", err)
	}
	if got.ID != 7 || len(got.Cases) != 2 {
		t.Fatalf("set = %+v", got)
	}
	if got.Cases[0].InputKey != "1 1\n" || got.Cases[0].OutputKey != "2\n" {
		t.Fatalf("first case = %+v", got.Cases[0])
	}
	if got.Cases[1].InputKey != "2 3\n" || got.Cases[1].OutputKey != "5\n" {
		t.Fatalf("second case = %+v", got.Cases[1])
	}
	if got.Cases[0].TimeLimit != 10*time.Second || got.Cases[0].MemoryKB != 262144 {
		t.Fatalf("case limits = %s/%d, want 10s/262144", got.Cases[0].TimeLimit, got.Cases[0].MemoryKB)
	}
}

func TestGetCurrentTestcaseSetRequiresStorage(t *testing.T) {
	repo := newFakeRepository()
	seedPublishableProblem(repo)
	service := newProblemService(repo, nil)

	_, err := service.GetCurrentTestcaseSet(context.Background(), 1)
	assertAppCode(t, err, "service_unavailable")
}

func TestRunProblemCheckRequiresOwnerOrAdmin(t *testing.T) {
	repo := newFakeRepository()
	store := &fakeStorage{}
	seedProblemCheckData(t, repo, store, `[]`, zipArchive(t, map[string]string{
		"1.in":  "1\n",
		"1.ans": "1\n",
	}), 1)
	service := newProblemService(repo, store)

	_, err := service.RunProblemCheck(context.Background(), auth.Actor{UserID: 20, Roles: []auth.Role{auth.RoleUser}}, 1)
	assertAppCode(t, err, "problem.forbidden")

	if _, err := service.RunProblemCheck(context.Background(), auth.Actor{UserID: 10, Roles: []auth.Role{"author"}, Permissions: seededPermissions("author")}, 1); err != nil {
		t.Fatalf("owner check failed: %v", err)
	}
	if _, err := service.RunProblemCheck(context.Background(), auth.Actor{UserID: 99, Roles: []auth.Role{"admin"}, Permissions: seededPermissions("admin")}, 1); err != nil {
		t.Fatalf("admin check failed: %v", err)
	}
}

func TestRunProblemCheckReportsArchiveFindings(t *testing.T) {
	tests := []struct {
		name      string
		archive   []byte
		caseCount int32
		wantCodes []string
	}{
		{
			name:      "unreadable storage object",
			archive:   nil,
			caseCount: 1,
			wantCodes: []string{"testcase.storage_unreadable"},
		},
		{
			name:      "invalid zip",
			archive:   []byte("not a zip"),
			caseCount: 1,
			wantCodes: []string{"testcase.zip_invalid"},
		},
		{
			name:      "empty archive",
			archive:   zipArchive(t, nil),
			caseCount: 1,
			wantCodes: []string{"testcase.archive_empty", "testcase.case_count_mismatch"},
		},
		{
			name: "missing pairs and case count mismatch",
			archive: zipArchive(t, map[string]string{
				"1.in":  "1\n",
				"2.ans": "2\n",
			}),
			caseCount: 2,
			wantCodes: []string{"testcase.output_missing", "testcase.input_missing", "testcase.archive_empty", "testcase.case_count_mismatch"},
		},
		{
			name: "high compression ratio",
			archive: zipArchive(t, map[string]string{
				"1.in":  strings.Repeat("a", 1<<20),
				"1.ans": "1\n",
			}),
			caseCount: 1,
			wantCodes: []string{"testcase.compression_ratio_exceeded"},
		},
		{
			name: "valid archive has no findings",
			archive: zipArchive(t, map[string]string{
				"1.in":  "1\n",
				"1.ans": "1\n",
			}),
			caseCount: 1,
			wantCodes: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo, store := newFakeRepository(), &fakeStorage{}
			seedProblemCheckData(t, repo, store, `[]`, tt.archive, tt.caseCount)
			result, err := newProblemService(repo, store).RunProblemCheck(t.Context(), testActor(10, "author"), 1)
			if err != nil {
				t.Fatal(err)
			}
			assertFindingCodes(t, result.Findings, tt.wantCodes)
			if result.Summary.Valid != (len(tt.wantCodes) == 0) || result.Summary.ErrorCount != len(tt.wantCodes) {
				t.Fatalf("summary = %+v, want %d errors", result.Summary, len(tt.wantCodes))
			}
			data, err := json.Marshal(result)
			if err != nil || bytes.Contains(data, []byte("cases.zip")) {
				t.Fatalf("check leaks key or marshal failed: %s %v", data, err)
			}
		})
	}
}

func testActor(id int64, role auth.Role) auth.Actor {
	return auth.Actor{UserID: id, Roles: []auth.Role{role}, Permissions: seededPermissions(role)}
}

func seedPublishableProblem(repo *fakeRepository) {
	repo.problems[1] = ProblemRecord{
		ID: 1, OwnerUserID: 10, Title: "A", Status: StatusDraft, Visibility: VisibilityPrivate,
		Difficulty: DifficultyMedium, TimeLimitMS: 10000, MemoryLimitKB: 262144, CurrentTestcaseSetID: 7,
		Statement: &Statement{ProblemID: 1, Title: "A", CreateStatementInput: CreateStatementInput{Content: "Markdown", Samples: []SampleInput{}}},
	}
	repo.testcaseSets[7] = TestcaseSetRecord{StorageKey: "cases.zip", TestcaseSetResponse: TestcaseSetResponse{
		ID: 7, ProblemID: 1, CaseCount: 1, SizeBytes: 1, UploadedByUserID: 10, ChecksumSHA256: sha256Hex([]byte("a")), IsCurrent: true,
	}}
}

func seedProblemCheckData(t testing.TB, repo *fakeRepository, store *fakeStorage, samples string, archive []byte, count int32) {
	t.Helper()
	seedPublishableProblem(repo)
	if err := json.Unmarshal([]byte(samples), &repo.problems[1].Statement.Samples); err != nil {
		t.Fatal(err)
	}
	set := repo.testcaseSets[7]
	if archive != nil {
		set.ChecksumSHA256 = sha256Hex(archive)
		set.SizeBytes = int64(len(archive))
		store.objects = map[string][]byte{set.StorageKey: archive}
	}
	set.CaseCount = count
	repo.testcaseSets[7] = set
}

func blockerCodes(blockers []ProblemAuthoringBlocker) []string {
	codes := make([]string, 0, len(blockers))
	for _, blocker := range blockers {
		codes = append(codes, blocker.Code)
	}
	sort.Strings(codes)
	return codes
}

func assertFindingCodes(t *testing.T, findings []Finding, want []string) {
	t.Helper()
	got := make([]string, 0, len(findings))
	for _, finding := range findings {
		got = append(got, finding.Code)
		if finding.Severity != ProblemCheckSeverityError {
			t.Fatalf("finding %s severity = %s, want error", finding.Code, finding.Severity)
		}
	}
	sort.Strings(got)
	want = append([]string(nil), want...)
	sort.Strings(want)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("finding codes = %v, want %v; findings=%+v", got, want, findings)
	}
}

func TestProblemAuthoringStateExposesFlowAndBlockerSteps(t *testing.T) {
	repo := newFakeRepository()
	repo.problems[1] = ProblemRecord{ID: 1, OwnerUserID: 10, Status: StatusDraft, Visibility: VisibilityPrivate, TimeLimitMS: 1000, MemoryLimitKB: 262144}
	service := newProblemService(repo, &fakeStorage{})

	state, err := service.GetProblemAuthoringState(t.Context(), auth.Actor{UserID: 10, Roles: []auth.Role{"author"}, Permissions: seededPermissions("author")}, 1)
	if err != nil {
		t.Fatalf("GetProblemAuthoringState returned error: %v", err)
	}
	if state.Flow.CurrentStep != AuthoringStepStatement || state.Flow.Remaining != 3 {
		t.Fatalf("flow = %+v", state.Flow)
	}
	wantSteps := map[string]string{
		AuthoringStepCreate:    AuthoringStepStatusDone,
		AuthoringStepStatement: AuthoringStepStatusTodo,
		AuthoringStepTestcase:  AuthoringStepStatusTodo,
		AuthoringStepReview:    AuthoringStepStatusTodo,
	}
	for _, step := range state.Flow.Steps {
		if wantSteps[step.Key] != step.Status {
			t.Fatalf("step %s = %s, want %s", step.Key, step.Status, wantSteps[step.Key])
		}
	}
	steps := map[string]string{}
	for _, blocker := range state.Blockers {
		steps[blocker.Code] = blocker.Step
	}
	if steps["problem.statement_required"] != AuthoringStepStatement || steps["problem.testcase_required"] != AuthoringStepTestcase {
		t.Fatalf("blocker steps = %+v", steps)
	}
}

func TestListProblemsBatchesTagLookup(t *testing.T) {
	repo := newFakeRepository()
	repo.problems[1] = ProblemRecord{ID: 1, Title: "First", Status: StatusPublished, Visibility: VisibilityPublic}
	repo.problems[2] = ProblemRecord{ID: 2, Title: "Second", Status: StatusPublished, Visibility: VisibilityPublic}
	repo.tags[1] = []Tag{{ID: 1, Name: "array"}}
	repo.tags[2] = []Tag{{ID: 2, Name: "dp"}}
	service := newProblemService(repo, &fakeStorage{})

	list, err := service.ListProblems(t.Context(), auth.Actor{Roles: []auth.Role{"admin"}, Permissions: seededPermissions("admin")}, ListProblemsFilter{})
	if err != nil {
		t.Fatalf("ListProblems returned error: %v", err)
	}
	if repo.tagBatchCalls != 1 {
		t.Fatalf("tag batch calls = %d, want 1", repo.tagBatchCalls)
	}
	byID := map[int64][]Tag{}
	for _, item := range list.Items {
		byID[item.ID] = item.Tags
	}
	if len(byID[1]) != 1 || byID[1][0].Name != "array" || len(byID[2]) != 1 || byID[2][0].Name != "dp" {
		t.Fatalf("tags = %+v", byID)
	}
}

func TestCreateStatementValidatesSamplesAndMirrorsTitle(t *testing.T) {
	repo := newFakeRepository()
	repo.problems[1] = ProblemRecord{ID: 1, OwnerUserID: 10, Title: "Two Sum", Status: StatusDraft, Visibility: VisibilityPrivate, TimeLimitMS: 1000, MemoryLimitKB: 262144}
	service := newProblemService(repo, &fakeStorage{})
	actor := auth.Actor{UserID: 10, Roles: []auth.Role{"author"}, Permissions: seededPermissions("author")}

	_, err := service.CreateStatement(t.Context(), actor, 1, CreateStatementInput{
		Content: "desc",
		Samples: []SampleInput{{Input: "", Output: "1"}},
	})
	assertAppCode(t, err, "statement.sample_invalid")

	_, err = service.CreateStatement(t.Context(), actor, 1, CreateStatementInput{
		Content: "desc",
		Samples: []SampleInput{{Input: strings.Repeat("a", maxSampleFieldBytes+1), Output: "1"}},
	})
	assertAppCode(t, err, "statement.sample_too_large")

	created, err := service.CreateStatement(t.Context(), actor, 1, CreateStatementInput{
		Content: "desc",
		Samples: []SampleInput{{Input: "1 1\n", Output: "2\n", Explanation: "sum"}},
	})
	if err != nil {
		t.Fatalf("CreateStatement returned error: %v", err)
	}
	if created.Title != "Two Sum" {
		t.Fatalf("statement title = %q, want problem title", created.Title)
	}
}

func TestCreateStatementSampleFieldByteLimits(t *testing.T) {
	repo := newFakeRepository()
	repo.problems[1] = ProblemRecord{ID: 1, OwnerUserID: 10, Title: "Two Sum", Status: StatusDraft, Visibility: VisibilityPrivate, TimeLimitMS: 1000, MemoryLimitKB: 262144}
	service := newProblemService(repo, &fakeStorage{})
	actor := auth.Actor{UserID: 10, Roles: []auth.Role{"author"}, Permissions: seededPermissions("author")}

	exact := strings.Repeat("a", maxSampleFieldBytes)
	created, err := service.CreateStatement(t.Context(), actor, 1, CreateStatementInput{
		Content: "desc",
		Samples: []SampleInput{{Input: exact, Output: "1", Explanation: exact}},
	})
	if err != nil {
		t.Fatalf("CreateStatement at exact byte limit returned error: %v", err)
	}
	if created.Title != "Two Sum" {
		t.Fatalf("statement title = %q, want problem title after exact-limit accept", created.Title)
	}

	// "你" is 3 UTF-8 bytes, so this explanation is one byte over the 64 KiB limit.
	over := strings.Repeat("a", maxSampleFieldBytes-2) + "你"
	if len(over) != maxSampleFieldBytes+1 {
		t.Fatalf("precondition: oversized explanation is %d bytes, want %d", len(over), maxSampleFieldBytes+1)
	}
	_, err = service.CreateStatement(t.Context(), actor, 1, CreateStatementInput{
		Content: "desc",
		Samples: []SampleInput{{Input: "1", Output: "1", Explanation: over}},
	})
	assertAppCode(t, err, "statement.sample_too_large")
}

func TestProblemInputValidation(t *testing.T) {
	actor := testActor(10, "author")
	service := newProblemService(newFakeRepository(), nil)
	for _, tc := range []struct {
		in   CreateProblemInput
		code string
	}{
		{CreateProblemInput{Title: " "}, "problem.title_required"},
		{CreateProblemInput{Title: strings.Repeat("题", 256)}, "problem.title_invalid"},
		{CreateProblemInput{Title: "x", Difficulty: "1"}, "problem.difficulty_invalid"},
		{CreateProblemInput{Title: "x", Difficulty: "expert"}, "problem.difficulty_invalid"},
		{CreateProblemInput{Title: "x", Visibility: "everyone"}, "problem.visibility_invalid"},
		{CreateProblemInput{Title: "x", TimeLimitMS: -1}, "problem.time_limit_invalid"},
		{CreateProblemInput{Title: "x", MemoryLimitKB: -1}, "problem.memory_limit_invalid"},
		{CreateProblemInput{Title: "x", Tags: []string{"  "}}, "tag.name_required"},
		{CreateProblemInput{Title: "x", Tags: []string{strings.Repeat("中", 65)}}, "tag.name_invalid"},
		{CreateProblemInput{Title: "x", Tags: []string{"C++", " c++ "}}, "tag.duplicate"},
	} {
		_, err := service.CreateProblem(t.Context(), actor, tc.in)
		assertAppCode(t, err, tc.code)
	}
	created, err := service.CreateProblem(t.Context(), actor, CreateProblemInput{
		Title: strings.Repeat("题", 255), Tags: []string{" C++ ", "C#", "C", strings.Repeat("中", 64)},
	})
	if err != nil || created.Status != StatusDraft || created.Visibility != VisibilityPrivate ||
		created.Difficulty != DifficultyMedium || created.TimeLimitMS != 1000 || created.MemoryLimitKB != 262144 {
		t.Fatalf("created = %+v err=%v", created, err)
	}
	for _, tc := range []struct {
		in   CreateStatementInput
		code string
	}{
		{CreateStatementInput{Content: " "}, "statement.content_required"},
		{CreateStatementInput{Content: "Markdown", Source: strings.Repeat("源", 256)}, "statement.source_invalid"},
		{CreateStatementInput{Content: "Markdown", Samples: []SampleInput{{Input: "1", Output: " "}}}, "statement.sample_invalid"},
	} {
		_, err = service.CreateStatement(t.Context(), actor, created.ID, tc.in)
		assertAppCode(t, err, tc.code)
	}
}

type fakeRepository struct {
	txMu                  sync.Mutex
	mu                    sync.RWMutex
	problems              map[int64]ProblemRecord
	testcaseSets          map[int64]TestcaseSetRecord
	tags                  map[int64][]Tag
	nextProblemID         int64
	nextTagID             int64
	nextTestcaseID        int64
	failCreateTestcaseSet bool
	lastListFilter        ListProblemsFilter
	tagBatchCalls         int
}

func newFakeRepository() *fakeRepository {
	return &fakeRepository{
		problems:     map[int64]ProblemRecord{},
		testcaseSets: map[int64]TestcaseSetRecord{},
		tags:         map[int64][]Tag{},
	}
}

func (r *fakeRepository) WithProblemAuthoringTx(ctx context.Context, fn func(context.Context, problemAuthoringTx) error) error {
	r.txMu.Lock()
	defer r.txMu.Unlock()
	return fn(ctx, r)
}

func (r *fakeRepository) CreateProblem(ctx context.Context, ownerUserID int64, input CreateProblemInput) (ProblemRecord, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.nextProblemID++
	p := ProblemRecord{
		ID:            r.nextProblemID,
		OwnerUserID:   ownerUserID,
		Title:         input.Title,
		Difficulty:    input.Difficulty,
		Visibility:    input.Visibility,
		Status:        StatusDraft,
		TimeLimitMS:   input.TimeLimitMS,
		MemoryLimitKB: input.MemoryLimitKB,
	}
	r.problems[p.ID] = p
	return p, nil
}

func (r *fakeRepository) GetProblem(ctx context.Context, id int64) (ProblemRecord, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	p, ok := r.problems[id]
	if !ok {
		return ProblemRecord{}, apperror.NotFound("problem.not_found", "problem not found")
	}
	return p, nil
}

func (r *fakeRepository) ListProblems(ctx context.Context, filter ListProblemsFilter) ([]ProblemRecord, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.lastListFilter = filter
	items := make([]ProblemRecord, 0)
	for _, problem := range r.problems {
		if filter.OwnerUserID > 0 && problem.OwnerUserID != filter.OwnerUserID {
			continue
		}
		items = append(items, problem)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].ID > items[j].ID })
	return items, nil
}

func (r *fakeRepository) ListProblemsByCursor(ctx context.Context, filter ListProblemsFilter) ([]ProblemRecord, error) {
	return r.listProblemsByCursor(ctx, filter)
}

func (r *fakeRepository) listProblemsByCursor(ctx context.Context, filter ListProblemsFilter) ([]ProblemRecord, error) {
	items, err := r.ListProblems(ctx, filter)
	if err != nil {
		return nil, err
	}
	cursor := filter.Cursor
	if cursor == nil {
		cursor = &ProblemCursor{CreatedAt: time.Date(9999, time.December, 31, 23, 59, 59, 999999999, time.UTC), ID: 1<<63 - 1}
	}
	items = items[:0]
	for _, problem := range r.problems {
		if filter.OwnerUserID > 0 && problem.OwnerUserID != filter.OwnerUserID {
			continue
		}
		if problem.CreatedAt.After(cursor.CreatedAt) || (problem.CreatedAt.Equal(cursor.CreatedAt) && problem.ID >= cursor.ID) {
			continue
		}
		items = append(items, problem)
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].CreatedAt.Equal(items[j].CreatedAt) {
			return items[i].ID > items[j].ID
		}
		return items[i].CreatedAt.After(items[j].CreatedAt)
	})
	if filter.Limit > 0 && len(items) > int(filter.Limit) {
		items = items[:filter.Limit]
	}
	return items, nil
}

func (r *fakeRepository) CountProblems(ctx context.Context, filter ListProblemsFilter) (int64, error) {
	items, err := r.ListProblems(ctx, filter)
	return int64(len(items)), err
}

func (r *fakeRepository) UpdateProblem(ctx context.Context, id int64, input UpdateProblemInput, status string) (ProblemRecord, error) {
	p, err := r.GetProblem(ctx, id)
	if err != nil {
		return ProblemRecord{}, err
	}
	if input.Title != nil {
		p.Title = *input.Title
	}
	p.Status = status
	if input.Visibility != nil {
		p.Visibility = *input.Visibility
	}
	if input.Difficulty != nil {
		p.Difficulty = *input.Difficulty
	}
	if input.MemoryLimitKB != nil {
		p.MemoryLimitKB = *input.MemoryLimitKB
	}
	if input.TimeLimitMS != nil {
		p.TimeLimitMS = *input.TimeLimitMS
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.problems[id] = p
	return p, nil
}

func (r *fakeRepository) SetProblemStatus(ctx context.Context, id int64, status string) (ProblemRecord, error) {
	p, err := r.GetProblem(ctx, id)
	if err != nil {
		return ProblemRecord{}, err
	}
	p.Status = status
	r.mu.Lock()
	defer r.mu.Unlock()
	r.problems[id] = p
	return p, nil
}

func (r *fakeRepository) ArchiveProblem(ctx context.Context, id int64) (ProblemRecord, error) {
	p, err := r.GetProblem(ctx, id)
	if err != nil {
		return ProblemRecord{}, err
	}
	p.DeletedAt = time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.problems[id] = p
	return p, nil
}

func (r *fakeRepository) RestoreProblem(ctx context.Context, id int64) (ProblemRecord, error) {
	p, err := r.GetProblem(ctx, id)
	if err != nil {
		return ProblemRecord{}, err
	}
	p.DeletedAt = time.Time{}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.problems[id] = p
	return p, nil
}

func (r *fakeRepository) RecordAudit(context.Context, audit.Event) error {
	return nil
}

func (r *fakeRepository) LockProblemForUpdate(ctx context.Context, id int64) (ProblemRecord, error) {
	return r.GetProblem(ctx, id)
}

func (r *fakeRepository) SaveProblemStatement(ctx context.Context, id int64, input CreateStatementInput, status string) (Statement, error) {
	p := r.problems[id]
	p.Statement = &Statement{ProblemID: id, Title: p.Title, CreateStatementInput: input}
	p.Status = status
	r.problems[id] = p
	return *p.Statement, nil
}

func (r *fakeRepository) ReplaceProblemTags(ctx context.Context, id int64, names []string) error {
	r.tags[id] = nil
	for _, name := range names {
		r.nextTagID++
		r.tags[id] = append(r.tags[id], Tag{ID: r.nextTagID, Name: name})
	}
	return nil
}

func (r *fakeRepository) ListProblemTagsByProblemIDs(ctx context.Context, problemIDs []int64) (map[int64][]Tag, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.tagBatchCalls++
	grouped := make(map[int64][]Tag, len(problemIDs))
	for _, problemID := range problemIDs {
		grouped[problemID] = append([]Tag(nil), r.tags[problemID]...)
	}
	return grouped, nil
}

func (r *fakeRepository) ClearCurrentTestcaseSet(ctx context.Context, id int64) error {
	p := r.problems[id]
	if p.CurrentTestcaseSetID != 0 {
		set := r.testcaseSets[p.CurrentTestcaseSetID]
		set.IsCurrent = false
		r.testcaseSets[set.ID] = set
		p.CurrentTestcaseSetID = 0
		r.problems[id] = p
	}
	return nil
}

func (r *fakeRepository) CreateTestcaseSet(ctx context.Context, set TestcaseSetRecord) (TestcaseSetRecord, error) {
	if r.failCreateTestcaseSet {
		return TestcaseSetRecord{}, errors.New("set insert failed")
	}
	r.nextTestcaseID++
	set.ID = r.nextTestcaseID
	set.UploadedAt = time.Now()
	r.testcaseSets[set.ID] = set
	p := r.problems[set.ProblemID]
	p.CurrentTestcaseSetID = set.ID
	r.problems[p.ID] = p
	return set, nil
}

func (r *fakeRepository) GetCurrentTestcaseSet(ctx context.Context, problemID int64) (TestcaseSetRecord, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	id := r.problems[problemID].CurrentTestcaseSetID
	if id == 0 {
		return TestcaseSetRecord{}, apperror.NotFound("problem.not_found", "problem not found")
	}
	return r.testcaseSets[id], nil
}

func (r *fakeRepository) GetProblemStats(ctx context.Context, problemID int64) (ProblemStats, error) {
	return ProblemStats{}, errors.New("not implemented")
}

func (r *fakeRepository) ListProblemSubmissionCounts(ctx context.Context, problemIDs []int64) (map[int64]ProblemSubmissionCounts, error) {
	return map[int64]ProblemSubmissionCounts{}, nil
}

type fakeStorage struct {
	mu      sync.Mutex
	puts    []string
	deletes []string
	objects map[string][]byte
}

func (s *fakeStorage) Put(ctx context.Context, object storage.Object) (storage.ObjectInfo, error) {
	var data []byte
	if object.Body != nil {
		data, _ = io.ReadAll(object.Body)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.puts = append(s.puts, object.Key)
	if s.objects == nil {
		s.objects = make(map[string][]byte)
	}
	s.objects[object.Key] = append([]byte(nil), data...)
	return storage.ObjectInfo{Key: object.Key, Size: object.Size, ContentType: object.ContentType}, nil
}

func (s *fakeStorage) Get(ctx context.Context, key string) (io.ReadCloser, storage.ObjectInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, ok := s.objects[key]
	if !ok {
		return nil, storage.ObjectInfo{}, apperror.NotFound("testcase.archive_not_found", "testcase archive not found")
	}
	return io.NopCloser(bytes.NewReader(data)), storage.ObjectInfo{Key: key, Size: int64(len(data))}, nil
}

func (s *fakeStorage) Delete(ctx context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deletes = append(s.deletes, key)
	delete(s.objects, key)
	return nil
}

func (s *fakeStorage) Stat(ctx context.Context, key string) (storage.ObjectInfo, error) {
	return storage.ObjectInfo{}, errors.New("not implemented")
}

func zipArchive(t testing.TB, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	writer := zip.NewWriter(&buf)
	for name, content := range files {
		file, err := writer.Create(name)
		if err != nil {
			t.Fatalf("create zip entry: %v", err)
		}
		if _, err := file.Write([]byte(content)); err != nil {
			t.Fatalf("write zip entry: %v", err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}
	return buf.Bytes()
}

func assertAppCode(t *testing.T, err error, code string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error code %s, got nil", code)
	}
	appErr, ok := apperror.From(err)
	if !ok {
		t.Fatalf("expected app error %s, got %T %v", code, err, err)
	}
	if !strings.EqualFold(appErr.Code, code) {
		t.Fatalf("expected error code %s, got %s", code, appErr.Code)
	}
}

func assertHTTPStatus(t *testing.T, err error, status int) {
	t.Helper()
	appErr, ok := apperror.From(err)
	if !ok {
		t.Fatalf("expected app error, got %T %v", err, err)
	}
	if appErr.HTTPStatus != status {
		t.Fatalf("expected HTTP status %d, got %d", status, appErr.HTTPStatus)
	}
}

type failingBodyReader struct{}

func (failingBodyReader) Read([]byte) (int, error) {
	return 0, errors.New("disk I/O error")
}

type applicationErrorBodyReader struct{}

func (applicationErrorBodyReader) Read([]byte) (int, error) {
	return 0, apperror.New("storage.read_failed", "disk I/O error", http.StatusInternalServerError)
}

type failingArchiveReader struct {
	body io.ReadCloser
}

func (r failingArchiveReader) Get(context.Context, string) (io.ReadCloser, storage.ObjectInfo, error) {
	return r.body, storage.ObjectInfo{}, nil
}

func TestRunProblemCheckReportsFailedArchiveReadAsUnreadable(t *testing.T) {
	repo := newFakeRepository()
	store := &fakeStorage{}
	seedProblemCheckData(t, repo, store, `[]`, zipArchive(t, map[string]string{
		"1.in":  "1 1\n",
		"1.ans": "2\n",
	}), 1)
	service := newProblemService(repo, store)
	service.checks.archives = failingArchiveReader{body: io.NopCloser(failingBodyReader{})}

	result, err := service.RunProblemCheck(context.Background(), auth.Actor{UserID: 10, Roles: []auth.Role{"author"}, Permissions: seededPermissions("author")}, 1)
	if err != nil {
		t.Fatalf("RunProblemCheck returned error: %v", err)
	}

	assertFindingCodes(t, result.Findings, []string{"testcase.storage_unreadable"})
	summary := result.Summary
	if summary.StorageReadable || summary.ZipReadable || summary.Valid {
		t.Fatalf("summary = %+v, want storage_readable false, zip_readable false, valid false", summary)
	}
}

func TestRunProblemCheckDoesNotTreatOtherAppErrorsAsReadableStorage(t *testing.T) {
	repo := newFakeRepository()
	store := &fakeStorage{}
	seedProblemCheckData(t, repo, store, `[]`, zipArchive(t, map[string]string{
		"1.in":  "1 1\n",
		"1.ans": "2\n",
	}), 1)
	service := newProblemService(repo, store)
	service.checks.archives = failingArchiveReader{body: io.NopCloser(applicationErrorBodyReader{})}

	result, err := service.RunProblemCheck(context.Background(), auth.Actor{UserID: 10, Roles: []auth.Role{"author"}, Permissions: seededPermissions("author")}, 1)
	if err != nil {
		t.Fatalf("RunProblemCheck returned error: %v", err)
	}
	assertFindingCodes(t, result.Findings, []string{"testcase.storage_unreadable"})
	if summary := result.Summary; summary.StorageReadable || summary.ZipReadable || summary.Valid {
		t.Fatalf("summary = %+v, want storage_readable false, zip_readable false, valid false", summary)
	}
}

type countingZeroReader struct {
	remaining int64
	read      int64
}

func (r *countingZeroReader) Read(p []byte) (int, error) {
	if r.remaining == 0 {
		return 0, io.EOF
	}
	n := len(p)
	if int64(n) > r.remaining {
		n = int(r.remaining)
	}
	clear(p[:n])
	r.remaining -= int64(n)
	r.read += int64(n)
	return n, nil
}

type streamingArchiveReader struct {
	body io.ReadCloser
}

func (r streamingArchiveReader) Get(context.Context, string) (io.ReadCloser, storage.ObjectInfo, error) {
	return r.body, storage.ObjectInfo{}, nil
}

func TestRunProblemCheckReportsOversizedArchiveAsReadable(t *testing.T) {
	repo := newFakeRepository()
	store := &fakeStorage{}
	seedProblemCheckData(t, repo, store, `[]`, nil, 1)
	set := repo.testcaseSets[7]
	set.SizeBytes = MaxTestcaseArchiveBytes
	repo.testcaseSets[7] = set
	// Provide more than cap+1 bytes so the assertion below fails if the read limit is removed.
	body := &countingZeroReader{remaining: MaxTestcaseArchiveBytes + 2}
	service := newProblemService(repo, store)
	service.checks.archives = streamingArchiveReader{body: io.NopCloser(body)}

	result, err := service.RunProblemCheck(context.Background(), auth.Actor{UserID: 10, Roles: []auth.Role{"author"}, Permissions: seededPermissions("author")}, 1)
	if err != nil {
		t.Fatalf("RunProblemCheck returned error: %v", err)
	}
	assertFindingCodes(t, result.Findings, []string{codeArchiveTooLarge})
	if summary := result.Summary; !summary.StorageReadable || summary.ZipReadable || summary.Valid {
		t.Fatalf("summary = %+v, want storage_readable true, zip_readable false, valid false", summary)
	}
	if body.read != MaxTestcaseArchiveBytes+1 {
		t.Fatalf("read %d bytes, want limit plus one byte (%d)", body.read, MaxTestcaseArchiveBytes+1)
	}
}

func TestRunProblemCheckReportsInvalidZipAsReadableStorage(t *testing.T) {
	repo := newFakeRepository()
	store := &fakeStorage{}
	seedProblemCheckData(t, repo, store, `[]`, []byte("not a zip"), 1)
	service := newProblemService(repo, store)

	result, err := service.RunProblemCheck(context.Background(), auth.Actor{UserID: 10, Roles: []auth.Role{"author"}, Permissions: seededPermissions("author")}, 1)
	if err != nil {
		t.Fatalf("RunProblemCheck returned error: %v", err)
	}
	assertFindingCodes(t, result.Findings, []string{codeZipInvalid})
	if summary := result.Summary; !summary.StorageReadable || summary.ZipReadable || summary.Valid {
		t.Fatalf("summary = %+v, want storage_readable true, zip_readable false, valid false", summary)
	}
}

func TestArchiveReadStopsAtRecordedSizePlusOne(t *testing.T) {
	set := TestcaseSetRecord{StorageKey: "test", TestcaseSetResponse: TestcaseSetResponse{SizeBytes: 17}}
	for _, tc := range []struct{ available, want int64 }{
		{16, 16}, {MaxTestcaseArchiveBytes + 2, 18},
	} {
		body := &countingZeroReader{remaining: tc.available}
		result := verifyStoredArchive(t.Context(), streamingArchiveReader{body: io.NopCloser(body)}, set, ArchiveOptions{})
		assertFindingCodes(t, result.findings, []string{codeArchiveCorrupted})
		if body.read != tc.want || !result.storageReadable || result.zipReadable {
			t.Fatalf("read=%d want=%d storage=%t zip=%t", body.read, tc.want, result.storageReadable, result.zipReadable)
		}
	}
}

func TestProblemMutationsBlockDeletedAndUnprivilegedActors(t *testing.T) {
	archive := zipArchive(t, map[string]string{"1.in": "1", "1.ans": "1"})
	for _, tc := range []struct {
		name    string
		actor   auth.Actor
		deleted bool
		code    string
	}{
		{"wrong owner", testActor(11, "author"), false, "problem.forbidden"},
		{"reviewer", testActor(11, "reviewer"), false, "problem.forbidden"},
		{"revoked", auth.Actor{UserID: 10, Roles: []auth.Role{"author"}}, false, "problem.forbidden"},
		{"deleted owner", testActor(10, "author"), true, "problem.not_found"},
		{"deleted manager", testActor(11, "admin"), true, "problem.not_found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, store := newFakeRepository(), &fakeStorage{}
			seedPublishableProblem(repo)
			p := repo.problems[1]
			if tc.deleted {
				p.DeletedAt = time.Now()
				repo.problems[1] = p
			}
			service := newProblemService(repo, store)
			ctx := t.Context()
			_, _, err := service.UploadTestcaseArchive(ctx, tc.actor, 1, uploadArchiveInput(archive))
			assertAppCode(t, err, tc.code)
			_, err = service.CreateStatement(ctx, tc.actor, 1, CreateStatementInput{Content: "replacement"})
			assertAppCode(t, err, tc.code)
			_, err = service.UpdateProblem(ctx, tc.actor, 1, UpdateProblemInput{Tags: []string{"C++"}})
			assertAppCode(t, err, tc.code)
			_, err = service.RunProblemCheck(ctx, tc.actor, 1)
			assertAppCode(t, err, tc.code)
			if len(store.puts) != 0 || repo.problems[1] != p || len(repo.tags) != 0 {
				t.Fatal("denied mutation changed problem or object storage")
			}
		})
	}
}

func TestSelfRunCannotProbeHiddenProblems(t *testing.T) {
	repo := newFakeRepository()
	seedPublishableProblem(repo)
	reader := NewProblemReader(repo, nil, nil)
	item := repo.problems[1]
	item.Status = StatusPublished
	for _, visibility := range []string{VisibilityPrivate, VisibilityContestOnly} {
		item.Visibility = visibility
		repo.problems[1] = item
		err := reader.ValidateRunProblem(t.Context(), auth.Actor{UserID: 20}, 1)
		assertAppCode(t, err, "problem.not_found")
		if err := reader.ValidateRunProblem(t.Context(), auth.Actor{UserID: item.OwnerUserID}, 1); err != nil {
			t.Fatal(err)
		}
	}
}
