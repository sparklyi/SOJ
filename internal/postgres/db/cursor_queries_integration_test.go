package db

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

func queryFixture(t *testing.T) (pgx.Tx, *Queries, cursorQueryIntegrationFixture) {
	t.Helper()
	dsn := os.Getenv("SOJ_TEST_DATABASE_DSN")
	if dsn == "" {
		t.Skip("SOJ_TEST_DATABASE_DSN is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	tx, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	return tx, New(tx), seedCursorQueryIntegrationData(t, tx)
}

func TestCursorQueriesExecuteAgainstPostgres(t *testing.T) {
	ctx := t.Context()
	tx, queries, fixture := queryFixture(t)
	before := pgtype.Timestamptz{Time: time.Now().Add(24 * time.Hour), Valid: true}

	users, err := queries.ListUsersByCursor(ctx, ListUsersByCursorParams{
		Keyword:         pgtype.Text{String: fixture.token, Valid: true},
		BeforeCreatedAt: before,
		BeforeID:        1<<63 - 1,
		Limit:           10,
	})
	if err != nil || len(users) != 2 {
		t.Fatalf("list users: len=%d err=%v", len(users), err)
	}

	problems, err := queries.ListProblemsByCursor(ctx, ListProblemsByCursorParams{
		Keyword:         pgtype.Text{String: fixture.token, Valid: true},
		BeforeCreatedAt: before,
		BeforeID:        1<<63 - 1,
		Limit:           10,
	})
	if err != nil || len(problems) != 1 || problems[0].ID != fixture.publicProblemID {
		t.Fatalf("list public problems: rows=%v err=%v", problems, err)
	}
	viewerProblems, err := queries.ListProblemsByCursor(ctx, ListProblemsByCursorParams{
		Keyword:         pgtype.Text{String: fixture.token, Valid: true},
		ViewerUserID:    fixture.userTwoID,
		BeforeCreatedAt: before,
		BeforeID:        1<<63 - 1,
		Limit:           10,
	})
	if err != nil || len(viewerProblems) != 2 {
		t.Fatalf("list viewer problems: len=%d err=%v", len(viewerProblems), err)
	}

	contests, err := queries.ListContestsByCursor(ctx, ListContestsByCursorParams{
		Keyword:         pgtype.Text{String: fixture.token, Valid: true},
		VisibleToUserID: pgtype.Int8{Int64: fixture.userOneID, Valid: true},
		BeforeStartAt:   before,
		BeforeID:        1<<63 - 1,
		Limit:           10,
	})
	if err != nil || len(contests) != 2 {
		t.Fatalf("list visible contests: len=%d err=%v", len(contests), err)
	}

	submissions, err := queries.ListSubmissionsByCursor(ctx, ListSubmissionsByCursorParams{
		UserID:            pgtype.Int8{Int64: fixture.userOneID, Valid: true},
		Status:            pgtype.Text{String: "accepted", Valid: true},
		BeforeSubmittedAt: before,
		BeforeID:          1<<63 - 1,
		Limit:             10,
	})
	if err != nil || len(submissions) != 1 || submissions[0].Submission.ID != fixture.submissionID || submissions[0].OutcomeStatus != "accepted" {
		t.Fatalf("list submissions: rows=%v err=%v", submissions, err)
	}

	queuedSubmissions, err := queries.ListSubmissionsByCursor(ctx, ListSubmissionsByCursorParams{
		UserID:            pgtype.Int8{Int64: fixture.userOneID, Valid: true},
		Status:            pgtype.Text{String: "queued", Valid: true},
		BeforeSubmittedAt: before,
		BeforeID:          1<<63 - 1,
		Limit:             10,
	})
	if err != nil || len(queuedSubmissions) != 1 || queuedSubmissions[0].Submission.ID != fixture.queuedSubmissionID || queuedSubmissions[0].OutcomeStatus != "queued" {
		t.Fatalf("list queued submissions: rows=%v err=%v", queuedSubmissions, err)
	}

	queued := queuedSubmissions[0]
	if !queued.EffectiveAttemptID.Valid || queued.EffectiveAttemptID.Int64 == queued.LatestAttemptID {
		t.Fatalf("queued rejudge displaced an accepted outcome: %+v", queued)
	}
	// Both rows have the same submitted_at. Moving the cursor must not
	// repeat or drop a submission in a tie.
	rows, err := queries.ListSubmissionsByCursor(ctx, ListSubmissionsByCursorParams{
		UserID:            pgtype.Int8{Int64: fixture.userOneID, Valid: true},
		BeforeSubmittedAt: queued.Submission.SubmittedAt, BeforeID: queued.Submission.ID, Limit: 1,
	})
	if err != nil || len(rows) != 1 || rows[0].Submission.ID != fixture.submissionID {
		t.Fatalf("seek: %+v %v", rows, err)
	}
	if _, err := tx.Exec(ctx, "UPDATE users SET deleted_at=now() WHERE id=$1", fixture.userOneID); err != nil {
		t.Fatal(err)
	}
	for _, status := range []string{"active", "deleted"} {
		users, err := queries.ListUsersByCursor(ctx, ListUsersByCursorParams{
			Keyword: pgtype.Text{String: fixture.token, Valid: true}, Status: pgtype.Text{String: status, Valid: true},
			BeforeCreatedAt: before, BeforeID: 1<<63 - 1, Limit: 10,
		})
		if err != nil || len(users) != 1 || users[0].DeletedAt.Valid != (status == "deleted") {
			t.Fatalf("filter %s users: %d %v", status, len(users), err)
		}
	}
}

type cursorQueryIntegrationFixture struct {
	token                                                                                                                string
	userOneID, userTwoID, publicProblemID, languageID, testcaseSetID, privateContestID, submissionID, queuedSubmissionID int64
}

func insertID(t *testing.T, tx pgx.Tx, sql string, args ...any) int64 {
	t.Helper()
	var id int64
	if err := tx.QueryRow(t.Context(), sql+" RETURNING id", args...).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func seedCursorQueryIntegrationData(t *testing.T, tx pgx.Tx) cursorQueryIntegrationFixture {
	t.Helper()
	// Let the database allocate identities. Rollback isolates these examples
	// even when other packages are testing the same schema concurrently.
	token := time.Now().UTC().Format("20060102T150405.000000000")
	fixture := cursorQueryIntegrationFixture{token: token}
	const user = `INSERT INTO users(email,password_hash,username) VALUES ($1,'unused',$2)`
	fixture.userOneID = insertID(t, tx, user, token+"-one@example.test", token+"-one")
	fixture.userTwoID = insertID(t, tx, user, token+"-two@example.test", token+"-two")
	const problem = `INSERT INTO problems(owner_user_id,title,difficulty,visibility,status) VALUES ($1,$2,$3,$4,$5)`
	fixture.publicProblemID = insertID(t, tx, problem, fixture.userOneID, token+" public", 1, 1, 3)
	insertID(t, tx, problem, fixture.userTwoID, token+" private", 3, 0, 0)
	fixture.languageID = insertID(t, tx, `INSERT INTO languages(slug,name,time_limit_ms,memory_limit_kb) VALUES ($1,'Go',1000,262144)`, token+"-go")
	fixture.testcaseSetID = insertID(t, tx, `INSERT INTO test_case_sets(problem_id,storage_key,checksum_sha256,size_bytes,case_count,is_current,uploaded_by_user_id)
        VALUES ($1,$2,repeat('a',64),1,1,true,$3)`, fixture.publicProblemID, token+"/cases.zip", fixture.userOneID)
	const contest = `INSERT INTO contests(owner_user_id,title,visibility,status,start_at,freeze_at,end_at)
        VALUES ($1,$2,$3,1,now()-interval '1 hour',now()+interval '1 hour',now()+interval '2 hours')`
	insertID(t, tx, contest, fixture.userOneID, token+" public contest", 1)
	fixture.privateContestID = insertID(t, tx, contest, fixture.userTwoID, token+" private contest", 0)
	if _, err := tx.Exec(t.Context(), `INSERT INTO contest_participants(contest_id,user_id,display_name) VALUES($1,$2,$3)`, fixture.privateContestID, fixture.userOneID, token); err != nil {
		t.Fatal(err)
	}
	const submission = `INSERT INTO submissions(user_id,problem_id,language_id,source_code) VALUES ($1,$2,$3,'private source')`
	fixture.submissionID = insertID(t, tx, submission, fixture.userOneID, fixture.publicProblemID, fixture.languageID)
	fixture.queuedSubmissionID = insertID(t, tx, submission, fixture.userOneID, fixture.publicProblemID, fixture.languageID)
	for _, id := range []int64{fixture.submissionID, fixture.queuedSubmissionID} {
		insertID(t, tx, `INSERT INTO judge_attempts(submission_id,problem_id,test_case_set_id,time_limit_ms,memory_limit_kb,status,verdict,finished_at)
            VALUES($1,$2,$3,1000,262144,3,1,now())`, id, fixture.publicProblemID, fixture.testcaseSetID)
	}
	batch := insertID(t, tx, `INSERT INTO rejudge_batches(problem_id,requested_by_user_id,request_reason) VALUES($1,$2,'test rejudge')`, fixture.publicProblemID, fixture.userTwoID)
	insertID(t, tx, `INSERT INTO judge_attempts(submission_id,problem_id,test_case_set_id,time_limit_ms,memory_limit_kb,rejudge_batch_id)
        VALUES($1,$2,$3,1000,262144,$4)`, fixture.queuedSubmissionID, fixture.publicProblemID, fixture.testcaseSetID, batch)
	return fixture
}
