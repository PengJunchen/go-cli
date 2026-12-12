package tools

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/pengjunchen/go-cli/internal/tracing"
)

const (
	// defaultBashTimeout is the default execution timeout when none is
	// configured.
	defaultBashTimeout = 30 * time.Second

	// defaultBashMaxOutput caps the amount of captured output.
	defaultBashMaxOutput = 1 << 20 // 1 MiB

	// defaultBashWorkdir is the working directory used when none is configured.
	defaultBashWorkdir = "."

	// Timeout tiers for classifyCommand. When TimeoutTier is enabled, the
	// timeout for each command is chosen by classification rather than using
	// the fixed defaultBashTimeout.
	timeoutTierFast   = 5 * time.Second   // read-only / quick commands
	timeoutTierNormal = 30 * time.Second  // default tier
	timeoutTierSlow   = 300 * time.Second // builds, test suites, installs
)

// BashToolOption configures a BashTool.
type BashToolOption func(*BashTool)

// WithTimeout sets the command execution timeout.
func WithTimeout(d time.Duration) BashToolOption {
	return func(t *BashTool) { t.Timeout = d }
}

// WithEnv merges additional environment variables into the command's
// environment.
func WithEnv(env map[string]string) BashToolOption {
	return func(t *BashTool) {
		if t.Env == nil {
			t.Env = map[string]string{}
		}
		for k, v := range env {
			t.Env[k] = v
		}
	}
}

// WithBashWorkdir sets the working directory for executed commands.
func WithBashWorkdir(dir string) BashToolOption {
	return func(t *BashTool) { t.Workdir = dir }
}

// WithMaxOutput caps the number of bytes of captured output.
func WithMaxOutput(n int) BashToolOption {
	return func(t *BashTool) { t.MaxOutput = n }
}

// WithBashSandbox attaches a BashSandbox that validates commands before
// execution. When set, Execute calls Validate before running the command and
// returns the error without executing if validation fails. When unset (the
// default) Execute returns an error indicating a sandbox is required; use
// WithNoSandbox() to explicitly opt out.
func WithBashSandbox(sb BashSandbox) BashToolOption {
	return func(t *BashTool) { t.Sandbox = sb }
}

// WithNoSandbox explicitly disables sandbox enforcement by setting an
// AllowAllSandbox that permits every command. This is the opt-out path for
// callers that intentionally want unrestricted command execution.
func WithNoSandbox() BashToolOption {
	return func(t *BashTool) { t.Sandbox = AllowAllSandbox{} }
}

// WithResourceLimits attaches process-level CPU and memory limits that are
// applied to each spawned command.
func WithResourceLimits(limits ResourceLimits) BashToolOption {
	return func(t *BashTool) { t.ResourceLimits = limits }
}

// WithTimeoutTier enables per-command timeout classification. When enabled,
// each command's timeout is determined by classifyCommand instead of using the
// fixed default timeout.
func WithTimeoutTier(enabled bool) BashToolOption {
	return func(t *BashTool) { t.TimeoutTier = enabled }
}

// BashTool executes shell commands and returns their combined output. It
// implements the ToolDefinition interface.
type BashTool struct {
	// Timeout bounds how long a command may run before it is canceled.
	Timeout time.Duration
	// Env holds additional environment variables applied on top of the
	// process environment.
	Env map[string]string
	// Workdir is the directory the command runs in.
	Workdir string
	// MaxOutput caps the number of bytes of captured output.
	MaxOutput int
	// Sandbox, when non-nil, validates commands before execution.
	Sandbox BashSandbox
	// ResourceLimits, when non-zero, applies process-level CPU and memory
	// limits to each spawned command.
	ResourceLimits ResourceLimits
	// TimeoutTier, when true, enables per-command timeout classification
	// via classifyCommand instead of the fixed Timeout.
	TimeoutTier bool
}

var _ ToolDefinition = (*BashTool)(nil)

// NewBashTool returns a BashTool with a default timeout of 30s. Options may
// override the defaults.
func NewBashTool(opts ...BashToolOption) *BashTool {
	t := &BashTool{
		Timeout:   defaultBashTimeout,
		Workdir:   defaultBashWorkdir,
		MaxOutput: defaultBashMaxOutput,
		Env:       map[string]string{},
	}
	for _, opt := range opts {
		opt(t)
	}
	return t
}

