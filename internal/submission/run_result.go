package submission

import (
	"math"
	"strings"
	"time"

	"SOJ/internal/judge"
)

const (
	// Match the sandbox's shared stdout/stderr budget even for other executors.
	runOutputMaxBytes = 1 << 20
	runErrorMaxBytes  = 500
)

func runWithResult(run RunRecord, result judge.Result) RunRecord {
	finished := time.Now().UTC()
	run.Status = dbStatus(result.Verdict)
	run.Stdout = runText(result.Stdout, runOutputMaxBytes)
	run.Stderr = runText(result.Stderr, runOutputMaxBytes-len(run.Stdout))
	if len(result.Stdout)+len(result.Stderr) > runOutputMaxBytes && run.Status == StatusAccepted {
		run.Status = StatusOutputLimit
	}
	run.CompileOutput = truncateCompileOutput(result.CompileOutput)
	if message := runText(result.ErrorMessage, runErrorMaxBytes); message != "" {
		run.ErrorMessage = &message
	}
	if result.TimeMS > 0 && result.TimeMS <= math.MaxInt32 {
		run.TimeMS = new(int32(result.TimeMS))
	}
	if result.MemoryKB > 0 && result.MemoryKB <= math.MaxInt32 {
		run.MemoryKB = new(int32(result.MemoryKB))
	}
	run.FinishedAt = &finished
	run.UpdatedAt = finished
	return run
}

func runText(value string, limit int) string {
	if len(value) > limit {
		value = value[:limit]
	}
	return strings.ToValidUTF8(value, "")
}
