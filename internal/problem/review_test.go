package problem

import (
	"context"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	"SOJ/internal/apperror"
	"SOJ/internal/auth"
)

func TestProblemReviewQueueOffsetRange(t *testing.T) {
	const pageSize int32 = 20
	const lastPage = math.MaxInt32/pageSize + 1
	lastFilter := ProblemReviewQueueFilter{Page: lastPage, PageSize: pageSize}
	tests := []struct {
		name    string
		filter  ProblemReviewQueueFilter
		want    ProblemReviewQueueFilter
		wantErr bool
	}{
		{name: "last valid page", filter: lastFilter, want: lastFilter},
		{name: "offset overflow", filter: ProblemReviewQueueFilter{Page: lastPage + 1, PageSize: pageSize}, wantErr: true},
		{name: "defaults", want: ProblemReviewQueueFilter{Page: 1, PageSize: 20}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store, service := reviewFixture(t, StatusInReview)

			queue, err := service.Queue(t.Context(), testActor(9, "reviewer"), tt.filter)
			if tt.wantErr {
				appErr, ok := apperror.From(err)
				if !ok || appErr.HTTPStatus != http.StatusBadRequest || appErr.Code != "request.invalid" {
					t.Errorf("Queue error = %v, want request.invalid (HTTP 400)", err)
				}
				if len(store.queueFilters) != 0 {
					t.Errorf("store received filters %v, want no calls", store.queueFilters)
				}
				return
			}
			if err != nil {
				t.Fatalf("Queue returned error: %v", err)
			}
			if len(store.queueFilters) != 1 || store.queueFilters[0] != tt.want {
				t.Errorf("store received filters %v, want [%+v]", store.queueFilters, tt.want)
			}
			if queue.Page != tt.want.Page || queue.PageSize != tt.want.PageSize {
				t.Errorf("queue page = %d, size = %d, want page %d and size %d", queue.Page, queue.PageSize, tt.want.Page, tt.want.PageSize)
			}
		})
	}
}

type reviewMemoryStore struct {
	*fakeRepository
	archives     *fakeStorage
	events       []ProblemReviewEvent
	queueFilters []ProblemReviewQueueFilter
	mutateOnLock func()
	locks        int
}

func reviewFixture(t *testing.T, status string) (*reviewMemoryStore, *ProblemReviewService) {
	t.Helper()
	repo := newFakeRepository()
	archives := &fakeStorage{}
	seedProblemCheckData(t, repo, archives, `[]`, zipArchive(t, map[string]string{"1.in": "1", "1.ans": "1"}), 1)
	p := repo.problems[1]
	p.Status = status
	if status == StatusInReview {
		p.PendingReviewID = 9
	}
	repo.problems[1] = p
	store := &reviewMemoryStore{fakeRepository: repo, archives: archives}
	return store, NewProblemReviewService(store, archives, RBACProblemPolicy{})
}

func (s *reviewMemoryStore) ListProblemsForReview(_ context.Context, filter ProblemReviewQueueFilter) ([]ProblemRecord, int64, error) {
	s.queueFilters = append(s.queueFilters, filter)
	p := s.problems[1]
	if p.Status != StatusInReview || !p.DeletedAt.IsZero() {
		return []ProblemRecord{}, 0, nil
	}
	return []ProblemRecord{p}, 1, nil
}

func (s *reviewMemoryStore) ListProblemReviewEvents(context.Context, int64) ([]ProblemReviewEvent, error) {
	return s.events, nil
}

func (s *reviewMemoryStore) WithProblemReviewTx(ctx context.Context, fn func(context.Context, problemReviewTx) error) error {
	return fn(ctx, s)
}

func (s *reviewMemoryStore) LockProblemForReview(ctx context.Context, id int64) (ProblemRecord, error) {
	s.locks++
	if s.mutateOnLock != nil {
		s.mutateOnLock()
	}
	return s.GetProblem(ctx, id)
}

