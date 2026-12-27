package contest

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"SOJ/internal/apperror"
	"SOJ/internal/auth"
	"SOJ/internal/submission"
)

func newContestService(repo *memoryRepository, now ...func() time.Time) *Service {
	clock := time.Now
	if len(now) > 0 && now[0] != nil {
		clock = now[0]
	}
	repo.now = clock
	reader := NewContestReader(repo, clock)
	return NewService(
		reader,
		NewContestAuthoring(repo, reader),
		NewContestPolicy(reader, repo),
		NewScoreboardService(reader, repo),
	)
}

func TestScoreboardUsesACMPenaltyAndTieRank(t *testing.T) {
	start := time.Date(2026, 7, 5, 10, 0, 0, 0, time.UTC)
	repo := newMemoryRepository()
	repo.contests[1] = ContestRecord{
		ID:          1,
		OwnerUserID: 10,
		Title:       "ACM",
		Visibility:  VisibilityPublic,
		Status:      StatusPublished,
		StartAt:     start,
		EndAt:       start.Add(3 * time.Hour),
		FreezeAt:    start.Add(2 * time.Hour),
	}
	repo.problems[1] = []ContestProblem{
		{ContestID: 1, ProblemID: 101, Label: "A", DisplayOrder: 1},
		{ContestID: 1, ProblemID: 102, Label: "B", DisplayOrder: 2},
	}
	repo.registrations[1] = []ContestRegistration{
		{ContestID: 1, UserID: 20, DisplayName: "alice", SolvedCount: 1, PenaltyMinutes: 30},
		{ContestID: 1, UserID: 21, DisplayName: "bob", SolvedCount: 1, PenaltyMinutes: 30},
		{ContestID: 1, UserID: 22, DisplayName: "cara", SolvedCount: 1, PenaltyMinutes: 35},
	}
	repo.submissions[1] = []testSubmission{
		{ID: 1, UserID: 20, ProblemID: 101, Status: CellAttempted, SubmittedAt: start.Add(time.Minute)},
		{ID: 2, UserID: 20, ProblemID: 101, Status: CellAccepted, SubmittedAt: start.Add(10 * time.Minute)},
		{ID: 3, UserID: 21, ProblemID: 101, Status: CellAccepted, SubmittedAt: start.Add(30 * time.Minute)},
		{ID: 4, UserID: 22, ProblemID: 101, Status: CellAccepted, SubmittedAt: start.Add(35 * time.Minute)},
		{ID: 5, UserID: 22, ProblemID: 102, Status: CellAttempted, SubmittedAt: start.Add(time.Minute)},
		{ID: 6, UserID: 22, ProblemID: 102, Status: CellAttempted, SubmittedAt: start.Add(2 * time.Minute)},
	}
	service := newContestService(repo, func() time.Time { return start.Add(90 * time.Minute) })

	board, err := service.Scoreboard(context.Background(), auth.Actor{UserID: 30, Roles: []auth.Role{auth.RoleUser}}, 1, ScoreboardQuery{View: ScoreboardViewLive, PageSize: 100})
	if err != nil {
		t.Fatalf("Scoreboard returned error: %v", err)
	}
	if len(board.Rows) != 3 {
		t.Fatalf("row count = %d, want 3", len(board.Rows))
	}
	if board.Rows[0].Rank != 1 || board.Rows[0].DisplayName != "alice" || board.Rows[0].PenaltyMinutes != 30 {
		t.Fatalf("row[0] = %+v", board.Rows[0])
	}
	if board.Rows[1].Rank != 1 || board.Rows[1].DisplayName != "bob" || board.Rows[1].PenaltyMinutes != 30 {
		t.Fatalf("row[1] = %+v", board.Rows[1])
	}
	if board.Rows[2].Rank != 3 || board.Rows[2].DisplayName != "cara" || board.Rows[2].Cells[1].Attempts != 2 {
		t.Fatalf("row[2] = %+v", board.Rows[2])
	}
}

func TestScoreboardSnapshotTieBreak(t *testing.T) {
	rows := []ScoreboardRow{
		{UserID: 30, DisplayName: "sam", SolvedCount: 2, PenaltyMinutes: 60},
		{UserID: 20, DisplayName: "sam", SolvedCount: 2, PenaltyMinutes: 60},
		{UserID: 10, DisplayName: "alex", SolvedCount: 1, PenaltyMinutes: 30},
	}
	rankRows(rows)

	want := []struct {
		userID int64
		rank   int32
	}{{20, 1}, {30, 1}, {10, 3}}
	for i, row := range rows {
		if row.UserID != want[i].userID || row.Rank != want[i].rank {
			t.Errorf("row %d = (user %d, rank %d), want (user %d, rank %d)", i, row.UserID, row.Rank, want[i].userID, want[i].rank)
		}
	}
}

