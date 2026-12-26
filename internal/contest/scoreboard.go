package contest

import (
	"context"
	"fmt"
	"math"
	"sort"
	"time"

	"SOJ/internal/apperror"
	"SOJ/internal/auth"
)

type ScoreboardResponse struct {
	ContestID   int64            `json:"contest_id"`
	View        ScoreboardView   `json:"view"`
	GeneratedAt time.Time        `json:"generated_at"`
	Problems    []ContestProblem `json:"problems"`
	Rows        []ScoreboardRow  `json:"rows"`
	NextCursor  *string          `json:"next_cursor,omitempty"`
}

type ScoreboardRow struct {
	Rank           int32            `json:"rank"`
	UserID         int64            `json:"user_id"`
	DisplayName    string           `json:"display_name"`
	SolvedCount    int32            `json:"solved_count"`
	PenaltyMinutes int32            `json:"penalty_minutes"`
	Cells          []ScoreboardCell `json:"cells"`
	displayOrder   int32
}

type ScoreboardCell struct {
	ProblemID        int64      `json:"problem_id"`
	Alias            string     `json:"alias,omitempty"`
	Status           string     `json:"status"`
	Attempts         int32      `json:"attempts"`
	FrozenAttempts   int32      `json:"frozen_attempts,omitempty"`
	AcceptedAt       *time.Time `json:"accepted_at,omitempty"`
	PenaltyMinutes   int32      `json:"penalty_minutes"`
	LastSubmissionID *int64     `json:"last_submission_id,omitempty"`
}

type effectiveSubmission struct {
	ID, UserID, ProblemID int64
	SubmittedAt           time.Time
	Accepted              bool
}

type hiddenAttempts struct {
	UserID, ProblemID int64
	Count             int32
}

type scoreData interface {
	contestProblemReader
	ListEffectiveSubmissions(ctx context.Context, contestID int64, userIDs []int64, submittedBefore time.Time, cutoff *time.Time) ([]effectiveSubmission, error)
}

type scoreboardReader interface {
	contestClock
	scoreData
	registrationReader
	GetContest(context.Context, int64) (ContestRecord, error)
	ListScoreboardParticipants(context.Context, int64, scoreboardCursor, int32) ([]ContestRegistration, error)
	ListFrozenStandings(context.Context, int64, int32, int32) ([]ScoreboardRow, error)
	ListHiddenAttempts(context.Context, int64, []int64, time.Time) ([]hiddenAttempts, error)
}

type standingsWriter interface {
	contestClock
	scoreData
	LockContest(context.Context, int64) (ContestRecord, error)
	ListContestParticipants(context.Context, int64) ([]ContestRegistration, error)
	PublishFrozenStandings(context.Context, int64, []ScoreboardRow) error
	FinalizeStandings(context.Context, int64) (bool, error)
}

type scoreboardStore interface {
	ReadScoreboard(context.Context, func(scoreboardReader) error) error
	ListContestsDueForStandings(context.Context, time.Time, int32) ([]int64, error)
	WriteStandings(context.Context, func(standingsWriter) error) error
}

type ScoreboardService struct {
	reader *ContestReader
	store  scoreboardStore
}

func NewScoreboardService(reader *ContestReader, store scoreboardStore) *ScoreboardService {
	if reader == nil {
		panic("scoreboard reader is required")
	}
	if store == nil {
		panic("scoreboard store is required")
	}
	return &ScoreboardService{reader: reader, store: store}
}

// Scoreboard reads the publication markers, ranking page and cells from one snapshot.
func (s *ScoreboardService) Scoreboard(ctx context.Context, actor auth.Actor, contestID int64, query ScoreboardQuery) (ScoreboardResponse, error) {
	actor, err := s.reader.actorWithContestRoles(ctx, actor, contestID)
	if err != nil {
		return ScoreboardResponse{}, err
	}
	pageSize, err := normalizeScoreboardPageSize(query.PageSize)
	if err != nil {
		return ScoreboardResponse{}, err
	}
	cursor, err := decodeScoreboardCursor(query.Cursor)
	if err != nil {
		return ScoreboardResponse{}, err
	}
	var board ScoreboardResponse
	err = s.store.ReadScoreboard(ctx, func(tx scoreboardReader) error {
		contest, err := tx.GetContest(ctx, contestID)
		if err != nil {
			return err
		}
		if err := canReadContestAs(ctx, tx, actor, contest); err != nil {
			return err
		}
		now, err := tx.ContestTime(ctx)
		if err != nil {
			return err
		}
		view, generatedAt, err := scoreboardView(actor, contest, query.View, now)
		if err != nil {
			return err
		}
		if err := cursor.validate(contest, view); err != nil {
			return err
		}
		problems, err := visibleContestProblems(ctx, tx, actor, contest, now)
		if err != nil {
			return err
		}
		board = ScoreboardResponse{ContestID: contestID, View: view, GeneratedAt: generatedAt.UTC(), Problems: problems}
		var more bool
		if view == ScoreboardViewFrozen {
			board.Rows, more, err = frozenPage(ctx, tx, contest, problems, cursor, pageSize)
		} else {
			board.Rows, more, err = rankedPage(ctx, tx, contest, problems, cursor, pageSize)
		}
		if err != nil {
			return err
		}
		if more {
			next, err := cursor.next(contest, view, board.Rows)
			if err != nil {
				return err
			}
			board.NextCursor = &next
		}
		return nil
	})
	if err != nil {
		return ScoreboardResponse{}, err
	}
	return board, nil
}

