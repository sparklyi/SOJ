package contest

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"time"

	"SOJ/internal/apperror"
)

const (
	defaultScoreboardPageSize int32 = 20
	maxScoreboardPageSize     int32 = 100
)

type ScoreboardQuery struct {
	View     ScoreboardView
	PageSize int32
	Cursor   string
}

type scoreboardCursor struct {
	ContestID         int64          `json:"contest_id"`
	View              ScoreboardView `json:"view"`
	AfterDisplayOrder int32          `json:"after_display_order,omitempty"`
	FinalizedAt       *time.Time     `json:"standings_finalized_at,omitempty"`
	AfterSolvedCount  int32          `json:"after_solved_count,omitempty"`
	AfterPenalty      int32          `json:"after_penalty,omitempty"`
	AfterDisplayName  string         `json:"after_display_name,omitempty"`
	AfterUserID       int64          `json:"after_user_id,omitempty"`
	RowsSeen          int32          `json:"rows_seen,omitempty"`
	LastRank          int32          `json:"last_rank,omitempty"`
}

func normalizeScoreboardPageSize(size int32) (int32, error) {
	if size < 1 || size > maxScoreboardPageSize {
		return 0, apperror.BadRequest("invalid_argument", fmt.Sprintf("scoreboard page_size must be between 1 and %d", maxScoreboardPageSize))
	}
	return size, nil
}

func encodeScoreboardCursor(cursor scoreboardCursor) (string, error) {
	payload, err := json.Marshal(cursor)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(payload), nil
}

func decodeScoreboardCursor(raw string) (scoreboardCursor, error) {
	if raw == "" {
		return scoreboardCursor{}, nil
	}
	payload, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return scoreboardCursor{}, invalidScoreboardCursor()
	}
	var cursor scoreboardCursor
	if err := json.Unmarshal(payload, &cursor); err != nil || cursor.ContestID <= 0 || cursor.View == "" {
		return scoreboardCursor{}, invalidScoreboardCursor()
	}
	return cursor, nil
}

func invalidScoreboardCursor() error {
	return apperror.BadRequest("invalid_cursor", "scoreboard cursor is invalid or stale")
}

func (c scoreboardCursor) validate(contest ContestRecord, view ScoreboardView) error {
	if c.ContestID == 0 {
		return nil
	}
	if c.ContestID != contest.ID || c.View != view {
		return invalidScoreboardCursor()
	}
	if view == ScoreboardViewFrozen {
		if c.AfterDisplayOrder <= 0 || c.FinalizedAt != nil || c.RowsSeen != 0 || c.AfterUserID != 0 {
			return invalidScoreboardCursor()
		}
		return nil
	}
	if view == ScoreboardViewFinal {
		if c.FinalizedAt == nil || contest.StandingsFinalizedAt == nil || !c.FinalizedAt.Equal(*contest.StandingsFinalizedAt) {
			return invalidScoreboardCursor()
		}
	} else if c.FinalizedAt != nil {
		return invalidScoreboardCursor()
	}
	if c.AfterDisplayOrder != 0 || c.AfterSolvedCount < 0 || c.AfterPenalty < 0 || !validText(c.AfterDisplayName, 64) ||
		c.AfterUserID <= 0 || c.RowsSeen > math.MaxInt32-maxScoreboardPageSize || c.LastRank <= 0 || c.LastRank > c.RowsSeen {
		return invalidScoreboardCursor()
	}
	return nil
}

func (c scoreboardCursor) next(contest ContestRecord, view ScoreboardView, rows []ScoreboardRow) (string, error) {
	last := rows[len(rows)-1]
	next := scoreboardCursor{ContestID: contest.ID, View: view}
	if view == ScoreboardViewFrozen {
		next.AfterDisplayOrder = last.displayOrder
	} else {
		next.AfterSolvedCount = last.SolvedCount
		next.AfterPenalty = last.PenaltyMinutes
		next.AfterDisplayName = last.DisplayName
		next.AfterUserID = last.UserID
		next.RowsSeen = c.RowsSeen + int32(len(rows))
		next.LastRank = last.Rank
		if view == ScoreboardViewFinal {
			next.FinalizedAt = contest.StandingsFinalizedAt
		}
	}
	return encodeScoreboardCursor(next)
}
