package contest

import (
	"context"
	"slices"
	"sort"
	"strings"
	"time"

	"SOJ/internal/apperror"
	"SOJ/internal/audit"
	"SOJ/internal/auth"
)

type testSubmission struct {
	ID, UserID, ProblemID int64
	Status                string
	SubmittedAt, JudgedAt time.Time
}

type memoryRepository struct {
	nextID            int64
	contestReads      int
	registrationReads int
	contests          map[int64]ContestRecord
	problems          map[int64][]ContestProblem
	registrations     map[int64][]ContestRegistration
	submissions       map[int64][]testSubmission
	frozen            map[int64][]ScoreboardRow
	now               func() time.Time
}

func newMemoryRepository() *memoryRepository {
	return &memoryRepository{
		nextID:        100,
		contests:      make(map[int64]ContestRecord),
		problems:      make(map[int64][]ContestProblem),
		registrations: make(map[int64][]ContestRegistration),
		submissions:   make(map[int64][]testSubmission),
		frozen:        make(map[int64][]ScoreboardRow),
		now:           time.Now,
	}
}

func (r *memoryRepository) ContestTime(context.Context) (time.Time, error) {
	return r.now(), nil
}

func (r *memoryRepository) WithTx(ctx context.Context, fn func(context.Context, contestTransaction) error) error {
	return fn(ctx, r)
}

func (r *memoryRepository) RecordAudit(context.Context, audit.Event) error { return nil }

func (r *memoryRepository) CreateContest(_ context.Context, input ContestRecord) (ContestRecord, error) {
	r.nextID++
	input.ID = r.nextID
	input.CreatedAt = r.now()
	input.UpdatedAt = input.CreatedAt
	r.contests[input.ID] = input
	return input, nil
}

func (r *memoryRepository) GetContest(_ context.Context, id int64) (ContestRecord, error) {
	r.contestReads++
	row, ok := r.contests[id]
	if !ok || row.DeletedAt != nil {
		return ContestRecord{}, apperror.NotFound("contest.not_found", "contest not found")
	}
	return row, nil
}

func (r *memoryRepository) GetContestForResultVisibility(_ context.Context, id int64) (ContestRecord, error) {
	r.contestReads++
	if c, ok := r.contests[id]; ok {
		return c, nil
	}
	return ContestRecord{}, apperror.NotFound("contest.not_found", "contest not found")
}

func (r *memoryRepository) LockContest(ctx context.Context, id int64) (ContestRecord, error) {
	return r.GetContest(ctx, id)
}

func (r *memoryRepository) ListContests(_ context.Context, filter ListContestFilter) ([]ContestRecord, int64, error) {
	var rows []ContestRecord
	for _, row := range r.contests {
		if row.DeletedAt != nil || filter.Status != "" && row.phase(filter.asOf) != filter.Status {
			continue
		}
		if filter.Visibility != "" && row.Visibility != filter.Visibility || !strings.Contains(strings.ToLower(row.Title), strings.ToLower(filter.Keyword)) {
			continue
		}
		if !filter.IncludePrivate && row.OwnerUserID != filter.VisibleToUserID && !slices.Contains(filter.VisibleToContestIDs, row.ID) {
			if row.Status != StatusPublished || (row.Visibility != VisibilityPublic && !r.activeRegistration(row.ID, filter.VisibleToUserID)) {
				continue
			}
		}
		if cursor := filter.Cursor; cursor != nil && (row.StartAt.After(cursor.StartAt) || row.StartAt.Equal(cursor.StartAt) && row.ID >= cursor.ID) {
			continue
		}
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].StartAt.Equal(rows[j].StartAt) {
			return rows[i].ID > rows[j].ID
		}
		return rows[i].StartAt.After(rows[j].StartAt)
	})
	total := len(rows)
	rows = rows[min(int(filter.Offset), total):]
	return rows[:min(len(rows), int(filter.Limit))], int64(total), nil
}

func (r *memoryRepository) ListContestsByCursor(ctx context.Context, filter ListContestFilter) ([]ContestRecord, error) {
	rows, _, err := r.ListContests(ctx, filter)
	return rows, err
}

func (r *memoryRepository) activeRegistration(contestID, userID int64) bool {
	return slices.ContainsFunc(r.registrations[contestID], func(row ContestRegistration) bool { return row.UserID == userID })
}

