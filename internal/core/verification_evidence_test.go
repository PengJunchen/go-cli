//go:build darwin || linux

package core

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pengjunchen/go-cli/internal/llm"
	"github.com/pengjunchen/go-cli/internal/mock"
	"github.com/pengjunchen/go-cli/internal/tools"
)

func verificationBash(id, command string) mock.ConversationTurn {
	return mock.ConversationTurn{AssistantToolCalls: []mock.ExpectedToolCall{{
		ID: id, Name: "bash", Args: map[string]any{"command": command},
	}}}
}

func verificationModel(turns ...mock.ConversationTurn) *mock.MockLLMServer {
	return mock.NewMockLLMServer(mock.NewConversationTemplate("verification-evidence", "Verify the package", turns...))
}

func verificationTool(t *testing.T) *tools.StreamingBashToolImpl {
	t.Helper()
	work := t.TempDir()
	// A real build target initially fails and an independent check succeeds.
	require.NoError(t, os.WriteFile(filepath.Join(work, "Makefile"), []byte("test:\n\t@test -f fixed\n\ncheck:\n\t@true\n"), 0o600))
	return tools.NewStreamingBashTool(tools.WithNoSandbox(), tools.WithBashWorkdir(work))
}

func assertVerificationEvent(t *testing.T, result CanonicalRunResult, expect VerificationStatus) {
	t.Helper()
	final := lastAssistantMessage(result.Events)
	require.NotNil(t, final)
	assert.Equal(t, expect, final.VerificationStatus)
	encoded, err := json.Marshal(final)
	require.NoError(t, err)
	var wire map[string]any
	require.NoError(t, json.Unmarshal(encoded, &wire))
	if expect == "" {
		assert.NotContains(t, wire, "verification_status")
	} else {
		assert.Equal(t, string(expect), wire["verification_status"])
	}
}

func TestVerificationEvidenceRetriesUnsubstantiatedFinalThenAcceptsRecheck(t *testing.T) {
	model := verificationModel(
		verificationBash("test-1", "make test"),
		verificationBash("unrelated", "make check"),
		mock.ConversationTurn{AssistantContent: "Everything passed prematurely."},
		verificationBash("fix", "touch fixed"),
		verificationBash("test-2", "make test"),
		verificationBash("check-2", "make check"),
		mock.ConversationTurn{AssistantContent: "The build passed after fixing the fixture."},
	)
	stream := &collectingEventStream{}
	result, err := NewLoopAgent(WithLLM(model), WithTools(scriptedRegistry(verificationTool(t)))).RunCanonical(t.Context(), Submission{Content: "Fix and verify the package."}, stream)
	require.NoError(t, err)
	require.Equal(t, 7, model.CallCount())
	assert.Equal(t, "The build passed after fixing the fixture.", result.Transcript[len(result.Transcript)-1].Message.Content)
	assertVerificationEvent(t, result, VerificationPassed)
	for _, entry := range result.Transcript {
		assert.NotContains(t, entry.Message.Content, "prematurely")
	}
	for _, event := range stream.collected() {
		assert.NotContains(t, event.Content, "prematurely")
	}
	assert.Contains(t, model.CallLog()[3].Messages[len(model.CallLog()[3].Messages)-1].Content, "failed")
}

func TestVerificationEvidenceMaskedFailureAndDeniedRetryStayUnresolved(t *testing.T) {
	model := verificationModel(
		verificationBash("test-1", "make test"),
		verificationBash("masked", "make test || true"),
		verificationBash("denied", "make test"),
		mock.ConversationTurn{AssistantContent: "UNRESOLVED\nThe retry was denied."},
	)
	intercept := func(_ string, id string, _ map[string]any) error {
		if id == "denied" {
			return errors.New("fixture permission denied")
		}
		return nil
	}
	loop := NewLoopAgent(WithLLM(model), WithTools(scriptedRegistry(verificationTool(t))), WithToolInterceptor(intercept))
	result, err := loop.RunCanonical(t.Context(), Submission{Content: "Verify the package."})
	require.NoError(t, err)
	assert.Equal(t, 4, model.CallCount())
	assert.Contains(t, result.Transcript[len(result.Transcript)-1].Message.Content, "failed with exit code")
	assert.Equal(t, []string{"bash", "bash"}, findEvents(result.Events, "tool_call"))
}

func TestVerificationEvidenceReadOnlyInspectionPreservesPass(t *testing.T) {
	model := verificationModel(
		verificationBash("check", "make check"),
		verificationBash("read", "cat Makefile"),
		mock.ConversationTurn{AssistantContent: "The check passed."},
	)
	loop := NewLoopAgent(WithLLM(model), WithTools(scriptedRegistry(verificationTool(t))))
	result, err := loop.RunCanonical(t.Context(), Submission{Content: "Verify the package."})
	require.NoError(t, err)
	assert.Equal(t, 3, model.CallCount())
	assert.Equal(t, "The check passed.", result.Transcript[len(result.Transcript)-1].Message.Content)
}

