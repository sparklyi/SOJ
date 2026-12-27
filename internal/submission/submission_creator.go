package submission

import (
	"bytes"
	"context"
	"unicode/utf8"

	"SOJ/internal/apperror"
	"SOJ/internal/auth"
)

const maxSubmissionSourceBytes = 1 << 20

type submissionCreationStore interface {
	CreateSubmissionWithAttempt(context.Context, int64, CreateSubmissionInput) (SubmissionRecord, error)
}

type statsRefresher interface {
	Refresh(context.Context)
}

// SubmissionCreator validates the request. The store must check mutable
// admission rules and snapshot the judging inputs in the write transaction.
type SubmissionCreator struct {
	store submissionCreationStore
	stats statsRefresher
}

type SubmissionCreatorOptions struct {
	Store submissionCreationStore
	Stats statsRefresher
}

func NewSubmissionCreator(options SubmissionCreatorOptions) *SubmissionCreator {
	return &SubmissionCreator{store: options.Store, stats: options.Stats}
}

func (s *SubmissionCreator) CreateSubmission(ctx context.Context, actor auth.Actor, input CreateSubmissionInput) (CreateSubmissionOutput, error) {
	if !actor.Authenticated() {
		return CreateSubmissionOutput{}, apperror.Unauthorized("auth_required", "authentication required")
	}
	if input.ProblemID <= 0 || input.LanguageID <= 0 || (input.ContestID != nil && *input.ContestID <= 0) {
		return CreateSubmissionOutput{}, apperror.BadRequest("submission.invalid_id", "submission IDs must be positive")
	}
	if len(input.Source) == 0 {
		return CreateSubmissionOutput{}, apperror.BadRequest("source_required", "source is required")
	}
	if len(input.Source) > maxSubmissionSourceBytes {
		return CreateSubmissionOutput{}, apperror.Unprocessable("submission.source_too_large", "source exceeds 1 MiB")
	}
	if !utf8.Valid(input.Source) || bytes.IndexByte(input.Source, 0) >= 0 {
		return CreateSubmissionOutput{}, apperror.BadRequest("invalid_source", "source must be UTF-8 text without NUL")
	}
	submission, err := s.store.CreateSubmissionWithAttempt(ctx, actor.UserID, input)
	if err != nil {
		return CreateSubmissionOutput{}, err
	}
	if s.stats != nil {
		s.stats.Refresh(ctx)
	}
	return CreateSubmissionOutput{Submission: submission}, nil
}