func (r *memoryRepository) UpdateContest(_ context.Context, row ContestRecord) (ContestRecord, error) {
	row.UpdatedAt = r.now()
	r.contests[row.ID] = row
	return row, nil
}

func (r *memoryRepository) SoftDeleteContest(ctx context.Context, id int64) (ContestRecord, error) {
	row, err := r.GetContest(ctx, id)
	if err != nil {
		return ContestRecord{}, err
	}
	now := r.now()
	row.DeletedAt = &now
	r.contests[id] = row
	return row, nil
}

func (r *memoryRepository) ReplaceContestProblems(_ context.Context, _ auth.Actor, contestID int64, problems []ContestProblem) error {
	r.problems[contestID] = slices.Clone(problems)
	return nil
}

func (r *memoryRepository) HasContestProblem(_ context.Context, contestID, problemID int64) (bool, error) {
	return slices.ContainsFunc(r.problems[contestID], func(p ContestProblem) bool { return p.ProblemID == problemID }), nil
}

func (r *memoryRepository) ListContestProblems(_ context.Context, contestID int64) ([]ContestProblem, error) {
	rows := slices.Clone(r.problems[contestID])
	sort.Slice(rows, func(i, j int) bool { return rows[i].DisplayOrder < rows[j].DisplayOrder })
	return rows, nil
}

func (r *memoryRepository) CreateRegistration(_ context.Context, input ContestRegistration) (ContestRegistration, error) {
	if r.activeRegistration(input.ContestID, input.UserID) {
		return ContestRegistration{}, apperror.Conflict("contest.registration_exists", "contest registration already exists")
	}
	r.registrations[input.ContestID] = append(r.registrations[input.ContestID], input)
	return input, nil
}

func (r *memoryRepository) DeleteRegistration(_ context.Context, contestID, userID int64) error {
	rows := r.registrations[contestID]
	for i, row := range rows {
		if row.UserID == userID {
			r.registrations[contestID] = slices.Delete(rows, i, i+1)
			return nil
		}
	}
	return registrationNotFound()
}

func (r *memoryRepository) GetRegistration(_ context.Context, contestID, userID int64) (ContestRegistration, error) {
	r.registrationReads++
	for _, row := range r.registrations[contestID] {
		if row.UserID == userID {
			return row, nil
		}
	}
	return ContestRegistration{}, registrationNotFound()
}

func (r *memoryRepository) ListContestParticipants(_ context.Context, contestID int64) ([]ContestRegistration, error) {
	return slices.Clone(r.registrations[contestID]), nil
}

func (r *memoryRepository) ListScoreboardParticipants(_ context.Context, contestID int64, cursor scoreboardCursor, limit int32) ([]ContestRegistration, error) {
	rows := slices.Clone(r.registrations[contestID])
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
	if cursor.View == ScoreboardViewLive {
		pos := int(cursor.RowsSeen) - 1
		if pos < 0 || pos >= len(rows) {
			return nil, invalidScoreboardCursor()
		}
		anchor := rows[pos]
		first := pos
		for first > 0 && rows[first-1].SolvedCount == anchor.SolvedCount && rows[first-1].PenaltyMinutes == anchor.PenaltyMinutes {
			first--
		}
		if anchor.UserID != cursor.AfterUserID || anchor.DisplayName != cursor.AfterDisplayName || anchor.SolvedCount != cursor.AfterSolvedCount ||
			anchor.PenaltyMinutes != cursor.AfterPenalty || first+1 != int(cursor.LastRank) {
			return nil, invalidScoreboardCursor()
		}
	}
	if cursor.ContestID != 0 {
		rows = slices.DeleteFunc(rows, func(row ContestRegistration) bool {
			if row.SolvedCount != cursor.AfterSolvedCount {
				return row.SolvedCount > cursor.AfterSolvedCount
			}
			if row.PenaltyMinutes != cursor.AfterPenalty {
				return row.PenaltyMinutes < cursor.AfterPenalty
			}
			if row.DisplayName != cursor.AfterDisplayName {
				return row.DisplayName < cursor.AfterDisplayName
			}
			return row.UserID <= cursor.AfterUserID
		})
	}
	return rows[:min(len(rows), int(limit))], nil
}

