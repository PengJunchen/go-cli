// Command project_learning evaluates sanitized project traces and manages a
// short-lived, explicitly invoked go-cli experiment.
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf8"
)

type options struct {
	root, project, state, input, setup, cli, cliSHA, variant, promptFile string
	task                                                                 experimentCase
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := command(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr); err != nil && !errors.Is(err, flag.ErrHelp) {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func command(ctx context.Context, args []string, in io.Reader, out, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("use collect, plan, evaluate, arm, canary, status, or rollback")
	}
	op := args[0]
	opts, err := parseOptions(op, args[1:], stderr)
	if err != nil {
		return err
	}
	root, err := directory(opts.root)
	if err != nil {
		return err
	}
	if !safeID.MatchString(opts.project) {
		return errors.New("a pseudonymous project ID with 1 to 64 letters, digits, hyphens, or underscores is required")
	}
	var prompt string
	if op == "collect" || op == "canary" {
		prompt, err = promptText(opts.promptFile)
		if err != nil {
			return err
		}
		opts.task.Prompt = digest([]byte(prompt))
	}
	if op == "collect" {
		row := observation{
			Version: schemaVersion, Project: opts.project, Case: opts.task, Variant: opts.variant,
			Binding: trialBinding{Root: digest([]byte(root)), Setup: opts.setup, Binary: opts.cliSHA},
		}
		err := useInput(opts.input, in, func(input io.Reader) error {
			observed, err := collect(input)
			row.Metrics = observed
			return err
		})
		if err != nil {
			return err
		}
		if err := validateObservation(row); err != nil {
			return err
		}
		return writeJSON(out, row)
	}
	dir, err := directory(opts.state)
	if err != nil {
		return err
	}
	relative, err := filepath.Rel(root, dir)
	if err == nil && filepath.IsLocal(relative) {
		return errors.New("keep the private campaign directory outside the project root")
	}

	return withCampaign(dir, root, opts.project, func(s *state) error {
		changed := s.expireCanary()
		switch op {
		case "plan", "evaluate":
			update := s.plan
			if op == "evaluate" {
				update = s.evaluate
			}
			err := useInput(opts.input, in, func(input io.Reader) error {
				rows, hash, err := readEvidence(input, opts.project, s.RootSHA)
				if err != nil {
					return err
				}
				updated, err := update(rows, hash)
				changed = changed || updated
				return err
			})
			if err != nil {
				return err
			}
		case "arm":
			if err := inspectBinary(opts.cli, s.Report.Binding.Binary); err != nil {
				return err
			}
			if s.Canary.CLIPath == opts.cli && s.Report.Candidate == opts.variant && supported(opts.variant) {
				break
			}
			if err := s.arm(opts.variant, opts.cli); err != nil {
				return err
			}
			changed = true
		case "canary":
			return runCanary(ctx, opts, root, dir, prompt, s, in, out, stderr)
		case "rollback":
			s.Canary.Remaining, s.Canary.Pending = 0, ""
			s.Canary.Status, s.Canary.Reason = "rolled_back", "operator rollback"
			if s.Report.Decision == "awaiting_holdout" {
				s.Report.Decision = "abandoned"
			}
			changed = true
		}
		if changed {
			if err := saveState(dir, s); err != nil {
				return err
			}
		}
		return writeJSON(out, struct {
			Project string      `json:"project"`
			Round   int         `json:"round"`
			Report  report      `json:"report"`
			Canary  canaryState `json:"canary"`
		}{s.Project, s.Round, s.Report, s.Canary})
	})
}

func parseOptions(op string, args []string, stderr io.Writer) (options, error) {
	var opts options
	flags := flag.NewFlagSet(op, flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.StringVar(&opts.root, "root", "", "existing canonical project workspace")
	flags.StringVar(&opts.project, "project", "", "pseudonymous project identifier")
	if op != "collect" {
		flags.StringVar(&opts.state, "state", "", "existing private campaign directory outside the workspace")
	}
	switch op {
	case "plan", "evaluate":
		flags.StringVar(&opts.input, "input", "-", "sanitized NDJSON file or - for stdin")
	case "collect":
		flags.StringVar(&opts.input, "input", "-", "go-cli prompt --output json capture or - for stdin")
		flags.StringVar(&opts.cliSHA, "cli-sha256", "", "trusted go-cli executable SHA-256")
		flags.StringVar(&opts.variant, "variant", baselinePolicy, "experiment variant")
	case "arm":
		flags.StringVar(&opts.variant, "variant", "", "explicitly opt in to the eligible candidate")
	case "canary", "status", "rollback":
	default:
		return options{}, fmt.Errorf("unknown project learning command %q", op)
	}
	if op == "collect" || op == "canary" {
		flags.StringVar(&opts.promptFile, "prompt-file", "", "local file with the exact submitted CLI prompt")
		flags.StringVar(&opts.task.Task, "task", "", "pseudonymous task identifier")
		flags.StringVar(&opts.task.Family, "family", "", "pseudonymous task family")
		flags.StringVar(&opts.task.Workload, "workload-sha256", "", "SHA-256 of the agreed sanitized workload descriptor")
		flags.StringVar(&opts.setup, "setup-sha256", "", "SHA-256 of the current experiment setup descriptor")
	}
	if op == "arm" || op == "canary" {
		flags.StringVar(&opts.cli, "cli", "", "operator-selected canonical absolute path to the trusted go-cli binary")
	}
	if err := flags.Parse(args); err != nil {
		return options{}, err
	}
	if flags.NArg() != 0 {
		return options{}, errors.New("unexpected positional arguments")
	}
	return opts, nil
}

func useInput(path string, stdin io.Reader, fn func(io.Reader) error) error {
	if path == "-" {
		return fn(stdin)
	}
	raw, err := readBoundedFile(path, maxTraceBytes)
	if err != nil {
		return err
	}
	return fn(bytes.NewReader(raw))
}

func promptText(path string) (string, error) {
	raw, err := readBoundedFile(path, 32<<10)
	if err != nil {
		return "", err
	}
	text := strings.TrimRight(string(raw), "\n")
	if strings.TrimSpace(text) == "" || strings.IndexByte(text, 0) >= 0 || !utf8.ValidString(text) {
		return "", errors.New("a nonempty text prompt is required")
	}
	return text, nil
}