func scoreboardView(actor auth.Actor, contest ContestRecord, view ScoreboardView, now time.Time) (ScoreboardView, time.Time, error) {
	if view == "" {
		switch {
		case !now.Before(contest.EndAt):
			view = ScoreboardViewFinal
		case !now.Before(contest.FreezeAt):
			view = ScoreboardViewFrozen
		default:
			view = ScoreboardViewLive
		}
	}
	switch view {
	case ScoreboardViewLive:
		if now.Before(contest.FreezeAt) || canViewContestResults(actor, contest) {
			return view, now, nil
		}
		return view, time.Time{}, apperror.Forbidden("contest.scoreboard_hidden", "live scoreboard is hidden after freeze time")
	case ScoreboardViewFrozen:
		if now.Before(contest.FreezeAt) {
			return view, time.Time{}, apperror.BadRequest("invalid_argument", "frozen view is not available before freeze time")
		}
		if contest.FrozenStandingsPublishedAt != nil {
			return view, *contest.FrozenStandingsPublishedAt, nil
		}
	case ScoreboardViewFinal:
		if now.Before(contest.EndAt) {
			return view, time.Time{}, apperror.Forbidden("contest.scoreboard_hidden", "final scoreboard is hidden before contest end")
		}
		if contest.StandingsFinalizedAt != nil {
			return view, *contest.StandingsFinalizedAt, nil
		}
	default:
		return view, time.Time{}, apperror.BadRequest("invalid_argument", "scoreboard view is invalid")
	}
	return view, time.Time{}, apperror.New("contest.scoreboard_not_ready", "scoreboard is not ready", 503)
}

func rankedPage(ctx context.Context, tx scoreboardReader, contest ContestRecord, problems []ContestProblem, cursor scoreboardCursor, size int32) ([]ScoreboardRow, bool, error) {
	participants, err := tx.ListScoreboardParticipants(ctx, contest.ID, cursor, size+1)
	if err != nil {
		return nil, false, err
	}
	more := len(participants) > int(size)
	if more {
		participants = participants[:size]
	}
	rows, err := scoreRows(ctx, tx, contest, problems, participants, false)
	if err != nil {
		return nil, false, err
	}
	applyPageRanks(rows, cursor)
	return rows, more, nil
}

func frozenPage(ctx context.Context, tx scoreboardReader, contest ContestRecord, problems []ContestProblem, cursor scoreboardCursor, size int32) ([]ScoreboardRow, bool, error) {
	rows, err := tx.ListFrozenStandings(ctx, contest.ID, cursor.AfterDisplayOrder, size+1)
	if err != nil {
		return nil, false, err
	}
	more := len(rows) > int(size)
	if more {
		rows = rows[:size]
	}
	if len(rows) == 0 {
		return []ScoreboardRow{}, false, nil
	}
	userIDs := make([]int64, len(rows))
	for i := range rows {
		userIDs[i] = rows[i].UserID
		if err := validateFrozenRow(rows[i], problems); err != nil {
			return nil, false, err
		}
	}
	hidden, err := tx.ListHiddenAttempts(ctx, contest.ID, userIDs, contest.FreezeAt)
	if err != nil {
		return nil, false, err
	}
	counts := make(map[[2]int64]int32, len(hidden))
	for _, item := range hidden {
		counts[[2]int64{item.UserID, item.ProblemID}] = item.Count
	}
	for i := range rows {
		for j := range rows[i].Cells {
			cell := &rows[i].Cells[j]
			cell.Alias = problems[j].Label
			if count := counts[[2]int64{rows[i].UserID, cell.ProblemID}]; count > 0 && cell.Status != CellAccepted {
				cell.Status = CellFrozen
				cell.FrozenAttempts = count
			}
		}
	}
	return rows, more, nil
}

// Only public results are persisted. Labels come from the locked problem list,
// and hidden attempt counts are added after paging, never to the frozen rows.
func validateFrozenRow(row ScoreboardRow, problems []ContestProblem) error {
	if row.Cells == nil || len(row.Cells) != len(problems) {
		return fmt.Errorf("invalid frozen problem count for participant %d", row.UserID)
	}
	var solved int32
	var penalty int64
	for i, cell := range row.Cells {
		if cell.ProblemID != problems[i].ProblemID || cell.Alias != "" || cell.FrozenAttempts != 0 ||
			cell.Attempts < 0 || cell.PenaltyMinutes < 0 {
			return fmt.Errorf("invalid frozen result for participant %d at position %d", row.UserID, i+1)
		}
		switch cell.Status {
		case CellAccepted:
			if cell.AcceptedAt == nil || cell.LastSubmissionID == nil {
				return fmt.Errorf("incomplete frozen solve for participant %d", row.UserID)
			}
			solved++
			penalty += int64(cell.PenaltyMinutes)
		case CellNone, CellAttempted:
			if cell.AcceptedAt != nil || cell.PenaltyMinutes != 0 || (cell.Status == CellNone) != (cell.Attempts == 0) {
				return fmt.Errorf("invalid frozen attempts for participant %d", row.UserID)
			}
		default:
			return fmt.Errorf("invalid frozen status for participant %d", row.UserID)
		}
	}
	if solved != row.SolvedCount || penalty != int64(row.PenaltyMinutes) {
		return fmt.Errorf("inconsistent frozen score for participant %d", row.UserID)
	}
	return nil
}

