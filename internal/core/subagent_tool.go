package core

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/pengjunchen/go-cli/internal/tools"
)

// SubagentTask describes a unit of work delegated to a sub-agent.
type SubagentTask struct {
	// ContextMode selects independent (default) or inherited conversation data.
	ContextMode string
	// ID uniquely identifies the task and names the spawned sub-agent.
	ID string
	// Prompt is the instruction the sub-agent executes.
	Prompt string
	// SystemPrompt is an explicit system prompt for the sub-agent. When empty,
	// Role (if set) selects a role template; otherwise the default prompt is
	// used.
	SystemPrompt string
	// Role optionally selects a role template (researcher, implementer,
	// reviewer, tester) when SystemPrompt is empty.
	Role string
	// Tools lists the tool names available to the sub-agent.
	Tools []string
	// Model optionally overrides the LLM model used by the sub-agent. When
	// empty, the sub-agent inherits the parent model.
	Model string
	// MaxTurns bounds the sub-agent turn loop. Zero leaves it unset.
	MaxTurns int
}

// SubagentResult is the outcome of dispatching a SubagentTask.
type SubagentResult struct {
	// PhysicalSessionID identifies an independently resumable managed child.
	PhysicalSessionID string
	// TaskID links the result back to the originating task.
	TaskID string
	// Content is the final message produced by the sub-agent.
	Content string
	// Error carries any error the sub-agent reported.
	Error error
	// Duration is how long the dispatch took end to end.
	Duration time.Duration
}

// SubagentDispatcher manages sub-agent lifecycle and task dispatch.
type SubagentDispatcher interface {
	// Dispatch creates a sub-agent for the task, runs it to completion, and
	// returns the result.
	Dispatch(ctx context.Context, task SubagentTask) (SubagentResult, error)
	// ParallelDispatch dispatches all tasks concurrently and returns results
	// in input order. The first error encountered is returned (if any),
	// though all tasks are still attempted.
	ParallelDispatch(ctx context.Context, tasks []SubagentTask) ([]SubagentResult, error)
	// ListRunning returns the tasks currently in flight.
	ListRunning() []SubagentTask
}

// SubagentEventForwarder is a callback invoked for each event emitted by a
// running sub-agent. The taskID identifies which sub-agent produced the event,
// allowing callers to prefix or indent the output. When no forwarder is set,
// sub-agent events are drained silently.
type SubagentEventForwarder func(taskID string, ev AgentEvent)

// defaultMaxConcurrentSubagents bounds how many sub-agent runs may execute at
// once across both Dispatch and ParallelDispatch. It protects the host from
// resource exhaustion when many sub-tasks are dispatched concurrently.
const defaultMaxConcurrentSubagents = 5

// DefaultSubagentDispatcher is the default SubagentDispatcher. It uses a
// SubAgentFactory to spawn sub-agents, tracks in-flight tasks, and emits
// slog.Debug tracing around dispatch lifecycle events.
type DefaultSubagentDispatcher struct {
	factory SubAgentFactory
	onEvent SubagentEventForwarder

	mu      sync.Mutex
	running map[string]SubagentTask

	// sem is a buffered channel (capacity defaultMaxConcurrentSubagents) used
	// as a global concurrency semaphore. It is shared by Dispatch and
	// ParallelDispatch so that the in-flight sub-agent count never exceeds the
	// limit regardless of which entry point produced the work.
	sem chan struct{}
}

var _ SubagentDispatcher = (*DefaultSubagentDispatcher)(nil)

// NewDefaultSubagentDispatcher builds a dispatcher backed by factory. A nil
// factory falls back to the process-wide default SubAgentFactory.
func NewDefaultSubagentDispatcher(factory SubAgentFactory) *DefaultSubagentDispatcher {
	if factory == nil {
		factory = GetSubAgentFactory()
	}
	return &DefaultSubagentDispatcher{
		factory: factory,
		running: make(map[string]SubagentTask),
		sem:     make(chan struct{}, defaultMaxConcurrentSubagents),
	}
}

