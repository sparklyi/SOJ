package contest

import (
	"context"
	"strings"
	"time"

	"SOJ/internal/apperror"
	"SOJ/internal/audit"
	"SOJ/internal/auth"
)

type contestWriter interface {
	WithTx(context.Context, func(context.Context, contestTransaction) error) error
}

// ContestAuthoring owns contest lifecycle writes and their atomic problem updates.
type ContestAuthoring struct {
	store  contestWriter
	reader *ContestReader
}

func NewContestAuthoring(store contestWriter, reader *ContestReader) *ContestAuthoring {
	if store == nil {
		panic("contest authoring store is required")
	}
	if reader == nil {
		panic("contest authoring reader is required")
	}
	return &ContestAuthoring{store: store, reader: reader}
}

// PostgreSQL stores microseconds. Validate the same boundaries that will be persisted.
func contestTime(t time.Time) time.Time {
	return t.UTC().Truncate(time.Microsecond)
}

func (a *ContestAuthoring) CreateContest(ctx context.Context, actor auth.Actor, input ContestInput) (ContestRecord, error) {
	if err := requireContestCreator(actor); err != nil {
		return ContestRecord{}, err
	}
	if input.Status == "" {
		input.Status = StatusDraft
	}
	record := ContestRecord{
		OwnerUserID: actor.UserID, Title: strings.TrimSpace(input.Title), Description: input.Description,
		Visibility: input.Visibility, Status: input.Status, StartAt: contestTime(input.StartAt),
		EndAt: contestTime(input.EndAt), FreezeAt: contestTime(input.FreezeAt),
	}
	if record.Visibility == VisibilityPrivate {
		record.InviteCodeHash = hashInviteCode(input.InviteCode)
	}
	if err := validateContest(record); err != nil {
		return ContestRecord{}, err
	}
	problems, err := contestProblems(0, input.Problems)
	if err != nil {
		return ContestRecord{}, err
	}

	var created ContestRecord
	err = a.store.WithTx(ctx, func(ctx context.Context, tx contestTransaction) error {
		var err error
		created, err = tx.CreateContest(ctx, record)
		if err != nil {
			return err
		}
		for i := range problems {
			problems[i].ContestID = created.ID
		}
		return tx.ReplaceContestProblems(ctx, actor, created.ID, problems)
	})
	if err != nil {
		return ContestRecord{}, err
	}
	created.Problems = problems
	created.Status = created.phase(created.CreatedAt)
	created.CurrentUserRoles = []auth.Role{}
	created.CurrentUserPermissions = []auth.Permission{}
	return created, nil
}

func (a *ContestAuthoring) UpdateContest(ctx context.Context, actor auth.Actor, id int64, input ContestUpdateInput) (ContestRecord, error) {
	var updated ContestRecord
	var now time.Time
	err := a.store.WithTx(ctx, func(ctx context.Context, tx contestTransaction) error {
		current, err := tx.LockContest(ctx, id)
		if err != nil {
			return err
		}
		if err := requireContestWriter(actor, current); err != nil {
			return err
		}
		now, err = tx.ContestTime(ctx)
		if err != nil {
			return err
		}
		next, err := applyContestUpdate(current, input, contestTime(now))
		if err != nil {
			return err
		}
		if input.Problems != nil {
			problems, err := contestProblems(id, *input.Problems)
			if err != nil {
				return err
			}
			if err := tx.ReplaceContestProblems(ctx, actor, id, problems); err != nil {
				return err
			}
		}
		updated, err = tx.UpdateContest(ctx, next)
		return err
	})
	if err != nil {
		return ContestRecord{}, err
	}
	return a.reader.withFrontendContract(ctx, actor, updated, now)
}

func applyContestUpdate(current ContestRecord, input ContestUpdateInput, now time.Time) (ContestRecord, error) {
	next := current
	if input.Title != nil {
		next.Title = strings.TrimSpace(*input.Title)
	}
	if input.Description != nil {
		next.Description = input.Description
	}
	if input.Visibility != nil {
		next.Visibility = *input.Visibility
	}
	if next.Visibility == VisibilityPublic {
		next.InviteCodeHash = ""
	} else if input.InviteCode != nil {
		next.InviteCodeHash = hashInviteCode(*input.InviteCode)
	}
	if input.Status != nil {
		next.Status = *input.Status
	}
	if input.StartAt != nil {
		next.StartAt = contestTime(*input.StartAt)
	}
	if input.EndAt != nil {
		next.EndAt = contestTime(*input.EndAt)
	}
	if input.FreezeAt != nil {
		next.FreezeAt = contestTime(*input.FreezeAt)
	}
	if current.Status == StatusPublished && !now.Before(current.StartAt) {
		if input.Problems != nil || !next.StartAt.Equal(current.StartAt) || next.Status != current.Status {
			return ContestRecord{}, apperror.Conflict("contest.started", "contest start, publication and problems are locked after start")
		}
		if !now.Before(current.EndAt) && !next.EndAt.Equal(current.EndAt) {
			return ContestRecord{}, apperror.Conflict("contest.ended", "contest has ended")
		}
		if !now.Before(current.FreezeAt) && !next.FreezeAt.Equal(current.FreezeAt) {
			return ContestRecord{}, apperror.Conflict("contest.frozen", "freeze time is locked")
		}
		// Ending a running contest cannot retroactively discard accepted submissions.
		if next.EndAt.After(current.StartAt) && next.EndAt.Before(current.EndAt) && next.EndAt.Before(now) {
			next.EndAt = now
		}
	}
	if next.EndAt.Before(current.EndAt) && next.FreezeAt.After(next.EndAt) && input.FreezeAt == nil {
		next.FreezeAt = next.EndAt
	}
	return next, validateContest(next)
}

// DeleteContest preserves publication state, participants, submissions and standings.
func (a *ContestAuthoring) DeleteContest(ctx context.Context, actor auth.Actor, id int64) (ContestRecord, error) {
	var deleted ContestRecord
	err := a.store.WithTx(ctx, func(ctx context.Context, tx contestTransaction) error {
		current, err := tx.LockContest(ctx, id)
		if err != nil {
			return err
		}
		if err := requireContestWriter(actor, current); err != nil {
			return err
		}
		deleted, err = tx.SoftDeleteContest(ctx, id)
		if err != nil {
			return err
		}
		return tx.RecordAudit(ctx, audit.Event{
			ActorUserID: actor.UserID, Action: audit.ActionContestArchived, ObjectType: audit.ObjectContest, ObjectID: id,
		})
	})
	return deleted, err
}
