package contest

import (
	"context"
	"strings"
	"time"

	"SOJ/internal/apperror"
	"SOJ/internal/auth"
	"SOJ/internal/submission"
)

// ContestPolicy owns registration, submission admission, and result visibility rules.
type ContestPolicy struct {
	reader        *ContestReader
	registrations contestWriter
}

// NewContestPolicy builds contest policies with their registration writer.
func NewContestPolicy(reader *ContestReader, registrations contestWriter) *ContestPolicy {
	if reader == nil {
		panic("contest policy reader is required")
	}
	if registrations == nil {
		panic("contest registration writer is required")
	}
	return &ContestPolicy{reader: reader, registrations: registrations}
}

// AuthorizeContestRejudge is also used for existing batch detail and cancellation.
// After deletion only the owner or a global contest manager can manage history.
// New batches additionally require ValidateContestRejudgeTarget and a locked target.
func (p *ContestPolicy) AuthorizeContestRejudge(ctx context.Context, actor auth.Actor, id int64) error {
	contest, err := p.reader.store.GetContestForResultVisibility(ctx, id)
	if err != nil {
		return err
	}
	if contest.DeletedAt != nil {
		if !actor.Authenticated() {
			return apperror.Unauthorized("auth_required", "authentication required")
		}
		if actor.UserID == contest.OwnerUserID || canManageAllContests(actor) {
			return nil
		}
		return apperror.Forbidden("contest.not_allowed", "contest history access denied")
	}
	actor, err = p.reader.actorWithContestRoles(ctx, actor, contest.ID)
	if err != nil {
		return err
	}
	return requireContestJudge(actor, contest)
}

// ValidateContestRejudgeTarget checks whether a contest is ended and rejudgeable.
func (p *ContestPolicy) ValidateContestRejudgeTarget(ctx context.Context, id int64) error {
	contest, err := p.reader.getContest(ctx, id)
	if err != nil {
		return err
	}
	now, err := p.reader.now(ctx)
	if err != nil {
		return err
	}
	if contest.Status != StatusPublished || now.Before(contest.EndAt) {
		return apperror.Conflict("rejudge.contest_not_ended", "contest must be ended before rejudge")
	}
	return nil
}

// A cancellation and a new registration serialize with schedule and invite changes.
// Check the clock only after acquiring the contest lock.
func (p *ContestPolicy) changeRegistration(ctx context.Context, actor auth.Actor, id int64, change func(contestTransaction, ContestRecord, time.Time) error) error {
	if !actor.Authenticated() {
		return apperror.Unauthorized("auth_required", "authentication required")
	}
	return p.registrations.WithTx(ctx, func(ctx context.Context, tx contestTransaction) error {
		contest, err := tx.LockContest(ctx, id)
		if err != nil {
			return err
		}
		now, err := tx.ContestTime(ctx)
		if err != nil {
			return err
		}
		if contest.Status != StatusPublished || !now.Before(contest.StartAt) {
			return apperror.Conflict("contest.registration_closed", "registration requires a published contest before its start")
		}
		return change(tx, contest, now)
	})
}

func (p *ContestPolicy) Register(ctx context.Context, actor auth.Actor, contestID int64, input RegistrationInput) (ContestRegistration, error) {
	var registration ContestRegistration
	err := p.changeRegistration(ctx, actor, contestID, func(tx contestTransaction, contest ContestRecord, now time.Time) error {
		if contest.Visibility == VisibilityPrivate {
			if contest.InviteCodeHash == "" {
				return apperror.Forbidden("contest.invite_code_required", "invite code is required")
			}
			if contest.InviteCodeHash != hashInviteCode(input.InviteCode) {
				return apperror.Forbidden("contest.invite_code_invalid", "invite code is invalid")
			}
		}
		displayName := strings.TrimSpace(input.DisplayName)
		if !validText(displayName, 64) {
			return apperror.BadRequest("request.invalid", "display_name must contain 1 to 64 characters")
		}
		var err error
		registration, err = tx.CreateRegistration(ctx, ContestRegistration{
			ContestID: contestID, UserID: actor.UserID, DisplayName: displayName, RegisteredAt: now,
		})
		return err
	})
	return registration, err
}

func (p *ContestPolicy) CancelRegistration(ctx context.Context, actor auth.Actor, contestID int64) error {
	return p.changeRegistration(ctx, actor, contestID, func(tx contestTransaction, _ ContestRecord, _ time.Time) error {
		return tx.DeleteRegistration(ctx, contestID, actor.UserID)
	})
}

// ValidateSubmission checks contest admission for a submission.
func (p *ContestPolicy) ValidateSubmission(ctx context.Context, actor auth.Actor, problemID, contestID int64) error {
	if !actor.Authenticated() {
		return apperror.Unauthorized("auth_required", "authentication required")
	}
	contest, err := p.reader.getContest(ctx, contestID)
	if err != nil {
		return err
	}
	actor, err = p.reader.actorWithContestRoles(ctx, actor, contest.ID)
	if err != nil {
		return err
	}
	if contest.Status != StatusPublished {
		return apperror.Forbidden("contest.not_started", "contest is not accepting submissions")
	}
	now, err := p.reader.now(ctx)
	if err != nil {
		return err
	}
	if now.Before(contest.StartAt) {
		return apperror.Forbidden("contest.not_started", "contest has not started")
	}
	if !now.Before(contest.EndAt) {
		return apperror.Forbidden("contest.ended", "contest has ended")
	}
	if !isContestStaff(actor, contest) {
		registered, err := isRegistered(ctx, p.reader.store, contestID, actor.UserID)
		if err != nil {
			return err
		}
		if !registered {
			return apperror.Forbidden("contest.registration_required", "contest registration required")
		}
	}
	// Check membership only after admission. A problem can be withdrawn after
	// the contest problem list has been locked.
	available, err := p.reader.store.HasContestProblem(ctx, contestID, problemID)
	if err != nil {
		return err
	}
	if !available {
		return apperror.NotFound("contest.problem_not_found", "problem is not in contest")
	}
	return nil
}

