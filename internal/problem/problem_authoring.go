package problem

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"strings"
	"time"

	"SOJ/internal/apperror"
	"SOJ/internal/audit"
	"SOJ/internal/auth"
	"SOJ/internal/storage"
)

type problemAuthoringStore interface {
	GetProblem(ctx context.Context, id int64) (ProblemRecord, error)
	WithProblemAuthoringTx(ctx context.Context, fn func(context.Context, problemAuthoringTx) error) error
}

type problemAuthoringTx interface {
	CreateProblem(ctx context.Context, ownerUserID int64, input CreateProblemInput) (ProblemRecord, error)
	UpdateProblem(ctx context.Context, id int64, input UpdateProblemInput, status string) (ProblemRecord, error)
	SetProblemStatus(ctx context.Context, id int64, status string) (ProblemRecord, error)
	ArchiveProblem(ctx context.Context, id int64) (ProblemRecord, error)
	RestoreProblem(ctx context.Context, id int64) (ProblemRecord, error)
	RecordAudit(ctx context.Context, event audit.Event) error
	LockProblemForUpdate(ctx context.Context, id int64) (ProblemRecord, error)
	SaveProblemStatement(ctx context.Context, id int64, input CreateStatementInput, status string) (Statement, error)
	ReplaceProblemTags(ctx context.Context, id int64, names []string) error
	ClearCurrentTestcaseSet(ctx context.Context, id int64) error
	CreateTestcaseSet(ctx context.Context, set TestcaseSetRecord) (TestcaseSetRecord, error)
}

// ProblemAuthoring owns problem creation and mutation workflows.
type ProblemAuthoring struct {
	store    problemAuthoringStore
	archives testcaseArchiveWriter
	stats    statsRefresher
}

// ProblemAuthoringOption adjusts optional collaborators.
type ProblemAuthoringOption func(*ProblemAuthoring)

// WithAuthoringStatsRefresher wires the site statistics cache refresher.
func WithAuthoringStatsRefresher(refresher statsRefresher) ProblemAuthoringOption {
	return func(a *ProblemAuthoring) { a.stats = refresher }
}

// NewProblemAuthoring builds an authoring service with its transactional store and archive sink.
// It panics if store is nil.
func NewProblemAuthoring(store problemAuthoringStore, archives testcaseArchiveWriter, options ...ProblemAuthoringOption) *ProblemAuthoring {
	if store == nil {
		panic("problem authoring store is required")
	}
	authoring := &ProblemAuthoring{store: store, archives: archives}
	for _, option := range options {
		option(authoring)
	}
	return authoring
}

func (a *ProblemAuthoring) CreateProblem(ctx context.Context, actor auth.Actor, input CreateProblemInput) (ProblemRecord, error) {
	if err := (RBACProblemPolicy{}).CanCreate(actor); err != nil {
		return ProblemRecord{}, err
	}
	input = applyProblemDefaults(input)
	if err := validateCreateProblem(input); err != nil {
		return ProblemRecord{}, err
	}
	tags, err := normalizeTags(input.Tags)
	if err != nil {
		return ProblemRecord{}, err
	}
	var created ProblemRecord
	err = a.store.WithProblemAuthoringTx(ctx, func(ctx context.Context, tx problemAuthoringTx) error {
		var err error
		created, err = tx.CreateProblem(ctx, actor.UserID, input)
		if err != nil || len(tags) == 0 {
			return err
		}
		return tx.ReplaceProblemTags(ctx, created.ID, tags)
	})
	return created, err
}

func (a *ProblemAuthoring) UpdateProblem(ctx context.Context, actor auth.Actor, id int64, input UpdateProblemInput) (ProblemRecord, error) {
	if input.Status != nil {
		return ProblemRecord{}, apperror.Conflict("problem.status_managed_by_review", "problem status changes must use the review workflow")
	}
	if err := validateUpdateProblem(input); err != nil {
		return ProblemRecord{}, err
	}
	tags, err := normalizeTags(input.Tags)
	if err != nil {
		return ProblemRecord{}, err
	}
	var updated ProblemRecord
	var refresh bool
	err = a.store.WithProblemAuthoringTx(ctx, func(ctx context.Context, tx problemAuthoringTx) error {
		current, err := tx.LockProblemForUpdate(ctx, id)
		if err != nil {
			return err
		}
		if err := canWriteProblem(actor, current); err != nil {
			return err
		}
		if input.Title == nil && input.Visibility == nil && input.Difficulty == nil && input.TimeLimitMS == nil && input.MemoryLimitKB == nil && input.Tags == nil {
			updated = current
			return nil
		}
		status := current.Status
		if status == StatusInReview {
			status = StatusDraft
		}
		updated, err = tx.UpdateProblem(ctx, id, input, status)
		if err != nil {
			return err
		}
		refresh = isPublicProblem(current) != isPublicProblem(updated)
		if input.Tags != nil {
			return tx.ReplaceProblemTags(ctx, id, tags)
		}
		return nil
	})
	if err == nil && refresh && a.stats != nil {
		a.stats.Refresh(ctx)
	}
	return updated, err
}