func (s *reviewMemoryStore) CreateProblemReviewEvent(_ context.Context, event ProblemReviewEvent) error {
	event.ID = int64(len(s.events) + 1)
	s.events = append(s.events, event)
	p := s.problems[event.ProblemID]
	p.PendingReviewID = 0
	if event.Decision == ReviewDecisionSubmit {
		p.PendingReviewID = event.ID
	}
	s.problems[event.ProblemID] = p
	return nil
}

func TestReviewRequiresCompleteProblemBeforeSubmission(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		invalidate func(*ProblemRecord, *TestcaseSetRecord)
	}{
		{"no statement", "problem.statement_required", func(p *ProblemRecord, _ *TestcaseSetRecord) { p.Statement = nil }},
		{"blank Markdown", "problem.statement_required", func(p *ProblemRecord, _ *TestcaseSetRecord) { p.Statement.Content = "  " }},
		{"sample", "statement.sample_invalid", func(p *ProblemRecord, _ *TestcaseSetRecord) { p.Statement.Samples = []SampleInput{{Input: "x"}} }},
		{"time", "problem.limits_invalid", func(p *ProblemRecord, _ *TestcaseSetRecord) { p.TimeLimitMS = 0 }},
		{"memory", "problem.limits_invalid", func(p *ProblemRecord, _ *TestcaseSetRecord) { p.MemoryLimitKB = -1 }},
		{"no package", "problem.testcase_required", func(p *ProblemRecord, _ *TestcaseSetRecord) { p.CurrentTestcaseSetID = 0 }},
		{"no checksum", "problem.testcase_invalid", func(_ *ProblemRecord, set *TestcaseSetRecord) { set.ChecksumSHA256 = "" }},
		{"invalid checksum", "problem.testcase_invalid", func(_ *ProblemRecord, set *TestcaseSetRecord) { set.ChecksumSHA256 = strings.Repeat("A", 64) }},
		{"no cases", "problem.testcase_invalid", func(_ *ProblemRecord, set *TestcaseSetRecord) { set.CaseCount = 0 }},
		{"archived", "problem.not_found", func(p *ProblemRecord, _ *TestcaseSetRecord) { p.DeletedAt = time.Now() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, status := range []string{StatusDraft, StatusInReview} {
				store, service := reviewFixture(t, status)
				p, set := store.problems[1], store.testcaseSets[7]
				tc.invalidate(&p, &set)
				store.problems[1], store.testcaseSets[7] = p, set
				var err error
				if status == StatusDraft {
					_, err = service.Submit(t.Context(), testActor(10, "author"), 1)
				} else {
					_, err = service.Decide(t.Context(), testActor(11, "reviewer"), 1, ProblemReviewDecisionInput{Decision: ReviewDecisionApprove})
				}
				assertAppCode(t, err, tc.code)
				if len(store.events) != 0 || store.problems[1].Status != status {
					t.Fatalf("invalid transition: %+v", store.events)
				}
			}
		})
	}
}