func TestFrozenScoreboardHidesAttemptsAfterFreeze(t *testing.T) {
	start := time.Date(2026, 7, 5, 10, 0, 0, 0, time.UTC)
	freeze := start.Add(time.Hour)
	repo := newMemoryRepository()
	repo.contests[1] = ContestRecord{
		ID:          1,
		OwnerUserID: 10,
		Title:       "Frozen",
		Visibility:  VisibilityPublic,
		Status:      StatusPublished,
		StartAt:     start,
		EndAt:       start.Add(3 * time.Hour),
		FreezeAt:    freeze,
	}
	repo.problems[1] = []ContestProblem{
		{ContestID: 1, ProblemID: 101, Label: "A", DisplayOrder: 1},
		{ContestID: 1, ProblemID: 102, Label: "B", DisplayOrder: 2},
	}
	repo.registrations[1] = []ContestRegistration{
		{ContestID: 1, UserID: 20, DisplayName: "alice"},
	}
	repo.submissions[1] = []testSubmission{
		{ID: 1, UserID: 20, ProblemID: 101, Status: CellAccepted, SubmittedAt: start.Add(20 * time.Minute), JudgedAt: start.Add(21 * time.Minute)},
		{ID: 2, UserID: 20, ProblemID: 102, Status: CellAttempted, SubmittedAt: freeze.Add(5 * time.Minute), JudgedAt: freeze.Add(6 * time.Minute)},
		{ID: 3, UserID: 20, ProblemID: 102, Status: CellAccepted, SubmittedAt: freeze.Add(7 * time.Minute), JudgedAt: freeze.Add(8 * time.Minute)},
	}
	service := newContestService(repo, func() time.Time { return freeze.Add(30 * time.Minute) })
	if _, err := service.GenerateDueScoreSnapshots(context.Background(), 10); err != nil {
		t.Fatalf("GenerateDueScoreSnapshots returned error: %v", err)
	}

	board, err := service.Scoreboard(context.Background(), auth.Actor{UserID: 20, Roles: []auth.Role{auth.RoleUser}}, 1, ScoreboardQuery{View: ScoreboardViewFrozen, PageSize: 100})
	if err != nil {
		t.Fatalf("Scoreboard returned error: %v", err)
	}
	row := board.Rows[0]
	if row.Cells[0].Status != CellAccepted || row.SolvedCount != 1 {
		t.Fatalf("first cell/row = %+v", row)
	}
	if row.Cells[1].Status != CellFrozen || row.Cells[1].FrozenAttempts != 2 || row.Cells[1].AcceptedAt != nil {
		t.Fatalf("second cell = %+v, want hidden frozen attempts", row.Cells[1])
	}
}

func TestSubmissionResultVisibilityUsesContestFreezePolicy(t *testing.T) {
	start := time.Date(2026, 7, 5, 10, 0, 0, 0, time.UTC)
	freeze := start.Add(time.Hour)
	end := start.Add(3 * time.Hour)
	repo := newMemoryRepository()
	repo.contests[1] = ContestRecord{
		ID:          1,
		OwnerUserID: 10,
		Title:       "Frozen",
		Visibility:  VisibilityPublic,
		Status:      StatusPublished,
		StartAt:     start,
		EndAt:       end,
		FreezeAt:    freeze,
	}
	service := newContestService(repo, func() time.Time { return freeze.Add(30 * time.Minute) })
	contestant := auth.Actor{UserID: 20, Roles: []auth.Role{auth.RoleUser}}

	judgedBeforeFreeze := freeze.Add(-time.Minute)
	visible, err := service.SubmissionResultVisibility(context.Background(), contestant, submission.ContestSubmissionVisibility{
		ID:          1,
		UserID:      20,
		ProblemID:   101,
		ContestID:   1,
		SubmittedAt: freeze.Add(-2 * time.Minute),
		JudgedAt:    &judgedBeforeFreeze,
	})
	if err != nil {
		t.Fatalf("visible SubmissionResultVisibility returned error: %v", err)
	}
	if visible.Visibility != "visible" || !visible.ShowResult || !visible.ShowCases || visible.ShowAdminDiagnostics {
		t.Fatalf("visible policy = %+v", visible)
	}

	judgedAfterFreeze := freeze.Add(time.Minute)
	hidden, err := service.SubmissionResultVisibility(context.Background(), contestant, submission.ContestSubmissionVisibility{
		ID:          2,
		UserID:      20,
		ProblemID:   101,
		ContestID:   1,
		SubmittedAt: freeze.Add(-2 * time.Minute),
		JudgedAt:    &judgedAfterFreeze,
	})
	if err != nil {
		t.Fatalf("hidden SubmissionResultVisibility returned error: %v", err)
	}
	if hidden.Visibility != "frozen" || hidden.ShowResult || hidden.ShowCases || hidden.ShowAdminDiagnostics {
		t.Fatalf("hidden pre-freeze submission policy = %+v", hidden)
	}

	afterFreeze, err := service.SubmissionResultVisibility(context.Background(), contestant, submission.ContestSubmissionVisibility{
		ID:          3,
		UserID:      20,
		ProblemID:   101,
		ContestID:   1,
		SubmittedAt: freeze.Add(time.Minute),
		JudgedAt:    &judgedAfterFreeze,
	})
	if err != nil {
		t.Fatalf("after-freeze SubmissionResultVisibility returned error: %v", err)
	}
	if afterFreeze.Visibility != "frozen" || afterFreeze.ShowResult || afterFreeze.ShowCases || afterFreeze.ShowAdminDiagnostics {
		t.Fatalf("after-freeze policy = %+v", afterFreeze)
	}

	adminVisible, err := service.SubmissionResultVisibility(context.Background(), auth.Actor{UserID: 99, Roles: []auth.Role{"admin"}, Permissions: seededPermissions("admin")}, submission.ContestSubmissionVisibility{
		ID:          4,
		UserID:      20,
		ProblemID:   101,
		ContestID:   1,
		SubmittedAt: freeze.Add(time.Minute),
		JudgedAt:    &judgedAfterFreeze,
	})
	if err != nil {
		t.Fatalf("admin SubmissionResultVisibility returned error: %v", err)
	}
	if adminVisible.Visibility != "visible" || !adminVisible.ShowResult || !adminVisible.ShowCases || !adminVisible.ShowAdminDiagnostics {
		t.Fatalf("admin policy = %+v", adminVisible)
	}

	finalService := newContestService(repo, func() time.Time { return end.Add(time.Minute) })
	finalVisible, err := finalService.SubmissionResultVisibility(context.Background(), contestant, submission.ContestSubmissionVisibility{
		ID:          5,
		UserID:      20,
		ProblemID:   101,
		ContestID:   1,
		SubmittedAt: freeze.Add(time.Minute),
		JudgedAt:    &judgedAfterFreeze,
	})
	if err != nil {
		t.Fatalf("final SubmissionResultVisibility returned error: %v", err)
	}
	if finalVisible.Visibility != "visible" || !finalVisible.ShowResult || !finalVisible.ShowCases || finalVisible.ShowAdminDiagnostics {
		t.Fatalf("final policy = %+v", finalVisible)
	}
}

