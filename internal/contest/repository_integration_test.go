package contest

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"SOJ/internal/auth"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The worker scans all contests. Give each test a separate search_path so it can
// only discover its own fixtures, even when other packages use the same server.
func contestTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("SOJ_TEST_DATABASE_DSN")
	if dsn == "" {
		t.Skip("SOJ_TEST_DATABASE_DSN is not set")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal("invalid test database configuration")
	}
	schema := pgx.Identifier{fmt.Sprintf("contest_it_%d", time.Now().UnixNano())}.Sanitize()
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	cfg.MaxConns = 4
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal("cannot open test database")
	}
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(t.Context(), "CREATE SCHEMA "+schema); err != nil {
		t.Fatalf("create contest fixture schema: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Errorf("drop contest fixture schema: %v", err)
		}
	})
	migrations, err := filepath.Glob("../migrations/*.up.sql")
	if err != nil || len(migrations) == 0 {
		t.Fatalf("find contest schema migrations: %v", err)
	}
	for _, path := range migrations {
		sql, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		contestExec(t, pool, string(sql))
	}
	contestExec(t, pool, `INSERT INTO users(email, password_hash, username)
		SELECT 'user' || n || '@example.test', 'fixture', 'user' || n FROM generate_series(1, 6) n`)
	return pool
}

func contestExec(t *testing.T, pool *pgxpool.Pool, query string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(t.Context(), query, args...); err != nil {
		t.Fatalf("contest fixture statement: %v", err)
	}
}

func postgresContestService(pool *pgxpool.Pool, now func() time.Time) *Service {
	repo := NewPostgresRepository(pool)
	roles := NewPostgresContestRoleStore(pool)
	reader := NewContestReader(repo, now, roles)
	return NewService(reader, NewContestAuthoring(repo, reader), NewContestPolicy(reader, repo), NewScoreboardService(reader, repo), roles)
}

func contestAdmin() auth.Actor {
	return auth.Actor{UserID: 1, Roles: []auth.Role{"admin"}, Permissions: seededPermissions("admin")}
}

