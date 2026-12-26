package submission

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"SOJ/internal/judge"
	judgeevents "SOJ/internal/judge/events"
	"SOJ/internal/postgres/db"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// ErrInvalidJudgeResult identifies a permanently invalid result message.
// Callers can dead-letter it without treating a database outage as bad input.
var ErrInvalidJudgeResult = errors.New("invalid judge result")

const (
	attemptQueued int16 = iota
	attemptDispatching
	attemptDispatched
	attemptCompleted
	attemptFailed
	attemptCanceled
)

// Indices match judge_attempts.verdict and test_case_results.verdict.
var verdicts = [...]judge.Verdict{
	1: judge.VerdictAccepted,
	2: judge.VerdictWrongAnswer,
	3: judge.VerdictCompileError,
	4: judge.VerdictRuntimeError,
	5: judge.VerdictTimeLimit,
	6: judge.VerdictMemoryLimit,
	7: judge.VerdictOutputLimit,
}

func verdictStatus(code int16) string {
	if code <= 0 || int(code) >= len(verdicts) {
		return StatusSystemErr
	}
	return string(verdicts[code])
}

func attemptStatus(status, verdict int16) string {
	switch status {
	case attemptQueued:
		return StatusQueued
	case attemptDispatching, attemptDispatched:
		return StatusRunning
	case attemptCompleted:
		return verdictStatus(verdict)
	case attemptCanceled:
		return StatusCanceled
	default:
		return StatusSystemErr
	}
}

// No judge-provided checker output can be displayed here: even a short diff
// can contain both a private test case and its expected answer.
func caseMessage(status string) string {
	switch status {
	case StatusWrongAnswer:
		return "Wrong answer"
	case StatusRuntimeErr:
		return "Runtime error"
	case StatusTimeLimit:
		return "Time limit exceeded"
	case StatusMemoryLimit:
		return "Memory limit exceeded"
	case StatusOutputLimit:
		return "Output limit exceeded"
	default:
		return ""
	}
}

// A duplicate result is acknowledged without touching immutable evidence or
// live scores. A transaction error (including commit failure) is never an ACK.
func (r *SQLRepository) CompleteJudgeAttemptResult(ctx context.Context, input CompleteJudgeAttemptResultInput) (bool, error) {
	id, err := strconv.ParseInt(input.AttemptKey, 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != input.AttemptKey {
		return false, fmt.Errorf("%w: invalid judge attempt ID", ErrInvalidJudgeResult)
	}
	var persisted bool
	err = r.withTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		attempt, err := q.LockJudgeAttemptForResult(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: unknown attempt %d", ErrInvalidJudgeResult, id)
		}
		if err != nil {
			return err
		}
		switch attempt.Status {
		case attemptCompleted, attemptFailed, attemptCanceled:
			return nil
		case attemptQueued, attemptDispatching, attemptDispatched:
			// An ACK can arrive after a result or be lost before a retry.
		default:
			return errors.New("invalid judge attempt state")
		}
		finish, cases, err := prepareJudgeResult(id, attempt.CaseCount, input)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrInvalidJudgeResult, err)
		}
		if len(cases.Indices) != 0 {
			if err := q.InsertJudgeCaseResults(ctx, cases); err != nil {
				return err
			}
		}
		score, err := lockSubmissionScore(ctx, q, attempt)
		if err != nil {
			return err
		}
		if err := q.FinishJudgeAttempt(ctx, finish); err != nil {
			return err
		}
		if score != nil && finish.Status == attemptCompleted {
			if err := q.RecomputeSubmissionScore(ctx, *score); err != nil {
				return err
			}
		}
		persisted = true
		return nil
	})
	return persisted && err == nil, err
}