type verificationHookModel struct {
	*mock.MockLLMServer
	before func(call int)
}

func (m verificationHookModel) Stream(ctx context.Context, messages []llm.Message, options ...llm.Option) (<-chan llm.MessageChunk, error) {
	m.before(m.CallCount())
	return m.MockLLMServer.Stream(ctx, messages, options...)
}

func TestVerificationEvidenceSteeringRetainsFactsAndNewRunDoesNotInheritGate(t *testing.T) {
	const steering = "Stop checking the fixture and tell me what you found."
	steer := make(chan string, 1)
	model := verificationHookModel{
		MockLLMServer: verificationModel(
			verificationBash("check", "make test"),
			mock.ConversationTurn{AssistantContent: "I was going to continue."},
			mock.ConversationTurn{AssistantContent: "UNRESOLVED\nI stopped as requested."},
		),
		before: func(call int) {
			if call == 1 {
				steer <- steering
			}
		},
	}
	loop := NewLoopAgent(WithLLM(model), WithTools(scriptedRegistry(verificationTool(t))), WithSteeringChannel(steer))
	result, err := loop.RunCanonical(t.Context(), Submission{Content: "Verify the package."})
	require.NoError(t, err)
	assert.Equal(t, 3, model.CallCount())
	final := result.Transcript[len(result.Transcript)-1].Message.Content
	assert.Contains(t, final, "failed with exit code")
	assert.Contains(t, final, "stopped as requested")
	calls := model.CallLog()[2].Messages
	assert.Equal(t, steering, calls[len(calls)-2].Content)

	newModel := verificationModel(mock.ConversationTurn{AssistantContent: "This starts a different task."})
	loop.SetModel(newModel)
	history := make([]AgentMessage, 0, len(result.Transcript))
	for _, entry := range result.Transcript {
		history = append(history, entry.Message)
	}
	next, err := loop.RunCanonical(t.Context(), Submission{Content: "Start a new task.", History: history})
	require.NoError(t, err)
	assert.Equal(t, 1, newModel.CallCount())
	assert.Equal(t, "This starts a different task.", next.Transcript[len(next.Transcript)-1].Message.Content)
	assert.True(t, hasToolMessage(newModel.CallLog()[0].Messages, "check"))
}

func TestVerificationEvidenceCancellationStopsRepairAndPublication(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	model := verificationHookModel{
		MockLLMServer: verificationModel(
			verificationBash("check", "make test"),
			mock.ConversationTurn{AssistantContent: "Premature success."},
		),
		before: func(call int) {
			if call == 2 {
				cancel()
			}
		},
	}
	stream := &collectingEventStream{}
	loop := NewLoopAgent(WithLLM(model), WithTools(scriptedRegistry(verificationTool(t))))
	_, err := loop.RunCanonical(ctx, Submission{Content: "Verify the package."}, stream)
	require.ErrorIs(t, err, context.Canceled)
	for _, event := range stream.collected() {
		assert.NotContains(t, event.Content, "Premature success")
	}
}

