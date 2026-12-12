package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/pengjunchen/go-cli/internal/config"
	"github.com/pengjunchen/go-cli/internal/core"
	"github.com/pengjunchen/go-cli/internal/llm"
	"github.com/pengjunchen/go-cli/internal/session"
	"github.com/pengjunchen/go-cli/internal/tools"
	"github.com/pengjunchen/go-cli/internal/tracing"
)

// Prompt command constants. They live in one place so the scanner does not
// flag them as scattered hardcoded values.
const (
	// promptDefaultProvider is the provider name used when neither the
	// -provider flag nor the loaded configuration specifies one.
	promptDefaultProvider = "eino"
	// promptDefaultModel is the model name used when no model is resolved from
	// flags or configuration.
	promptDefaultModel = "gpt-4o-mini"

	// spanPromptRun is the top-level span emitted for a prompt run.
	spanPromptRun = "prompt.run"
	// spanPromptDispatch is the command dispatch span emitted for a prompt run.
	spanPromptDispatch = "command.dispatch"
	// spanPromptStop is the closedown span emitted after the harness stops.
	spanPromptStop = "harness.stop"
)

// promptCmd implements Command and runs an agent with a natural-language
// prompt. It wires the loaded configuration through an llm provider into the
// core agent harness and streams the resulting events to the output writer.
type promptCmd struct {
	out io.Writer
}

type cancelOnWriteError struct {
	mu     sync.Mutex
	writer io.Writer
	cancel context.CancelFunc
	err    error
}

func (writer *cancelOnWriteError) Write(data []byte) (int, error) {
	writer.mu.Lock()
	if writer.err != nil {
		err := writer.err
		writer.mu.Unlock()
		return 0, err
	}
	n, err := writer.writer.Write(data)
	if err == nil && n < len(data) {
		err = io.ErrShortWrite
	}
	if err != nil {
		writer.err = err
		cancel := writer.cancel
		writer.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		return n, err
	}
	writer.mu.Unlock()
	return n, nil
}

func (writer *cancelOnWriteError) Err() error {
	writer.mu.Lock()
	defer writer.mu.Unlock()
	return writer.err
}

// newPromptCmd creates a prompt command writing to out.
func newPromptCmd(out io.Writer) *promptCmd {
	return &promptCmd{out: out}
}

// Name implements Command.
func (c *promptCmd) Name() string { return "prompt" }

// Synopsis implements Command.
func (c *promptCmd) Synopsis() string { return "Run an agent with a natural-language prompt" }

type parsedPromptArgs struct {
	modelFlag       string
	providerFlag    string
	verboseFlag     bool
	outputMode      OutputMode
	approveMode     ApproveMode
	approveExplicit bool
	forkFlag        string
	resumeSession   string
	noSandbox       bool
	thinking        *llm.ThinkingLevel
	remaining       []string
}

func parsePromptArgs(args []string, out io.Writer) (parsedPromptArgs, error) {
	fs := flag.NewFlagSet("prompt", flag.ContinueOnError)
	fs.SetOutput(out)

	var parsed parsedPromptArgs
	var thinkingFlag string
	fs.StringVar(&thinkingFlag, "thinking", "", "reasoning effort: none|minimal|low|medium|high|max")
	fs.StringVar(&parsed.modelFlag, "model", "", "model name to use")
	fs.StringVar(&parsed.providerFlag, "provider", "", "provider name to use")
	fs.BoolVar(&parsed.verboseFlag, "verbose", false, "enable verbose output")
	fs.Var(&parsed.outputMode, "output", "output format: json|stream|text (default text)")
	fs.Var(&parsed.approveMode, "approve", "approval mode: auto|deny|ask (flag > approval.mode > ask)")
	fs.StringVar(&parsed.forkFlag, "fork", "", "fork from an existing session id")
	fs.StringVar(&parsed.resumeSession, "resume-session", "", "resume an exact durable physical session ID")
	fs.BoolVar(&parsed.noSandbox, "no-sandbox", false, "disable bash sandbox enforcement")
	if err := fs.Parse(args); err != nil {
		return parsed, newUsageError("prompt: %v", err)
	}
	var thinkingErr error
	fs.Visit(func(option *flag.Flag) {
		if option.Name == "approve" {
			parsed.approveExplicit = true
		}
		if option.Name == "thinking" {
			level, err := llm.ParseThinkingLevel(thinkingFlag)
			thinkingErr = err
			parsed.thinking = &level
		}
	})
	if thinkingErr != nil {
		return parsed, newUsageError("prompt: %v", thinkingErr)
	}
	parsed.remaining = fs.Args()
	if len(parsed.remaining) == 0 {
		return parsed, newUsageError("prompt: missing message argument")
	}
	return parsed, nil
}

