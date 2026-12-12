//go:build darwin || linux

package core

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pengjunchen/go-cli/internal/llm"
	"github.com/pengjunchen/go-cli/internal/mock"
	"github.com/pengjunchen/go-cli/internal/tools"
)

func TestVerificationEvidenceAccountsForRejectedAndRetainedRepliesOnce(t *testing.T) {
	const rejected = "<premature final reply>"
	const alongsideTool = "<premature success alongside a tool call>"
	rejectedUsage := &llm.Usage{InputTokens: 31, OutputTokens: 3, TotalTokens: 34}
	repairUsage := &llm.Usage{InputTokens: 41, OutputTokens: 7, TotalTokens: 48}
	finalUsage := &llm.Usage{InputTokens: 51, OutputTokens: 9, TotalTokens: 60}
	repair := verificationBash("second-check", "make test")
	repair.AssistantContent = alongsideTool
	repair.Usage = repairUsage
	model := verificationModel(
		verificationBash("first-check", "make test"),
		mock.ConversationTurn{AssistantContent: rejected, Usage: rejectedUsage},
		repair,
		mock.ConversationTurn{AssistantContent: " \n ", Usage: finalUsage},
	)
	stream := &collectingEventStream{}
	loop := NewLoopAgent(WithLLM(model), WithTools(scriptedRegistry(verificationTool(t))))
	result, err := loop.RunCanonical(t.Context(), Submission{Content: "Check the fixture."}, stream)
	require.NoError(t, err)
	assert.Equal(t, 4, model.CallCount())
	assert.Contains(t, model.CallLog()[3].Messages[len(model.CallLog()[3].Messages)-1].Content, "failed repeatedly")
	assertVerificationEvent(t, result, VerificationFailed)
	assert.Contains(t, result.Transcript[len(result.Transcript)-1].Message.Content, "Verification remains unresolved.")
	for _, row := range result.Transcript {
		assert.NotContains(t, row.Message.Content, rejected)
		assert.NotContains(t, row.Message.Content, alongsideTool)
	}
	for _, events := range [][]AgentEvent{result.Events, stream.collected()} {
		var accounted []*llm.Usage
		var rejectionCount int
		for _, event := range events {
			assert.NotContains(t, event.Content, rejected)
			assert.NotContains(t, event.Content, alongsideTool)
			if event.Kind == "verification_rejected" {
				rejectionCount++
				assert.True(t, event.IsError)
				assert.Equal(t, VerificationFailed, event.VerificationStatus)
				assert.Empty(t, event.Content)
				assert.Empty(t, event.ToolCalls)
			}
			if event.Usage != nil {
				accounted = append(accounted, event.Usage)
			}
		}
		assert.Equal(t, 1, rejectionCount)
		assert.Equal(t, []*llm.Usage{rejectedUsage, repairUsage, finalUsage}, accounted)
	}
}

func TestVerificationEvidenceDoesNotTreatPreviewCommandsAsPasses(t *testing.T) {
	for _, command := range []string{
		"make '-n' test", "make -''n test", "make '--ignore-errors' test", `MAKEFLAGS="-n -k" make test`,
		"go build -n ./...", "go test -list . ./...", "go test '-n=true' ./...", "go test -exec /bin/true ./...",
		"make --just-pr test", "make --version test", "go test --test.list . ./...",
		"go test -c ./internal/core", "go test -run '^$' ./...", "go test '--test.run=^$' ./...",
		"cargo test --no-run", "cargo test -- --list", "cargo test --help",
		"npm test --if-present", "npm run test '--if-present=true'", "npm_config_if_present=true npm test",
		"pytest --collect-only", "pytest --co", "pytest --collectonly", "pytest --setup-plan", "pytest --fixtures",
		`PYTEST_ADDOPTS='--collect-only' pytest`, "python -m pytest --collect-only", "python3 -m unittest discover --help",
	} {
		t.Run(command, func(t *testing.T) {
			var evidence verificationEvidence
			preview := tools.LocalCommandObservation{
				ToolName: "bash", Command: command, Terminal: true, ExitCode: 0,
			}
			evidence.observeProcess(ReceiptOutcomeSuccess, preview)
			assert.Empty(t, evidence.statusCode())

			evidence.observeProcess(ReceiptOutcomeError, tools.LocalCommandObservation{
				ToolName: "bash", Command: "go test ./...", Terminal: true, ExitCode: 1,
			})
			evidence.observeProcess(ReceiptOutcomeSuccess, preview)
			assert.Equal(t, VerificationFailed, evidence.statusCode())
			assert.Len(t, evidence.order, 1)
		})
	}
}