func TestSubmissionResultVisibilitiesCachesContestAccessPerContest(t *testing.T) {
	start := time.Date(2026, 7, 5, 10, 0, 0, 0, time.UTC)
	repo := newMemoryRepository()
	repo.contests[1] = ContestRecord{
		ID:          1,
		OwnerUserID: 10,
		Title:       "Public",
		Visibility:  VisibilityPublic,
		Status:      StatusPublished,
		StartAt:     start,
		EndAt:       start.Add(3 * time.Hour),
		FreezeAt:    start.Add(2 * time.Hour),
	}
	repo.contests[2] = ContestRecord{
		ID:          2,
		OwnerUserID: 10,
		Title:       "Private",
		Visibility:  VisibilityPrivate,
		Status:      StatusPublished,
		StartAt:     start,
		EndAt:       start.Add(3 * time.Hour),
		FreezeAt:    start.Add(2 * time.Hour),
	}
	repo.registrations[2] = []ContestRegistration{{ContestID: 2, UserID: 20}}
	service := newContestService(repo, func() time.Time { return start.Add(time.Hour) })

	visibilities, err := service.SubmissionResultVisibilities(context.Background(), auth.Actor{UserID: 20, Roles: []auth.Role{auth.RoleUser}}, []submission.ContestSubmissionVisibility{
		{ID: 1, UserID: 20, ProblemID: 101, ContestID: 1, SubmittedAt: start.Add(time.Minute)},
		{ID: 2, UserID: 20, ProblemID: 102, ContestID: 1, SubmittedAt: start.Add(2 * time.Minute)},
		{ID: 3, UserID: 20, ProblemID: 101, ContestID: 2, SubmittedAt: start.Add(3 * time.Minute)},
		{ID: 4, UserID: 20, ProblemID: 102, ContestID: 2, SubmittedAt: start.Add(4 * time.Minute)},
	})
	if err != nil {
		t.Fatalf("SubmissionResultVisibilities returned error: %v", err)
	}
	if len(visibilities) != 4 {
		t.Fatalf("visibility count=%d, want 4", len(visibilities))
	}
	for submissionID, visibility := range visibilities {
		if visibility.Visibility != "visible" || !visibility.ShowResult || !visibility.ShowCases {
			t.Fatalf("submission %d visibility=%+v, want visible result and cases", submissionID, visibility)
		}
	}
	if repo.contestReads != 2 || repo.registrationReads != 1 {
		t.Fatalf("contest access reads: contests=%d registrations=%d, want 2/1", repo.contestReads, repo.registrationReads)
	}
}

func TestFinalScoreboardUsesFinalizedLiveScores(t *testing.T) {
	start := time.Date(2026, 7, 5, 10, 0, 0, 0, time.UTC)
	repo := newMemoryRepository()
	repo.contests[1] = ContestRecord{
		ID:          1,
		OwnerUserID: 10,
		Title:       "Final",
		Visibility:  VisibilityPublic,
		Status:      StatusPublished,
		StartAt:     start,
		EndAt:       start.Add(time.Hour),
		FreezeAt:    start.Add(30 * time.Minute),
	}
	repo.problems[1] = []ContestProblem{{ContestID: 1, ProblemID: 101, Label: "A", DisplayOrder: 1}}
	repo.registrations[1] = []ContestRegistration{{ContestID: 1, UserID: 20, DisplayName: "alice"}}
	repo.registrations[1][0].SolvedCount = 1
	repo.registrations[1][0].PenaltyMinutes = 40
	repo.submissions[1] = []testSubmission{{ID: 1, UserID: 20, ProblemID: 101, Status: CellAccepted, SubmittedAt: start.Add(40 * time.Minute)}}
	service := newContestService(repo, func() time.Time { return start.Add(2 * time.Hour) })
	if _, err := service.GenerateDueScoreSnapshots(context.Background(), 10); err != nil {
		t.Fatalf("GenerateDueScoreSnapshots returned error: %v", err)
	}

	board, err := service.Scoreboard(context.Background(), auth.Actor{UserID: 20, Roles: []auth.Role{auth.RoleUser}}, 1, ScoreboardQuery{View: ScoreboardViewFinal, PageSize: 100})
	if err != nil {
		t.Fatalf("Scoreboard returned error: %v", err)
	}
	if board.View != ScoreboardViewFinal || board.Rows[0].SolvedCount != 1 || board.Rows[0].PenaltyMinutes != 40 {
		t.Fatalf("board = %+v", board)
	}
	if board.Rows[0].Cells[0].Attempts != 0 {
		t.Fatalf("accepted attempts = %d, want wrong attempts before accepted", board.Rows[0].Cells[0].Attempts)
	}
}