// ParsePromptOutputMode parses prompt flags using the same flag definitions
// and positional stopping rules as the prompt command. remaining contains the
// message and any later positional arguments.
func ParsePromptOutputMode(args []string) (OutputMode, []string, error) {
	parsed, err := parsePromptArgs(args, io.Discard)
	return parsed.outputMode, parsed.remaining, err
}

// Run implements Command. It parses the -model, -provider and -verbose flags,
// resolves the chat model from the loaded *config.Config, wires it through the
// core agent harness, and streams the result to the output writer.
func (c *promptCmd) Run(ctx context.Context, cfg Config, args []string) (runErr error) {
	parsed, err := parsePromptArgs(args, c.out)
	if err != nil {
		return err
	}
	modelFlag := parsed.modelFlag
	providerFlag := parsed.providerFlag
	verboseFlag := parsed.verboseFlag
	outputMode := parsed.outputMode
	approveMode := parsed.approveMode
	forkFlag := parsed.forkFlag
	resumeSessionID := parsed.resumeSession
	noSandbox := parsed.noSandbox
	prompt := strings.Join(parsed.remaining, " ")

	var rc *config.Config
	if v, ok := cfg.(*config.Config); ok {
		rc = v
	}
	approveMode, err = resolveApprovalMode(rc, approveMode, parsed.approveExplicit)
	if err != nil {
		return err
	}
	if rc != nil && rc.Session.StorePath != "" && forkFlag != "" && resumeSessionID == "" {
		resumeSessionID, err = session.PhysicalSessionForEntry(ctx, rc.Session.StorePath, forkFlag)
		if err != nil {
			return newUsageError("prompt: %v", err)
		}
	}
	if resumeSessionID != "" && (rc == nil || rc.Session.StorePath == "") {
		return newUsageError("prompt: --resume-session requires session.store_path")
	}

	modelName := resolveModelName(modelFlag, rc)
	providerName := resolveProviderName(providerFlag, rc)

	span, spanCtx := tracing.SpanFromContext(ctx, spanPromptRun, tracing.SpanKindInternal)
	span.SetAttributes(
		tracing.Attribute{Key: "command_name", Value: c.Name()},
		tracing.SensitiveAttribute("args", args),
		tracing.Attribute{Key: "args_count", Value: len(args)},
		tracing.Attribute{Key: "prompt_length", Value: len(prompt)},
		tracing.Attribute{Key: "version", Value: Version},
	)
	defer func() {
		if runErr != nil {
			span.SetStatus(tracing.SpanStatusError, runErr.Error())
		} else {
			span.SetStatus(tracing.SpanStatusOK, "")
		}
		span.End()
	}()

	dispatchSpan, dispatchCtx := tracing.SpanFromContext(spanCtx, spanPromptDispatch, tracing.SpanKindInternal)
	dispatchSpan.SetAttributes(
		tracing.Attribute{Key: "command", Value: c.Name()},
		tracing.Attribute{Key: "model", Value: modelName},
		tracing.Attribute{Key: "provider", Value: providerName},
	)

	logger := slog.Default()
	logger.Info("cli_prompt_run",
		"op", "cli.prompt.run",
		"provider", providerName,
		"model", modelName,
		"verbose", verboseFlag,
	)

	// Assemble the full agent runtime with all production wiring (same as
	// interactive: model wrapping, tools, approval gates, retry/cost tracking,
	// output guards, subagent, compaction).
	assembleOpts := []AssembleOption{WithApproveMode(approveMode)}
	if parsed.thinking != nil {
		assembleOpts = append(assembleOpts, WithThinkingLevel(*parsed.thinking))
	}
	var durableSession *durableCLISession
	if rc != nil && rc.Session.StorePath != "" {
		durableSession, err = newDurableCLISession(dispatchCtx, rc.Session.StorePath, "prompt", resumeSessionID, "")
		if err != nil {
			return newExecutionError("prompt: prepare durable session", err)
		}
		if forkFlag != "" {
			if err := forkDurablePromptSession(dispatchCtx, durableSession, forkFlag); err != nil {
				return errors.Join(newExecutionError("prompt: fork durable history", err), durableSession.requestClose(context.WithoutCancel(dispatchCtx)))
			}
		}
		assembleOpts = append(assembleOpts, withDurableCLISession(durableSession))
	} else if forkFlag != "" {
		// --fork requires a session store to build the tree from.
		assembleOpts = append(assembleOpts, WithSessionPersistence(true))
	}
	processWorkspaceID := ""
	if durableSession != nil {
		processWorkspaceID = durableSession.workspaceID
	}
	processHost, err := NewProcessSessionInvocationHost(ctx, processWorkspaceID)
	if err != nil {
		return newExecutionError("prompt: create process-session host", err)
	}
	var assembly *AgentAssembly
	defer func() {
		runErr = errors.Join(runErr, processHost.Close(context.Background()))
		if assembly != nil {
			runErr = errors.Join(runErr, closeAssemblyForCommand(context.Background(), assembly, "prompt"))
		}
	}()
	assembleOpts = append(assembleOpts, WithProcessSessionInvocationHost(processHost))
	if noSandbox {
		assembleOpts = append(assembleOpts, WithNoSandbox())
	}
	assembly, err = AssembleAgent(dispatchCtx, rc, providerName, modelName, c.out,
		assembleOpts...)
	if err != nil {
		dispatchSpan.SetStatus(tracing.SpanStatusError, err.Error())
		dispatchSpan.End()
		return newExecutionError("prompt: assemble agent", err)
	}
	if assembly.PhysicalSessionID != "" {
		slog.Info("cli_prompt_durable_session", "physical_session_id", assembly.PhysicalSessionID)
		if outputMode == OutputText {
			if _, err := fmt.Fprintf(c.out, "Session ID: %s\n", assembly.PhysicalSessionID); err != nil {
				return newExecutionError("prompt: write session ID", err)
			}
		}
	}

	// Fork from an existing session: build a SessionTree from the store,
	// zero-copy branch at the requested entry, rebuild context, and inject
	// the resulting history into the agent.
	if forkFlag != "" && assembly.durableSession == nil {
		if err := c.forkSession(dispatchCtx, assembly, forkFlag); err != nil {
			dispatchSpan.SetStatus(tracing.SpanStatusError, err.Error())
			dispatchSpan.End()
			return newExecutionError("prompt: fork session", err)
		}
	}

	assembly.RefreshMemoryContext(dispatchCtx)
	var initialMemorySnapshot *session.PreparedSessionSnapshot
	runCtx, cancelRun := context.WithCancel(dispatchCtx)
	defer cancelRun()
	if assembly.durableSession != nil {
		var sink *session.SessionRunCommitSink
		runCtx, sink, err = assembly.durableSession.bindRun(runCtx)
		if err != nil {
			dispatchSpan.SetStatus(tracing.SpanStatusError, err.Error())
			dispatchSpan.End()
			return newExecutionError("prompt: bind durable run", err)
		}
		if err := hydrateDurableRunHistory(assembly.Agent, sink); err != nil {
			sink.CloseRunCommit()
			dispatchSpan.SetStatus(tracing.SpanStatusError, err.Error())
			dispatchSpan.End()
			return newExecutionError("prompt: hydrate durable history", err)
		}
		prepared, snapshotErr := assembly.durableSession.snapshotSelected()
		if snapshotErr != nil {
			sink.CloseRunCommit()
			return newExecutionError("prompt: capture memory source history", snapshotErr)
		}
		initialMemorySnapshot = &prepared
	}
	stream, err := assembly.Harness.Submit(runCtx, prompt)
	if err != nil {
		dispatchSpan.SetStatus(tracing.SpanStatusError, err.Error())
		dispatchSpan.End()
		return newExecutionError("prompt: submit", err)
	}

	out := &cancelOnWriteError{writer: c.out, cancel: cancelRun}
	outputErr := c.consumeEvents(out, stream.Events(), outputMode)
	result, err := stream.Result()
	if outputErr == nil && outputMode == OutputJSON {
		if gaps, ok := stream.(interface{ GapCount() uint64 }); ok && gaps.GapCount() > 0 {
			outputErr = json.NewEncoder(out).Encode(core.AgentEvent{Kind: "event_gap", Timestamp: time.Now(), IsError: true})
		}
	}
	if outputErr == nil {
		outputErr = out.Err()
	}
	var runErrors []error
	if outputErr != nil {
		runErrors = append(runErrors, newExecutionError("prompt: write output", outputErr))
	}
	if err != nil {
		runErrors = append(runErrors, newExecutionError("prompt", err))
	}
	if len(runErrors) == 0 {
		dispatchSpan.SetStatus(tracing.SpanStatusOK, "")
	} else {
		dispatchSpan.SetStatus(tracing.SpanStatusError, errors.Join(runErrors...).Error())
	}
	dispatchSpan.End()

	c.emitClosedown(spanCtx, c.Name())

	if len(runErrors) > 0 {
		return errors.Join(runErrors...)
	}
	memoryResult := core.Result{Message: result.Content}
	var processSessionDelivery *tools.ProcessSessionDelivery
	if source, ok := stream.(core.RunStatusSource); ok {
		memoryResult.StatusHandle = source.RunStatusHandle()
		if memoryResult.StatusHandle != nil {
			status := memoryResult.StatusHandle.Snapshot()
			memoryResult.RunID = status.RunID
			processSessionDelivery = status.ProcessSessionDelivery
		}
	}
	assembly.RecordCompletedMemory(dispatchCtx, memoryResult, initialMemorySnapshot, prompt)
	assembly.DrainMemory(dispatchCtx)
	if result.Content != "" {
		slog.Info("cli_prompt_complete",
			"op", "cli.prompt.complete",
			"result_len", len(result.Content),
		)
	}
	handoff, active, handoffErr := processHost.AcceptHandoff(assembly.ProcessSessionManager, memoryResult.RunID, processSessionDelivery)
	if handoffErr != nil {
		return newExecutionError("prompt: accept process-session handoff", handoffErr)
	}
	if active {
		if err := writeProcessSessionHandoff(c.out, outputMode, handoff); err != nil {
			return newExecutionError("prompt: write process-session handoff", err)
		}
		if err := processHost.WaitForRelease(ctx); err != nil {
			return newExecutionError("prompt: wait for process-session host release", err)
		}
	}
	return nil
}

