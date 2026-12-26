package problem

import (
	"bytes"
	"context"
	"io"

	"SOJ/internal/auth"
)

type problemCheckStore interface {
	GetProblem(context.Context, int64) (ProblemRecord, error)
	testcaseSetStore
}

// ProblemCheckService returns a diagnostic snapshot and has no write port.
type ProblemCheckService struct {
	store    problemCheckStore
	archives testcaseArchiveReader
}

func NewProblemCheckService(store problemCheckStore, archives testcaseArchiveReader) *ProblemCheckService {
	if store == nil {
		panic("problem check store is required")
	}
	return &ProblemCheckService{store: store, archives: archives}
}

func (s *ProblemCheckService) RunProblemCheck(ctx context.Context, actor auth.Actor, problemID int64) (ProblemCheckResult, error) {
	p, err := s.store.GetProblem(ctx, problemID)
	if err != nil {
		return ProblemCheckResult{}, err
	}
	if err := canWriteProblem(actor, p); err != nil {
		return ProblemCheckResult{}, err
	}
	state, err := loadReadiness(ctx, s.store, p)
	if err != nil {
		return ProblemCheckResult{}, err
	}
	result := ProblemCheckResult{ProblemID: problemID, TestcaseSetID: p.CurrentTestcaseSetID, Findings: []Finding{}}
	for _, blocker := range state.blockers {
		result.Findings = append(result.Findings, errorFinding(blocker.Code, "", blocker.Message))
	}
	if state.set != nil {
		archive := verifyStoredArchive(ctx, s.archives, *state.set, ArchiveOptions{})
		result.Findings = append(result.Findings, archive.findings...)
		result.Summary.StorageReadable = archive.storageReadable
		result.Summary.ZipReadable = archive.zipReadable
		result.Summary.CaseCount = len(archive.testcases)
	}
	result.Summary.FindingCount = len(result.Findings)
	for _, finding := range result.Findings {
		switch finding.Severity {
		case ProblemCheckSeverityError:
			result.Summary.ErrorCount++
		case ProblemCheckSeverityWarning:
			result.Summary.WarningCount++
		case ProblemCheckSeverityInfo:
			result.Summary.InfoCount++
		}
	}
	result.Summary.Valid = result.Summary.ErrorCount == 0
	return result, nil
}

type storedArchive struct {
	archiveParseResult
	storageReadable bool
	zipReadable     bool
}

// Use identical byte, digest, ZIP and case-count checks for preflight,
// publication and the judge-facing reader. Never expose object keys in findings.
func verifyStoredArchive(ctx context.Context, archives testcaseArchiveReader, set TestcaseSetRecord, options ArchiveOptions) storedArchive {
	var result storedArchive
	fail := func(code, message string) storedArchive {
		result.findings = []Finding{errorFinding(code, "", message)}
		return result
	}
	if archives == nil {
		return fail("testcase.storage_unreadable", "testcase object storage is unavailable")
	}
	body, info, err := archives.Get(ctx, set.StorageKey)
	if err != nil {
		return fail("testcase.storage_unreadable", "testcase archive cannot be read from storage")
	}
	defer func() { _ = body.Close() }()
	if info.Size > MaxTestcaseArchiveBytes {
		result.storageReadable = true
		return fail(codeArchiveTooLarge, "testcase archive is too large")
	}
	// Even when storage omits the content length, a single extra byte
	// suffices to detect a larger replacement without downloading the rest.
	limit := min(set.SizeBytes, int64(MaxTestcaseArchiveBytes))
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return fail("testcase.storage_unreadable", "testcase archive cannot be read from storage")
	}
	result.storageReadable = true
	if len(data) > MaxTestcaseArchiveBytes {
		return fail(codeArchiveTooLarge, "testcase archive is too large")
	}
	if int64(len(data)) != set.SizeBytes || info.Size > 0 && info.Size != set.SizeBytes {
		return fail(codeArchiveCorrupted, "testcase archive size does not match")
	}
	options.ExpectedSHA256 = set.ChecksumSHA256
	result.archiveParseResult = parseArchive(bytes.NewReader(data), int64(len(data)), options)
	for _, finding := range result.findings {
		if finding.Code == codeZipInvalid || finding.Code == codeArchiveCorrupted {
			return result
		}
	}
	result.zipReadable = true
	if int32(len(result.testcases)) != set.CaseCount {
		result.findings = append(result.findings, errorFinding(codeCaseCountMismatch, "", "case count does not match the stored testcase set"))
	}
	return result
}
