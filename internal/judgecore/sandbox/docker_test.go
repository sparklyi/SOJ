package sandbox

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"SOJ/internal/judge"
)

func TestDockerSandboxCompileUsesSecureContainerSpec(t *testing.T) {
	client := &recordingDockerClient{runOutput: commandOutput{}}
	s := NewDockerSandbox(DockerSandboxOptions{
		Client:  client,
		Runtime: "runsc",
	})
	workspace, err := s.Prepare(context.Background(), PrepareRequest{
		Profile: testGoProfile(),
		Source:  []byte("package main\nfunc main() {}\n"),
		Limits:  Limits{TimeLimit: time.Second, MemoryKB: 262144, OutputLimitBytes: 1024},
	})
	if err != nil {
		t.Fatalf("Prepare returned error: %v", err)
	}
	cleanupDockerWorkspace(t, s, workspace)

	compiled, err := s.Compile(context.Background(), workspace, testGoProfile())
	if err != nil {
		t.Fatalf("Compile returned error: %v", err)
	}
	if compiled.Verdict != judge.VerdictAccepted {
		t.Fatalf("compile verdict = %q", compiled.Verdict)
	}
	if len(client.runs) != 1 {
		t.Fatalf("runs = %d, want 1", len(client.runs))
	}
	spec := client.runs[0]
	if spec.Runtime != "runsc" || spec.Image != "soj-runner-go:test" {
		t.Fatalf("runtime/image = %q/%q", spec.Runtime, spec.Image)
	}
	if !spec.NetworkDisabled || !spec.ReadOnlyRootFS || !spec.CapDropAll || !contains(spec.SecurityOpt, "no-new-privileges") {
		t.Fatalf("insecure container spec = %+v", spec)
	}
	if spec.User == "" || spec.PidsLimit == 0 || spec.MemoryBytes == 0 || spec.OutputLimitBytes != 1024 {
		t.Fatalf("resource spec = %+v", spec)
	}
	if len(spec.Mounts) != 1 || spec.Mounts[0].ContainerPath != "/workspace" || spec.Mounts[0].Mode != "rw" {
		t.Fatalf("mounts = %+v", spec.Mounts)
	}
	if containsPrefix(spec.Env, "SOJ_DATABASE_DSN=") || containsPrefix(spec.Env, "SOJ_REDIS_ADDR=") || containsPrefix(spec.Env, "SOJ_STORAGE_SECRET_KEY=") {
		t.Fatalf("runner env leaked business credentials: %+v", spec.Env)
	}
}

func TestDockerSandboxRunMapsVerdicts(t *testing.T) {
	cases := []struct {
		name    string
		output  commandOutput
		err     error
		want    judge.Verdict
		message string
	}{
		{name: "accepted", output: commandOutput{stdout: "3\n"}, want: judge.VerdictAccepted},
		{name: "runtime error", output: commandOutput{stderr: "panic", exitCode: int32Ptr(2)}, err: errors.New("exit status 2"), want: judge.VerdictRuntimeError, message: "panic"},
		{name: "time limit", err: context.DeadlineExceeded, want: judge.VerdictTimeLimit, message: "time limit exceeded"},
		{name: "output limit", err: errOutputLimit, want: judge.VerdictOutputLimit, message: "output limit exceeded"},
		{name: "memory limit", output: commandOutput{stderr: "killed", exitCode: int32Ptr(137)}, err: errors.New("exit status 137"), want: judge.VerdictMemoryLimit},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := &recordingDockerClient{runOutput: tc.output, runErr: tc.err}
			s := NewDockerSandbox(DockerSandboxOptions{Client: client})
			workspace, err := s.Prepare(context.Background(), PrepareRequest{Profile: testGoProfile(), Source: []byte("package main\nfunc main() {}\n")})
			if err != nil {
				t.Fatalf("Prepare returned error: %v", err)
			}
			cleanupDockerWorkspace(t, s, workspace)
			result, err := s.Run(context.Background(), workspace, testGoProfile(), RunRequest{Stdin: "1 2\n", Limits: Limits{TimeLimit: time.Second}})
			if err != nil {
				t.Fatalf("Run returned error: %v", err)
			}
			if result.Verdict != tc.want {
				t.Fatalf("verdict = %q, want %q", result.Verdict, tc.want)
			}
			if tc.message != "" && !strings.Contains(result.ErrorMessage, tc.message) {
				t.Fatalf("error message = %q, want %q", result.ErrorMessage, tc.message)
			}
		})
	}
}