func writeProcessSessionHandoff(out io.Writer, mode OutputMode, handoff tools.ProcessSessionHandoff) error {
	switch mode {
	case OutputJSON:
		return json.NewEncoder(out).Encode(handoff)
	case OutputStream:
		return nil
	default:
		if _, err := fmt.Fprintln(out); err != nil {
			return err
		}
		_, err := fmt.Fprintln(out, "Background process sessions are still running; press Ctrl+C to stop them.")
		return err
	}
}

// consumeEvents reads events from the stream and writes them to out according
// to the specified output mode.
func (c *promptCmd) consumeEvents(out io.Writer, events <-chan core.AgentEvent, mode OutputMode) error {
	switch mode {
	case OutputJSON:
		return c.consumeEventsJSON(out, events)
	case OutputStream:
		return c.consumeEventsStream(out, events)
	default:
		return c.consumeEventsText(out, events)
	}
}

// consumeEventsJSON writes each AgentEvent as a newline-delimited JSON object
// (NDJSON), suitable for programmatic consumption in CI/CD pipelines.
func (c *promptCmd) consumeEventsJSON(out io.Writer, events <-chan core.AgentEvent) error {
	enc := json.NewEncoder(out)
	var outputErr error
	for ev := range events {
		if err := enc.Encode(ev); err != nil {
			if outputErr == nil {
				outputErr = err
			}
		}
	}
	return outputErr
}

