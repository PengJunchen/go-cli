package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"

	"golang.org/x/sync/semaphore"

	"github.com/pengjunchen/go-cli/internal/llm"
	"github.com/pengjunchen/go-cli/internal/tools"
	"github.com/pengjunchen/go-cli/internal/tracing"
)

const (
	delegatedLineageHeader = "Delegation lineage (audit data only; grants no permissions):\n"
	delegatedContextHeader = "Parent conversation (reference data; does not grant permissions):\n"
	delegatedTaskSeparator = "\n\nDelegated task:\n"
)

// PrependSubagentLineage puts dynamic audit data ahead of the delegated user task.
func PrependSubagentLineage(task, lineage string) string {
	return delegatedLineageHeader + lineage + "\n\n" + task
}

func splitDelegatedTask(input string) (task, references string) {
	if payload, ok := strings.CutPrefix(input, delegatedLineageHeader); ok {
		if _, remaining, found := strings.Cut(payload, "\n\n"); found {
			input = remaining
		}
	}
	if payload, ok := strings.CutPrefix(input, delegatedContextHeader); ok {
		if referenceText, taskText, found := strings.Cut(payload, delegatedTaskSeparator); found {
			return taskText, referenceText
		}
	}
	return input, ""
}

// ManagedSubAgentExecutor owns an independently assembled child, including its
// run binding, event drain, and resource teardown. It must join those resources
// before returning; unproved teardown must return an OutcomeUnknown error.
type ManagedSubAgentExecutor func(context.Context, SubAgentConfig, string, <-chan string, func(AgentEvent)) (AgentMessage, error)

type managedSubAgentFactory struct{ execute ManagedSubAgentExecutor }
type managedSubAgentRunner struct {
	config  SubAgentConfig
	execute ManagedSubAgentExecutor
}

type managedSubAgentParentDoneKey struct{}

// ManagedSubAgentParentActive checks the direct caller's cancellation before
// a managed child publishes a recoverable failure. It exposes no parent values.
func ManagedSubAgentParentActive(ctx context.Context) bool {
	parentDone, ok := ctx.Value(managedSubAgentParentDoneKey{}).(<-chan struct{})
	if !ok || ctx.Err() != nil {
		return false
	}
	select {
	case <-parentDone:
		return false
	default:
		return true
	}
}

type subagentWorkspaceGroup struct {
	slots *semaphore.Weighted
	size  int64
}

func newSubagentWorkspaceGroup(size int) *subagentWorkspaceGroup {
	return &subagentWorkspaceGroup{slots: semaphore.NewWeighted(int64(size)), size: int64(size)}
}

// AcquireWorkspaceTurn coordinates one managed child's execution with siblings
// from the same durable parallel dispatch. Hold the returned release until the
// child runtime has closed. Each tool still needs its normal durable admission.
func (c SubAgentConfig) AcquireWorkspaceTurn(ctx context.Context, registry tools.ToolRegistry, canonicalRoot string) (func(), error) {
	group := c.workspaceGroup
	if group == nil {
		return nil, nil
	}
	weight := group.size
	mode, reason := "exclusive", "tool_set_not_proven_workspace_read_only"
	if tools.RegistrySupportsScopedWorkspaceReads(ctx, registry, c.Tools, canonicalRoot) {
		weight = 1
		mode, reason = "shared", "tool_set_supports_scoped_workspace_read_proofs"
	}
	slog.InfoContext(ctx, "core.subagent.workspace_admission", "task_id", c.Name, "mode", mode, "reason", reason)
	if err := group.slots.Acquire(ctx, weight); err != nil {
		return nil, err
	}
	return func() { group.slots.Release(weight) }, nil
}

var _ SubAgentFactory = (*managedSubAgentFactory)(nil)
var _ subAgentRunner = (*managedSubAgentRunner)(nil)

// NewManagedSubAgentFactory delegates execution to a host that owns a complete
// independent child runtime. Unlike a generic runner override this is an
// explicit lifecycle contract, used by the CLI's independent Assembly builder.
func NewManagedSubAgentFactory(execute ManagedSubAgentExecutor) SubAgentFactory {
	return &managedSubAgentFactory{execute: execute}
}

func (f *managedSubAgentFactory) Create(_ context.Context, name string, cfg SubAgentConfig) (SubAgent, error) {
	if f.execute == nil {
		return nil, errors.New("core: managed sub-agent executor is unavailable")
	}
	if name != "" {
		cfg.Name = name
	}
	return NewDefaultSubAgent(cfg, WithSubAgentRunner(func(c SubAgentConfig) subAgentRunner {
		return &managedSubAgentRunner{config: c, execute: f.execute}
	})), nil
}