func isPublicProblem(p ProblemRecord) bool {
	return p.DeletedAt.IsZero() && p.Status == StatusPublished && p.Visibility == VisibilityPublic
}

func (a *ProblemAuthoring) ArchiveProblem(ctx context.Context, actor auth.Actor, id int64) (ProblemRecord, error) {
	var archived ProblemRecord
	var wasPublicPublished bool
	err := a.store.WithProblemAuthoringTx(ctx, func(ctx context.Context, tx problemAuthoringTx) error {
		current, err := tx.LockProblemForUpdate(ctx, id)
		if err != nil {
			return err
		}
		if err := (RBACProblemPolicy{}).CanEdit(actor, current); err != nil {
			return err
		}
		if !current.DeletedAt.IsZero() {
			archived = current
			return nil
		}
		wasPublicPublished = isPublicProblem(current)
		archived, err = tx.ArchiveProblem(ctx, id)
		if err != nil {
			return err
		}
		return tx.RecordAudit(ctx, audit.Event{
			ActorUserID: actor.UserID,
			Action:      audit.ActionProblemArchived,
			ObjectType:  audit.ObjectProblem,
			ObjectID:    id,
			Metadata:    map[string]string{"previous_status": current.Status},
		})
	})
	if err == nil && wasPublicPublished && a.stats != nil {
		a.stats.Refresh(ctx)
	}
	return archived, err
}

// RestoreProblem re-lists an archived problem. It is administrator-only: the
// problem admin surface takes problems down and puts them back; authors keep
// using their own console for authoring changes.
func (a *ProblemAuthoring) RestoreProblem(ctx context.Context, actor auth.Actor, id int64) (ProblemRecord, error) {
	if err := (RBACProblemPolicy{}).CanRestore(actor); err != nil {
		return ProblemRecord{}, err
	}
	var restored ProblemRecord
	err := a.store.WithProblemAuthoringTx(ctx, func(ctx context.Context, tx problemAuthoringTx) error {
		current, err := tx.LockProblemForUpdate(ctx, id)
		if err != nil {
			return err
		}
		if current.DeletedAt.IsZero() {
			return apperror.Conflict("problem.not_archived", "problem is not archived")
		}
		restored, err = tx.RestoreProblem(ctx, id)
		if err != nil {
			return err
		}
		return tx.RecordAudit(ctx, audit.Event{
			ActorUserID: actor.UserID,
			Action:      audit.ActionProblemRestored,
			ObjectType:  audit.ObjectProblem,
			ObjectID:    id,
		})
	})
	if err == nil && isPublicProblem(restored) && a.stats != nil {
		a.stats.Refresh(ctx)
	}
	return restored, err
}

// A new statement or package invalidates both a pending and a completed
// review. Preserve changes_requested so resubmission records its real origin.
func revisionStatus(status string) string {
	if status == StatusPublished || status == StatusInReview {
		return StatusDraft
	}
	return status
}

func (a *ProblemAuthoring) CreateStatement(ctx context.Context, actor auth.Actor, problemID int64, input CreateStatementInput) (Statement, error) {
	input.Source = strings.TrimSpace(input.Source)
	if err := validateStatement(input); err != nil {
		return Statement{}, err
	}
	if input.Samples == nil {
		input.Samples = []SampleInput{}
	}
	var statement Statement
	var refresh bool
	err := a.store.WithProblemAuthoringTx(ctx, func(ctx context.Context, tx problemAuthoringTx) error {
		p, err := tx.LockProblemForUpdate(ctx, problemID)
		if err != nil {
			return err
		}
		if err := canWriteProblem(actor, p); err != nil {
			return err
		}
		refresh = isPublicProblem(p)
		statement, err = tx.SaveProblemStatement(ctx, problemID, input, revisionStatus(p.Status))
		return err
	})
	if err == nil && refresh && a.stats != nil {
		a.stats.Refresh(ctx)
	}
	return statement, err
}