func TestDockerSandboxObserverRecordsPhaseDuration(t *testing.T) {
	client := &recordingDockerClient{runOutput: commandOutput{stdout: "3\n"}}
	observer := &recordingSandboxObserver{}
	s := NewDockerSandbox(DockerSandboxOptions{Client: client, Observer: observer})
	workspace, err := s.Prepare(context.Background(), PrepareRequest{Profile: testGoProfile(), Source: []byte("package main\nfunc main() {}\n")})
	if err != nil {
		t.Fatalf("Prepare returned error: %v", err)
	}
	cleanupDockerWorkspace(t, s, workspace)

	if _, err := s.Run(context.Background(), workspace, testGoProfile(), RunRequest{Stdin: "1 2\n", Limits: Limits{TimeLimit: time.Second}}); err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if len(observer.phases) != 1 || observer.phases[0].backend != BackendDocker || observer.phases[0].phase != "run" || observer.phases[0].result != "success" {
		t.Fatalf("observer phases = %+v", observer.phases)
	}
}

func TestDockerSandboxObserverRecordsContainerCleanupFailure(t *testing.T) {
	client := &recordingDockerClient{runOutput: commandOutput{stdout: "3\n"}, removeErr: errors.New("remove failed")}
	observer := &recordingSandboxObserver{}
	s := NewDockerSandbox(DockerSandboxOptions{Client: client, Observer: observer})
	workspace, err := s.Prepare(context.Background(), PrepareRequest{Profile: testGoProfile(), Source: []byte("package main\nfunc main() {}\n")})
	if err != nil {
		t.Fatalf("Prepare returned error: %v", err)
	}
	cleanupDockerWorkspace(t, s, workspace)

	if _, err := s.Run(context.Background(), workspace, testGoProfile(), RunRequest{Limits: Limits{TimeLimit: time.Second}}); err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if observer.cleanupFailures != 1 {
		t.Fatalf("cleanup failures = %d, want 1", observer.cleanupFailures)
	}
}

func TestDockerSandboxContainerCleanupUsesDeadline(t *testing.T) {
	cleanupTimeout := 25 * time.Millisecond
	client := &recordingDockerClient{runOutput: commandOutput{stdout: "3\n"}, waitForRemoveDeadline: true}
	observer := &recordingSandboxObserver{}
	s := NewDockerSandbox(DockerSandboxOptions{
		Client:         client,
		CleanupTimeout: cleanupTimeout,
		Observer:       observer,
	})
	workspace, err := s.Prepare(context.Background(), PrepareRequest{Profile: testGoProfile(), Source: []byte("package main\nfunc main() {}\n")})
	if err != nil {
		t.Fatalf("Prepare returned error: %v", err)
	}
	cleanupDockerWorkspace(t, s, workspace)

	started := time.Now()
	if _, err := s.Run(context.Background(), workspace, testGoProfile(), RunRequest{Limits: Limits{TimeLimit: time.Second}}); err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	elapsed := time.Since(started)

	if !client.removeSawDeadline {
		t.Fatal("RemoveContainer context did not have a deadline")
	}
	if elapsed < cleanupTimeout/2 {
		t.Fatalf("Run returned after %v, want cleanup to wait for its %v deadline", elapsed, cleanupTimeout)
	}
	if elapsed > time.Second {
		t.Fatalf("Run returned after %v, cleanup deadline was not enforced", elapsed)
	}
	if observer.cleanupFailures != 1 || observer.cleanupTimeouts != 1 {
		t.Fatalf("cleanup metrics = failures:%d timeouts:%d, want 1 each", observer.cleanupFailures, observer.cleanupTimeouts)
	}
	if len(observer.cleanupTimeoutResources) != 1 || observer.cleanupTimeoutResources[0] != cleanupResourceContainer {
		t.Fatalf("cleanup timeout resources = %v, want %q", observer.cleanupTimeoutResources, cleanupResourceContainer)
	}
}

