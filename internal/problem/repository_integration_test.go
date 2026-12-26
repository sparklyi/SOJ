package problem

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"SOJ/internal/auth"
	"SOJ/internal/storage"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Use a private schema so transactions can actually commit, including parallel
// uploads and a reviewer racing a resubmission, without touching other fixtures.
type problemFixture struct {
	pool                      *pgxpool.Pool
	repo                      *PostgresRepository
	service                   *Service
	storage                   *fakeStorage
	author, reviewer, manager auth.Actor
}

func newProblemFixture(t *testing.T) *problemFixture {
	t.Helper()
	dsn := os.Getenv("SOJ_TEST_DATABASE_DSN")
	if dsn == "" {
		t.Skip("SOJ_TEST_DATABASE_DSN is not set")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal("invalid integration database configuration")
	}
	name := fmt.Sprintf("problem_test_%d", time.Now().UnixNano())
	cfg.ConnConfig.RuntimeParams["search_path"] = name
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal("cannot open integration test pool")
	}
	t.Cleanup(pool.Close)
	schema := pgx.Identifier{name}.Sanitize()
	if _, err = pool.Exec(t.Context(), "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	migration, err := os.ReadFile(filepath.Join("..", "migrations", "000001_initial.up.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(t.Context(), string(migration)); err != nil {
		t.Fatal(err)
	}
	actor := func(role auth.Role) auth.Actor {
		t.Helper()
		var id int64
		if err := pool.QueryRow(t.Context(), `INSERT INTO users(email,username,password_hash) VALUES ($1,$2,'test') RETURNING id`, string(role)+"@example.test", string(role)).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return testActor(id, role)
	}
	repo, archives := NewPostgresRepository(pool), &fakeStorage{}
	service := NewService(NewProblemReader(repo, archives, nil), NewProblemAuthoring(repo, archives), NewProblemCheckService(repo, archives), NewProblemReviewService(repo, archives, RBACProblemPolicy{}))
	return &problemFixture{pool: pool, repo: repo, service: service, storage: archives, author: actor("author"), reviewer: actor("reviewer"), manager: actor("admin")}
}

func (f *problemFixture) create(t *testing.T, title string, tags ...string) int64 {
	t.Helper()
	created, err := f.service.CreateProblem(t.Context(), f.author, CreateProblemInput{Title: title, Visibility: VisibilityPublic, Tags: tags})
	if err != nil {
		t.Fatal(err)
	}
	return created.ID
}

func (f *problemFixture) ready(t *testing.T, id int64) TestcaseSetRecord {
	t.Helper()
	if _, err := f.service.CreateStatement(t.Context(), f.author, id, CreateStatementInput{
		Content: "## 求和\n计算 A+B。\n", Source: "练习",
		Samples: []SampleInput{{Input: "2 3\n", Output: "5\n", Explanation: "2+3=5"}, {Input: "0 1", Output: "1"}},
	}); err != nil {
		t.Fatal(err)
	}
	archive := zipArchive(t, map[string]string{"1.in": "2 3\n", "1.ans": "5\n"})
	set, _, err := f.service.UploadTestcaseArchive(t.Context(), f.author, id, uploadArchiveInput(archive))
	if err != nil {
		t.Fatal(err)
	}
	if set.ProblemID != id || set.UploadedByUserID != f.author.UserID || set.ChecksumSHA256 != sha256Hex(archive) || set.CaseCount != 1 || !set.IsCurrent {
		t.Fatalf("set=%+v", set)
	}
	return set
}

