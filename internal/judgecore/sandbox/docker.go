package sandbox

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"SOJ/internal/judge"
	"SOJ/internal/language"
)

const (
	// imagePullTimeout bounds one image download. It is deliberately generous:
	// a first deploy pulls from a registry the machine may never have talked to.
	imagePullTimeout = 10 * time.Minute

	defaultDockerRunnerUser  = "1000:1000"
	defaultDockerPidsLimit   = 128
	defaultDockerTmpfs       = "/tmp:rw,nosuid,nodev,noexec,size=128m"
	cleanupResourceContainer = "container"
	cleanupResourceWorkspace = "workspace"
)

type DockerClient interface {
	Run(ctx context.Context, spec DockerRunSpec) (commandOutput, error)
	RemoveContainer(ctx context.Context, name string) error
	RuntimeAvailable(ctx context.Context, runtime string) (bool, error)
	Pull(ctx context.Context, image string) error
}

type DockerSandboxOptions struct {
	Client DockerClient
	// ProbeImage is any runner image, used to verify the runtime with a
	// container that runs nothing. Languages name their own images.
	ProbeImage     string
	Runtime        string
	TempDir        string
	User           string
	CleanupTimeout time.Duration
	Observer       SandboxObserver
	Logger         *slog.Logger
}

type DockerRunSpec struct {
	Name             string
	Image            string
	Runtime          string
	Workdir          string
	User             string
	NetworkDisabled  bool
	ReadOnlyRootFS   bool
	CapDropAll       bool
	SecurityOpt      []string
	Mounts           []DockerMount
	Tmpfs            []string
	Env              []string
	Command          []string
	Stdin            string
	TimeLimit        time.Duration
	MemoryBytes      int64
	PidsLimit        int
	OutputLimitBytes int64
	Labels           map[string]string
}

type DockerMount struct {
	HostPath      string
	ContainerPath string
	Mode          string
}

type DockerSandbox struct {
	client         DockerClient
	runtime        string
	probeImage     string
	tempDir        string
	user           string
	cleanupTimeout time.Duration
	observer       SandboxObserver
	logger         *slog.Logger
}

type SandboxObserver interface {
	ObserveSandboxPhase(backend, phase, result string, duration time.Duration)
	RecordSandboxBackendError(backend, phase, class string)
	RecordSandboxCleanupFailure(backend, resource string)
	RecordSandboxCleanupTimeout(backend, resource string)
}

func NewDockerSandbox(options DockerSandboxOptions) *DockerSandbox {
	client := options.Client
	if client == nil {
		client = dockerCLIClient{binary: "docker"}
	}
	user := strings.TrimSpace(options.User)
	if user == "" {
		user = defaultDockerRunnerUser
	}
	cleanupTimeout := options.CleanupTimeout
	if cleanupTimeout <= 0 {
		cleanupTimeout = DefaultCleanupTimeout
	}
	return &DockerSandbox{
		client:         client,
		runtime:        strings.TrimSpace(options.Runtime),
		probeImage:     strings.TrimSpace(options.ProbeImage),
		tempDir:        options.TempDir,
		user:           user,
		cleanupTimeout: cleanupTimeout,
		observer:       options.Observer,
		logger:         options.Logger,
	}
}

func (s *DockerSandbox) Name() string {
	return BackendDocker
}

func (s *DockerSandbox) Profile() string {
	if s.runtime != "" {
		return s.runtime
	}
	return "default"
}