func TestGenerateDueScoreSnapshotsCreatesFrozenAndFinalOnce(t *testing.T) {
	start := time.Date(2026, 7, 5, 10, 0, 0, 0, time.UTC)
	freeze := start.Add(time.Hour)
	end := start.Add(2 * time.Hour)
	now := end.Add(10 * time.Minute)
	repo := newMemoryRepository()
	repo.contests[1] = ContestRecord{
		ID:          1,
		OwnerUserID: 10,
		Title:       "Snapshots",
		Visibility:  VisibilityPublic,
		Status:      StatusPublished,
		StartAt:     start,
		EndAt:       end,
		FreezeAt:    freeze,
	}
	repo.problems[1] = []ContestProblem{{ContestID: 1, ProblemID: 101, Label: "A", DisplayOrder: 1}}
	repo.registrations[1] = []ContestRegistration{{ContestID: 1, UserID: 20, DisplayName: "alice"}}
	repo.submissions[1] = []testSubmission{
		{ID: 1, UserID: 20, ProblemID: 101, Status: CellAccepted, SubmittedAt: freeze.Add(10 * time.Minute), JudgedAt: freeze.Add(11 * time.Minute)},
	}
	repo.registrations[1][0].SolvedCount = 1
	repo.registrations[1][0].PenaltyMinutes = 70
	service := newContestService(repo, func() time.Time { return now })

	created, err := service.GenerateDueScoreSnapshots(context.Background(), 10)
	if err != nil {
		t.Fatalf("GenerateDueScoreSnapshots returned error: %v", err)
	}
	if created.Frozen != 1 || created.Final != 1 {
		t.Fatalf("created = %+v, want one frozen and one final", created)
	}
	if len(repo.frozen[1]) != 1 || repo.contests[1].FrozenStandingsPublishedAt == nil || repo.contests[1].StandingsFinalizedAt == nil {
		t.Fatal("missing frozen rows or publication times")
	}
	if cell := repo.frozen[1][0].Cells[0]; cell.Status != CellNone || cell.FrozenAttempts != 0 || cell.Alias != "" {
		t.Fatalf("persisted non-public data: %+v", cell)
	}
	frozen, err := service.Scoreboard(t.Context(), auth.Actor{UserID: 20}, 1, ScoreboardQuery{View: ScoreboardViewFrozen, PageSize: 1})
	if err != nil || frozen.Rows[0].Cells[0].Status != CellFrozen || frozen.Rows[0].Cells[0].FrozenAttempts != 1 {
		t.Fatalf("frozen board = %+v, err=%v", frozen, err)
	}
	final, err := service.Scoreboard(t.Context(), auth.Actor{UserID: 20}, 1, ScoreboardQuery{PageSize: 1})
	if err != nil || final.Rows[0].SolvedCount != 1 || final.Rows[0].PenaltyMinutes != 70 {
		t.Fatalf("final board = %+v, err=%v", final, err)
	}
	now = now.Add(time.Minute)
	created, err = service.GenerateDueScoreSnapshots(t.Context(), 10)
	if err != nil || created != (ScoreSnapshotGenerationResult{}) || len(repo.frozen[1]) != 1 {
		t.Fatalf("second run created = %+v err=%v, want no duplicates", created, err)
	}
}

func TestLiveScoreboardAfterFreezeRequiresOwnerOrAdmin(t *testing.T) {
	start := time.Date(2026, 7, 5, 10, 0, 0, 0, time.UTC)
	repo := newMemoryRepository()
	repo.contests[1] = ContestRecord{
		ID:          1,
		OwnerUserID: 10,
		Title:       "Private live",
		Visibility:  VisibilityPublic,
		Status:      StatusPublished,
		StartAt:     start,
		EndAt:       start.Add(3 * time.Hour),
		FreezeAt:    start.Add(time.Hour),
	}
	repo.problems[1] = []ContestProblem{{ContestID: 1, ProblemID: 101, Label: "A", DisplayOrder: 1}}
	service := newContestService(repo, func() time.Time { return start.Add(90 * time.Minute) })

	_, err := service.Scoreboard(context.Background(), auth.Actor{UserID: 20, Roles: []auth.Role{auth.RoleUser}}, 1, ScoreboardQuery{View: ScoreboardViewLive, PageSize: 100})
	if codeOf(err) != "contest.scoreboard_hidden" {
		t.Fatalf("user live error = %v, want contest.scoreboard_hidden", err)
	}
	if _, err := service.Scoreboard(context.Background(), auth.Actor{UserID: 10, Roles: []auth.Role{auth.RoleUser}}, 1, ScoreboardQuery{View: ScoreboardViewLive, PageSize: 100}); err != nil {
		t.Fatalf("owner live returned error: %v", err)
	}
	if _, err := service.Scoreboard(context.Background(), auth.Actor{UserID: 99, Roles: []auth.Role{"admin"}, Permissions: seededPermissions("admin")}, 1, ScoreboardQuery{View: ScoreboardViewLive, PageSize: 100}); err != nil {
		t.Fatalf("admin live returned error: %v", err)
	}
}

func TestListContestsAppliesVisibilityRules(t *testing.T) {
	start := time.Date(2026, 7, 5, 10, 0, 0, 0, time.UTC)
	repo := newMemoryRepository()
	repo.contests[1] = ContestRecord{ID: 1, OwnerUserID: 10, Title: "Public", Visibility: VisibilityPublic, Status: StatusPublished, StartAt: start, EndAt: start.Add(time.Hour), FreezeAt: start.Add(30 * time.Minute)}
	repo.contests[2] = ContestRecord{ID: 2, OwnerUserID: 10, Title: "Private", Visibility: VisibilityPrivate, Status: StatusPublished, StartAt: start, EndAt: start.Add(time.Hour), FreezeAt: start.Add(30 * time.Minute)}
	repo.contests[3] = ContestRecord{ID: 3, OwnerUserID: 30, Title: "Registered", Visibility: VisibilityPrivate, Status: StatusPublished, StartAt: start, EndAt: start.Add(time.Hour), FreezeAt: start.Add(30 * time.Minute)}
	repo.registrations[3] = []ContestRegistration{{ContestID: 3, UserID: 20}}
	service := newContestService(repo)

	plainUser, err := service.ListContests(context.Background(), auth.Actor{UserID: 40, Roles: []auth.Role{auth.RoleUser}}, ListContestFilter{})
	if err != nil {
		t.Fatalf("plain user ListContests returned error: %v", err)
	}
	if len(plainUser.Items) != 1 || plainUser.Total != 1 || plainUser.Items[0].ID != 1 {
		t.Fatalf("plain user list = %+v, want public contest only", plainUser)
	}

	registered, err := service.ListContests(context.Background(), auth.Actor{UserID: 20, Roles: []auth.Role{auth.RoleUser}}, ListContestFilter{})
	if err != nil {
		t.Fatalf("registered ListContests returned error: %v", err)
	}
	if len(registered.Items) != 2 || registered.Total != 2 {
		t.Fatalf("registered list = %+v, want public plus registered private", registered)
	}

	admin, err := service.ListContests(context.Background(), auth.Actor{UserID: 99, Roles: []auth.Role{"admin"}, Permissions: seededPermissions("admin")}, ListContestFilter{})
	if err != nil {
		t.Fatalf("admin ListContests returned error: %v", err)
	}
	if len(admin.Items) != 3 || admin.Total != 3 {
		t.Fatalf("admin list = %+v, want all contests", admin)
	}
}

