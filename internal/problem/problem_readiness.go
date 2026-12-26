package problem

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"SOJ/internal/apperror"
)

type testcaseSetStore interface {
	GetCurrentTestcaseSet(context.Context, int64) (TestcaseSetRecord, error)
}

type problemReadiness struct {
	set      *TestcaseSetRecord
	blockers []ProblemAuthoringBlocker
}

// Readiness describes the current database state. Object verification is
// deliberately separate so the review transaction never waits on storage.
func loadReadiness(ctx context.Context, store testcaseSetStore, p ProblemRecord) (problemReadiness, error) {
	state := problemReadiness{blockers: []ProblemAuthoringBlocker{}}
	if p.Statement == nil || strings.TrimSpace(p.Statement.Content) == "" {
		state.blockers = append(state.blockers, ProblemAuthoringBlocker{
			Code: "problem.statement_required", Message: "a statement is required before review", Step: AuthoringStepStatement,
		})
	} else if err := validateStatement(p.Statement.CreateStatementInput); err != nil {
		issue, ok := apperror.From(err)
		if !ok {
			return problemReadiness{}, err
		}
		state.blockers = append(state.blockers, ProblemAuthoringBlocker{Code: issue.Code, Message: issue.Message, Step: AuthoringStepStatement})
	}
	if p.TimeLimitMS <= 0 || p.MemoryLimitKB <= 0 {
		state.blockers = append(state.blockers, ProblemAuthoringBlocker{
			Code: "problem.limits_invalid", Message: "time and memory limits must be positive", Step: AuthoringStepCreate,
		})
	}
	if p.CurrentTestcaseSetID == 0 {
		state.blockers = append(state.blockers, ProblemAuthoringBlocker{
			Code: "problem.testcase_required", Message: "a current testcase set is required before review", Step: AuthoringStepTestcase,
		})
		return state, nil
	}
	set, err := store.GetCurrentTestcaseSet(ctx, p.ID)
	if err != nil {
		return problemReadiness{}, err
	}
	if set.ID != p.CurrentTestcaseSetID || set.ProblemID != p.ID || !set.IsCurrent {
		return problemReadiness{}, apperror.Conflict("problem.testcase_changed", "current testcase set changed")
	}
	if !validSetMetadata(set) {
		state.blockers = append(state.blockers, ProblemAuthoringBlocker{
			Code: "problem.testcase_invalid", Message: "current testcase set metadata is invalid", Step: AuthoringStepTestcase,
		})
		return state, nil
	}
	state.set = &set
	return state, nil
}

func validSetMetadata(set TestcaseSetRecord) bool {
	if set.ID <= 0 || set.ProblemID <= 0 || set.UploadedByUserID <= 0 || set.CaseCount <= 0 ||
		set.CaseCount > MaxTestcaseCount || set.SizeBytes <= 0 || set.SizeBytes > MaxTestcaseArchiveBytes ||
		strings.TrimSpace(set.StorageKey) == "" || !validText(set.StorageKey, 255) ||
		len(set.ChecksumSHA256) != sha256.Size*2 || set.ChecksumSHA256 != strings.ToLower(set.ChecksumSHA256) {
		return false
	}
	_, err := hex.DecodeString(set.ChecksumSHA256)
	return err == nil
}

func requireReady(ctx context.Context, store testcaseSetStore, p ProblemRecord) (TestcaseSetRecord, error) {
	state, err := loadReadiness(ctx, store, p)
	if err != nil {
		return TestcaseSetRecord{}, err
	}
	if len(state.blockers) > 0 {
		issue := state.blockers[0]
		return TestcaseSetRecord{}, apperror.Unprocessable(issue.Code, issue.Message)
	}
	return *state.set, nil
}
