package contest

import (
	"context"

	"SOJ/internal/apperror"
)

// GenerateDueScoreSnapshots keeps the worker API. The only materialized rows
// are the frozen standings. A finalized contest reuses the live ranking.
func (s *ScoreboardService) GenerateDueScoreSnapshots(ctx context.Context, limit int32) (ScoreSnapshotGenerationResult, error) {
	if limit <= 0 {
		limit = 100
	}
	asOf, err := s.reader.now(ctx)
	if err != nil {
		return ScoreSnapshotGenerationResult{}, err
	}
	ids, err := s.store.ListContestsDueForStandings(ctx, asOf, limit)
	if err != nil {
		return ScoreSnapshotGenerationResult{}, err
	}
	var result ScoreSnapshotGenerationResult
	for _, id := range ids {
		var published ScoreSnapshotGenerationResult
		err := s.store.WriteStandings(ctx, func(tx standingsWriter) error {
			contest, err := tx.LockContest(ctx, id)
			if appErr, ok := apperror.From(err); ok && appErr.Code == "contest.not_found" {
				return nil // Deleted between the scan and the lock.
			}
			if err != nil {
				return err
			}
			if contest.Status != StatusPublished {
				return nil
			}
			now, err := tx.ContestTime(ctx)
			if err != nil {
				return err
			}
			if contest.FrozenStandingsPublishedAt == nil && !now.Before(contest.FreezeAt) {
				if err := publishFrozen(ctx, tx, contest); err != nil {
					return err
				}
				published.Frozen = 1
			}
			if contest.StandingsFinalizedAt == nil && !now.Before(contest.EndAt) {
				// The contest lock excludes new submissions and rejudge batches.
				// Recheck pending attempts after the lock, in a fresh statement.
				finalized, err := tx.FinalizeStandings(ctx, id)
				if err != nil {
					return err
				}
				if finalized {
					published.Final = 1
				}
			}
			return nil
		})
		if err != nil {
			return result, err
		}
		result.Frozen += published.Frozen
		result.Final += published.Final
	}
	return result, nil
}

func publishFrozen(ctx context.Context, tx standingsWriter, contest ContestRecord) error {
	problems, err := tx.ListContestProblems(ctx, contest.ID)
	if err != nil {
		return err
	}
	participants, err := tx.ListContestParticipants(ctx, contest.ID)
	if err != nil {
		return err
	}
	rows, err := scoreRows(ctx, tx, contest, problems, participants, true)
	if err != nil {
		return err
	}
	rankRows(rows)
	for _, row := range rows {
		if err := validateFrozenRow(row, problems); err != nil {
			return err
		}
	}
	return tx.PublishFrozenStandings(ctx, contest.ID, rows)
}