func TestListContestsByCursorReturnsNextCursor(t *testing.T) {
	start := time.Date(2026, 7, 20, 10, 0, 0, 0, time.UTC)
	repo := newMemoryRepository()
	repo.contests[2] = ContestRecord{ID: 2, Title: "Second", Visibility: VisibilityPublic, Status: StatusPublished, StartAt: start.Add(-time.Minute), EndAt: start, FreezeAt: start}
	repo.contests[1] = ContestRecord{ID: 1, Title: "First", Visibility: VisibilityPublic, Status: StatusPublished, StartAt: start.Add(-2 * time.Minute), EndAt: start, FreezeAt: start}
	service := newContestService(repo)

	viewer := auth.Actor{UserID: 30, Roles: []auth.Role{auth.RoleUser}}
	page, err := service.ListContestsByCursor(context.Background(), viewer, ListContestFilter{PageSize: 1})
	if err != nil {
		t.Fatalf("ListContestsByCursor returned error: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].ID != 2 {
		t.Fatalf("items = %+v, want contest 2", page.Items)
	}
	if page.NextCursor == nil || page.NextCursor.ID != 2 || !page.NextCursor.StartAt.Equal(repo.contests[2].StartAt) {
		t.Fatalf("next cursor = %+v, want contest 2 cursor", page.NextCursor)
	}

	second, err := service.ListContestsByCursor(context.Background(), viewer, ListContestFilter{PageSize: 1, Cursor: page.NextCursor})
	if err != nil {
		t.Fatalf("second cursor page: %v", err)
	}
	if len(second.Items) != 1 || second.Items[0].ID != 1 || second.NextCursor != nil {
		t.Fatalf("second cursor page = %+v, want only contest 1 without next cursor", second)
	}
}

func TestContestReadsRequireAuthentication(t *testing.T) {
	// 站点策略：比赛内容（列表、翻页、详情）一律要求登录。
	start := time.Date(2026, 7, 20, 10, 0, 0, 0, time.UTC)
	repo := newMemoryRepository()
	repo.contests[1] = ContestRecord{ID: 1, Title: "Public", Visibility: VisibilityPublic, Status: StatusPublished, StartAt: start, EndAt: start.Add(time.Hour), FreezeAt: start}
	service := newContestService(repo)
	anonymous := auth.Anonymous("req")

	_, err := service.ListContests(context.Background(), anonymous, ListContestFilter{})
	assertAuthRequired(t, err)

	_, err = service.ListContestsByCursor(context.Background(), anonymous, ListContestFilter{})
	assertAuthRequired(t, err)

	_, err = service.GetContest(context.Background(), anonymous, 1)
	assertAuthRequired(t, err)
}

func assertAuthRequired(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("expected auth.required error, got nil")
	}
	appErr, ok := apperror.From(err)
	if !ok {
		t.Fatalf("expected app error, got %T %v", err, err)
	}
	if appErr.Code != "auth.required" {
		t.Fatalf("expected auth.required, got %s", appErr.Code)
	}
}

func TestContestResponsesIncludeFrontendContractFields(t *testing.T) {
	start := time.Date(2026, 7, 5, 10, 0, 0, 0, time.UTC)
	repo := newMemoryRepository()
	repo.contests[1] = ContestRecord{ID: 1, OwnerUserID: 10, Title: "Public", Visibility: VisibilityPublic, Status: StatusPublished, StartAt: start, EndAt: start.Add(time.Hour), FreezeAt: start.Add(30 * time.Minute)}
	repo.problems[1] = []ContestProblem{{ContestID: 1, ProblemID: 101, Label: "A", DisplayOrder: 1, Title: "Two Sum"}}
	repo.registrations[1] = []ContestRegistration{{ContestID: 1, UserID: 20}}
	service := newContestService(repo, func() time.Time { return start })
	actor := auth.Actor{UserID: 20, Roles: []auth.Role{auth.RoleUser}}

	list, err := service.ListContests(context.Background(), actor, ListContestFilter{})
	if err != nil {
		t.Fatalf("ListContests returned error: %v", err)
	}
	if len(list.Items) != 1 {
		t.Fatalf("list = %+v, want one contest", list)
	}
	if !list.Items[0].Registered {
		t.Fatalf("list contest = %+v, want registered contest", list.Items[0])
	}
	if len(list.Items[0].Problems) != 1 || list.Items[0].Problems[0].Title != "Two Sum" {
		t.Fatalf("list problems = %+v, want enriched problem title", list.Items[0].Problems)
	}

	detail, err := service.GetContest(context.Background(), actor, 1)
	if err != nil {
		t.Fatalf("GetContest returned error: %v", err)
	}
	if !detail.Registered {
		t.Fatalf("detail = %+v, want registered contest", detail)
	}
}

func TestAuthorizeContestRejudgeRequiresContestOperatorAndEndedContest(t *testing.T) {
	repo := newMemoryRepository()
	now := time.Now()
	repo.contests[1] = ContestRecord{ID: 1, OwnerUserID: 10, Status: StatusPublished, Visibility: VisibilityPublic, EndAt: now}
	repo.contests[2] = ContestRecord{ID: 2, OwnerUserID: 10, Status: StatusPublished, Visibility: VisibilityPublic, EndAt: now.Add(time.Hour)}
	service := newContestService(repo, func() time.Time { return now })
	service.reader.roles = &contestRoleMemoryStore{roles: map[[2]int64][]auth.Role{{1, 30}: {"contest_judge"}}}
	if err := service.ValidateContestRejudgeTarget(t.Context(), 1); err != nil {
		t.Fatal(err)
	}

	if err := service.AuthorizeContestRejudge(t.Context(), auth.Actor{UserID: 10, Roles: []auth.Role{auth.RoleUser}}, 1); err != nil {
		t.Fatalf("owner authorization returned error: %v", err)
	}
	if err := service.AuthorizeContestRejudge(t.Context(), auth.Actor{UserID: 99, Roles: []auth.Role{"admin"}, Permissions: seededPermissions("admin")}, 1); err != nil {
		t.Fatalf("admin authorization returned error: %v", err)
	}
	if err := service.AuthorizeContestRejudge(t.Context(), auth.Actor{UserID: 30, Roles: []auth.Role{"contest_judge"}, Permissions: seededPermissions("contest_judge")}, 1); err != nil {
		t.Fatalf("contest judge authorization returned error: %v", err)
	}
	if codeOf(service.AuthorizeContestRejudge(t.Context(), auth.Actor{UserID: 20, Roles: []auth.Role{auth.RoleUser}}, 1)) != "contest.not_allowed" {
		t.Fatalf("unrelated actor should be forbidden")
	}
	if codeOf(service.ValidateContestRejudgeTarget(t.Context(), 2)) != "rejudge.contest_not_ended" {
		t.Fatalf("running contest should not be rejudged")
	}
}