func (s *DockerSandbox) Probe(ctx context.Context) (Capabilities, error) {
	capabilities := Capabilities{
		Backend:         s.Name(),
		Profile:         s.Profile(),
		Runtime:         s.Profile(),
		ProductionReady: false,
	}
	if s.runtime == "" {
		capabilities.UnsafeReason = "docker runtime is not set; production requires runsc"
		return capabilities, nil
	}
	available, err := s.client.RuntimeAvailable(ctx, s.runtime)
	if err != nil {
		return Capabilities{}, err
	}
	if !available {
		capabilities.UnsafeReason = fmt.Sprintf("docker runtime %q is unavailable", s.runtime)
		return capabilities, nil
	}
	if s.runtime != "runsc" {
		capabilities.UnsafeReason = fmt.Sprintf("docker runtime %q is not the required runsc runtime", s.runtime)
		return capabilities, nil
	}
	if err := s.probeNoopContainer(ctx); err != nil {
		capabilities.UnsafeReason = fmt.Sprintf("docker runsc probe container failed: %v", err)
		return capabilities, nil
	}
	capabilities.ProductionReady = true
	return capabilities, nil
}

// PrepareImages pulls the runner images the configured languages name.
//
// A pull is the slowest thing an agent does, and it must not happen inside a
// run: the run's time limit would kill the container while the image is still
// downloading. Doing it at startup also means the sandbox probe meets a cached
// image instead of racing a pull against its own deadline.
func (s *DockerSandbox) PrepareImages(ctx context.Context, images []string) error {
	unique := make([]string, 0, len(images))
	for _, image := range images {
		image = strings.TrimSpace(image)
		if image == "" || slices.Contains(unique, image) {
			continue
		}
		unique = append(unique, image)
	}
	slices.Sort(unique)

	for _, image := range unique {
		pullCtx, cancel := context.WithTimeout(ctx, imagePullTimeout)
		started := time.Now()
		err := s.client.Pull(pullCtx, image)
		cancel()
		if err != nil {
			return fmt.Errorf("pull runner image %s: %w", image, err)
		}
		if s.logger != nil {
			s.logger.InfoContext(ctx, "runner image ready", "image", image, "duration", time.Since(started))
		}
	}
	return nil
}

func (s *DockerSandbox) Prepare(ctx context.Context, request PrepareRequest) (Workspace, error) {
	dir, err := os.MkdirTemp(s.tempDir, "soj-docker-*")
	if err != nil {
		return Workspace{}, err
	}
	if err := os.Chmod(dir, 0777); err != nil {
		_ = os.RemoveAll(dir)
		return Workspace{}, err
	}
	sourcePath := filepath.Join(dir, request.Profile.SourceFile)
	if err := os.WriteFile(sourcePath, request.Source, 0644); err != nil {
		_ = os.RemoveAll(dir)
		return Workspace{}, err
	}
	return Workspace{Dir: dir, SourcePath: sourcePath, BinaryPath: filepath.Join(dir, request.Profile.BinaryFile), Limits: request.Limits}, nil
}

func (s *DockerSandbox) Compile(ctx context.Context, workspace Workspace, profile language.Profile) (CompileResult, error) {
	if len(profile.Compile) == 0 {
		return CompileResult{Verdict: judge.VerdictAccepted}, nil
	}
	compileLimits := Limits{TimeLimit: 30 * time.Second, MemoryKB: workspace.Limits.MemoryKB, OutputLimitBytes: workspace.Limits.OutputLimitBytes}
	output, err := s.runContainer(ctx, workspace, profile, "compile", "rw", "", compileLimits, render(profile.Compile, dockerWorkspace(workspace)))
	return compileResult(ctx, output, err)
}

func (s *DockerSandbox) Run(ctx context.Context, workspace Workspace, profile language.Profile, request RunRequest) (RunResult, error) {
	started := time.Now()
	output, err := s.runContainer(ctx, workspace, profile, "run", "ro", request.Stdin, request.Limits, render(profile.Run, dockerWorkspace(workspace)))
	result, err := runResult(ctx, output, err, time.Since(started))
	if result.Verdict == judge.VerdictRuntimeError && result.ExitCode != nil && *result.ExitCode == 137 {
		result.Verdict = judge.VerdictMemoryLimit
		result.ErrorMessage = "memory limit exceeded"
	}
	return result, err
}