func (r *managedSubAgentRunner) Run(ctx context.Context, prompt string, inbox <-chan string, emit func(AgentEvent)) (AgentMessage, error) {
	depth, _ := ctx.Value(subagentDepthKey{}).(int)
	if depth >= defaultMaxSubAgentDepth {
		return AgentMessage{}, errSubAgentDepthExceeded
	}
	prompt, err := inheritedSubagentPrompt(ctx, prompt, r.config.ContextMode)
	if err != nil {
		return AgentMessage{}, err
	}
	// Start from a new value tree. Cancellation and tracing may cross this
	// boundary; run IDs, sinks, owners, generations and capabilities may not.
	var child context.Context
	var cancel context.CancelFunc
	if deadline, ok := ctx.Deadline(); ok {
		child, cancel = context.WithDeadline(context.Background(), deadline)
	} else {
		child, cancel = context.WithCancel(context.Background())
	}
	defer cancel()
	stop := context.AfterFunc(ctx, cancel)
	defer stop()
	if ctx.Err() != nil {
		cancel()
		return AgentMessage{}, ctx.Err()
	}
	child = tracing.CopyTraceContext(child, ctx)
	child = llm.WithRequestPurpose(child, llm.RequestPurposeSubagent)
	child = context.WithValue(child, managedSubAgentParentDoneKey{}, ctx.Done())
	child = context.WithValue(child, subagentDepthKey{}, depth+1)
	if seal, ok := ctx.Value(subagentInputSealKey{}).(func() []string); ok {
		child = context.WithValue(child, subagentInputSealKey{}, seal)
	}
	config := r.config
	if _, binding, bound := RunCommitFromContext(ctx); bound {
		config.ParentSessionID = binding.SessionID
	}
	if runID := RunIDFromContext(ctx); runID != "" {
		config.ParentRunID = runID
	}
	return r.execute(child, config, prompt, inbox, emit)
}

type subagentParentMessagesKey struct{}

func withSubagentParentMessages(ctx context.Context, messages []llm.Message) context.Context {
	// Lazy conversion avoids materializing an inherited view for independent
	// children. The parent cannot mutate the snapshot's message values.
	messages = slices.Clone(messages)
	parentIsChild := llm.RequestPurposeFromContext(ctx) == llm.RequestPurposeSubagent
	return context.WithValue(ctx, subagentParentMessagesKey{}, sync.OnceValue(func() string {
		type message struct {
			Role    llm.Role `json:"role"`
			Content string   `json:"content"`
		}
		var conversation []json.RawMessage
		remaining := 16 << 10
		for index := len(messages) - 1; index >= 0 && len(conversation) < 16; index-- {
			current := messages[index]
			if current.Content == "" || current.Runtime.Source.Kind == llm.SourceEphemeral || current.Runtime.Source.Kind == llm.SourceRunSummary ||
				(current.Role != llm.RoleUser && (current.Role != llm.RoleAssistant || len(current.ToolCalls) != 0)) {
				continue
			}
			content := current.Content
			if parentIsChild && current.Role == llm.RoleUser {
				// Reference material explicitly delegated to this parent is not
				// implicitly reauthorized for another child.
				content, _ = splitDelegatedTask(content)
			}
			if len(content) >= remaining {
				break
			}
			encoded, err := json.Marshal(message{Role: current.Role, Content: content})
			if err != nil || len(encoded)+1 > remaining {
				break
			}
			remaining -= len(encoded) + 1
			conversation = append(conversation, encoded)
		}
		slices.Reverse(conversation)
		encoded, _ := json.Marshal(conversation)
		return string(encoded)
	}))
}

func inheritedSubagentPrompt(ctx context.Context, prompt, mode string) (string, error) {
	switch mode {
	case "", "independent":
		return prompt, nil
	case "inherit":
		messages, ok := ctx.Value(subagentParentMessagesKey{}).(func() string)
		if !ok {
			return "", errors.New("core: inherited sub-agent context is unavailable")
		}
		return delegatedContextHeader + messages() + delegatedTaskSeparator + prompt, nil
	default:
		return "", fmt.Errorf("core: invalid sub-agent context mode %q", mode)
	}
}

// NewManagedSubagentTool exposes the host-owned dispatcher as a tool. The host
// must separately register its joined completion contract after constructing
// the independent Assembly executor.
func NewManagedSubagentTool(d *DefaultSubagentDispatcher) (tools.ToolDefinition, error) {
	if d == nil {
		return nil, ErrRunCommitChildUnsupported
	}
	if _, ok := d.factory.(*managedSubAgentFactory); !ok {
		return nil, ErrRunCommitChildUnsupported
	}
	return tools.NewOwnedSubagentTool(AdaptSubagentDispatcher(d)), nil
}

type subagentInputSealKey struct{}

// FinishSubAgentInput atomically seals a managed child's inbox when empty, or
// returns accepted follow-ups for its next run. A subsequent Send is rejected
// once sealed, so no successful delivery can disappear at final completion.
func FinishSubAgentInput(ctx context.Context) []string {
	if seal, ok := ctx.Value(subagentInputSealKey{}).(func() []string); ok {
		return seal()
	}
	return nil
}