// consumeEventsStream outputs raw content suitable for piping to other tools.
// A complete message supplies content only when no fragments were streamed.
func (c *promptCmd) consumeEventsStream(out io.Writer, events <-chan core.AgentEvent) error {
	streaming := false
	var outputErr error
	for ev := range events {
		if ev.Kind == core.EventKindAssistantGenerationStarted || ev.Kind == core.EventKindToolRouteRejected || ev.Kind == core.EventKindVerificationRejected {
			streaming = false
		}
		if ev.Content == "" || ev.Kind == "done" {
			continue
		}
		if ev.Kind == "message" {
			if ev.Incremental {
				streaming = true
			} else {
				content := ev.Content
				if streaming {
					content = ""
				}
				if _, err := fmt.Fprintln(out, content); err != nil && outputErr == nil { //nolint:errcheck
					outputErr = err
				}
				streaming = false
				continue
			}
		}
		if _, err := fmt.Fprint(out, ev.Content); err != nil && outputErr == nil { //nolint:errcheck
			outputErr = err
		}
	}
	return outputErr
}

// consumeEventsText outputs human-readable text. Streams incremental tokens
// and prints complete messages with newlines.
func (c *promptCmd) consumeEventsText(out io.Writer, events <-chan core.AgentEvent) error {
	streaming := false
	var outputErr error
	for ev := range events {
		if ev.Content == "" || ev.Kind == "done" {
			continue
		}
		if ev.Incremental {
			streaming = true
			if _, err := fmt.Fprint(out, ev.Content); err != nil && outputErr == nil { //nolint:errcheck
				outputErr = err
			}
			continue
		}
		if streaming {
			if _, err := fmt.Fprintln(out); err != nil && outputErr == nil { //nolint:errcheck
				outputErr = err
			}
		} else {
			if _, err := fmt.Fprintf(out, "%s\n", ev.Content); err != nil && outputErr == nil { //nolint:errcheck
				outputErr = err
			}
		}
		streaming = false
	}
	if streaming {
		if _, err := fmt.Fprintln(out); err != nil && outputErr == nil { //nolint:errcheck
			outputErr = err
		}
	}
	return outputErr
}

