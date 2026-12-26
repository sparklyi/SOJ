package events

import (
	"fmt"
	"slices"
	"time"

	"SOJ/internal/judge"
)

const (
	RequestEventType = "judge.request.v2"
	ResultEventType  = "judge.result.v1"
)

type TestcaseSetRef struct {
	ID             int64  `json:"id"`
	ChecksumSHA256 string `json:"checksum_sha256"`
	StorageKey     string `json:"storage_key"`
	CaseCount      int32  `json:"case_count"`
	TimeLimitMS    int64  `json:"time_limit_ms,omitempty"`
	MemoryKB       int64  `json:"memory_kb,omitempty"`
}

type TraceContext struct {
	Traceparent string `json:"traceparent,omitempty"`
	Tracestate  string `json:"tracestate,omitempty"`
}

func (c TraceContext) Empty() bool {
	return c.Traceparent == "" && c.Tracestate == ""
}

// RequestEvent carries the source only on the private agent stream. The
// worker reads it from submissions when dispatching a pinned judge attempt.
type RequestEvent struct {
	ProtocolVersion string         `json:"protocol_version"`
	EventID         string         `json:"event_id"`
	AttemptID       string         `json:"attempt_id"`
	TraceID         string         `json:"trace_id"`
	TraceContext    TraceContext   `json:"trace_context,omitempty,omitzero"`
	SubmissionID    int64          `json:"submission_id"`
	LanguageSlug    string         `json:"language_slug"`
	SourceCode      string         `json:"source_code"`
	TestcaseSet     TestcaseSetRef `json:"testcase_set"`
	TimeoutMS       int64          `json:"timeout_ms"`
	MemoryKB        int64          `json:"memory_kb"`
	CreatedAt       time.Time      `json:"created_at"`
}

func (e RequestEvent) Validate() error {
	switch {
	case e.ProtocolVersion != "" && e.ProtocolVersion != RequestEventType:
		return fmt.Errorf("protocol_version must be %s", RequestEventType)
	case e.EventID == "":
		return fmt.Errorf("event_id is required")
	case e.AttemptID == "":
		return fmt.Errorf("attempt_id is required")
	case e.TraceID == "":
		return fmt.Errorf("trace_id is required")
	case e.SubmissionID <= 0:
		return fmt.Errorf("submission_id must be positive")
	case e.LanguageSlug == "":
		return fmt.Errorf("language_slug is required")
	case e.SourceCode == "":
		return fmt.Errorf("source_code is required")
	case e.TestcaseSet.ID <= 0:
		return fmt.Errorf("testcase_set.id must be positive")
	case e.TestcaseSet.ChecksumSHA256 == "":
		return fmt.Errorf("testcase_set.checksum_sha256 is required")
	case e.TestcaseSet.StorageKey == "":
		return fmt.Errorf("testcase_set.storage_key is required")
	case e.TestcaseSet.CaseCount <= 0:
		return fmt.Errorf("testcase_set.case_count must be positive")
	}
	return nil
}

type ResultEvent struct {
	ProtocolVersion string        `json:"protocol_version"`
	EventID         string        `json:"event_id"`
	RequestEventID  string        `json:"request_event_id"`
	AttemptID       string        `json:"attempt_id"`
	TraceID         string        `json:"trace_id"`
	TraceContext    TraceContext  `json:"trace_context,omitempty,omitzero"`
	Status          judge.Verdict `json:"status"`
	Result          judge.Result  `json:"result"`
	JudgedAt        time.Time     `json:"judged_at"`
}

func (e ResultEvent) Validate() error {
	if e.ProtocolVersion != "" && e.ProtocolVersion != ResultEventType {
		return fmt.Errorf("protocol_version must be %s", ResultEventType)
	}
	if err := validateResponseIdentity(e.EventID, e.RequestEventID, e.AttemptID, e.TraceID); err != nil {
		return err
	}
	if _, err := NormalizeVerdict(e.Status); err != nil {
		return fmt.Errorf("status: %w", err)
	}
	return nil
}

func validateResponseIdentity(eventID, requestEventID, attemptID, traceID string) error {
	if eventID == "" {
		return fmt.Errorf("event_id is required")
	}
	if requestEventID == "" {
		return fmt.Errorf("request_event_id is required")
	}
	if attemptID == "" {
		return fmt.Errorf("attempt_id is required")
	}
	if traceID == "" {
		return fmt.Errorf("trace_id is required")
	}
	return nil
}

func NormalizeVerdict(verdict judge.Verdict) (judge.Verdict, error) {
	switch verdict {
	case judge.VerdictAccepted,
		judge.VerdictWrongAnswer,
		judge.VerdictCompileError,
		judge.VerdictRuntimeError,
		judge.VerdictTimeLimit,
		judge.VerdictMemoryLimit,
		judge.VerdictOutputLimit,
		judge.VerdictSystemError,
		judge.VerdictCanceled:
		return verdict, nil
	case judge.VerdictTimeLimitExceeded:
		return judge.VerdictTimeLimit, nil
	case judge.VerdictMemoryLimitExceeded:
		return judge.VerdictMemoryLimit, nil
	default:
		return "", fmt.Errorf("unknown verdict %q", verdict)
	}
}

func NormalizeResult(result judge.Result) (judge.Result, error) {
	verdict, err := NormalizeVerdict(result.Verdict)
	if err != nil {
		return judge.Result{}, err
	}
	result.Verdict = verdict
	// Cases shares its backing array with the caller; normalize a copy so the
	// input keeps its original verdicts even when a later case fails.
	if result.Cases != nil {
		result.Cases = slices.Clone(result.Cases)
	}
	for i := range result.Cases {
		caseVerdict, err := NormalizeVerdict(result.Cases[i].Verdict)
		if err != nil {
			return judge.Result{}, fmt.Errorf("case %d: %w", result.Cases[i].Index, err)
		}
		result.Cases[i].Verdict = caseVerdict
	}
	return result, nil
}