func TestContestCRUDRegistrationAndPermissions(t *testing.T) {
	start := time.Date(2026, 7, 5, 10, 0, 0, 0, time.UTC)
	repo := newMemoryRepository()
	service := newContestService(repo, func() time.Time { return start.Add(-time.Hour) })
	owner := auth.Actor{UserID: 10, Roles: []auth.Role{"admin"}, Permissions: seededPermissions("admin")}

	_, err := service.CreateContest(context.Background(), owner, ContestInput{
		Title:      "Bad labels",
		Visibility: VisibilityPublic,
		Status:     StatusDraft,
		StartAt:    start,
		EndAt:      start.Add(time.Hour),
		FreezeAt:   start.Add(30 * time.Minute),
		Problems: []ContestProblemInput{
			{ProblemID: 101, Label: "A"},
			{ProblemID: 102, Label: "A"},
		},
	})
	if codeOf(err) != "contest.problem_label_conflict" {
		t.Fatalf("duplicate label error = %v", err)
	}

	created, err := service.CreateContest(context.Background(), owner, ContestInput{
		Title:      "Invited",
		Visibility: VisibilityPrivate,
		Status:     StatusPublished,
		StartAt:    start,
		EndAt:      start.Add(time.Hour),
		FreezeAt:   start.Add(30 * time.Minute),
		InviteCode: "secret",
		Problems: []ContestProblemInput{
			{ProblemID: 101, Label: "A"},
			{ProblemID: 102, Label: "B"},
		},
	})
	if err != nil {
		t.Fatalf("CreateContest returned error: %v", err)
	}
	if created.InviteCodeHash == "" || created.InviteCodeHash == "secret" {
		t.Fatal("expected a hashed invite code")
	}
	if repo.problems[created.ID][1].DisplayOrder != 2 {
		t.Fatalf("problems = %+v", repo.problems[created.ID])
	}

	_, err = service.UpdateContest(context.Background(), auth.Actor{UserID: 11, Roles: []auth.Role{auth.RoleUser}}, created.ID, ContestUpdateInput{Title: stringPtr("Nope")})
	if codeOf(err) != "contest.not_allowed" {
		t.Fatalf("stranger update error = %v", err)
	}
	updated, err := service.UpdateContest(context.Background(), auth.Actor{UserID: 99, Roles: []auth.Role{"admin"}, Permissions: seededPermissions("admin")}, created.ID, ContestUpdateInput{Title: stringPtr("Updated")})
	if err != nil {
		t.Fatalf("admin UpdateContest returned error: %v", err)
	}
	if updated.Title != "Updated" {
		t.Fatalf("updated title = %q", updated.Title)
	}

	_, err = service.Register(context.Background(), auth.Actor{UserID: 20, Roles: []auth.Role{auth.RoleUser}}, created.ID, RegistrationInput{
		DisplayName: "alice",

		InviteCode: "wrong",
	})
	if codeOf(err) != "contest.invite_code_invalid" {
		t.Fatalf("wrong invite error = %v", err)
	}
	registration, err := service.Register(context.Background(), auth.Actor{UserID: 20, Roles: []auth.Role{auth.RoleUser}}, created.ID, RegistrationInput{
		DisplayName: "alice",

		InviteCode: "secret",
	})
	if err != nil {
		t.Fatalf("Register returned error: %v", err)
	}
	if registration.UserID != 20 || registration.ContestID != created.ID || registration.DisplayName != "alice" {
		t.Fatalf("registration = %+v", registration)
	}
	_, err = service.Register(context.Background(), auth.Actor{UserID: 20, Roles: []auth.Role{auth.RoleUser}}, created.ID, RegistrationInput{
		DisplayName: "alice",

		InviteCode: "secret",
	})
	if codeOf(err) != "contest.registration_exists" {
		t.Fatalf("duplicate registration error = %v", err)
	}
	if _, err := service.DeleteContest(context.Background(), owner, created.ID); err != nil {
		t.Fatalf("DeleteContest returned error: %v", err)
	}
	if repo.contests[created.ID].Status != StatusPublished || repo.contests[created.ID].DeletedAt == nil {
		t.Fatal("soft delete must retain publication status")
	}
}