func TestDockerSandboxWorkspaceCleanupRecordsTimeout(t *testing.T) {
	observer := &recordingSandboxObserver{}
	var logs bytes.Buffer
	s := NewDockerSandbox(DockerSandboxOptions{
		Observer: observer,
		Logger:   slog.New(slog.NewJSONHandler(&logs, nil)),
	})
	ctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	<-ctx.Done()

	err := s.Cleanup(ctx, Workspace{Dir: t.TempDir()})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Cleanup error = %v, want context deadline exceeded", err)
	}
	if observer.cleanupFailures != 1 || observer.cleanupTimeouts != 1 {
		t.Fatalf("cleanup metrics = failures:%d timeouts:%d, want 1 each", observer.cleanupFailures, observer.cleanupTimeouts)
	}
	if len(observer.cleanupTimeoutResources) != 1 || observer.cleanupTimeoutResources[0] != cleanupResourceWorkspace {
		t.Fatalf("cleanup timeout resources = %v, want %q", observer.cleanupTimeoutResources, cleanupResourceWorkspace)
	}
	if !strings.Contains(logs.String(), `"resource":"workspace"`) || !strings.Contains(logs.String(), `"timeout":true`) {
		t.Fatalf("cleanup log = %q, want workspace timeout fields", logs.String())
	}
}

func TestDockerSandboxCompileMapsCompileError(t *testing.T) {
	client := &recordingDockerClient{runOutput: commandOutput{stderr: "syntax error", exitCode: int32Ptr(1)}, runErr: errors.New("exit status 1")}
	s := NewDockerSandbox(DockerSandboxOptions{Client: client})
	workspace, err := s.Prepare(context.Background(), PrepareRequest{Profile: testCpp17Profile(), Source: []byte("bad")})
	if err != nil {
		t.Fatalf("Prepare returned error: %v", err)
	}
	cleanupDockerWorkspace(t, s, workspace)

	compiled, err := s.Compile(context.Background(), workspace, testCpp17Profile())
	if err != nil {
		t.Fatalf("Compile returned error: %v", err)
	}
	if compiled.Verdict != judge.VerdictCompileError || !strings.Contains(compiled.ErrorMessage, "syntax error") {
		t.Fatalf("compile result = %+v", compiled)
	}
}

func TestDockerSandboxProbeReportsRunscReadiness(t *testing.T) {
	client := &recordingDockerClient{runtimeAvailable: true}
	s := NewDockerSandbox(DockerSandboxOptions{Client: client, ProbeImage: "soj-runner-go:test", Runtime: "runsc"})
	capabilities, err := s.Probe(context.Background())
	if err != nil {
		t.Fatalf("Probe returned error: %v", err)
	}
	if !capabilities.ProductionReady || capabilities.Runtime != "runsc" {
		t.Fatalf("capabilities = %+v", capabilities)
	}
	if len(client.runs) != 1 {
		t.Fatalf("probe runs = %d, want 1", len(client.runs))
	}
	probe := client.runs[0]
	if probe.Runtime != "runsc" || !probe.NetworkDisabled || !probe.ReadOnlyRootFS || probe.User == "" || !probe.CapDropAll {
		t.Fatalf("probe spec is not production-shaped: %+v", probe)
	}

	client.runtimeAvailable = false
	client.runs = nil
	capabilities, err = s.Probe(context.Background())
	if err != nil {
		t.Fatalf("Probe returned error: %v", err)
	}
	if capabilities.ProductionReady || !strings.Contains(capabilities.UnsafeReason, "runsc") {
		t.Fatalf("capabilities = %+v, want unsafe runsc reason", capabilities)
	}
}