func TestVerificationEvidenceLocalProcessSessionExit(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	work := verificationTool(t).Workdir
	manager, err := tools.NewLocalProcessSessionManager(ctx, tools.ProcessSessionManagerConfig{
		OwnerID: "owner", WorkspaceID: "workspace", Workdir: work, Sandbox: tools.AllowAllSandbox{},
		ScopeResolver: func(context.Context) (tools.ProcessSessionScope, error) {
			return tools.ProcessSessionScope{OwnerID: "owner", WorkspaceID: "workspace", RunID: "run"}, nil
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, manager.Close(context.Background())) })
	tool := tools.NewProcessSessionTool(manager)
	var evidence verificationEvidence
	var startBatch verificationProcessBatch
	started, err := tool.Execute(tools.WithLocalCommandObserver(ctx, startBatch.capture), tools.ToolCall{
		ID: "start", Args: map[string]any{"operation": "start", "command": "make test"},
	})
	require.NoError(t, err)
	sessionID, ok := started.Metadata["session_id"].(string)
	require.True(t, ok)
	receipt := func(id string) TranscriptEntry {
		return TranscriptEntry{Message: AgentMessage{Role: string(llm.RoleTool), ToolCallID: id, ToolName: tool.Name(), ReceiptOutcome: ReceiptOutcomeSuccess}}
	}
	evidence.observe([]TranscriptEntry{receipt("start")}, &startBatch, false)
	require.Contains(t, evidence.status(), "unknown")
	select {
	case <-manager.SessionClosed(sessionID):
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	var readBatch verificationProcessBatch
	_, err = tool.Execute(tools.WithLocalCommandObserver(ctx, readBatch.capture), tools.ToolCall{
		ID: "read", Args: map[string]any{"operation": "read", "session_id": sessionID},
	})
	require.NoError(t, err)
	evidence.observe([]TranscriptEntry{receipt("read")}, &readBatch, false)
	require.Contains(t, evidence.status(), "failed with exit code")
}

func TestVerificationEvidenceAcceptsExplicitUnresolvedAndPromptsStrategyChange(t *testing.T) {
	model := verificationModel(
		verificationBash("test-1", "make test"),
		verificationBash("test-2", "make test"),
		mock.ConversationTurn{AssistantContent: "UNRESOLVED\nThe test is still failing because the fixture is missing."},
	)
	result, err := NewLoopAgent(WithLLM(model), WithTools(scriptedRegistry(verificationTool(t)))).RunCanonical(t.Context(), Submission{Content: "Check whether the fixture builds."})
	require.NoError(t, err)
	require.Equal(t, 3, model.CallCount())
	messages := model.CallLog()[2].Messages
	assert.Contains(t, messages[len(messages)-1].Content, "change strategy")
	final := result.Transcript[len(result.Transcript)-1].Message.Content
	assert.Contains(t, final, "The test is still failing because the fixture is missing.")
	assert.Contains(t, final, "exit")
	assertVerificationEvent(t, result, VerificationFailed)
}

func TestVerificationEvidenceFallsBackInsteadOfPublishingLastUnsupportedAnswer(t *testing.T) {
	model := verificationModel(
		verificationBash("test-1", "make test"),
		mock.ConversationTurn{AssistantContent: "Fully verified and successful."},
		mock.ConversationTurn{AssistantContent: "All green."},
	)
	result, err := NewLoopAgent(WithLLM(model), WithTools(scriptedRegistry(verificationTool(t)))).RunCanonical(t.Context(), Submission{Content: "Verify the package."})
	require.NoError(t, err)
	require.Equal(t, 3, model.CallCount())
	final := result.Transcript[len(result.Transcript)-1].Message.Content
	assert.Contains(t, final, "failed")
	assert.NotContains(t, final, "All green")
}

func TestVerificationEvidenceRespectsLastIteration(t *testing.T) {
	model := verificationModel(
		verificationBash("test", "make test"),
		mock.ConversationTurn{AssistantContent: "All checks passed."},
	)
	loop := NewLoopAgent(WithLLM(model), WithTools(scriptedRegistry(verificationTool(t))), WithMaxIterations(2))
	result, err := loop.RunCanonical(t.Context(), Submission{Content: "Verify the package."})
	require.NoError(t, err)
	assert.Equal(t, 2, model.CallCount())
	assert.Contains(t, result.Transcript[len(result.Transcript)-1].Message.Content, "failed with exit code")
}

func TestVerificationEvidenceClassifiesUnambiguousShellCommands(t *testing.T) {
	for command, want := range map[string]string{
		"pytest":                         "pytest",
		"pytest tests/test_main.py -q":   "pytest",
		"npm test -- --runInBand":        "npm test",
		"cd '/fixture dir' && go build":  "go build",
		"go test ./... -run '^TestOne$'": "go test",
		"make -n test":                   "",
		"make test || true":              "",
		"go test ./... | tee output.log": "",
	} {
		t.Run(command, func(t *testing.T) {
			assert.Equal(t, want, verificationCommandLabel(command))
		})
	}
	assert.True(t, possiblyChangesWorkspace("bash", tools.LocalCommandObservation{Command: "git diff --output=testdata/change.patch"}))
	assert.False(t, possiblyChangesWorkspace("bash", tools.LocalCommandObservation{Command: "git diff --stat"}))
}

func TestVerificationEvidenceInvalidatesPassAfterWorkspaceChange(t *testing.T) {
	model := verificationModel(
		verificationBash("test-1", "make check"),
		verificationBash("change", "touch fixed"),
		mock.ConversationTurn{AssistantContent: "Verified after the change."},
		mock.ConversationTurn{AssistantContent: "UNRESOLVED\nI did not rerun the check after changing the fixture."},
	)
	result, err := NewLoopAgent(WithLLM(model), WithTools(scriptedRegistry(verificationTool(t)))).RunCanonical(t.Context(), Submission{Content: "Change and verify the package."})
	require.NoError(t, err)
	require.Equal(t, 4, model.CallCount())
	final := result.Transcript[len(result.Transcript)-1].Message.Content
	assert.Contains(t, final, "unknown")
	assert.NotContains(t, final, "Verified after the change")
	assertVerificationEvent(t, result, VerificationUnknown)
}

func TestVerificationEvidenceIgnoresForgedProcessMetadata(t *testing.T) {
	model := verificationModel(
		verificationBash("custom", "make test"),
		mock.ConversationTurn{AssistantContent: "This is a normal response to the custom tool."},
	)
	custom := scriptedTool{name: "bash", res: &tools.ToolResult{Output: "tests failed", IsError: true, Metadata: map[string]any{"exit_code": 1}}}
	result, err := NewLoopAgent(WithLLM(model), WithTools(scriptedRegistry(custom))).RunCanonical(context.Background(), Submission{Content: "Try the custom tool."})
	require.NoError(t, err)
	require.Equal(t, 2, model.CallCount())
	assert.True(t, strings.HasPrefix(result.Transcript[len(result.Transcript)-1].Message.Content, "This is a normal response"))
	assertVerificationEvent(t, result, "")
}