// Name returns the tool name.
func (t *BashTool) Name() string { return "bash" }

// Description returns a brief description of the tool.
func (t *BashTool) Description() string {
	window := fmt.Sprintf("The configured host execution window is %s", t.Timeout)
	if t.TimeoutTier {
		window = "The host selects an execution window by command category"
	}
	return "bash: runs a synchronous, managed shell command and returns its combined output. Args: command (string), timeout_ms (optional positive integer milliseconds; only shortens the host-selected window). " + window + "; host runtime and parent cancellation may end it earlier. Wait for command-local parallel jobs (for example, cmd & wait); an unwaited background process is not a persistent worker. Longer synchronous commands require an appropriate host-configured execution window."
}

// Parameters returns the JSON Schema for the command this tool executes.
func (t *BashTool) Parameters() any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"command": map[string]any{"type": "string"},
			"timeout_ms": map[string]any{
				"type": "integer", "minimum": 1, "maximum": maxBashTimeoutMilliseconds,
				"description": "Optional execution timeout in milliseconds; only shortens the host-selected command window. Parent and runtime deadlines may end execution earlier.",
			},
		},
		"required":             []any{"command"},
		"additionalProperties": false,
	}
}

// Execute runs the given shell command under the tool's timeout and captures
// combined stdout+stderr. A command that exceeds the timeout is killed and an
// error is returned.
func (t *BashTool) Execute(ctx context.Context, call ToolCall) (*ToolResult, error) {
	span, _ := tracing.SpanFromContext(ctx, "tool.call", tracing.SpanKindClient)
	logger := tracing.NewTraceLogger(span, slog.Default())

	start := time.Now()

	command, ok := call.Args["command"].(string)
	if !ok || strings.TrimSpace(command) == "" {
		span.SetAttributes(tracing.Attribute{Key: "success", Value: false})
		logger.Error("bash.missing_command", "tool", "bash")
		return nil, errors.New("bash: missing string argument 'command'")
	}

	timeout, err := t.executionTimeout(ctx, command, call.Args)
	if err != nil {
		reportPreparedNoProcessCompletion(ctx)
		span.SetAttributes(tracing.Attribute{Key: "success", Value: false})
		logger.Error("bash.invalid_timeout", "tool", "bash")
		return nil, err
	}

	// A sandbox is required by default. When Sandbox is nil, return an
	// error unless the caller explicitly opted out via WithNoSandbox().
	if t.Sandbox == nil {
		span.SetAttributes(tracing.Attribute{Key: "success", Value: false})
		logger.Error("bash.sandbox_required", "tool", "bash")
		return nil, errors.New("bash: sandbox is required but not configured; use --no-sandbox to override")
	}

	// Resolve workDir to an absolute path so that relative values like
	// "." are checked against the whitelist correctly.
	workDir := t.Workdir
	if absDir, absErr := filepath.Abs(t.Workdir); absErr == nil {
		workDir = absDir
	}
	if err := t.Sandbox.Validate(ctx, command, workDir); err != nil {
		// Validation completes synchronously before any local process helper is
		// entered, so this concrete rejection can attest the no-process path.
		reportPreparedNoProcessCompletion(ctx)
		span.SetAttributes(tracing.Attribute{Key: "success", Value: false})
		logger.Error("bash.sandbox_blocked", "tool", "bash", "err", err)
		return nil, err
	}

	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := execCtx.Err(); err != nil {
		return nil, fmt.Errorf("bash: canceled before start: %w", err)
	}

	limits, err := effectiveBashResourceSettings(t.ResourceLimits, t.Sandbox)
	if err != nil {
		reportPreparedNoProcessCompletion(ctx)
		span.SetAttributes(tracing.Attribute{Key: "success", Value: false})
		logger.Error("bash.invalid_resource_limits", "tool", "bash", "err", err)
		return nil, err
	}

	cmd := exec.Command("bash", "-c", command)
	cmd.Dir = t.Workdir
	cmd.Env = filteredEnv(t.Env)
	if _, supplied := bashRuntimeInputFromContext(ctx); supplied {
		cmd.Stdin = runtimeBashStdin(ctx)
	}

	managed, err := startManagedLocalBashCommand(execCtx, cancel, cmd, limits)
	if err != nil {
		return nil, fmt.Errorf("bash: start: %w", err)
	}
	capture := newBoundedOutputCapture(t.MaxOutput)
	lifecycle := managed.collect(execCtx, func(reader io.Reader, stream string) (bool, error) {
		_, readErr := io.Copy(capture.writer(stream), reader)
		return readErr == nil, readErr
	})
	reportPreparedLocalProcessCompletion(ctx, lifecycle)
	reportLocalBashCompletion(ctx, call.ID, command, workDir, lifecycle)
	ms := time.Since(start).Milliseconds()
	_, _, output, truncated := capture.snapshot("\n[output truncated]")
	metadata := map[string]any{
		"duration_ms":       ms,
		"truncated":         truncated,
		"containment_scope": processContainmentScope,
	}
	runErr := lifecycle.runErr
	readerErr := lifecycle.readerErr
	cleanupErr := lifecycle.cleanupErr
	if cleanupErr != nil {
		metadata["cleanup_error"] = cleanupErr.Error()
	}
	if readerErr != nil {
		metadata["read_error"] = readerErr.Error()
	}
	if lifecycle.escalated && execCtx.Err() == nil {
		metadata["error"] = "background process stopped; outcome unknown"
	}

	if lifecycle.interrupted {
		span.SetAttributes(tracing.Attribute{Key: "success", Value: false})
		metadata["exit_code"] = -1
		message := "canceled"
		cause := error(execCtx.Err())
		if cause == nil {
			cause = context.Canceled
		}
		if errors.Is(cause, context.DeadlineExceeded) {
			message = "timed out"
			cause = fmt.Errorf("bash: timed out after %s: %w", timeout.String(), cause)
		}
		metadata["error"] = message
		logger.Error("bash.execution_interrupted",
			"tool", "bash",
			"duration_ms", ms,
			"reason", message,
			"timeout", timeout.String())
		return &ToolResult{Output: output, Metadata: metadata}, bashLifecycleError(ctx, execCtx, cause, lifecycle)
	}

	if !lifecycle.quiescent {
		span.SetAttributes(tracing.Attribute{Key: "success", Value: false})
		metadata["exit_code"] = exitCode(runErr)
		cause := errors.Join(errProcessCleanupUnconfirmed, cleanupErr, readerErr)
		return &ToolResult{Output: output, Metadata: metadata}, pendingProcessErrorWithDone(cause, true, lifecycle.executionDone)
	}

	if lifecycle.escalated {
		span.SetAttributes(tracing.Attribute{Key: "success", Value: false})
		metadata["exit_code"] = exitCode(runErr)
		return &ToolResult{Output: output, Metadata: metadata}, newUnknownExecutionError(errors.Join(errProcessGroupRemained, runErr))
	}

	if readerErr != nil {
		span.SetAttributes(tracing.Attribute{Key: "success", Value: false})
		metadata["exit_code"] = exitCode(runErr)
		return &ToolResult{Output: output, Metadata: metadata}, newUnknownExecutionError(fmt.Errorf("bash: output read failed: %w", readerErr))
	}

	if runErr != nil {
		span.SetAttributes(tracing.Attribute{Key: "success", Value: false})
		exitCode := exitCode(runErr)
		metadata["exit_code"] = exitCode
		logger.Error("bash.exec_failed",
			"tool", "bash",
			"duration_ms", ms,
			"exit_code", exitCode,
			"err", runErr)
		return &ToolResult{Output: output, Metadata: metadata}, fmt.Errorf("bash: %w", runErr)
	}

	span.SetAttributes(tracing.Attribute{Key: "success", Value: true})
	if code, ok := processExitCode(runErr); ok {
		metadata["exit_code"] = code
	} else {
		metadata["exit_code"] = 0
	}
	logger.Info("bash.exec",
		"tool", "bash",
		"duration_ms", ms,
		"output_bytes", len(output))

	return &ToolResult{Output: output, Metadata: metadata}, nil
}