func TestReviewDecisionsAndPermissions(t *testing.T) {
	store, service := reviewFixture(t, StatusDraft)
	author, reviewer := testActor(10, "author"), testActor(11, "reviewer")
	ctx := t.Context()
	_, err := service.Submit(ctx, testActor(11, "author"), 1)
	assertAppCode(t, err, "problem.forbidden")
	submitted, err := service.Submit(ctx, author, 1)
	if err != nil || submitted.Status != StatusInReview || len(store.events) != 1 {
		t.Fatalf("submit=%+v err=%v", submitted, err)
	}
	_, err = service.Decide(ctx, testActor(10, "reviewer"), 1, ProblemReviewDecisionInput{Decision: ReviewDecisionApprove})
	assertAppCode(t, err, "problem.self_review_forbidden")
	for _, tc := range []struct{ decision, comment, code string }{
		{"publish", "", "problem.review_decision_invalid"},
		{ReviewDecisionRequestChanges, "   ", "problem.review_comment_required"},
		{ReviewDecisionApprove, strings.Repeat("改", 1001), "problem.review_comment_invalid"},
	} {
		_, err = service.Decide(ctx, reviewer, 1, ProblemReviewDecisionInput{Decision: tc.decision, Comment: tc.comment})
		assertAppCode(t, err, tc.code)
	}
	comment := strings.Repeat("改", 1000)
	returned, err := service.Decide(ctx, reviewer, 1, ProblemReviewDecisionInput{Decision: ReviewDecisionRequestChanges, Comment: " " + comment + " "})
	if err != nil || returned.Status != StatusChangesRequested || len(store.events) != 2 || store.events[1].Comment != comment {
		t.Fatalf("return=%+v events=%+v err=%v", returned, store.events, err)
	}
	if _, err = service.Submit(ctx, author, 1); err != nil {
		t.Fatal(err)
	}
	approved, err := service.Decide(ctx, reviewer, 1, ProblemReviewDecisionInput{Decision: ReviewDecisionApprove})
	if err != nil || approved.Status != StatusPublished || len(store.events) != 4 {
		t.Fatalf("approved=%+v err=%v", approved, err)
	}
	if store.events[2].FromStatus != StatusChangesRequested || store.events[3].ActorUserID != 11 || store.events[3].ToStatus != StatusPublished {
		t.Fatalf("events=%+v", store.events)
	}
	_, err = service.Events(ctx, testActor(12, auth.RoleUser), 1)
	assertAppCode(t, err, "problem.forbidden")
	if _, err = service.Events(ctx, author, 1); err != nil {
		t.Fatal(err)
	}
}

func TestApprovalAlwaysVerifiesCurrentObjectBeforeLock(t *testing.T) {
	for _, failure := range []string{"missing", "checksum", "size", "case_count", "bad_zip"} {
		t.Run(failure, func(t *testing.T) {
			store, service := reviewFixture(t, StatusInReview)
			preflight, err := NewProblemCheckService(store, store.archives).RunProblemCheck(t.Context(), testActor(10, "author"), 1)
			if err != nil || !preflight.Summary.Valid {
				t.Fatalf("preflight=%+v err=%v", preflight, err)
			}
			set := store.testcaseSets[7]
			switch failure {
			case "missing":
				delete(store.archives.objects, set.StorageKey)
			case "checksum":
				store.archives.objects[set.StorageKey][0] ^= 1
			case "size":
				set.SizeBytes++
			case "case_count":
				set.CaseCount++
			case "bad_zip":
				bad := []byte("invalid")
				set.ChecksumSHA256 = sha256Hex(bad)
				set.SizeBytes = int64(len(bad))
				store.archives.objects[set.StorageKey] = bad
			}
			store.testcaseSets[7] = set
			_, err = service.Decide(t.Context(), testActor(11, "reviewer"), 1, ProblemReviewDecisionInput{Decision: ReviewDecisionApprove})
			assertAppCode(t, err, "problem.check_failed")
			if store.locks != 0 || len(store.events) != 0 || store.problems[1].Status != StatusInReview {
				t.Fatalf("locks=%d events=%+v", store.locks, store.events)
			}
		})
	}
}

func TestReviewRechecksLockedSubmission(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*ProblemRecord)
	}{
		{"status", func(p *ProblemRecord) { p.Status = StatusChangesRequested }},
		{"resubmitted", func(p *ProblemRecord) { p.PendingReviewID++ }},
		{"package", func(p *ProblemRecord) { p.CurrentTestcaseSetID++ }},
		{"deleted", func(p *ProblemRecord) { p.DeletedAt = time.Now() }},
		{"updated", func(p *ProblemRecord) { p.UpdatedAt = time.Now() }},
		{"ownership", func(p *ProblemRecord) { p.OwnerUserID = 11 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, service := reviewFixture(t, StatusInReview)
			store.mutateOnLock = func() { p := store.problems[1]; tc.change(&p); store.problems[1] = p }
			_, err := service.Decide(t.Context(), testActor(11, "reviewer"), 1, ProblemReviewDecisionInput{Decision: ReviewDecisionApprove})
			if err == nil || store.locks != 1 || len(store.events) != 0 || store.problems[1].Status == StatusPublished {
				t.Fatalf("locks=%d events=%+v err=%v", store.locks, store.events, err)
			}
		})
	}
}
