package main

import (
	"context"
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const maxBinaryBytes = 512 << 20

func openBinary(path string) (*os.File, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("a canonical absolute go-cli path is required")
	}
	canonical, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, fmt.Errorf("resolve trusted CLI path: %w", err)
	}
	if canonical != path {
		return nil, errors.New("use the canonical CLI path without symlinks")
	}
	expectedFile, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("stat trusted CLI path: %w", err)
	}
	if !expectedFile.Mode().IsRegular() || expectedFile.Mode().Perm()&0o022 != 0 ||
		expectedFile.Mode().Perm()&0o111 == 0 || expectedFile.Size() > maxBinaryBytes {
		return nil, errors.New("trusted CLI must be a bounded regular executable writable only by its owner")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open trusted CLI: %w", err)
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("stat trusted CLI: %w", err)
	}
	if !os.SameFile(info, expectedFile) || info.Mode() != expectedFile.Mode() {
		_ = file.Close()
		return nil, errors.New("trusted CLI file changed while opening")
	}
	return file, nil
}

func verifyBinary(file *os.File, expected string, copyTo io.Writer) error {
	if !validSHA(expected) {
		return errors.New("a measured binary digest is required")
	}
	hasher := sha256.New()
	length, err := io.Copy(io.MultiWriter(hasher, copyTo), io.LimitReader(file, maxBinaryBytes+1))
	if err != nil {
		return fmt.Errorf("read trusted CLI: %w", err)
	}
	if length > maxBinaryBytes || hex.EncodeToString(hasher.Sum(nil)) != expected {
		return errors.New("CLI binary differs from the measured build")
	}
	return nil
}

func checkBinaryProgram(file *os.File) error {
	built, err := buildinfo.Read(file)
	if err != nil || built.Path != "github.com/pengjunchen/go-cli/cmd/cli" {
		return errors.New("trusted CLI path does not contain the go-cli program")
	}
	return nil
}

func inspectBinary(path, expected string) error {
	file, err := openBinary(path)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	if err := checkBinaryProgram(file); err != nil {
		return err
	}
	return verifyBinary(file, expected, io.Discard)
}

// snapshotBinary copies the exact verified bytes into a private directory
// before launch, so replacing the selected pathname cannot change the program.
func snapshotBinary(dir, path, expected string) (string, func(), error) {
	source, err := openBinary(path)
	if err != nil {
		return "", nil, err
	}
	defer func() { _ = source.Close() }()
	private, err := os.MkdirTemp(dir, ".canary-cli-")
	if err != nil {
		return "", nil, fmt.Errorf("create private CLI snapshot directory: %w", err)
	}
	cleanup := func() { _ = os.RemoveAll(private) }
	snapshot := filepath.Join(private, filepath.Base(path))
	file, err := os.OpenFile(snapshot, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		cleanup()
		return "", nil, fmt.Errorf("create private CLI snapshot: %w", err)
	}
	err = verifyBinary(source, expected, file)
	if err == nil {
		err = checkBinaryProgram(file)
	}
	if err == nil {
		err = file.Chmod(0o500)
	}
	if err := errors.Join(err, file.Close()); err != nil {
		cleanup()
		return "", nil, err
	}
	return snapshot, cleanup, nil
}

func runCanary(ctx context.Context, opts options, root, dir, prompt string, s *state, in io.Reader, out, stderr io.Writer) error {
	if !validCase(opts.task) || s.Report.Binding.Setup != opts.setup || s.Canary.CLIPath != opts.cli {
		return errors.New("canary requires a new case and the armed CLI path and measured setup")
	}
	binary, cleanup, err := snapshotBinary(dir, opts.cli, s.Report.Binding.Binary)
	if err != nil {
		return err
	}
	defer cleanup()
	if err := ctx.Err(); err != nil {
		return err
	}
	variant, err := s.reserveCanary(caseKeys(opts.task)...)
	if err != nil {
		return err
	}
	// Commit the reservation first, so a crash cannot repeat a task that
	// might have reached a tool. Only explicit later tasks enter fallback.
	if err := saveState(dir, s); err != nil {
		return err
	}
	result, runErr := runPrompt(ctx, binary, root, variant, prompt, in, out, stderr)
	s.finishCanary(result, runErr)
	saveErr := saveState(dir, s)
	statusErr := writeJSON(stderr, struct {
		Variant string  `json:"variant"`
		Metrics metrics `json:"observation"`
		Status  string  `json:"canary_status"`
		Reason  string  `json:"reason,omitempty"`
	}{variant, result, s.Canary.Status, s.Canary.Reason})
	return errors.Join(runErr, saveErr, statusErr)
}

func runPrompt(ctx context.Context, binary, root, variant, prompt string, in io.Reader, out, stderr io.Writer) (metrics, error) {
	runCtx, cancel := context.WithTimeout(ctx, 20*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(runCtx, binary, "prompt", "--output", "json", "--", prompt)
	cmd.Dir = root
	cmd.Env = canaryEnvironment(cmd.Environ(), variant)
	cmd.Stdin, cmd.Stderr = in, stderr
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = 5 * time.Second
	stdout, forward := io.Pipe()
	defer func() { _ = stdout.Close() }()
	defer func() { _ = forward.Close() }()
	cmd.Stdout = forward
	if err := cmd.Start(); err != nil {
		return metrics{}, fmt.Errorf("start trusted CLI: %w", err)
	}
	joined := make(chan error, 1)
	go func() {
		waitErr := cmd.Wait()
		_ = forward.Close()
		joined <- waitErr
	}()
	result, collectErr := collect(io.TeeReader(stdout, out))
	if collectErr != nil {
		cancel()
		_ = stdout.Close()
	}
	if err := errors.Join(collectErr, <-joined); err != nil {
		return result, fmt.Errorf("canary CLI invocation: %w", err)
	}
	return result, nil
}

func canaryEnvironment(input []string, variant string) []string {
	env := make([]string, 0, len(input)+3)
	for _, entry := range input {
		// Keep normal CLI configuration and credentials. Loader overrides and
		// private bootstrap state cannot establish the measured program identity.
		if strings.HasPrefix(entry, "LD_") || strings.HasPrefix(entry, "DYLD_") || strings.HasPrefix(entry, "GO_CLI_PRIVATE_REAPER_") {
			continue
		}
		name, _, _ := strings.Cut(entry, "=")
		switch name {
		case "GO_CLI_RUNTIME_STABLE_TOOL_PREFIX", "GO_CLI_RUNTIME_HISTORY_RESULT_PROJECTION", "GO_CLI_RUNTIME_INCREMENTAL_FILE_CONTEXT":
			continue
		}
		env = append(env, entry)
	}
	return append(env,
		"GO_CLI_RUNTIME_STABLE_TOOL_PREFIX="+strconv.FormatBool(variant == stablePolicy),
		"GO_CLI_RUNTIME_HISTORY_RESULT_PROJECTION="+strconv.FormatBool(variant == historyPolicy),
		"GO_CLI_RUNTIME_INCREMENTAL_FILE_CONTEXT="+strconv.FormatBool(variant == incrementalPolicy),
	)
}