// PromptGuidelines returns usage hints for the bash tool.
func (t *BashTool) PromptGuidelines() []string {
	return []string{"Use bash for shell commands. Prefer dedicated file tools from the current tool list for reading, editing, or searching."}
}

// envSlice converts the tool's environment map to "K=V" entries suitable for
// cmd.Env.
func envSlice(env map[string]string) []string {
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	return out
}

// envWhitelist is the set of environment variables inherited from the parent
// process when spawning subprocesses. Variables not in this list — including
// any matching *_API_KEY, *_TOKEN, or *_SECRET — are dropped to prevent
// accidental secret leakage to child processes (AC-1).
var envWhitelist = map[string]bool{
	"PATH":       true,
	"GOPATH":     true,
	"GOCACHE":    true,
	"GOMODCACHE": true,
	"HOME":       true,
	"USER":       true,
	"SHELL":      true,
	"LANG":       true,
	"LC_ALL":     true,
	"LC_CTYPE":   true,
	"TERM":       true,
}

// sensitiveEnvSuffixes lists the case-insensitive name suffixes that mark an
// environment variable as sensitive. Variables matching any suffix are filtered
// out of the extra environment to prevent credential leakage to child
// processes (AC-1).
var sensitiveEnvSuffixes = []string{
	"_KEY",
	"_TOKEN",
	"_SECRET",
	"_PASSWORD",
	"_CREDENTIAL",
	"_API_KEY",
}