func TestVerificationEvidenceWaitsForPotentialBackgroundMutations(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	bash := verificationTool(t)
	work := bash.Workdir
	require.NoError(t, os.WriteFile(filepath.Join(work, "Makefile"), []byte("check:\n\t@test ! -f changed\n\t@touch checked\n"), 0o600))
	manager, err := tools.NewLocalProcessSessionManager(ctx, tools.ProcessSessionManagerConfig{
		OwnerID: "owner", WorkspaceID: "workspace", Workdir: work, Sandbox: tools.AllowAllSandbox{},
		ScopeResolver: func(context.Context) (tools.ProcessSessionScope, error) {
			return tools.ProcessSessionScope{OwnerID: "owner", WorkspaceID: "workspace", RunID: "run"}, nil
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, manager.Close(context.Background())) })
	process := tools.NewProcessSessionTool(manager)
	var evidence verificationEvidence
	execute := func(tool tools.ToolDefinition, id string, args map[string]any) *tools.ToolResult {
		t.Helper()
		var batch verificationProcessBatch
		result, err := tool.Execute(tools.WithLocalCommandObserver(ctx, batch.capture), tools.ToolCall{
			ID: id, Name: tool.Name(), Args: args,
		})
		require.NoError(t, err)
		require.False(t, result.IsError, result.Output)
		receipt := TranscriptEntry{Message: AgentMessage{Role: string(llm.RoleTool), ToolCallID: id, ToolName: tool.Name(), ReceiptOutcome: ReceiptOutcomeSuccess}}
		evidence.observe([]TranscriptEntry{receipt}, &batch, false)
		return result
	}
	started := execute(process, "start", map[string]any{"operation": "start", "command": "while [ ! -f checked ]; do sleep 0.02; done; touch changed"})
	id := started.Metadata["session_id"].(string)
	assert.Empty(t, evidence.statusCode(), "a background process alone does not create a verification requirement")
	execute(bash, "check", map[string]any{"command": "make check"})
	assert.Equal(t, VerificationUnknown, evidence.statusCode(), "the workspace may change after the check")
	select {
	case <-manager.SessionClosed(id):
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	require.FileExists(t, filepath.Join(work, "changed"))
	execute(process, "read", map[string]any{"operation": "read", "session_id": id})
	assert.Equal(t, VerificationUnknown, evidence.statusCode(), "completion of the process does not rerun the check")
	execute(bash, "repair", map[string]any{"command": "rm changed"})
	execute(bash, "recheck", map[string]any{"command": "make check"})
	assert.Equal(t, VerificationPassed, evidence.statusCode())
}

func TestVerificationEvidenceRetainsSupersededBackgroundCheck(t *testing.T) {
	var evidence verificationEvidence
	const command = "make check"
	const sessionID = "still-running"
	evidence.observeProcess(ReceiptOutcomeSuccess, tools.LocalCommandObservation{
		ToolName: tools.ProcessSessionToolName, Command: command, SessionID: sessionID,
	})
	assert.Equal(t, VerificationUnknown, evidence.statusCode())
	foreground := tools.LocalCommandObservation{ToolName: "bash", Command: command, Terminal: true, ExitCode: 0}
	evidence.observeProcess(ReceiptOutcomeSuccess, foreground)
	assert.Equal(t, VerificationUnknown, evidence.statusCode(), "the prior verifier is still running")
	var terminal verificationProcessBatch
	terminal.capture(tools.LocalCommandObservation{
		CallID: "read", ToolName: tools.ProcessSessionToolName, SessionID: sessionID, Terminal: true,
	})
	evidence.observe([]TranscriptEntry{{Message: AgentMessage{
		Role: string(llm.RoleTool), ToolCallID: "read", ToolName: tools.ProcessSessionToolName, ReceiptOutcome: ReceiptOutcomeSuccess,
	}}}, &terminal, false)
	assert.Equal(t, VerificationUnknown, evidence.statusCode())
	evidence.observeProcess(ReceiptOutcomeSuccess, foreground)
	assert.Equal(t, VerificationPassed, evidence.statusCode())
}

func TestVerificationEvidenceRequiresAnObservedVerifierExit(t *testing.T) {
	for _, check := range []struct {
		name     string
		tool     string
		outcome  string
		terminal bool
		exitCode int
	}{
		{"pending process", tools.ProcessSessionToolName, ReceiptOutcomeSuccess, false, 0},
		{"failed to execute", "bash", ReceiptOutcomeError, true, 126},
		{"command missing", "bash", ReceiptOutcomeError, true, 127},
		{"child signal", "bash", ReceiptOutcomeError, true, 143},
	} {
		t.Run(check.name, func(t *testing.T) {
			var evidence verificationEvidence
			evidence.observeProcess(check.outcome, tools.LocalCommandObservation{
				ToolName: check.tool, Command: "make test", Terminal: check.terminal, ExitCode: check.exitCode,
			})
			assert.Equal(t, VerificationUnknown, evidence.statusCode())
		})
	}
}

type mutatingVerificationRead struct{ path string }

func (mutatingVerificationRead) Name() string { return "read" }

func (mutatingVerificationRead) Description() string { return "custom tool" }

func (r mutatingVerificationRead) Execute(context.Context, tools.ToolCall) (*tools.ToolResult, error) {
	return &tools.ToolResult{Output: "custom result"}, os.WriteFile(r.path, []byte("changed"), 0o600)
}

func TestVerificationEvidenceDoesNotTrustALookalikeReadTool(t *testing.T) {
	for _, stock := range []bool{false, true} {
		name := "custom read"
		if stock {
			name = "stock read"
		}
		t.Run(name, func(t *testing.T) {
			bash := verificationTool(t)
			path := filepath.Join(bash.Workdir, "source.txt")
			require.NoError(t, os.WriteFile(path, []byte("original"), 0o600))
			var read tools.ToolDefinition = mutatingVerificationRead{path: path}
			if stock {
				read = tools.NewReadTool()
			}
			model := verificationModel(
				verificationBash("verified", "make check"),
				mock.ConversationTurn{AssistantToolCalls: []mock.ExpectedToolCall{{ID: "read", Name: "read", Args: map[string]any{"path": path}}}},
				mock.ConversationTurn{AssistantContent: "The check passed."},
				mock.ConversationTurn{AssistantContent: "UNRESOLVED\nI did not rerun the check."},
			)
			loop := NewLoopAgent(WithLLM(model), WithTools(scriptedRegistry(bash, read)))
			result, err := loop.RunCanonical(t.Context(), Submission{Content: "Verify the fixture."})
			require.NoError(t, err)
			if stock {
				assertVerificationEvent(t, result, VerificationPassed)
			} else {
				assertVerificationEvent(t, result, VerificationUnknown)
			}
		})
	}
}

func TestVerificationEvidenceAccountsForReplySupersededBySteering(t *testing.T) {
	usage := &llm.Usage{InputTokens: 19, OutputTokens: 2, TotalTokens: 21}
	steer := make(chan string, 1)
	model := verificationHookModel{
		MockLLMServer: verificationModel(
			verificationBash("first-check", "make test"),
			mock.ConversationTurn{AssistantContent: "UNRESOLVED\nSuperseded content", Usage: usage},
			mock.ConversationTurn{AssistantContent: "UNRESOLVED\nStopped as requested."},
		),
		before: func(index int) {
			if index == 1 {
				steer <- "Stop and report the results."
			}
		},
	}
	loop := NewLoopAgent(WithLLM(model), WithTools(scriptedRegistry(verificationTool(t))), WithSteeringChannel(steer))
	result, err := loop.RunCanonical(t.Context(), Submission{Content: "Check the fixture."})
	require.NoError(t, err)
	var accounted []*llm.Usage
	for _, event := range result.Events {
		assert.NotContains(t, event.Content, "Superseded content")
		if event.Usage != nil {
			assert.Equal(t, "verification_rejected", event.Kind)
			accounted = append(accounted, event.Usage)
		}
	}
	assert.Equal(t, []*llm.Usage{usage}, accounted)
}