func TestUpdateContestTitleNormalization(t *testing.T) {
	start := time.Date(2026, 7, 5, 10, 0, 0, 0, time.UTC)
	repo := newMemoryRepository()
	service := newContestService(repo, func() time.Time { return start.Add(-time.Hour) })
	owner := auth.Actor{UserID: 10, Roles: []auth.Role{"admin"}, Permissions: seededPermissions("admin")}

	created, err := service.CreateContest(context.Background(), owner, ContestInput{
		Title:       "  Spring  Round  ",
		Description: stringPtr("  keep me  "),
		Visibility:  VisibilityPublic,
		Status:      StatusDraft,
		StartAt:     start,
		EndAt:       start.Add(time.Hour),
		FreezeAt:    start.Add(30 * time.Minute),
	})
	if err != nil {
		t.Fatalf("CreateContest returned error: %v", err)
	}
	if created.Title != "Spring  Round" {
		t.Fatalf("created title = %q, want %q", created.Title, "Spring  Round")
	}

	padded := "  Spring  Round  "
	updated, err := service.UpdateContest(context.Background(), owner, created.ID, ContestUpdateInput{Title: &padded})
	if err != nil {
		t.Fatalf("UpdateContest with padded title returned error: %v", err)
	}
	if updated.Title != "Spring  Round" {
		t.Fatalf("updated title = %q, want %q", updated.Title, "Spring  Round")
	}
	if padded != "  Spring  Round  " {
		t.Fatalf("caller title was mutated to %q", padded)
	}
	if updated.Description == nil || *updated.Description != "  keep me  " {
		t.Fatalf("description = %v, want it unchanged", updated.Description)
	}

	updated, err = service.UpdateContest(context.Background(), owner, created.ID, ContestUpdateInput{Description: stringPtr("new")})
	if err != nil {
		t.Fatalf("UpdateContest without title returned error: %v", err)
	}
	if updated.Title != "Spring  Round" {
		t.Fatalf("title after omitted update = %q, want unchanged", updated.Title)
	}

	_, err = service.UpdateContest(context.Background(), owner, created.ID, ContestUpdateInput{Title: stringPtr("   ")})
	if codeOf(err) != "request.invalid" {
		t.Fatalf("whitespace-only title error = %v, want request.invalid", err)
	}
}

func TestPrivateContestRequiresInviteCode(t *testing.T) {
	start := time.Date(2026, 7, 5, 10, 0, 0, 0, time.UTC)
	repo := newMemoryRepository()
	service := newContestService(repo)
	owner := auth.Actor{UserID: 10, Roles: []auth.Role{"admin"}, Permissions: seededPermissions("admin")}

	_, err := service.CreateContest(context.Background(), owner, ContestInput{
		Title:      "Locked",
		Visibility: VisibilityPrivate,
		Status:     StatusDraft,
		StartAt:    start,
		EndAt:      start.Add(time.Hour),
		FreezeAt:   start.Add(30 * time.Minute),
	})
	if codeOf(err) != "contest.invite_code_required" {
		t.Fatalf("private create error = %v, want contest.invite_code_required", err)
	}

	created, err := service.CreateContest(context.Background(), owner, ContestInput{
		Title:      "Public",
		Visibility: VisibilityPublic,
		Status:     StatusDraft,
		StartAt:    start,
		EndAt:      start.Add(time.Hour),
		FreezeAt:   start.Add(30 * time.Minute),
	})
	if err != nil {
		t.Fatalf("CreateContest returned error: %v", err)
	}
	_, err = service.UpdateContest(context.Background(), owner, created.ID, ContestUpdateInput{Visibility: stringPtr(VisibilityPrivate)})
	if codeOf(err) != "contest.invite_code_required" {
		t.Fatalf("private update error = %v, want contest.invite_code_required", err)
	}

	service = newContestService(repo, func() time.Time { return start.Add(-time.Hour) })
	repo.contests[99] = ContestRecord{ID: 99, OwnerUserID: 10, Visibility: VisibilityPrivate, Status: StatusPublished, StartAt: start, EndAt: start.Add(time.Hour), FreezeAt: start.Add(30 * time.Minute)}
	_, err = service.Register(context.Background(), auth.Actor{UserID: 20, Roles: []auth.Role{auth.RoleUser}}, 99, RegistrationInput{})
	if codeOf(err) != "contest.invite_code_required" {
		t.Fatalf("register without stored invite error = %v, want contest.invite_code_required", err)
	}
}

func TestValidateSubmissionRequiresPublishedRegistrationAndWindow(t *testing.T) {
	start := time.Date(2026, 7, 5, 10, 0, 0, 0, time.UTC)
	repo := newMemoryRepository()
	repo.contests[1] = ContestRecord{ID: 1, OwnerUserID: 10, Visibility: VisibilityPrivate, Status: StatusPublished, StartAt: start, EndAt: start.Add(time.Hour), FreezeAt: start.Add(30 * time.Minute)}
	repo.problems[1] = []ContestProblem{{ContestID: 1, ProblemID: 101, Label: "A", DisplayOrder: 1}}
	service := newContestService(repo, func() time.Time { return start.Add(10 * time.Minute) })

	err := service.ValidateSubmission(context.Background(), auth.Actor{UserID: 20, Roles: []auth.Role{auth.RoleUser}}, 101, 1)
	if codeOf(err) != "contest.registration_required" {
		t.Fatalf("unregistered submit error = %v", err)
	}
	repo.registrations[1] = []ContestRegistration{{ContestID: 1, UserID: 20, DisplayName: "alice"}}
	if err := service.ValidateSubmission(context.Background(), auth.Actor{UserID: 20, Roles: []auth.Role{auth.RoleUser}}, 101, 1); err != nil {
		t.Fatalf("registered submit returned error: %v", err)
	}
	err = service.ValidateSubmission(context.Background(), auth.Actor{UserID: 20, Roles: []auth.Role{auth.RoleUser}}, 102, 1)
	if codeOf(err) != "contest.problem_not_found" {
		t.Fatalf("outside problem error = %v", err)
	}

	service = newContestService(repo, func() time.Time { return start.Add(2 * time.Hour) })
	err = service.ValidateSubmission(context.Background(), auth.Actor{UserID: 20, Roles: []auth.Role{auth.RoleUser}}, 101, 1)
	if codeOf(err) != "contest.ended" {
		t.Fatalf("ended submit error = %v", err)
	}
}