// SetEventForwarder registers a callback that receives every event emitted by
// running sub-agents. Pass nil to disable forwarding (events are drained
// silently). This is the integration seam for forwarding sub-agent events to
// the main EventStream or TUI.
func (d *DefaultSubagentDispatcher) SetEventForwarder(fn SubagentEventForwarder) {
	d.mu.Lock()
	d.onEvent = fn
	d.mu.Unlock()
}

// forwardEvents drains evCh, forwarding each event to the onEvent callback (if
// set) so sub-agent activity is visible to the parent. When no forwarder is
// registered, events are silently consumed.
func (d *DefaultSubagentDispatcher) forwardEvents(taskID string, evCh <-chan AgentEvent) {
	d.mu.Lock()
	fn := d.onEvent
	d.mu.Unlock()
	for ev := range evCh {
		if fn != nil {
			fn(taskID, ev)
		}
	}
}

// Dispatch creates a sub-agent for task, streams its events to a drain, waits
// for the final message, and returns the result. The task is tracked as
// running for the duration of the dispatch.
func (d *DefaultSubagentDispatcher) Dispatch(ctx context.Context, task SubagentTask) (result SubagentResult, dispatchErr error) {
	start := time.Now()
	managed := d.managesIndependentChildren()
	if _, _, bound := RunCommitFromContext(ctx); bound && !managed {
		return SubagentResult{TaskID: task.ID, Error: ErrRunCommitChildUnsupported, Duration: time.Since(start)}, ErrRunCommitChildUnsupported
	}
	slog.Debug("core.subagent_dispatcher.dispatch",
		"task_id", task.ID,
		"prompt_len", len(task.Prompt),
		"tools", len(task.Tools),
		"max_turns", task.MaxTurns,
	)

	config := SubAgentConfig{
		Name:               task.ID,
		SystemPrompt:       resolveSubAgentSystemPrompt(task),
		Role:               task.Role,
		CustomSystemPrompt: task.SystemPrompt != "",
		Tools:              resolveSubAgentTools(task),
		Model:              task.Model,
		MaxTurns:           task.MaxTurns,
		ContextMode:        task.ContextMode,
	}
	sub, err := d.factory.Create(ctx, task.ID, config)
	if err != nil {
		res := SubagentResult{TaskID: task.ID, Error: err, Duration: time.Since(start)}
		slog.Debug("core.subagent_dispatcher.create_failed", "task_id", task.ID, "error", err)
		return res, err
	}

	d.mu.Lock()
	d.running[task.ID] = task
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		delete(d.running, task.ID)
		d.mu.Unlock()
	}()

	if err := d.acquireSlot(ctx); err != nil {
		res := SubagentResult{TaskID: task.ID, Error: err, Duration: time.Since(start)}
		slog.Debug("core.subagent_dispatcher.sem_canceled", "task_id", task.ID, "error", err)
		return res, err
	}
	defer func() { d.releaseSlot(managed, dispatchErr) }()

	// Pass the parent ctx (which carries the tracer) to the sub-agent so it can
	// create child spans linked to the parent span for trace continuity.
	slog.Debug("core.subagent_dispatcher.tracer_inherit", "task_id", task.ID)
	evCh, err := sub.Run(ctx, task.Prompt)
	if err != nil {
		res := SubagentResult{TaskID: task.ID, Error: err, Duration: time.Since(start)}
		slog.Debug("core.subagent_dispatcher.run_failed", "task_id", task.ID, "error", err)
		return res, err
	}

	// Forward the event stream so the sub-agent is never blocked publishing
	// events while we wait for the final message. When an event forwarder is
	// registered, events are forwarded to the parent; otherwise they are
	// silently drained. A local WaitGroup (rather than a shared dispatcher
	// field) ensures concurrent Dispatch calls don't race on Add/Wait when the
	// counter transitions through zero.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		d.forwardEvents(task.ID, evCh)
	}()

	final, waitErr := sub.Wait(ctx)
	wg.Wait() // ensure all forwarded events are processed before returning
	if managed {
		final, waitErr = sub.Wait(context.WithoutCancel(ctx))
	}
	duration := time.Since(start)

	slog.Debug("core.subagent_dispatcher.complete",
		"task_id", task.ID,
		"duration", duration,
		"error", waitErr != nil,
	)

	return SubagentResult{
		PhysicalSessionID: subagentPhysicalSessionID(sub),
		TaskID:            task.ID,
		Content:           final.Content,
		Error:             waitErr,
		Duration:          duration,
	}, waitErr
}