func TestDockerRunArgsKeepsStdinOpenWhenProvided(t *testing.T) {
	args := dockerRunArgs(DockerRunSpec{
		Name:    "soj-run",
		Image:   "soj-runner-go:test",
		Stdin:   "1 1\n",
		Command: []string{"/workspace/main"},
	}, "cid")
	if !contains(args, "--interactive") {
		t.Fatalf("docker run args = %v, want --interactive for stdin", args)
	}
}

func cleanupDockerWorkspace(t *testing.T, s *DockerSandbox, workspace Workspace) {
	t.Helper()
	t.Cleanup(func() {
		if err := s.Cleanup(context.Background(), workspace); err != nil {
			t.Errorf("Cleanup returned error: %v", err)
		}
	})
}

type recordingDockerClient struct {
	pulls                 []string
	pullErr               error
	runs                  []DockerRunSpec
	runOutput             commandOutput
	runErr                error
	removeErr             error
	removeSawDeadline     bool
	waitForRemoveDeadline bool
	runtimeAvailable      bool
}

func (c *recordingDockerClient) Pull(ctx context.Context, image string) error {
	c.pulls = append(c.pulls, image)
	return c.pullErr
}

func (c *recordingDockerClient) Run(ctx context.Context, spec DockerRunSpec) (commandOutput, error) {
	c.runs = append(c.runs, spec)
	return c.runOutput, c.runErr
}

func (c *recordingDockerClient) RemoveContainer(ctx context.Context, name string) error {
	if _, ok := ctx.Deadline(); ok {
		c.removeSawDeadline = true
	} else if c.waitForRemoveDeadline {
		return c.removeErr
	}
	if c.waitForRemoveDeadline {
		<-ctx.Done()
		return ctx.Err()
	}
	return c.removeErr
}

func (c *recordingDockerClient) RuntimeAvailable(ctx context.Context, runtime string) (bool, error) {
	return c.runtimeAvailable, nil
}

func contains(items []string, want string) bool {
	for _, item := range items {
		if item == want {
			return true
		}
	}
	return false
}

func containsPrefix(items []string, prefix string) bool {
	for _, item := range items {
		if strings.HasPrefix(item, prefix) {
			return true
		}
	}
	return false
}

func int32Ptr(value int32) *int32 {
	return &value
}

type recordingSandboxObserver struct {
	backendErrors           int
	phases                  []recordedSandboxPhase
	cleanupFailures         int
	cleanupTimeouts         int
	cleanupFailureResources []string
	cleanupTimeoutResources []string
}

type recordedSandboxPhase struct {
	backend string
	phase   string
	result  string
}

func (o *recordingSandboxObserver) ObserveSandboxPhase(backend, phase, result string, duration time.Duration) {
	o.phases = append(o.phases, recordedSandboxPhase{backend: backend, phase: phase, result: result})
}

func (o *recordingSandboxObserver) RecordSandboxBackendError(backend, phase, class string) {
	o.backendErrors++
}

func (o *recordingSandboxObserver) RecordSandboxCleanupFailure(backend, resource string) {
	o.cleanupFailures++
	o.cleanupFailureResources = append(o.cleanupFailureResources, resource)
}

func (o *recordingSandboxObserver) RecordSandboxCleanupTimeout(backend, resource string) {
	o.cleanupTimeouts++
	o.cleanupTimeoutResources = append(o.cleanupTimeoutResources, resource)
}