func TestContestProblems(t *testing.T) {
	tests := []struct {
		name         string
		contestID    int64
		inputs       []ContestProblemInput
		wantProblems []ContestProblem
		wantCode     string
	}{
		{
			name: "padded labels collide after trim",
			inputs: []ContestProblemInput{
				{ProblemID: 101, Label: "  A  "},
				{ProblemID: 102, Label: "A"},
			},
			wantCode: "contest.problem_label_conflict",
		},
		{
			name: "repeated IDs with different labels",
			inputs: []ContestProblemInput{
				{ProblemID: 101, Label: "A"},
				{ProblemID: 101, Label: "B"},
			},
			wantCode: "contest.problem_conflict",
		},
		{
			name: "whitespace-only label",
			inputs: []ContestProblemInput{
				{ProblemID: 101, Label: "   "},
			},
			wantCode: "request.invalid",
		},
		{
			name: "nonpositive problem ID zero",
			inputs: []ContestProblemInput{
				{ProblemID: 0, Label: "A"},
			},
			wantCode: "request.invalid",
		},
		{
			name: "nonpositive problem ID negative",
			inputs: []ContestProblemInput{
				{ProblemID: -1, Label: "A"},
			},
			wantCode: "request.invalid",
		},
		{
			name:      "valid list with unsorted IDs preserves input order and trims labels",
			contestID: 42,
			inputs: []ContestProblemInput{
				{ProblemID: 300, Label: "  P1  "},
				{ProblemID: 100, Label: "P2"},
				{ProblemID: 200, Label: "\tP3 "},
			},
			wantProblems: []ContestProblem{
				{ContestID: 42, ProblemID: 300, Label: "P1", DisplayOrder: 1},
				{ContestID: 42, ProblemID: 100, Label: "P2", DisplayOrder: 2},
				{ContestID: 42, ProblemID: 200, Label: "P3", DisplayOrder: 3},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			contestID := tt.contestID
			if contestID == 0 {
				contestID = 1
			}
			got, err := contestProblems(contestID, tt.inputs)
			if tt.wantCode != "" {
				if codeOf(err) != tt.wantCode {
					t.Fatalf("codeOf(err) = %q, want %q (err: %v)", codeOf(err), tt.wantCode, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(got) != len(tt.wantProblems) {
				t.Fatalf("len(got) = %d, want %d", len(got), len(tt.wantProblems))
			}
			for i, p := range got {
				if p != tt.wantProblems[i] {
					t.Errorf("got[%d] = %+v, want %+v", i, p, tt.wantProblems[i])
				}
			}
		})
	}
}

func codeOf(err error) string {
	if err == nil {
		return ""
	}
	var appErr *apperror.Error
	if errors.As(err, &appErr) {
		return appErr.Code
	}
	return err.Error()
}

func stringPtr(value string) *string { return &value }

func TestContestFieldLimitsAndLifecycle(t *testing.T) {
	ctx := t.Context()
	start := time.Date(2026, 7, 5, 10, 0, 0, 0, time.UTC)
	now := start.Add(-time.Hour)
	repo := newMemoryRepository()
	service := newContestService(repo, func() time.Time { return now })
	input := ContestInput{Title: strings.Repeat("赛", 255), Visibility: VisibilityPublic, Status: StatusPublished,
		StartAt: start, FreezeAt: start.Add(time.Hour), EndAt: start.Add(2 * time.Hour),
		Problems: []ContestProblemInput{{ProblemID: 1, Label: strings.Repeat("题", 16)}}}
	admin := contestAdmin()
	for _, tt := range []struct {
		name string
		edit func(*ContestInput)
	}{
		{"title over 255", func(c *ContestInput) { c.Title += "赛" }},
		{"missing visibility", func(c *ContestInput) { c.Visibility = "" }},
		{"running not stored", func(c *ContestInput) { c.Status = StatusRunning }},
		{"ended not stored", func(c *ContestInput) { c.Status = StatusEnded }},
		{"label over 16", func(c *ContestInput) {
			c.Problems = []ContestProblemInput{{ProblemID: 1, Label: strings.Repeat("题", 17)}}
		}},
		{"start and end in same microsecond", func(c *ContestInput) { c.EndAt = start.Add(time.Nanosecond); c.FreezeAt = start }},
		{"freeze before start", func(c *ContestInput) { c.FreezeAt = start.Add(-time.Second) }},
		{"freeze after end", func(c *ContestInput) { c.FreezeAt = c.EndAt.Add(time.Second) }},
		{"null in description", func(c *ContestInput) { c.Description = stringPtr("x\x00y") }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			bad := input
			tt.edit(&bad)
			if _, err := service.CreateContest(t.Context(), admin, bad); codeOf(err) != "request.invalid" {
				t.Fatalf("invalid create: %v", err)
			}
		})
	}
	contest, err := service.CreateContest(ctx, admin, input)
	if err != nil {
		t.Fatal(err)
	}
	user := auth.Actor{UserID: 2}
	for _, name := range []string{"   ", strings.Repeat("名", 65), "bad\x00name"} {
		if _, err := service.Register(ctx, user, contest.ID, RegistrationInput{DisplayName: name}); codeOf(err) != "request.invalid" {
			t.Fatalf("invalid display name: %v", err)
		}
	}
	if _, err := service.Register(ctx, user, contest.ID, RegistrationInput{DisplayName: strings.Repeat("名", 64)}); err != nil {
		t.Fatal(err)
	}
	now = start
	later := start.Add(time.Minute)
	for _, change := range []ContestUpdateInput{{StartAt: &later}, {Status: stringPtr(StatusDraft)}, {Problems: &input.Problems}} {
		if _, err := service.UpdateContest(ctx, admin, contest.ID, change); codeOf(err) != "contest.started" {
			t.Fatalf("changed locked contest: %v", err)
		}
	}
	now = input.FreezeAt
	if _, err := service.UpdateContest(ctx, admin, contest.ID, ContestUpdateInput{FreezeAt: &later}); codeOf(err) != "contest.frozen" {
		t.Fatalf("changed freeze: %v", err)
	}
	if _, err := service.UpdateContest(ctx, admin, contest.ID, ContestUpdateInput{EndAt: &start}); codeOf(err) != "request.invalid" {
		t.Fatalf("invalid end: %v", err)
	}
	now = input.EndAt
	extension := now.Add(time.Hour)
	if _, err := service.UpdateContest(ctx, admin, contest.ID, ContestUpdateInput{EndAt: &extension}); codeOf(err) != "contest.ended" {
		t.Fatalf("reopened ended contest: %v", err)
	}
}