func (s *DockerSandbox) Cleanup(ctx context.Context, workspace Workspace) error {
	cleanupCtx, cancel := s.cleanupContext(ctx)
	defer cancel()
	if err := removeWorkspace(cleanupCtx, workspace.Dir); err != nil {
		s.recordCleanupFailure(cleanupCtx, cleanupResourceWorkspace, err)
		return err
	}
	return nil
}

func (s *DockerSandbox) cleanupContext(parent context.Context) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	return context.WithTimeout(parent, s.cleanupTimeout)
}

func (s *DockerSandbox) cleanupContainer(name string) {
	cleanupCtx, cancel := s.cleanupContext(context.Background())
	defer cancel()
	if err := s.client.RemoveContainer(cleanupCtx, name); err != nil {
		s.recordCleanupFailure(cleanupCtx, cleanupResourceContainer, err)
	}
}

func (s *DockerSandbox) recordCleanupFailure(ctx context.Context, resource string, err error) {
	timedOut := errors.Is(err, context.DeadlineExceeded)
	if s.observer != nil {
		s.observer.RecordSandboxCleanupFailure(BackendDocker, resource)
		if timedOut {
			s.observer.RecordSandboxCleanupTimeout(BackendDocker, resource)
		}
	}
	if s.logger != nil {
		s.logger.ErrorContext(ctx, "sandbox cleanup failed", "backend", BackendDocker, "resource", resource, "timeout", timedOut, "error", err)
	}
}

func (s *DockerSandbox) runContainer(ctx context.Context, workspace Workspace, profile language.Profile, phase, mountMode, stdin string, limits Limits, command []string) (commandOutput, error) {
	spec, err := s.runSpec(workspace, profile, phase, mountMode, stdin, limits, command)
	if err != nil {
		if s.observer != nil {
			s.observer.RecordSandboxBackendError(BackendDocker, phase, "spec_error")
		}
		return commandOutput{}, err
	}
	defer s.cleanupContainer(spec.Name)
	started := time.Now()
	output, err := s.client.Run(ctx, spec)
	result := "success"
	if err != nil {
		result = "error"
	}
	if s.observer != nil {
		s.observer.ObserveSandboxPhase(BackendDocker, phase, result, time.Since(started))
	}
	if backendErr := dockerBackendError(output, err); backendErr != nil {
		if s.observer != nil {
			s.observer.RecordSandboxBackendError(BackendDocker, phase, "docker_error")
		}
		return commandOutput{}, fmt.Errorf("docker %s: %w", phase, backendErr)
	}
	return output, err
}

