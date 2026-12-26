package submission

import (
	"errors"
	"strconv"
	"testing"

	"SOJ/internal/judge"
)

func TestInconsistentCaseEvidenceCannotAwardSolve(t *testing.T) {
	f := newOutcomeFixture(t)
	ctx := t.Context()
	contest := f.contest(t)
	s := f.submit(t, &contest)
	attempt := strconv.FormatInt(s.LatestAttemptID, 10)
	ac := judge.CaseResult{Index: 1, Verdict: judge.VerdictAccepted}
	wa := judge.CaseResult{Index: 2, Verdict: judge.VerdictWrongAnswer}
	tle := judge.CaseResult{Index: 3, Verdict: judge.VerdictTimeLimitExceeded}
	for _, tc := range []struct {
		name    string
		verdict judge.Verdict
		cases   []judge.CaseResult
	}{
		{"accepted without cases", judge.VerdictAccepted, nil},
		{"accepted partial coverage", judge.VerdictAccepted, []judge.CaseResult{ac}},
		{"accepted includes failure", judge.VerdictAccepted, []judge.CaseResult{ac, wa, tle}},
		{"accepted duplicate count", judge.VerdictAccepted, []judge.CaseResult{ac, ac, ac}},
		{"failure but every case passed", judge.VerdictWrongAnswer, acceptedFixtureResult().Cases},
		{"failure differs from first failed case", judge.VerdictTimeLimit, []judge.CaseResult{tle, ac, wa}},
		{"failure before compilation with cases", judge.VerdictCompileError, []judge.CaseResult{ac}},
		{"invalid aggregate", judge.Verdict("unknown"), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ok, err := f.repo.CompleteJudgeAttemptResult(ctx, CompleteJudgeAttemptResultInput{
				AttemptKey: attempt, Result: judge.Result{Verdict: tc.verdict, Cases: tc.cases},
			})
			if ok || !errors.Is(err, ErrInvalidJudgeResult) {
				t.Fatalf("persisted=%v, err=%v", ok, err)
			}
			f.score(t, contest, 0, 0)
			if f.id(t, "SELECT count(*) FROM test_case_results") != 0 ||
				f.id(t, "SELECT count(*) FROM judge_attempts WHERE finished_at IS NULL AND verdict IS NULL") != 1 {
				t.Fatal("invalid result changed the attempt or case evidence")
			}
		})
	}
	// Order on the wire does not change the core's first-failure rule.
	f.finish(t, s.LatestAttemptID, judge.Result{Verdict: judge.VerdictWrongAnswer, Cases: []judge.CaseResult{tle, ac, wa}}, true)
	f.score(t, contest, 0, 0)
	if _, err := f.repo.CompleteJudgeAttemptResult(ctx, CompleteJudgeAttemptResultInput{AttemptKey: "99999"}); !errors.Is(err, ErrInvalidJudgeResult) {
		t.Fatalf("unrecognized attempt should go to DLQ: %v", err)
	}
}

func TestNonAcceptedVerdictsMayHaveNoCases(t *testing.T) {
	for _, v := range []judge.Verdict{
		judge.VerdictWrongAnswer, judge.VerdictCompileError, judge.VerdictRuntimeError,
		judge.VerdictTimeLimitExceeded, judge.VerdictMemoryLimitExceeded, judge.VerdictOutputLimit,
		judge.VerdictSystemError, judge.VerdictCanceled,
	} {
		row, cases, err := prepareJudgeResult(1, 3, CompleteJudgeAttemptResultInput{Result: judge.Result{Verdict: v}})
		if err != nil || len(cases.Indices) != 0 || attemptStatus(row.Status, row.Verdict.Int16) != dbStatus(v) {
			t.Errorf("verdict %s with no case rows: status=%d, err=%v", v, row.Status, err)
		}
	}
}