// ListRunning returns the tasks whose dispatch callbacks have not returned.
// Pending cleanup retains its concurrency slot after the callback returns.
func (d *DefaultSubagentDispatcher) ListRunning() []SubagentTask {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]SubagentTask, 0, len(d.running))
	for _, t := range d.running {
		out = append(out, t)
	}
	return out
}

// ParallelDispatch dispatches all tasks concurrently using sync.WaitGroup,
// collects results preserving input order, and returns the first error
// encountered (if any). All tasks are attempted regardless of individual
// failures.
//
// Sub-agents are created sequentially for deterministic factory assignment.
// A managed durable runtime can coordinate workspace access within the group.
func (d *DefaultSubagentDispatcher) ParallelDispatch(ctx context.Context, tasks []SubagentTask) ([]SubagentResult, error) {
	if len(tasks) == 0 {
		return []SubagentResult{}, nil
	}
	managed := d.managesIndependentChildren()
	_, _, bound := RunCommitFromContext(ctx)
	if bound && !managed {
		return nil, ErrRunCommitChildUnsupported
	}
	cancelGroup := func() {}
	if managed {
		ctx, cancelGroup = context.WithCancel(ctx)
		defer cancelGroup()
	}
	var workspaceGroup *subagentWorkspaceGroup
	if bound && len(tasks) > 1 {
		workspaceGroup = newSubagentWorkspaceGroup(len(tasks))
	}

	// Create sub-agents sequentially for deterministic factory assignment.
	starts := make([]time.Time, len(tasks))
	subs := make([]SubAgent, len(tasks))
	createErrs := make([]error, len(tasks))
	for i, task := range tasks {
		starts[i] = time.Now()
		config := SubAgentConfig{
			workspaceGroup:     workspaceGroup,
			Name:               task.ID,
			SystemPrompt:       resolveSubAgentSystemPrompt(task),
			Role:               task.Role,
			CustomSystemPrompt: task.SystemPrompt != "",
			Tools:              resolveSubAgentTools(task),
			Model:              task.Model,
			MaxTurns:           task.MaxTurns,
			ContextMode:        task.ContextMode,
		}
		subs[i], createErrs[i] = d.factory.Create(ctx, task.ID, config)
	}

	// Run all sub-agents concurrently.
	results := make([]SubagentResult, len(tasks))
	var wg sync.WaitGroup
	var firstErr error
	var errMu sync.Mutex

	for i, task := range tasks {
		wg.Add(1)
		go func(idx int, t SubagentTask) {
			defer wg.Done()

			if createErrs[idx] != nil {
				results[idx] = SubagentResult{TaskID: t.ID, Error: createErrs[idx], Duration: time.Since(starts[idx])}
				errMu.Lock()
				if firstErr == nil {
					firstErr = createErrs[idx]
				}
				errMu.Unlock()
				return
			}

			d.mu.Lock()
			d.running[t.ID] = t
			d.mu.Unlock()
			defer func() {
				d.mu.Lock()
				delete(d.running, t.ID)
				d.mu.Unlock()
			}()

			if err := d.acquireSlot(ctx); err != nil {
				results[idx] = SubagentResult{TaskID: t.ID, Error: err, Duration: time.Since(starts[idx])}
				errMu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				errMu.Unlock()
				return
			}
			var waitErr error
			defer func() { d.releaseSlot(managed, waitErr) }()

			// Pass the parent ctx (which carries the tracer) to the sub-agent so
			// it can create child spans linked to the parent span for trace
			// continuity.
			slog.Debug("core.subagent_dispatcher.tracer_inherit", "task_id", t.ID)
			evCh, err := subs[idx].Run(ctx, t.Prompt)
			if err != nil {
				results[idx] = SubagentResult{TaskID: t.ID, Error: err, Duration: time.Since(starts[idx])}
				errMu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				errMu.Unlock()
				return
			}

			wg.Add(1)
			go func() {
				defer wg.Done()
				d.forwardEvents(t.ID, evCh)
			}()

			waitCtx := ctx
			if managed {
				// Managed children either join or return an owned completion.
				// Group cancellation cannot hide a child's final pending error.
				waitCtx = context.WithoutCancel(ctx)
			}
			final, waitErr := subs[idx].Wait(waitCtx)
			results[idx] = SubagentResult{
				PhysicalSessionID: subagentPhysicalSessionID(subs[idx]),
				TaskID:            t.ID,
				Content:           final.Content,
				Error:             waitErr,
				Duration:          time.Since(starts[idx]),
			}
			var pending tools.PendingExecutionError
			if managed && errors.As(waitErr, &pending) {
				// A pending child can still own the exclusive workspace turn.
				// Cancel siblings in this group before waiting for them to return.
				cancelGroup()
			}
			if waitErr != nil {
				errMu.Lock()
				if firstErr == nil {
					firstErr = waitErr
				}
				errMu.Unlock()
			}
		}(i, task)
	}
	wg.Wait()
	if managed {
		return results, managedParallelSubagentError(results)
	}
	return results, firstErr
}