func dockerBackendError(output commandOutput, err error) error {
	if err == nil {
		return nil
	}
	// docker run reserves 125–127 for daemon and command startup errors.
	// Even a truncated startup diagnostic belongs to Docker.
	code := output.exitCode
	limit := errors.Is(err, errOutputLimit) || errors.Is(err, context.DeadlineExceeded)
	if code != nil && *code >= 125 && *code <= 127 {
		if limit {
			return fmt.Errorf("command failed to start (exit %d)", *code)
		}
		return err
	}
	if limit {
		return nil
	}
	// A signal to the CLI itself says nothing about the program.
	if code == nil || *code <= 0 || errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

func (s *DockerSandbox) runSpec(workspace Workspace, profile language.Profile, phase, mountMode, stdin string, limits Limits, command []string) (DockerRunSpec, error) {
	image := strings.TrimSpace(profile.Image)
	if image == "" {
		return DockerRunSpec{}, fmt.Errorf("language %q does not name a runner image", profile.Slug)
	}
	if len(command) == 0 {
		return DockerRunSpec{}, fmt.Errorf("docker runner command for phase %s is empty", phase)
	}
	return DockerRunSpec{
		Name:             dockerContainerName(phase, workspace.Dir),
		Image:            image,
		Runtime:          s.runtime,
		Workdir:          "/workspace",
		User:             s.user,
		NetworkDisabled:  true,
		ReadOnlyRootFS:   true,
		CapDropAll:       true,
		SecurityOpt:      []string{"no-new-privileges"},
		Mounts:           []DockerMount{{HostPath: workspace.Dir, ContainerPath: "/workspace", Mode: mountMode}},
		Tmpfs:            []string{defaultDockerTmpfs},
		Env:              []string{"HOME=/tmp", "TMPDIR=/tmp", "GOCACHE=/tmp/go-cache", "GOMODCACHE=/tmp/go-mod"},
		Command:          command,
		Stdin:            stdin,
		TimeLimit:        limits.TimeLimit,
		MemoryBytes:      limits.MemoryKB * 1024,
		PidsLimit:        defaultDockerPidsLimit,
		OutputLimitBytes: outputLimit(limits.OutputLimitBytes),
		Labels: map[string]string{
			"soj.sandbox":   BackendDocker,
			"soj.phase":     phase,
			"soj.language":  profile.Slug,
			"soj.workspace": filepath.Base(workspace.Dir),
		},
	}, nil
}

func (s *DockerSandbox) probeNoopContainer(ctx context.Context) error {
	image := s.probeImage
	if image == "" {
		return fmt.Errorf("no runner image is available to probe the sandbox")
	}
	spec := DockerRunSpec{
		Name:             dockerContainerName("probe", "probe"),
		Image:            image,
		Runtime:          s.runtime,
		Workdir:          "/workspace",
		User:             s.user,
		NetworkDisabled:  true,
		ReadOnlyRootFS:   true,
		CapDropAll:       true,
		SecurityOpt:      []string{"no-new-privileges"},
		Tmpfs:            []string{defaultDockerTmpfs},
		Env:              []string{"HOME=/tmp", "TMPDIR=/tmp"},
		Command:          []string{"sh", "-lc", `test "$(id -u)" = "1000" && test ! -e /var/run/docker.sock`},
		TimeLimit:        5 * time.Second,
		MemoryBytes:      128 * 1024 * 1024,
		PidsLimit:        32,
		OutputLimitBytes: 64 * 1024,
		Labels: map[string]string{
			"soj.sandbox": BackendDocker,
			"soj.phase":   "probe",
		},
	}
	defer s.cleanupContainer(spec.Name)
	_, err := s.client.Run(ctx, spec)
	return err
}

func dockerWorkspace(workspace Workspace) Workspace {
	out := workspace
	out.SourcePath = filepath.ToSlash(filepath.Join("/workspace", filepath.Base(workspace.SourcePath)))
	out.BinaryPath = filepath.ToSlash(filepath.Join("/workspace", filepath.Base(workspace.BinaryPath)))
	return out
}

func dockerContainerName(phase, workspaceDir string) string {
	base := strings.NewReplacer(".", "-", "_", "-", string(os.PathSeparator), "-").Replace(filepath.Base(workspaceDir))
	return fmt.Sprintf("soj-%s-%s-%d", phase, base, time.Now().UnixNano())
}

type dockerCLIClient struct {
	binary string
}

func (c dockerCLIClient) Run(ctx context.Context, spec DockerRunSpec) (commandOutput, error) {
	// A failed daemon ping can exit 1, just like a compiler. Keep Docker's
	// creation record outside the workspace so the program cannot forge it.
	dir, err := os.MkdirTemp("", "soj-cid-*")
	if err != nil {
		return commandOutput{}, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	cidFile := filepath.Join(dir, "cid")
	args := append([]string{c.binary}, dockerRunArgs(spec, cidFile)...)
	output, err := runCommand(ctx, "", args, spec.Stdin, Limits{TimeLimit: spec.TimeLimit, OutputLimitBytes: spec.OutputLimitBytes})
	if err == nil || ctx.Err() != nil {
		return output, err
	}
	cid, readErr := os.ReadFile(cidFile)
	if readErr != nil || len(cid) == 0 {
		if errors.Is(err, context.DeadlineExceeded) {
			return commandOutput{}, errors.New("docker timed out creating container")
		}
		if errors.Is(err, errOutputLimit) {
			return commandOutput{}, errors.New("docker output limit exceeded creating container")
		}
		return commandOutput{}, fmt.Errorf("create container: %w", err)
	}
	if output.exitCode != nil && *output.exitCode == 1 {
		if err := c.confirmRemoval(ctx, string(cid)); err != nil {
			return commandOutput{}, err
		}
	}
	return output, err
}

// docker run --rm waits for removal before reporting the program's exit.
// A failed attach can instead return 1 while the container is still present.
func (c dockerCLIClient) confirmRemoval(ctx context.Context, id string) error {
	ctx, cancel := context.WithTimeout(ctx, DefaultCleanupTimeout)
	defer cancel()
	remaining, err := exec.CommandContext(ctx, c.binary, "ps", "--all", "--quiet", "--filter", "id="+id).Output()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return errors.New("docker timed out confirming container removal")
	}
	if err != nil {
		return fmt.Errorf("confirm container removal: %w", err)
	}
	if len(remaining) != 0 {
		return errors.New("docker exited before the container was removed")
	}
	return nil
}

func (c dockerCLIClient) RemoveContainer(ctx context.Context, name string) error {
	if strings.TrimSpace(name) == "" {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, c.binary, "rm", "-f", name)
	output, err := cmd.CombinedOutput()
	if err == nil || strings.Contains(string(output), "No such container") {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return err
}

func (c dockerCLIClient) Pull(ctx context.Context, image string) error {
	cmd := exec.CommandContext(ctx, c.binary, "pull", image)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

func (c dockerCLIClient) RuntimeAvailable(ctx context.Context, runtime string) (bool, error) {
	if strings.TrimSpace(runtime) == "" {
		return true, nil
	}
	cmd := exec.CommandContext(ctx, c.binary, "info", "--format", "{{json .Runtimes}}")
	output, err := cmd.Output()
	if err != nil {
		return false, err
	}
	return strings.Contains(string(output), strconv.Quote(runtime)), nil
}

func dockerRunArgs(spec DockerRunSpec, cidFile string) []string {
	args := []string{"run", "--cidfile", cidFile, "--rm", "--name", spec.Name}
	if spec.Stdin != "" {
		args = append(args, "--interactive")
	}
	if spec.Runtime != "" {
		args = append(args, "--runtime", spec.Runtime)
	}
	if spec.NetworkDisabled {
		args = append(args, "--network", "none")
	}
	if spec.ReadOnlyRootFS {
		args = append(args, "--read-only")
	}
	if spec.CapDropAll {
		args = append(args, "--cap-drop", "ALL")
	}
	for _, item := range spec.SecurityOpt {
		args = append(args, "--security-opt", item)
	}
	if spec.User != "" {
		args = append(args, "--user", spec.User)
	}
	if spec.Workdir != "" {
		args = append(args, "--workdir", spec.Workdir)
	}
	if spec.MemoryBytes > 0 {
		args = append(args, "--memory", strconv.FormatInt(spec.MemoryBytes, 10))
	}
	if spec.PidsLimit > 0 {
		args = append(args, "--pids-limit", strconv.Itoa(spec.PidsLimit))
	}
	for _, tmpfs := range spec.Tmpfs {
		args = append(args, "--tmpfs", tmpfs)
	}
	for _, env := range spec.Env {
		args = append(args, "-e", env)
	}
	for _, mount := range spec.Mounts {
		args = append(args, "-v", fmt.Sprintf("%s:%s:%s", mount.HostPath, mount.ContainerPath, mount.Mode))
	}
	labels := make([]string, 0, len(spec.Labels))
	for key := range spec.Labels {
		labels = append(labels, key)
	}
	sort.Strings(labels)
	for _, key := range labels {
		args = append(args, "--label", fmt.Sprintf("%s=%s", key, spec.Labels[key]))
	}
	args = append(args, spec.Image)
	args = append(args, spec.Command...)
	return args
}