// isSensitiveEnvVar returns true when name matches a sensitive pattern
// (case-insensitive suffix match). Used to filter credentials such as
// OPENAI_API_KEY, GITHUB_TOKEN, CLIENT_SECRET, DB_PASSWORD from child
// process environments.
func isSensitiveEnvVar(name string) bool {
	upper := strings.ToUpper(name)
	for _, suffix := range sensitiveEnvSuffixes {
		if strings.HasSuffix(upper, suffix) {
			return true
		}
	}
	return false
}

// filteredEnv builds the environment slice for a subprocess by inheriting
// only whitelisted variables from os.Environ() and appending the tool's
// extra environment. Sensitive variables (matching *_KEY, *_TOKEN, *_SECRET,
// *_PASSWORD, *_CREDENTIAL) in the extra environment are filtered out to
// prevent secret leakage to child processes (AC-1).
func filteredEnv(extra map[string]string) []string {
	var env []string
	for _, kv := range os.Environ() {
		key, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if envWhitelist[key] {
			env = append(env, kv)
		}
	}
	// Filter sensitive variables from the extra environment to prevent
	// credential leakage to child processes (AC-1).
	filtered := make(map[string]string, len(extra))
	for k, v := range extra {
		if isSensitiveEnvVar(k) {
			slog.Debug("bash.filtered_sensitive_env", "var", k)
			continue
		}
		filtered[k] = v
	}
	env = append(env, envSlice(filtered)...)
	return env
}

// fastCommands are read-only or quick commands that get the fast timeout tier.
var fastCommands = map[string]bool{
	"ls": true, "cat": true, "head": true, "tail": true,
	"grep": true, "find": true, "wc": true, "echo": true,
}

// slowCommands are build/test/install commands that get the slow timeout tier.
var slowCommands = map[string]bool{
	"make": true, "go": true, "npm": true, "cargo": true, "docker": true,
}

// classifyCommand inspects the first token of cmd and returns the appropriate
// timeout tier. Commands are classified by their base name (so path prefixes
// like /usr/bin/ls are handled). Unknown or empty commands default to the
// normal tier.
func classifyCommand(cmd string) time.Duration {
	fields := strings.Fields(cmd)
	if len(fields) == 0 {
		return timeoutTierNormal
	}
	name := filepath.Base(fields[0])
	if fastCommands[name] {
		return timeoutTierFast
	}
	if slowCommands[name] {
		return timeoutTierSlow
	}
	return timeoutTierNormal
}

// exitCode extracts a process exit code from a command run error, defaulting
// to -1 when the error is not a generic exit error.
func exitCode(err error) int {
	if code, ok := processExitCode(err); ok {
		return code
	}
	return -1
}

// processExitCode extracts the numeric exit code from an *exec.ExitError.
func processExitCode(err error) (int, bool) {
	var ee *exec.ExitError
	if ok := errors.As(err, &ee); ok {
		return ee.ExitCode(), true
	}
	return 0, false
}