func (d *DefaultSubagentDispatcher) acquireSlot(ctx context.Context) error {
	select {
	case d.sem <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-d.sem
			return err
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (d *DefaultSubagentDispatcher) releaseSlot(managed bool, err error) {
	var pending tools.PendingExecutionError
	if !managed || !errors.As(err, &pending) {
		<-d.sem
		return
	}
	if done := pending.ExecutionDone(); done != nil {
		select {
		case <-done:
			<-d.sem
		default:
			go func() { <-done; <-d.sem }()
		}
	}
}

type pendingSubagentBatch struct {
	cause error
	done  <-chan struct{}
}

func (e pendingSubagentBatch) Error() string                  { return e.cause.Error() }
func (e pendingSubagentBatch) Unwrap() error                  { return e.cause }
func (e pendingSubagentBatch) ExecutionDone() <-chan struct{} { return e.done }
func (pendingSubagentBatch) OutcomeUnknown() bool             { return true }

func managedParallelSubagentError(results []SubagentResult) error {
	var failures []error
	var channels []<-chan struct{}
	unknown := false
	seen := make(map[<-chan struct{}]bool)
	for _, result := range results {
		if result.Error != nil {
			failures = append(failures, result.Error)
			unknown = unknown || hasUnknownToolOutcome(result.Error)
		}
		var pending tools.PendingExecutionError
		if !errors.As(result.Error, &pending) {
			continue
		}
		if done := pending.ExecutionDone(); !seen[done] {
			seen[done] = true
			channels = append(channels, done)
		}
	}
	if len(channels) == 0 {
		if len(failures) == 0 {
			return nil
		}
		if unknown {
			return toolOutcomeUnknownError{cause: errors.Join(failures...)}
		}
		return failures[0]
	}
	cause := errors.Join(failures...)
	if seen[nil] {
		return pendingSubagentBatch{cause: cause, done: make(chan struct{})}
	}
	if len(channels) == 1 {
		return pendingSubagentBatch{cause: cause, done: channels[0]}
	}
	done := make(chan struct{})
	go func() {
		for _, childDone := range channels {
			<-childDone
		}
		close(done)
	}()
	return pendingSubagentBatch{cause: cause, done: done}
}

// subagentDispatcherAdapter bridges a core.SubagentDispatcher to the
// tools.SubagentDispatcher contract. It exists because the tools package
// cannot import core (core already depends on tools), so the tool defines its
// own consumer-side contract that this adapter satisfies.
type subagentDispatcherAdapter struct {
	d SubagentDispatcher
}

var _ tools.SubagentDispatcher = (*subagentDispatcherAdapter)(nil)

// AdaptSubagentDispatcher wraps a core.SubagentDispatcher so it can back a
// tools.SubagentTool.
func AdaptSubagentDispatcher(d SubagentDispatcher) tools.SubagentDispatcher {
	return &subagentDispatcherAdapter{d: d}
}

// Dispatch converts the tools-level task into a core task, delegates, and
// converts the result back.
func (a *subagentDispatcherAdapter) Dispatch(ctx context.Context, task tools.SubagentTask) (tools.SubagentResult, error) {
	res, err := a.d.Dispatch(ctx, SubagentTask{
		ID:           task.ID,
		Prompt:       task.Prompt,
		SystemPrompt: task.SystemPrompt,
		Role:         task.Role,
		Tools:        task.Tools,
		Model:        task.Model,
		MaxTurns:     task.MaxTurns,
		ContextMode:  task.ContextMode,
	})
	return tools.SubagentResult{
		PhysicalSessionID: res.PhysicalSessionID,
		TaskID:            res.TaskID,
		Content:           res.Content,
		Error:             res.Error,
		Duration:          res.Duration,
	}, err
}

// ParallelDispatch converts the tools-level tasks into core tasks, delegates
// concurrently, and converts the results back.
func (a *subagentDispatcherAdapter) ParallelDispatch(ctx context.Context, tasks []tools.SubagentTask) ([]tools.SubagentResult, error) {
	coreTasks := make([]SubagentTask, len(tasks))
	for i, t := range tasks {
		coreTasks[i] = SubagentTask{
			ID:           t.ID,
			Prompt:       t.Prompt,
			SystemPrompt: t.SystemPrompt,
			Role:         t.Role,
			Tools:        t.Tools,
			Model:        t.Model,
			MaxTurns:     t.MaxTurns,
			ContextMode:  t.ContextMode,
		}
	}
	results, err := a.d.ParallelDispatch(ctx, coreTasks)
	out := make([]tools.SubagentResult, len(results))
	for i, r := range results {
		out[i] = tools.SubagentResult{
			PhysicalSessionID: r.PhysicalSessionID,
			TaskID:            r.TaskID,
			Content:           r.Content,
			Error:             r.Error,
			Duration:          r.Duration,
		}
	}
	return out, err
}

// ListRunning converts the core running tasks to the tools-level type.
func (a *subagentDispatcherAdapter) ListRunning() []tools.SubagentTask {
	tasks := a.d.ListRunning()
	out := make([]tools.SubagentTask, len(tasks))
	for i, t := range tasks {
		out[i] = tools.SubagentTask{
			ID:           t.ID,
			Prompt:       t.Prompt,
			SystemPrompt: t.SystemPrompt,
			Role:         t.Role,
			Tools:        t.Tools,
			Model:        t.Model,
			MaxTurns:     t.MaxTurns,
			ContextMode:  t.ContextMode,
		}
	}
	return out
}

// NewSubagentTool builds a tools.SubagentTool backed by a core
// SubagentDispatcher. This is the integration seam for callers that have a
// core dispatcher and want a registered tool.
func NewSubagentTool(d SubagentDispatcher) *tools.SubagentTool {
	return tools.NewSubagentTool(AdaptSubagentDispatcher(d))
}

func (d *DefaultSubagentDispatcher) managesIndependentChildren() bool {
	_, ok := d.factory.(*managedSubAgentFactory)
	return ok
}

func subagentPhysicalSessionID(sub SubAgent) string {
	if identified, ok := sub.(interface{ PhysicalSessionID() string }); ok {
		return identified.PhysicalSessionID()
	}
	return ""
}
