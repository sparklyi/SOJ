package contest

import (
	"testing"
	"time"
)

func TestScoreRowsUsesSubmissionOrderAndCutoff(t *testing.T) {
	start := time.Date(2026, 7, 13, 10, 0, 0, 0, time.UTC)
	freeze := start.Add(time.Hour)
	contest := ContestRecord{ID: 1, StartAt: start, FreezeAt: freeze, EndAt: start.Add(2 * time.Hour)}
	problems := []ContestProblem{{ContestID: 1, ProblemID: 101, Label: "A", DisplayOrder: 1}}
	participants := []ContestRegistration{{ContestID: 1, UserID: 20, DisplayName: "alice", SolvedCount: 1, PenaltyMinutes: 123}}
	attempt := func(id int64, status string, submitted, judged time.Time) testSubmission {
		return testSubmission{ID: id, UserID: 20, ProblemID: 101, Status: status, SubmittedAt: submitted, JudgedAt: judged}
	}
	ten, twenty := start.Add(10*time.Minute), start.Add(20*time.Minute)
	for _, tt := range []struct {
		name              string
		submissions       []testSubmission
		status            string
		attempts, penalty int32
		lastID            int64
	}{
		{"submission order wins over judgment order", []testSubmission{
			attempt(2, CellAccepted, twenty, twenty), attempt(1, CellAttempted, ten, freeze),
			attempt(3, CellAttempted, twenty.Add(time.Minute), freeze),
		}, CellAccepted, 1, 40, 2},
		{"submission ID breaks same-time ties", []testSubmission{
			attempt(2, CellAccepted, twenty, twenty), attempt(1, CellAttempted, twenty, freeze),
		}, CellAccepted, 1, 40, 2},
		{"cutoff uses prior wrong verdict before accepted rejudge", []testSubmission{
			attempt(1, CellAttempted, ten, freeze), attempt(1, CellAccepted, ten, freeze.Add(time.Second)),
		}, CellAttempted, 1, 0, 1},
		{"earliest acceptance after valid rejudge", []testSubmission{
			attempt(1, CellAttempted, ten, ten), attempt(1, CellAccepted, ten, freeze), attempt(2, CellAccepted, twenty, twenty),
		}, CellAccepted, 0, 10, 1},
		{"submission cutoff exclusive, verdict cutoff inclusive", []testSubmission{
			attempt(1, CellAccepted, freeze, freeze), attempt(2, CellAccepted, twenty, freeze.Add(time.Microsecond)),
		}, CellNone, 0, 0, 0},
		{"system error, cancellation and nonparticipant ignored", []testSubmission{
			attempt(1, "system_error", ten, ten), attempt(2, "canceled", ten, twenty), attempt(3, CellAccepted, twenty, twenty),
			{ID: 4, UserID: 99, ProblemID: 101, Status: CellAccepted, SubmittedAt: ten, JudgedAt: ten},
		}, CellAccepted, 0, 20, 3},
	} {
		t.Run(tt.name, func(t *testing.T) {
			repo := newMemoryRepository()
			repo.submissions[1] = tt.submissions
			rows, err := scoreRows(t.Context(), repo, contest, problems, participants, true)
			if err != nil || len(rows) != 1 {
				t.Fatalf("rows=%+v err=%v", rows, err)
			}
			cell := rows[0].Cells[0]
			if cell.Status != tt.status || cell.Attempts != tt.attempts || cell.PenaltyMinutes != tt.penalty || rows[0].PenaltyMinutes != tt.penalty {
				t.Fatalf("row = %+v", rows[0])
			}
			if (tt.lastID == 0) != (cell.LastSubmissionID == nil) || cell.LastSubmissionID != nil && *cell.LastSubmissionID != tt.lastID {
				t.Fatalf("last submission = %v, want %d", cell.LastSubmissionID, tt.lastID)
			}
			if err := validateFrozenRow(rows[0], problems); err != nil {
				t.Fatal(err)
			}
		})
	}
}