func TestPostgresContestCatalogAndRegistrations(t *testing.T) {
	ctx := t.Context()
	pool := contestTestPool(t)
	contestExec(t, pool, `INSERT INTO problems(owner_user_id,title,status,visibility) VALUES (1,'First',3,2),(1,'Second',3,2),(1,'Third',3,2);
		UPDATE problems SET deleted_at=now() WHERE id=3`)
	start := contestTime(time.Now().Add(time.Hour))
	now := start.Add(time.Hour) // deliberately ahead of PostgreSQL during registration
	service := postgresContestService(pool, func() time.Time { return now })
	admin, user := contestAdmin(), auth.Actor{UserID: 2}
	input := ContestInput{Title: "Round", Visibility: VisibilityPrivate, Status: StatusPublished, InviteCode: "fixture",
		StartAt: start, FreezeAt: start.Add(time.Hour), EndAt: start.Add(2 * time.Hour),
		Problems: []ContestProblemInput{{ProblemID: 2, Label: " P2 "}, {ProblemID: 1, Label: "P10"}}}
	private, err := service.CreateContest(ctx, admin, input)
	if err != nil {
		t.Fatal(err)
	}
	input.Visibility = VisibilityPublic
	public, err := service.CreateContest(ctx, admin, input)
	if err != nil || public.InviteCodeHash != "" {
		t.Fatalf("public contest retained invite or create failed: %v", err)
	}
	input.Status = StatusDraft
	draft, err := service.CreateContest(ctx, admin, input)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.GetContest(ctx, user, draft.ID); codeOf(err) != "contest.not_allowed" {
		t.Fatalf("draft read: %v", err)
	}
	if _, err := service.GetContest(ctx, user, private.ID); codeOf(err) != "contest.not_allowed" {
		t.Fatalf("private read: %v", err)
	}
	if _, err := service.Register(ctx, user, draft.ID, RegistrationInput{DisplayName: "same"}); codeOf(err) != "contest.registration_closed" {
		t.Fatalf("draft registration: %v", err)
	}
	reg := RegistrationInput{DisplayName: " same ", InviteCode: "fixture"}
	for i := 0; i < 2; i++ {
		participant, err := service.Register(ctx, user, private.ID, reg)
		if err != nil || participant.DisplayName != "same" || participant.RegisteredAt.IsZero() {
			t.Fatalf("registration=%+v err=%v", participant, err)
		}
		if _, err := service.Register(ctx, user, private.ID, reg); codeOf(err) != "contest.registration_exists" {
			t.Fatalf("duplicate registration: %v", err)
		}
		if i == 0 {
			if err := service.CancelRegistration(ctx, user, private.ID); err != nil {
				t.Fatal(err)
			}
			if err := service.CancelRegistration(ctx, user, private.ID); codeOf(err) != "contest.registration_not_found" {
				t.Fatalf("missing registration: %v", err)
			}
		}
	}
	if _, err := service.Register(ctx, auth.Actor{UserID: 3}, private.ID, reg); err != nil {
		t.Fatal(err)
	}
	filter := ListContestFilter{PageSize: 1, Status: StatusPublished, Keyword: "oun"}
	page, err := service.ListContests(ctx, user, filter)
	if err != nil || page.Total != 2 || len(page.Items) != 1 || page.Items[0].ID != public.ID {
		t.Fatalf("offset listing: total=%d err=%v", page.Total, err)
	}
	first, err := service.ListContestsByCursor(ctx, user, filter)
	if err != nil || first.NextCursor == nil || first.Items[0].ID != public.ID {
		t.Fatalf("first cursor page: %v", err)
	}
	filter.Cursor = first.NextCursor
	second, err := service.ListContestsByCursor(ctx, user, filter)
	if err != nil || second.NextCursor != nil || len(second.Items) != 1 || second.Items[0].ID != private.ID || !second.Items[0].Registered {
		t.Fatalf("second cursor page: count=%d err=%v", len(second.Items), err)
	}
	if len(second.Items[0].Problems) != 0 || len(first.Items[0].Problems) != 0 || len(page.Items[0].Problems) != 0 {
		t.Fatal("upcoming contest catalog exposed problem identities")
	}
	bad := []ContestProblemInput{{ProblemID: 3, Label: "A"}}
	if _, err := service.UpdateContest(ctx, admin, private.ID, ContestUpdateInput{Problems: &bad}); codeOf(err) != "contest.problem_not_found" {
		t.Fatalf("deleted problem: %v", err)
	}
	updated, err := service.UpdateContest(ctx, admin, private.ID, ContestUpdateInput{Visibility: stringPtr(VisibilityPublic)})
	if err != nil || updated.InviteCodeHash != "" || len(updated.Problems) != 2 {
		t.Fatalf("invite clear or problem rollback failed: %v", err)
	}
	// Move only the fixture's schedule. The API clock now trails the database.
	contestExec(t, pool, `UPDATE contests SET start_at=now()-interval '30 minutes', freeze_at=now()+interval '30 minutes', end_at=now()+interval '90 minutes' WHERE status=1;
		UPDATE contest_participants SET registered_at=now()-interval '40 minutes'`)
	now = time.Now().Add(-time.Hour)
	if err := service.CancelRegistration(ctx, user, private.ID); codeOf(err) != "contest.registration_closed" {
		t.Fatalf("late cancellation: %v", err)
	}
	if _, err := service.Register(ctx, auth.Actor{UserID: 4}, private.ID, reg); codeOf(err) != "contest.registration_closed" {
		t.Fatalf("late registration: %v", err)
	}
	if _, err := service.UpdateContest(ctx, admin, private.ID, ContestUpdateInput{Problems: &bad}); codeOf(err) != "contest.started" {
		t.Fatalf("changed locked problems: %v", err)
	}
	running, err := service.ListContestsByCursor(ctx, user, ListContestFilter{Status: StatusRunning, Visibility: VisibilityPublic})
	if err != nil || len(running.Items) != 2 || running.Items[0].Status != StatusRunning {
		t.Fatalf("running cursor count=%d err=%v", len(running.Items), err)
	}
	problems := running.Items[1].Problems
	if len(problems) != 2 || problems[0].Label != "P2" || problems[0].DisplayOrder != 1 || problems[0].Title != "Second" || problems[1].Label != "P10" {
		t.Fatalf("problem order: %+v", problems)
	}
	requestedEnd := time.Now().Add(-time.Minute)
	ended, err := service.UpdateContest(ctx, admin, private.ID, ContestUpdateInput{EndAt: &requestedEnd})
	if err != nil || ended.Status != StatusEnded || !ended.FreezeAt.Equal(ended.EndAt) || !ended.EndAt.After(requestedEnd) {
		t.Fatalf("early end: %v", err)
	}
	if err := service.ValidateContestRejudgeTarget(ctx, private.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := service.DeleteContest(ctx, admin, private.ID); err != nil {
		t.Fatal(err)
	}
	if err := service.ValidateContestRejudgeTarget(ctx, private.ID); codeOf(err) != "contest.not_found" {
		t.Fatalf("deleted target: %v", err)
	}
	var deleted bool
	err = pool.QueryRow(ctx, `SELECT status=1 AND deleted_at IS NOT NULL AND invite_code_hash IS NULL FROM contests WHERE id=$1`, private.ID).Scan(&deleted)
	if err != nil || !deleted {
		t.Fatalf("soft deletion: %v", err)
	}
	page, err = service.ListContests(ctx, admin, ListContestFilter{})
	if err != nil || page.Total != 2 {
		t.Fatalf("visible after deletion: total=%d err=%v", page.Total, err)
	}
}