// scoreRows loads effective judgments for just these users. Live/final totals
// come from the ranking index. Freeze totals must be rebuilt from the cutoff.
func scoreRows(ctx context.Context, tx scoreData, contest ContestRecord, problems []ContestProblem, participants []ContestRegistration, freeze bool) ([]ScoreboardRow, error) {
	rows := make([]ScoreboardRow, len(participants))
	if len(rows) == 0 {
		return rows, nil
	}
	columns := make(map[int64]int, len(problems))
	for i, problem := range problems {
		columns[problem.ProblemID] = i
	}
	users := make(map[int64]int, len(rows))
	ids := make([]int64, len(rows))
	for i, participant := range participants {
		users[participant.UserID] = i
		ids[i] = participant.UserID
		row := &rows[i]
		row.UserID, row.DisplayName = participant.UserID, participant.DisplayName
		if !freeze {
			row.SolvedCount, row.PenaltyMinutes = participant.SolvedCount, participant.PenaltyMinutes
		}
		row.Cells = make([]ScoreboardCell, len(problems))
		for j, problem := range problems {
			row.Cells[j] = ScoreboardCell{ProblemID: problem.ProblemID, Status: CellNone}
			if !freeze {
				row.Cells[j].Alias = problem.Label
			}
		}
	}
	if len(problems) == 0 {
		return rows, nil // Before the start a public page contains participants only.
	}
	before := contest.EndAt
	var cutoff *time.Time
	if freeze {
		before = contest.FreezeAt
		cutoff = &contest.FreezeAt
	}
	submissions, err := tx.ListEffectiveSubmissions(ctx, contest.ID, ids, before, cutoff)
	if err != nil {
		return nil, err
	}
	// The query orders each user's problem by submitted_at, id. A later
	// verdict cannot change the order in which prior wrong attempts count.
	for _, sub := range submissions {
		i, found := users[sub.UserID]
		j, listed := columns[sub.ProblemID]
		if !found || !listed {
			return nil, fmt.Errorf("unexpected scoreboard submission %d", sub.ID)
		}
		row := &rows[i]
		cell := &row.Cells[j]
		if cell.Status == CellAccepted {
			continue
		}
		cell.LastSubmissionID = &sub.ID
		if !sub.Accepted {
			cell.Status = CellAttempted
			cell.Attempts++
			continue
		}
		penalty := int64(sub.SubmittedAt.Sub(contest.StartAt)/time.Minute) + 20*int64(cell.Attempts)
		if penalty < 0 || penalty > math.MaxInt32 || freeze && penalty+int64(row.PenaltyMinutes) > math.MaxInt32 {
			return nil, fmt.Errorf("invalid penalty for submission %d", sub.ID)
		}
		cell.Status, cell.AcceptedAt, cell.PenaltyMinutes = CellAccepted, &sub.SubmittedAt, int32(penalty)
		if freeze {
			row.SolvedCount++
			row.PenaltyMinutes += cell.PenaltyMinutes
		}
	}
	return rows, nil
}

func applyPageRanks(rows []ScoreboardRow, cursor scoreboardCursor) {
	for i := range rows {
		switch {
		case i == 0 && cursor.ContestID != 0 && rows[i].SolvedCount == cursor.AfterSolvedCount && rows[i].PenaltyMinutes == cursor.AfterPenalty:
			rows[i].Rank = cursor.LastRank
		case i > 0 && rows[i].SolvedCount == rows[i-1].SolvedCount && rows[i].PenaltyMinutes == rows[i-1].PenaltyMinutes:
			rows[i].Rank = rows[i-1].Rank
		default:
			rows[i].Rank = cursor.RowsSeen + int32(i) + 1
		}
	}
}

// UTF-8 byte order matches display_name COLLATE "C" in the live rank index.
func rankRows(rows []ScoreboardRow) {
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].SolvedCount != rows[j].SolvedCount {
			return rows[i].SolvedCount > rows[j].SolvedCount
		}
		if rows[i].PenaltyMinutes != rows[j].PenaltyMinutes {
			return rows[i].PenaltyMinutes < rows[j].PenaltyMinutes
		}
		if rows[i].DisplayName != rows[j].DisplayName {
			return rows[i].DisplayName < rows[j].DisplayName
		}
		return rows[i].UserID < rows[j].UserID
	})
	applyPageRanks(rows, scoreboardCursor{})
	for i := range rows {
		rows[i].displayOrder = int32(i + 1)
	}
}