func TestIntegrationProblemReviewAndArchive(t *testing.T) {
	f := newProblemFixture(t)
	s, ctx := f.service, t.Context()
	id := f.create(t, "A+B", " 加法 ", "C++")
	_, err := s.SubmitProblemReview(ctx, f.author, id)
	assertAppCode(t, err, "problem.statement_required")
	set := f.ready(t, id)
	p, err := s.SubmitProblemReview(ctx, f.author, id)
	if err != nil || p.Status != StatusInReview || !p.PublishedAt.IsZero() {
		t.Fatalf("submit=%+v err=%v", p, err)
	}
	queue, err := s.ListProblemReviewQueue(ctx, f.reviewer, ProblemReviewQueueFilter{})
	if err != nil || queue.Total != 1 || len(queue.Items) != 1 || len(queue.Items[0].Tags) != 2 {
		t.Fatalf("queue=%+v err=%v", queue, err)
	}
	stmt, err := s.CurrentStatement(ctx, f.reviewer, id, 0)
	if err != nil || stmt.Title != "A+B" || stmt.Source != "练习" || len(stmt.Samples) != 2 || stmt.Samples[0].Input != "2 3\n" || stmt.Content != "## 求和\n计算 A+B。\n" {
		t.Fatalf("statement=%+v err=%v", stmt, err)
	}
	_, err = s.CurrentStatement(ctx, auth.Actor{}, id, 0)
	assertAppCode(t, err, "problem.not_found")
	if _, err = s.DecideProblemReview(ctx, f.reviewer, id, ProblemReviewDecisionInput{Decision: ReviewDecisionRequestChanges, Comment: "  请改标题  "}); err != nil {
		t.Fatal(err)
	}
	title := "New title"
	p1, err := s.UpdateProblem(ctx, f.author, id, UpdateProblemInput{Title: &title})
	if err != nil || p1.Status != StatusChangesRequested {
		t.Fatalf("update=%+v err=%v", p1, err)
	}
	if _, err = s.SubmitProblemReview(ctx, f.author, id); err != nil {
		t.Fatal(err)
	}
	// A failed event insert must roll back the corresponding status update.
	invalidActor := testActor(999999, "reviewer")
	decision := ProblemReviewDecisionInput{Decision: ReviewDecisionApprove}
	if _, err = s.DecideProblemReview(ctx, invalidActor, id, decision); err == nil {
		t.Fatal("missing reviewer should fail the event foreign key")
	}
	if after, err := f.repo.GetProblem(ctx, id); err != nil || after.Status != StatusInReview {
		t.Fatalf("status escaped rollback: %+v %v", after, err)
	}
	published, err := s.DecideProblemReview(ctx, f.reviewer, id, decision)
	if err != nil || published.Status != StatusPublished || published.PublishedAt.IsZero() {
		t.Fatalf("approval=%+v err=%v", published, err)
	}
	events, err := s.ListProblemReviewEvents(ctx, f.author, id)
	if err != nil || len(events) != 4 || events[0].Decision != ReviewDecisionApprove || events[0].ToStatus != StatusPublished ||
		events[1].FromStatus != StatusChangesRequested || events[2].Comment != "请改标题" || !events[0].CreatedAt.Equal(published.PublishedAt) {
		t.Fatalf("events=%+v err=%v", events, err)
	}
	ready, err := s.GetProblem(ctx, f.author, id, 0)
	if err != nil || ready.CurrentTestcaseSetID != set.ID {
		t.Fatalf("current test case set id=%d err=%v", ready.CurrentTestcaseSetID, err)
	}
	if err := s.reader.ValidateRunProblem(ctx, f.author, id); err != nil {
		t.Fatal(err)
	}
	public, err := s.CurrentStatement(ctx, auth.Actor{}, id, 0)
	if err != nil || public.Title != title {
		t.Fatalf("statement=%+v err=%v", public, err)
	}
	archived, err := s.ArchiveProblem(ctx, f.author, id)
	if err != nil || archived.Status != StatusPublished || archived.DeletedAt.IsZero() {
		t.Fatalf("archived=%+v err=%v", archived, err)
	}
	again, err := s.ArchiveProblem(ctx, f.author, id)
	if err != nil || !archived.DeletedAt.Equal(again.DeletedAt) {
		t.Fatalf("repeat archive=%+v err=%v", again, err)
	}
	for _, who := range []auth.Actor{{}, f.author, f.reviewer} {
		_, err = s.GetProblem(ctx, who, id, 0)
		assertAppCode(t, err, "problem.not_found")
	}
	err = s.reader.ValidateRunProblem(ctx, f.author, id)
	assertAppCode(t, err, "problem.not_found")
	_, err = s.SubmitProblemReview(ctx, f.author, id)
	assertAppCode(t, err, "problem.not_found")
	_, err = s.RestoreProblem(ctx, f.author, id)
	assertAppCode(t, err, "problem.forbidden")
	restored, err := s.RestoreProblem(ctx, f.manager, id)
	if err != nil || restored.Status != StatusPublished || !restored.DeletedAt.IsZero() {
		t.Fatalf("restored=%+v err=%v", restored, err)
	}
	var audits int
	if err = f.pool.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE object_type=3 AND object_id=$1`, id).Scan(&audits); err != nil || audits != 2 {
		t.Fatalf("audits=%d err=%v", audits, err)
	}
	// Revision plus a second approval preserves the first publication date.
	if _, err = s.CreateStatement(ctx, f.author, id, CreateStatementInput{Content: "revised"}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.SubmitProblemReview(ctx, f.author, id); err != nil {
		t.Fatal(err)
	}
	publishedAgain, err := s.DecideProblemReview(ctx, f.reviewer, id, decision)
	if err != nil || !publishedAgain.PublishedAt.Equal(published.PublishedAt) {
		t.Fatalf("second approval=%+v err=%v", publishedAgain, err)
	}
}

func TestIntegrationProblemTagsAndKeysetVisibility(t *testing.T) {
	f := newProblemFixture(t)
	ctx, s := t.Context(), f.service
	first := f.create(t, "Step one", " C++ ", "C#", "C", " 动态规划 ")
	second := f.create(t, "Step two", "c++")
	draft := f.create(t, "Step three", "C++")
	archived := f.create(t, "Step four", "C++")
	contest := f.create(t, "Step five", "C++")
	untagged := f.create(t, "Step six")
	// Force a tie at the seek boundary while keeping distinct access scopes.
	if _, err := f.pool.Exec(ctx, `UPDATE problems SET created_at='2025-01-01',status=CASE WHEN id=$1 THEN 0 ELSE 3 END,
        deleted_at=CASE WHEN id=$2 THEN now() END,visibility=CASE WHEN id=$3 THEN 2 ELSE 1 END`, draft, archived, contest); err != nil {
		t.Fatal(err)
	}
	tags, err := f.repo.ListProblemTagsByProblemIDs(ctx, []int64{first, second, untagged})
	if err != nil || len(tags[first]) != 4 || len(tags[second]) != 1 || len(tags[untagged]) != 0 {
		t.Fatalf("tags=%+v err=%v", tags, err)
	}
	cpp := tags[second][0]
	if cpp.Name != "C++" || cpp.ID <= 0 || !slices.Contains(tags[first], cpp) {
		t.Fatalf("tag identity changed: %+v", tags)
	}
	for _, tc := range []struct {
		name   string
		viewer auth.Actor
		want   []int64
	}{
		{"visitor", auth.Actor{}, []int64{second, first}},
		{"reviewer", f.reviewer, []int64{second, first}},
		{"owner", f.author, []int64{contest, draft, second, first}},
		{"manager", f.manager, []int64{contest, archived, draft, second, first}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			filter := ListProblemsFilter{Difficulty: DifficultyMedium, TagID: cpp.ID, Keyword: "step", Owner: "UTH"}
			page, err := s.ListProblems(ctx, tc.viewer, filter)
			if err != nil || page.Total != int64(len(tc.want)) || len(page.Items) != len(tc.want) {
				t.Fatalf("page=%+v err=%v", page, err)
			}
			filter.PageSize = 1
			for i, want := range tc.want {
				if item := page.Items[i]; item.ID != want || !slices.Contains(item.Tags, cpp) || item.DeletedAt.IsZero() != (item.ID != archived) {
					t.Fatalf("offset item %d=%+v, want id %d", i, item, want)
				}
				cursor, err := s.ListProblemsByCursor(ctx, tc.viewer, filter)
				if err != nil || len(cursor.Items) != 1 || cursor.Items[0].ID != want || (cursor.NextCursor != nil) != (i+1 < len(tc.want)) {
					t.Fatalf("cursor page %d=%+v want id=%d err=%v", i, cursor, want, err)
				}
				filter.Cursor = cursor.NextCursor
			}
		})
	}
	mine, err := s.ListProblemsByCursor(ctx, f.author, ListProblemsFilter{Mine: true, TagID: cpp.ID, Status: StatusDraft, Visibility: VisibilityPublic})
	if err != nil || len(mine.Items) != 1 || mine.Items[0].ID != draft {
		t.Fatalf("filtered mine=%+v err=%v", mine, err)
	}
	if _, err := s.UpdateProblem(ctx, f.author, second, UpdateProblemInput{Tags: []string{}}); err != nil {
		t.Fatal(err)
	}
	tags, err = f.repo.ListProblemTagsByProblemIDs(ctx, []int64{first, second})
	if err != nil || !slices.Contains(tags[first], cpp) || len(tags[second]) != 0 {
		t.Fatalf("clearing a tag affected other problems: %+v %v", tags, err)
	}
}

func TestIntegrationConcurrentProblemTagsAndUploads(t *testing.T) {
	f := newProblemFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	archive := zipArchive(t, map[string]string{"1.in": "1", "1.ans": "1"})
	id := f.create(t, "Parallel")
	other := f.create(t, "Other")
	var group sync.WaitGroup
	errs := make(chan error, 4)
	for _, item := range []struct {
		id   int64
		tags []string
	}{
		{id, []string{"Alpha", "Beta"}}, {other, []string{"beta", "alpha"}},
	} {
		group.Go(func() {
			_, err := f.service.UpdateProblem(ctx, f.author, item.id, UpdateProblemInput{Tags: item.tags})
			errs <- err
		})
		group.Go(func() {
			_, _, err := f.service.UploadTestcaseArchive(ctx, f.author, id, uploadArchiveInput(archive))
			errs <- err
		})
	}
	group.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	tags, err := f.repo.ListProblemTagsByProblemIDs(ctx, []int64{id, other})
	if err != nil || len(tags[id]) != 2 || !slices.Equal(tags[id], tags[other]) {
		t.Fatalf("concurrent tag reuse: %+v err=%v", tags, err)
	}
	var total, current, keys int
	err = f.pool.QueryRow(ctx, `SELECT count(*),count(*) FILTER (WHERE is_current),count(DISTINCT storage_key)
        FROM test_case_sets WHERE problem_id=$1`, id).Scan(&total, &current, &keys)
	if err != nil || total != 2 || current != 1 || keys != 2 || len(f.storage.objects) != 2 {
		t.Fatalf("total=%d current=%d keys=%d objects=%d err=%v", total, current, keys, len(f.storage.objects), err)
	}
	set, err := f.repo.GetCurrentTestcaseSet(ctx, id)
	if err != nil || !set.IsCurrent || set.ChecksumSHA256 != sha256Hex(archive) {
		t.Fatalf("current set=%+v err=%v", set, err)
	}
}

type onArchiveRead struct {
	storage    *fakeStorage
	beforeRead func()
}

func (a onArchiveRead) Get(ctx context.Context, key string) (io.ReadCloser, storage.ObjectInfo, error) {
	a.beforeRead()
	return a.storage.Get(ctx, key)
}

func TestIntegrationApprovalCannotPublishResubmittedContent(t *testing.T) {
	f := newProblemFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	id := f.create(t, "Race")
	set := f.ready(t, id)
	if _, err := f.service.SubmitProblemReview(ctx, f.author, id); err != nil {
		t.Fatal(err)
	}
	old, err := f.repo.GetProblem(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	var resubmitted bool
	review := NewProblemReviewService(f.repo, onArchiveRead{storage: f.storage, beforeRead: func() {
		// The unrelated write must finish during the storage read. Holding a
		// problem lock over Get would block it until the context deadline.
		if _, err := f.service.CreateStatement(ctx, f.author, id, CreateStatementInput{Content: "replacement"}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.service.SubmitProblemReview(ctx, f.author, id); err != nil {
			t.Fatal(err)
		}
		resubmitted = true
	}}, RBACProblemPolicy{})
	_, err = review.Decide(ctx, f.reviewer, id, ProblemReviewDecisionInput{Decision: ReviewDecisionApprove})
	assertAppCode(t, err, "problem.review_invalid_state")
	current, err := f.repo.GetProblem(ctx, id)
	if err != nil || !resubmitted || current.Status != StatusInReview || current.CurrentTestcaseSetID != set.ID ||
		current.PendingReviewID == old.PendingReviewID || current.Statement.Content != "replacement" {
		t.Fatalf("unexpected current review=%+v err=%v", current, err)
	}
}

func TestIntegrationProblemStatisticsUseEffectiveVerdict(t *testing.T) {
	f := newProblemFixture(t)
	ctx := t.Context()
	id := f.create(t, "Counts")
	set := f.ready(t, id)
	stats, err := f.service.Stats(ctx, f.author, id)
	if err != nil || stats.TotalSubmissions != 0 || stats.StatusCounts == nil || len(stats.StatusCounts) != 0 {
		t.Fatalf("empty stats=%+v err=%v", stats, err)
	}
	insertID := func(query string, args ...any) int64 {
		t.Helper()
		var id int64
		if err := f.pool.QueryRow(ctx, query, args...).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	lang := insertID(`INSERT INTO languages(slug,name,time_limit_ms,memory_limit_kb) VALUES ('test','Test',1000,262144) RETURNING id`)
	submit := func() int64 {
		return insertID(`INSERT INTO submissions (user_id,problem_id,language_id,source_code) VALUES ($1,$2,$3,'test') RETURNING id`, f.author.UserID, id, lang)
	}
	batch := func() int64 {
		return insertID(`INSERT INTO rejudge_batches(problem_id,requested_by_user_id,request_reason) VALUES ($1,$2,'test') RETURNING id`, id, f.manager.UserID)
	}
	attempt := func(submissionID int64, batchID any, status int, verdict any) {
		t.Helper()
		insertID(`INSERT INTO judge_attempts(submission_id,problem_id,test_case_set_id,rejudge_batch_id,time_limit_ms,memory_limit_kb,status,verdict,finished_at)
            VALUES ($1,$2,$3,$4,1000,262144,$5,$6,CASE WHEN $5::smallint>=3 THEN '2025-12-01'::timestamptz END) RETURNING id`,
			submissionID, id, set.ID, batchID, status, verdict)
	}
	accepted := submit()
	attempt(accepted, nil, 3, 2)
	attempt(accepted, batch(), 3, 1) // equal finish time, larger ID wins
	attempt(accepted, batch(), 4, nil)
	attempt(accepted, batch(), 0, nil)
	attempt(submit(), nil, 3, 7)
	attempt(submit(), nil, 0, nil)
	attempt(submit(), nil, 4, nil)
	stats, err = f.service.Stats(ctx, f.author, id)
	if err != nil || stats.TotalSubmissions != 4 || stats.AcceptedSubmissions != 1 || stats.AcceptanceRate != 0.25 ||
		stats.StatusCounts["accepted"] != 1 || stats.StatusCounts["output_limit"] != 1 ||
		stats.StatusCounts["queued"] != 1 || stats.StatusCounts["system_error"] != 1 {
		t.Fatalf("stats=%+v err=%v", stats, err)
	}
	page, err := f.service.ListProblems(ctx, f.author, ListProblemsFilter{Mine: true})
	if err != nil || len(page.Items) != 1 || page.Items[0].SubmissionCount != 4 || page.Items[0].AcceptedCount != 1 {
		t.Fatalf("page=%+v err=%v", page, err)
	}
}
