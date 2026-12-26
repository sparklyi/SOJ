package sandbox

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"SOJ/internal/judge"
	"SOJ/internal/language"
)

// interpretedProfile has no compile step: the run command executes the source
// directly. Nothing in the sandbox may require a build.
func interpretedProfile() language.Profile {
	return language.Profile{
		Slug:       "python3",
		Name:       "Python 3",
		Version:    "3.12",
		SourceFile: "main.py",
		Compile:    nil,
		Run:        []string{"python3", "{{source}}"},
		Image:      "soj-runner-python3:test",
	}
}

func TestProcessSandboxSkipsCompilationWithoutACompileCommand(t *testing.T) {
	runner := NewProcessSandbox()
	profile := interpretedProfile()

	workspace, err := runner.Prepare(context.Background(), PrepareRequest{
		Profile: profile,
		Source:  []byte("print('hi')\n"),
		Limits:  Limits{TimeLimit: 0, MemoryKB: 262144},
	})
	if err != nil {
		t.Fatalf("Prepare returned error: %v", err)
	}
	defer func() {
		if err := runner.Cleanup(context.Background(), workspace); err != nil {
			t.Fatalf("Cleanup returned error: %v", err)
		}
	}()

	compiled, err := runner.Compile(context.Background(), workspace, profile)
	if err != nil {
		t.Fatalf("Compile returned error: %v", err)
	}
	if compiled.Verdict != judge.VerdictAccepted {
		t.Fatalf("verdict = %q, want accepted: an interpreted language has nothing to build", compiled.Verdict)
	}
}

func TestDockerSandboxSkipsCompilationWithoutACompileCommand(t *testing.T) {
	client := &recordingDockerClient{runOutput: commandOutput{}}
	runner := NewDockerSandbox(DockerSandboxOptions{Client: client})
	profile := interpretedProfile()

	workspace, err := runner.Prepare(context.Background(), PrepareRequest{
		Profile: profile,
		Source:  []byte("print('hi')\n"),
		Limits:  Limits{TimeLimit: 0, MemoryKB: 262144},
	})
	if err != nil {
		t.Fatalf("Prepare returned error: %v", err)
	}
	defer cleanupDockerWorkspace(t, runner, workspace)

	compiled, err := runner.Compile(context.Background(), workspace, profile)
	if err != nil {
		t.Fatalf("Compile returned error: %v", err)
	}
	if compiled.Verdict != judge.VerdictAccepted {
		t.Fatalf("verdict = %q, want accepted", compiled.Verdict)
	}
	if len(client.runs) != 0 {
		t.Fatalf("container runs = %d, want 0: no compile command means no container", len(client.runs))
	}
}

func TestDockerSandboxPrepareImagesPullsEachImageOnce(t *testing.T) {
	client := &recordingDockerClient{}
	runner := NewDockerSandbox(DockerSandboxOptions{Client: client})

	if err := runner.PrepareImages(context.Background(), []string{"soj-runner-rust:test", "soj-runner-go:test", "soj-runner-rust:test", "  "}); err != nil {
		t.Fatalf("PrepareImages returned error: %v", err)
	}
	want := []string{"soj-runner-go:test", "soj-runner-rust:test"}
	if !slices.Equal(client.pulls, want) {
		t.Fatalf("pulls = %v, want %v", client.pulls, want)
	}
}

func TestDockerSandboxPrepareImagesReportsTheFailingImage(t *testing.T) {
	client := &recordingDockerClient{pullErr: errors.New("registry unreachable")}
	runner := NewDockerSandbox(DockerSandboxOptions{Client: client})

	err := runner.PrepareImages(context.Background(), []string{"soj-runner-java:test"})
	if err == nil {
		t.Fatal("PrepareImages returned nil error")
	}
	if !strings.Contains(err.Error(), "soj-runner-java:test") || !strings.Contains(err.Error(), "registry unreachable") {
		t.Fatalf("error = %v, want the image and the cause", err)
	}
}

func checkExecutionFailure(t *testing.T, ctx context.Context, s Sandbox, profile language.Profile, cause error) {
	t.Helper()
	compiled, err := s.Compile(ctx, Workspace{}, profile)
	if err == nil || (cause != nil && !errors.Is(err, cause)) || compiled != (CompileResult{}) {
		t.Errorf("Compile = %+v, %v; want no verdict and error (cause %v)", compiled, err, cause)
	}
	run, err := s.Run(ctx, Workspace{}, profile, RunRequest{})
	if err == nil || (cause != nil && !errors.Is(err, cause)) || run != (RunResult{}) {
		t.Errorf("Run = %+v, %v; want no verdict and error (cause %v)", run, err, cause)
	}
}

func TestProcessSandboxMissingExecutableHasNoVerdict(t *testing.T) {
	profile := testGoProfile()
	profile.Compile = []string{filepath.Join(t.TempDir(), "missing")}
	profile.Run = profile.Compile
	checkExecutionFailure(t, t.Context(), NewProcessSandbox(), profile, os.ErrNotExist)
}

func TestProcessSandboxProgramExit127IsGenuine(t *testing.T) {
	s := NewProcessSandbox()
	profile := testGoProfile()
	profile.Run = []string{"sh", "-c", "echo failed >&2; exit 127"}
	run, err := s.Run(t.Context(), Workspace{}, profile, RunRequest{})
	if err != nil || run.Verdict != judge.VerdictRuntimeError || run.Stderr != "failed\n" || run.ExitCode == nil || *run.ExitCode != 127 {
		t.Fatalf("Run = %+v, %v; want RE with stderr and exit code 127", run, err)
	}
}

func TestCallerDeadlineIsNotASandboxLimit(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 0)
	defer cancel()
	profile := testGoProfile()
	profile.Compile, profile.Run = []string{"true"}, []string{"true"}
	checkExecutionFailure(t, ctx, NewProcessSandbox(), profile, context.DeadlineExceeded)
	s := NewDockerSandbox(DockerSandboxOptions{Client: &recordingDockerClient{runErr: context.DeadlineExceeded}})
	checkExecutionFailure(t, ctx, s, profile, context.DeadlineExceeded)
}

func TestProcessSandboxBoundsDiagnosticsAcrossStreams(t *testing.T) {
	s := NewProcessSandbox()
	profile := testGoProfile()
	profile.Compile = []string{"sh", "-c", "printf abcdef; printf 123456 >&2; exit 1"}
	workspace := Workspace{Limits: Limits{OutputLimitBytes: 8}}
	compiled, err := s.Compile(t.Context(), workspace, profile)
	if err != nil || compiled.Verdict != judge.VerdictCompileError || compiled.ErrorMessage != "compile output limit exceeded" || len(compiled.Output) != 8 {
		t.Fatalf("Compile = %+v, %v; want CE with eight diagnostic bytes", compiled, err)
	}
}