func TestDockerSandboxBackendFailuresHaveNoVerdict(t *testing.T) {
	daemonErr := errors.New("daemon unavailable")
	for _, tc := range []struct {
		name string
		code *int32
		err  error
	}{
		{"client error", nil, daemonErr},
		{"daemon error", int32Ptr(125), daemonErr},
		{"cannot invoke command", int32Ptr(126), errors.New("exit status 126")},
		{"missing command", int32Ptr(127), errors.New("exit status 127")},
		{"killed CLI", int32Ptr(-1), errors.New("signal: killed")},
		{"canceled", int32Ptr(-1), context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &recordingDockerClient{
				runOutput: commandOutput{stderr: "internal detail", exitCode: tc.code},
				runErr:    tc.err,
			}
			observer := &recordingSandboxObserver{}
			s := NewDockerSandbox(DockerSandboxOptions{Client: client, Observer: observer})
			checkExecutionFailure(t, t.Context(), s, testGoProfile(), tc.err)
			if !errors.Is(tc.err, context.Canceled) && observer.backendErrors != 2 {
				t.Errorf("backend errors = %d, want 2", observer.backendErrors)
			}
		})
	}
}

func TestDockerSandboxInvalidSpecHasNoVerdict(t *testing.T) {
	client := &recordingDockerClient{}
	s := NewDockerSandbox(DockerSandboxOptions{Client: client})
	profile := testGoProfile()
	profile.Image = ""
	checkExecutionFailure(t, t.Context(), s, profile, nil)
	if len(client.runs) != 0 {
		t.Fatal("an invalid spec reached Docker")
	}
}

func TestDockerCLIDistinguishesStartupAndProgramErrors(t *testing.T) {
	// The CLI can exit 1 before creating a container. A program can emit
	// identical text and return 1 too, so stderr cannot identify the source.
	binary := filepath.Join(t.TempDir(), "docker")
	const script = `#!/bin/sh
case "$1" in
    rm) exit 0 ;;
    ps)
        [ "$5" = id=container-id ] || exit 2
        case "$SOJ_TEST_STATE" in
            attach-failed) echo container-id ;;
            unavailable) exit 1 ;;
        esac
        exit 0 ;;
esac
if [ "$2" = --cidfile ] && [ "$SOJ_TEST_STATE" != missing ]; then
    printf 'container-id' > "$3"
fi
echo "daemon unavailable" >&2
exit "$SOJ_TEST_EXIT"
`
	if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	s := NewDockerSandbox(DockerSandboxOptions{Client: dockerCLIClient{binary: binary}})
	profile := testGoProfile()
	t.Setenv("SOJ_TEST_EXIT", "1")
	for _, state := range []string{"missing", "attach-failed", "unavailable"} {
		t.Run(state, func(t *testing.T) {
			t.Setenv("SOJ_TEST_STATE", state)
			checkExecutionFailure(t, t.Context(), s, profile, nil)
		})
	}

	// A long startup diagnostic must not count against the program's budget,
	// even when the daemon created the container before rejecting the command.
	for _, state := range []string{"missing", "removed"} {
		t.Setenv("SOJ_TEST_STATE", state)
		t.Setenv("SOJ_TEST_EXIT", "126")
		run, err := s.Run(t.Context(), Workspace{}, profile, RunRequest{Limits: Limits{OutputLimitBytes: 8}})
		if err == nil || run != (RunResult{}) {
			t.Errorf("state=%s: Run = %+v, %v; want only a startup error", state, run, err)
		}
	}
	t.Setenv("SOJ_TEST_EXIT", "1")
	t.Setenv("SOJ_TEST_STATE", "removed")
	compiled, err := s.Compile(t.Context(), Workspace{}, profile)
	if err != nil || compiled.Verdict != judge.VerdictCompileError || compiled.Output != "daemon unavailable\n" {
		t.Errorf("Compile = %+v, %v; want CE with compiler output", compiled, err)
	}
	run, err := s.Run(t.Context(), Workspace{}, profile, RunRequest{})
	if err != nil || run.Verdict != judge.VerdictRuntimeError || run.Stderr != "daemon unavailable\n" || run.ExitCode == nil || *run.ExitCode != 1 {
		t.Errorf("Run = %+v, %v; want RE with program stderr and exit code 1", run, err)
	}
}
