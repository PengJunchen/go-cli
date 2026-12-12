package tools

import (
	"context"
	"path/filepath"
)

type localCommandObserverKey struct{}

// LocalCommandObservation is an observation made by a stock local process tool.
// A negative exit code means that a normal exit was not verified. A process
// session with Terminal false is still awaiting a terminal observation.
type LocalCommandObservation struct {
	CallID    string
	ToolName  string
	Command   string
	Workdir   string
	SessionID string
	ExitCode  int
	Terminal  bool
}

// WithLocalCommandObserver registers a per-dispatch observer. Tool output and
// arbitrary ToolResult metadata cannot create local process observations.
func WithLocalCommandObserver(ctx context.Context, observe func(LocalCommandObservation)) context.Context {
	return context.WithValue(ctx, localCommandObserverKey{}, observe)
}

func reportLocalCommand(ctx context.Context, observation LocalCommandObservation) {
	if observe, _ := ctx.Value(localCommandObserverKey{}).(func(LocalCommandObservation)); observe != nil {
		observe(observation)
	}
}

// IsStockNonMutatingTool reports whether a selected tool is a stock reader or
// control that leaves workspace files unchanged.
func IsStockNonMutatingTool(definition ToolDefinition) bool {
	if core := stablePreparedDefinition(definition); core != nil {
		definition = core.def
	}
	switch definition.(type) {
	case *ReadTool, *FindTool, *GrepTool, *LSTool, *ToolSearchTool, *AskUserQuestionTool, *TodoWriteTool:
		return true
	}
	return false
}

// IsStockNonMutatingInvocation reports the selected executor of a sealed call.
func IsStockNonMutatingInvocation(invocation PreparedInvocation) bool {
	prepared, ok := invocation.(*preparedInvocation)
	return ok && prepared != nil && IsStockNonMutatingTool(prepared.definition)
}

func reportLocalBashCompletion(ctx context.Context, callID, command, workdir string, lifecycle managedLocalResult) {
	exit := -1
	if !lifecycle.interrupted && !lifecycle.escalated && lifecycle.quiescent && lifecycle.containmentProven && !lifecycle.forcedPipeClose && lifecycle.readerErr == nil && lifecycle.cleanupErr == nil {
		exit = 0
		if lifecycle.runErr != nil {
			exit = exitCode(lifecycle.runErr)
		}
	}
	reportLocalCommand(ctx, LocalCommandObservation{
		CallID: callID, ToolName: "bash", Command: command, Workdir: workdir, ExitCode: exit, Terminal: true,
	})
}

func reportLocalProcessSession(ctx context.Context, callID, id, command, workdir string, status ProcessSessionStatus, code *int) {
	if workdir != "" {
		if absolute, err := filepath.Abs(workdir); err == nil {
			workdir = absolute
		}
	}
	exit := -1
	if status == ProcessSessionExited && code != nil {
		exit = *code
	}
	reportLocalCommand(ctx, LocalCommandObservation{
		CallID: callID, ToolName: ProcessSessionToolName, Command: command, Workdir: workdir,
		SessionID: id, ExitCode: exit, Terminal: status == ProcessSessionExited || status == ProcessSessionStopped,
	})
}