// SubmissionResultVisibility shares the history and freeze policy with list reads.
func (p *ContestPolicy) SubmissionResultVisibility(ctx context.Context, actor auth.Actor, sub submission.ContestSubmissionVisibility) (submission.SubmissionResultVisibility, error) {
	visibility, err := p.SubmissionResultVisibilities(ctx, actor, []submission.ContestSubmissionVisibility{sub})
	return visibility[sub.ID], err
}

type resultAccess struct {
	contest ContestRecord
	viewer  auth.Actor
	ownOnly bool
}

func (p *ContestPolicy) resultAccess(ctx context.Context, actor auth.Actor, contestID int64) (resultAccess, error) {
	contest, err := p.reader.store.GetContestForResultVisibility(ctx, contestID)
	if err != nil {
		return resultAccess{}, err
	}
	if contest.DeletedAt != nil {
		actor = withoutContestPermissions(actor)
	} else {
		actor, err = p.reader.actorWithContestRoles(ctx, actor, contestID)
		if err != nil {
			return resultAccess{}, err
		}
	}
	access := resultAccess{contest: contest, viewer: actor}
	if err := canReadContestAs(ctx, p.reader.store, actor, contest); err != nil {
		if appErr, ok := apperror.From(err); !ok || appErr.Code != "contest.not_allowed" {
			return resultAccess{}, err
		}
		// A former staff member can retain private-contest submissions without
		// any current role or registration. Only their own results remain readable.
		access.ownOnly = true
		access.viewer = auth.Actor{UserID: actor.UserID}
	}
	return access, nil
}

// SubmissionResultVisibilities looks up the viewer and schedule once per contest.
// An own-history exception must still be checked separately for each submission.
func (p *ContestPolicy) SubmissionResultVisibilities(ctx context.Context, actor auth.Actor, submissions []submission.ContestSubmissionVisibility) (map[int64]submission.SubmissionResultVisibility, error) {
	visibilities := make(map[int64]submission.SubmissionResultVisibility, len(submissions))
	if len(submissions) == 0 {
		return visibilities, nil
	}
	now, err := p.reader.now(ctx)
	if err != nil {
		return nil, err
	}
	byContest := make(map[int64]resultAccess)
	for _, sub := range submissions {
		access, ok := byContest[sub.ContestID]
		if !ok {
			access, err = p.resultAccess(ctx, actor, sub.ContestID)
			if err != nil {
				return nil, err
			}
			byContest[sub.ContestID] = access
		}
		if access.ownOnly && (!actor.Authenticated() || sub.UserID != actor.UserID) {
			return nil, apperror.Forbidden("contest.not_allowed", "contest access denied")
		}
		visibilities[sub.ID] = submissionResultVisibility(access.contest, access.viewer, sub, now)
	}
	return visibilities, nil
}

// CanReadSubmissionSource allows contest staff (owner or judge) to read the
// source of a submission made in their contest. It reuses the same contest
// visibility predicate as result reads rather than inventing a second model.
func (p *ContestPolicy) CanReadSubmissionSource(ctx context.Context, actor auth.Actor, sub submission.ContestSubmissionVisibility) (bool, error) {
	contest, err := p.reader.getContest(ctx, sub.ContestID)
	if err != nil {
		return false, err
	}
	actor, err = p.reader.actorWithContestRoles(ctx, actor, sub.ContestID)
	if err != nil {
		return false, err
	}
	if err := canReadContestAs(ctx, p.reader.store, actor, contest); err != nil {
		// Not allowed to read the contest at all: deny without leaking its existence.
		return false, nil
	}
	return canViewContestResults(actor, contest), nil
}

func submissionResultVisibility(contest ContestRecord, actor auth.Actor, sub submission.ContestSubmissionVisibility, now time.Time) submission.SubmissionResultVisibility {
	if canViewContestResults(actor, contest) {
		return submission.SubmissionResultVisibility{ShowResult: true, ShowCases: true, ShowAdminDiagnostics: true, Visibility: "visible"}
	}
	visible := submissionVisibleInFrozenWindow(contest, sub, now)
	if !visible {
		return submission.SubmissionResultVisibility{Visibility: "frozen"}
	}
	return submission.SubmissionResultVisibility{ShowResult: true, ShowCases: true, Visibility: "visible"}
}

func submissionVisibleInFrozenWindow(contest ContestRecord, sub submission.ContestSubmissionVisibility, now time.Time) bool {
	if now.Before(contest.FreezeAt) || !now.Before(contest.EndAt) {
		return true
	}
	if sub.JudgedAt == nil {
		return sub.SubmittedAt.Before(contest.FreezeAt)
	}
	return sub.SubmittedAt.Before(contest.FreezeAt) && !sub.JudgedAt.After(contest.FreezeAt)
}