func prepareJudgeResult(id int64, caseCount int32, input CompleteJudgeAttemptResultInput) (db.FinishJudgeAttemptParams, db.InsertJudgeCaseResultsParams, error) {
	result := input.Result
	finish := db.FinishJudgeAttemptParams{
		ID: id, TraceID: text(truncateText(input.TraceID, 64)),
		LanguageRuntime: text(truncateText(result.Manifest.LanguageRuntime, 128)),
		CompileOutput:   text(truncateCompileOutput(result.CompileOutput)),
	}
	var cases db.InsertJudgeCaseResultsParams
	verdict, err := judgeevents.NormalizeVerdict(result.Verdict)
	if err != nil {
		return finish, cases, errors.New("invalid judge verdict")
	}
	switch verdict {
	case judge.VerdictSystemError:
		finish.Status = attemptFailed
		finish.ErrorMessage = text(truncateText(result.ErrorMessage, 500))
	case judge.VerdictCanceled:
		finish.Status = attemptCanceled
	default:
		code := slices.Index(verdicts[:], verdict)
		if code <= 0 {
			return finish, cases, errors.New("unsupported judge verdict")
		}
		finish.Status = attemptCompleted
		finish.Verdict = pgtype.Int2{Int16: int16(code), Valid: true}
	}
	n := len(result.Cases)
	// Only a complete set of successful cases can award a solve. The core
	// may fail before running any cases (including during compilation).
	if verdict == judge.VerdictAccepted && (caseCount <= 0 || n != int(caseCount)) {
		return finish, cases, errors.New("accepted verdict requires every test case")
	}
	if n == 0 {
		return finish, cases, nil
	}
	if finish.Status != attemptCompleted || verdict == judge.VerdictCompileError || n > int(caseCount) {
		return finish, cases, errors.New("unexpected judge case count")
	}
	cases = db.InsertJudgeCaseResultsParams{
		AttemptID: id, Indices: make([]int32, n), Verdicts: make([]int16, n),
		TimesMs: make([]int32, n), MemoriesKb: make([]int32, n),
	}
	// JudgeCore selects the first failing verdict in test case order.
	// Message array order must not affect that decision.
	firstFailure := 0
	derived := judge.VerdictAccepted
	seen := make(map[int]bool, n)
	for i, item := range result.Cases {
		if item.Index < 1 || item.Index > int(caseCount) || seen[item.Index] {
			return finish, cases, fmt.Errorf("invalid or duplicate case index %d", item.Index)
		}
		seen[item.Index] = true
		v, err := judgeevents.NormalizeVerdict(item.Verdict)
		code := slices.Index(verdicts[:], v)
		if err != nil || code <= 0 || v == judge.VerdictCompileError {
			return finish, cases, fmt.Errorf("invalid verdict for case %d", item.Index)
		}
		if v != judge.VerdictAccepted && (firstFailure == 0 || item.Index < firstFailure) {
			firstFailure, derived = item.Index, v
		}
		if item.TimeMS < 0 || item.TimeMS > math.MaxInt32 || item.MemoryKB < 0 || item.MemoryKB > math.MaxInt32 {
			return finish, cases, fmt.Errorf("invalid resource use for case %d", item.Index)
		}
		cases.Indices[i], cases.Verdicts[i] = int32(item.Index), int16(code)
		cases.TimesMs[i], cases.MemoriesKb[i] = int32(item.TimeMS), int32(item.MemoryKB)
	}
	if derived != verdict {
		return finish, cases, errors.New("verdict does not match test cases")
	}
	return finish, cases, nil
}

func cleanJudgeText(value string) string {
	return strings.ReplaceAll(strings.ToValidUTF8(value, "�"), "\x00", "")
}

func truncateText(value string, limit int) string {
	value = cleanJudgeText(value)
	for i := range value {
		if limit == 0 {
			return value[:i]
		}
		limit--
	}
	return value
}

func truncateCompileOutput(value string) string {
	const maxBytes = 4096
	value = cleanJudgeText(value)
	if len(value) <= maxBytes {
		return value
	}
	n := maxBytes
	for !utf8.RuneStart(value[n]) {
		n--
	}
	return value[:n]
}