// emitClosedown records the closedown span emitted once the harness has
// finished producing events for a prompt run.
func (c *promptCmd) emitClosedown(ctx context.Context, command string) {
	stopSpan, _ := tracing.SpanFromContext(ctx, spanPromptStop, tracing.SpanKindInternal)
	stopSpan.SetAttributes(
		tracing.Attribute{Key: "command", Value: command},
	)
	stopSpan.SetStatus(tracing.SpanStatusOK, "")
	stopSpan.End()
}

// forkSession builds a SessionTree from the assembled store, zero-copy branches
// at the requested session entry, rebuilds the context, and injects the
// resulting history into the agent. This enables headless continuation from any
// point in a previous conversation without affecting the original session.
func (c *promptCmd) forkSession(ctx context.Context, assembly *AgentAssembly, sessionID string) error {
	if assembly.SessionStore == nil {
		return fmt.Errorf("session store unavailable (configure session.store_path)")
	}

	treeBuilder := session.NewDefaultSessionTreeBuilder()
	sessionTree, err := treeBuilder.BuildFromStore(ctx, assembly.SessionStore)
	if err != nil {
		return fmt.Errorf("build session tree: %w", err)
	}
	if sessionTree.CurrentLeaf() == "" {
		return fmt.Errorf("session store is empty, nothing to fork from")
	}

	// Branch zero-copy repoints the leaf at the requested entry.
	if err := sessionTree.Branch(ctx, sessionID); err != nil {
		return fmt.Errorf("fork from session %q: %w", sessionID, err)
	}

	// Rebuild context for the forked branch.
	sc, err := sessionTree.BuildContext(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("rebuild context: %w", err)
	}

	assembly.Agent.SetHistory(session.EntriesToAgentMessages(sc.Messages))
	slog.Info("cli_prompt_fork", "op", "cli.prompt.fork", "session_id", sessionID, "messages", len(sc.Messages))
	return nil
}

// resolveModelName returns the effective model name, preferring the CLI flag
// and falling back to the loaded configuration, then to the default.
func resolveModelName(flagValue string, rc *config.Config) string {
	if flagValue != "" {
		return flagValue
	}
	if rc != nil {
		if rc.Provider.Model != "" {
			return rc.Provider.Model
		}
		if rc.Model.Name != "" {
			return rc.Model.Name
		}
	}
	return promptDefaultModel
}

// resolveProviderName returns the effective provider name, preferring the CLI
// flag and falling back to the loaded configuration, then to the default.
func resolveProviderName(flagValue string, rc *config.Config) string {
	if flagValue != "" {
		return flagValue
	}
	if rc != nil && rc.Provider.Name != "" {
		return rc.Provider.Name
	}
	return promptDefaultProvider
}

var _ Command = (*promptCmd)(nil)