func (r *memoryRepository) ListEffectiveSubmissions(_ context.Context, contestID int64, userIDs []int64, before time.Time, cutoff *time.Time) ([]effectiveSubmission, error) {
	latest := make(map[int64]testSubmission)
	for _, sub := range r.submissions[contestID] {
		if !slices.Contains(userIDs, sub.UserID) || !sub.SubmittedAt.Before(before) || cutoff != nil && sub.JudgedAt.After(*cutoff) ||
			sub.Status != CellAccepted && sub.Status != CellAttempted {
			continue
		}
		if old, ok := latest[sub.ID]; !ok || !sub.JudgedAt.Before(old.JudgedAt) {
			latest[sub.ID] = sub
		}
	}
	out := make([]effectiveSubmission, 0, len(latest))
	for _, sub := range latest {
		out = append(out, effectiveSubmission{
			ID: sub.ID, UserID: sub.UserID, ProblemID: sub.ProblemID,
			SubmittedAt: sub.SubmittedAt, Accepted: sub.Status == CellAccepted,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].SubmittedAt.Equal(out[j].SubmittedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].SubmittedAt.Before(out[j].SubmittedAt)
	})
	return out, nil
}

func (r *memoryRepository) ListHiddenAttempts(ctx context.Context, contestID int64, userIDs []int64, freeze time.Time) ([]hiddenAttempts, error) {
	visible, err := r.ListEffectiveSubmissions(ctx, contestID, userIDs, freeze, &freeze)
	if err != nil {
		return nil, err
	}
	counted := map[int64]bool{}
	for _, sub := range visible {
		counted[sub.ID] = true
	}
	counts := map[[2]int64]int32{}
	for _, sub := range r.submissions[contestID] {
		if !counted[sub.ID] && slices.Contains(userIDs, sub.UserID) {
			counted[sub.ID] = true
			counts[[2]int64{sub.UserID, sub.ProblemID}]++
		}
	}
	out := make([]hiddenAttempts, 0, len(counts))
	for key, count := range counts {
		out = append(out, hiddenAttempts{UserID: key[0], ProblemID: key[1], Count: count})
	}
	return out, nil
}

func (r *memoryRepository) ReadScoreboard(_ context.Context, fn func(scoreboardReader) error) error {
	return fn(r)
}

func (r *memoryRepository) WriteStandings(_ context.Context, fn func(standingsWriter) error) error {
	return fn(r)
}

func (r *memoryRepository) ListContestsDueForStandings(_ context.Context, now time.Time, limit int32) ([]int64, error) {
	var ids []int64
	for id, c := range r.contests {
		if c.Status != StatusPublished || c.DeletedAt != nil {
			continue
		}
		if (!now.Before(c.FreezeAt) && c.FrozenStandingsPublishedAt == nil) || (!now.Before(c.EndAt) && c.StandingsFinalizedAt == nil && !r.pending(id)) {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids[:min(int(limit), len(ids))], nil
}

func (r *memoryRepository) PublishFrozenStandings(_ context.Context, contestID int64, rows []ScoreboardRow) error {
	c := r.contests[contestID]
	if c.FrozenStandingsPublishedAt != nil {
		return apperror.Conflict("contest.frozen", "already frozen")
	}
	r.frozen[contestID] = rows
	now := r.now()
	c.FrozenStandingsPublishedAt = &now
	r.contests[contestID] = c
	return nil
}

func (r *memoryRepository) ListFrozenStandings(_ context.Context, contestID int64, after, limit int32) ([]ScoreboardRow, error) {
	rows := make([]ScoreboardRow, 0, limit)
	for _, row := range r.frozen[contestID] {
		if row.displayOrder > after && len(rows) < int(limit) {
			row.Cells = slices.Clone(row.Cells)
			rows = append(rows, row)
		}
	}
	return rows, nil
}

func (r *memoryRepository) pending(id int64) bool {
	return slices.ContainsFunc(r.submissions[id], func(sub testSubmission) bool {
		return sub.Status == "queued" || sub.Status == "running"
	})
}

func (r *memoryRepository) FinalizeStandings(_ context.Context, id int64) (bool, error) {
	c := r.contests[id]
	if c.StandingsFinalizedAt != nil || r.pending(id) {
		return false, nil
	}
	now := r.now()
	c.StandingsFinalizedAt = &now
	r.contests[id] = c
	return true, nil
}