// UploadTestcaseArchive validates and uploads before taking a row lock. Old
// objects remain immutable because an earlier attempt can still refer to them.
func (a *ProblemAuthoring) UploadTestcaseArchive(ctx context.Context, actor auth.Actor, problemID int64, input UploadTestcaseInput) (TestcaseSetRecord, []Finding, error) {
	current, err := a.store.GetProblem(ctx, problemID)
	if err != nil {
		return TestcaseSetRecord{}, nil, err
	}
	if err := canWriteProblem(actor, current); err != nil {
		return TestcaseSetRecord{}, nil, err
	}
	if a.archives == nil {
		return TestcaseSetRecord{}, nil, apperror.ServiceUnavailable("object storage unavailable")
	}
	if input.Source == nil || input.Size <= 0 {
		return TestcaseSetRecord{}, nil, apperror.BadRequest(codeZipInvalid, "testcase archive must be a valid zip file")
	}
	if input.Size > MaxTestcaseArchiveBytes {
		return TestcaseSetRecord{}, nil, testcaseUploadTooLarge()
	}
	source := io.NewSectionReader(input.Source, 0, input.Size)
	manifest, findings := ValidateArchive(source, input.Size)
	if HasErrorFindings(findings) {
		return TestcaseSetRecord{}, findings, apperror.Unprocessable("testcase.archive_invalid", "testcase archive is invalid").
			WithDetails(map[string]any{"findings": findings})
	}
	key, err := testcaseArchiveKey(problemID)
	if err != nil {
		return TestcaseSetRecord{}, findings, err
	}
	digest := sha256.New()
	stored, err := a.archives.Put(ctx, storage.Object{
		Key: key, ContentType: "application/zip", Size: input.Size,
		Metadata: map[string]string{"problem-id": fmt.Sprint(problemID)}, Body: io.TeeReader(source, digest),
	})
	if err != nil {
		return TestcaseSetRecord{}, findings, err
	}
	if stored.Size != input.Size {
		a.removeUpload(ctx, key)
		return TestcaseSetRecord{}, findings, apperror.ServiceUnavailable("incomplete testcase archive upload")
	}
	set := TestcaseSetRecord{
		StorageKey: key,
		TestcaseSetResponse: TestcaseSetResponse{
			ProblemID: problemID, SizeBytes: input.Size, CaseCount: int32(len(manifest.Cases)),
			ChecksumSHA256: hex.EncodeToString(digest.Sum(nil)), UploadedByUserID: actor.UserID, IsCurrent: true,
		},
	}
	var created TestcaseSetRecord
	var refresh, committing bool
	err = a.store.WithProblemAuthoringTx(ctx, func(ctx context.Context, tx problemAuthoringTx) error {
		p, err := tx.LockProblemForUpdate(ctx, problemID)
		if err != nil {
			return err
		}
		if err := canWriteProblem(actor, p); err != nil {
			return err
		}
		if err := tx.ClearCurrentTestcaseSet(ctx, problemID); err != nil {
			return err
		}
		created, err = tx.CreateTestcaseSet(ctx, set)
		if err != nil {
			return err
		}
		refresh = isPublicProblem(p)
		if _, err := tx.SetProblemStatus(ctx, problemID, revisionStatus(p.Status)); err != nil {
			return err
		}
		committing = true
		return nil
	})
	if err != nil {
		// After COMMIT is sent its outcome can be unknown. Never delete a
		// package that could already be referenced by a committed attempt.
		if !committing {
			a.removeUpload(ctx, key)
		}
		return TestcaseSetRecord{}, findings, err
	}
	if refresh && a.stats != nil {
		a.stats.Refresh(ctx)
	}
	return created, findings, nil
}

func (a *ProblemAuthoring) removeUpload(ctx context.Context, key string) {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_ = a.archives.Delete(cleanup, key)
}

func applyProblemDefaults(input CreateProblemInput) CreateProblemInput {
	input.Title = strings.TrimSpace(input.Title)
	if input.Difficulty == "" {
		input.Difficulty = DifficultyMedium
	}
	if input.Visibility == "" {
		input.Visibility = VisibilityPrivate
	}
	if input.TimeLimitMS == 0 {
		input.TimeLimitMS = 1000
	}
	if input.MemoryLimitKB == 0 {
		input.MemoryLimitKB = 262144
	}
	if input.Tags == nil {
		input.Tags = []string{}
	}
	return input
}
