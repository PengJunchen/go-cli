package core //exempt:scan009

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pengjunchen/go-cli/internal/compaction"
	"github.com/pengjunchen/go-cli/internal/llm"
	"github.com/pengjunchen/go-cli/internal/tools"
	"github.com/pengjunchen/go-cli/internal/tracing"
)

// defaultMaxIterations bounds the number of think -> act -> observe turns a
// LoopAgent performs before giving up, guarding against runaway tool loops.
// Complex multi-step tasks (install dependencies, write code, run, debug)
// legitimately need many turns, so the default is generous.
const defaultMaxIterations = 200

const compactToolVisibilityLimit = 12
const maxCompactToolPromotions = 3

var compactToolEssentialNames = []string{
	"read", "write", "edit", "bash", "grep", "find", "ls",
	"tool_search", "dispatch_subagent", tools.ProcessSessionToolName,
}

var ordinaryStockToolNames = []string{"read", "edit", "bash", "grep", tools.ProcessSessionToolName}

const toolInterceptorCanceledOutput = "Tool call canceled by interceptor"

// maxContinuationAttempts bounds the number of automatic continuation
// requests the loop issues when the model output is truncated by max_tokens
// (finish_reason == "length"). If that budget is exhausted, the incomplete
// candidate is rejected rather than returned as a complete assistant turn.
const maxContinuationAttempts = 3

// errNilModel reports that a LoopAgent has no chat model wired up.
var errNilModel = errors.New("core: agent loop has no chat model")

// ErrLoopDetected is returned when an active tool attempt reaches the
// configured repeated-action threshold with terminate disposition.
var ErrLoopDetected = errors.New("core: active loop detected")

// errMaxIterations reports that a LoopAgent exhausted its iteration budget.
var errMaxIterations = errors.New("core: agent loop exceeded max iterations")

var errCurrentSubmissionNotPreserved = errors.New("core: compaction did not preserve the current submission")
var ErrEditRecoveryStaleRetry = errors.New("core: edit retry repeats the exact stale match after an unchanged read")

// loopConfig holds the configurable dependencies of a LoopAgent. All
// dependencies are interface types.
type loopConfig struct {
	model                          llm.BaseChatModel
	providerAttemptRecorder        func(llm.ProviderAttemptResult) error
	providerRetryPolicy            llm.RetryPolicy
	finalPIIGuardRepairGate        func(context.Context) bool
	tools                          tools.ToolRegistry
	maxIterations                  int
	allowedToolNames               []string
	preferredTools                 []string
	stableToolPrefix               bool
	modelWrapper                   ModelWrapper
	executionMode                  ExecutionMode
	toolInterceptors               []ToolInterceptor
	contextToolInterceptors        []ContextToolInterceptor
	systemPromptOverride           string
	promptBuilder                  SystemPromptBuilder
	projectPromptCheck             func(context.Context) error
	promptOpts                     SystemPromptOptions
	tracer                         *tracing.Tracer
	steerCh                        chan string
	followUpCh                     chan string
	thinkingConfig                 *llm.ThinkingConfig
	adaptiveThinking               bool
	midTurnCompactor               *compaction.MidTurnCompact
	compactor                      compaction.Compactor
	estimator                      compaction.TokenEstimator
	maxTokens                      int
	multimodalTokensPerItemReserve int
}

// LoopOption configures a LoopAgent at construction time.
type LoopOption func(*loopConfig)

// WithFinalPIIGuardRepairGate opts in to a single bounded final PII repair
// when the predicate permits the current run. A nil gate leaves it disabled.
func WithFinalPIIGuardRepairGate(gate func(context.Context) bool) LoopOption {
	return func(c *loopConfig) { c.finalPIIGuardRepairGate = gate }
}

// WithProviderAttemptRecorder installs the run-scoped sink for immutable
// provider results produced by resolver-built models.
func WithProviderAttemptRecorder(record func(llm.ProviderAttemptResult) error) LoopOption {
	return func(c *loopConfig) { c.providerAttemptRecorder = record }
}

// WithProviderRetryPolicy installs the policy used by the Loop-owned provider
// operation scheduler. Active middleware dispatches only the candidate chosen
// by Core and does not make retry decisions.
func WithProviderRetryPolicy(policy llm.RetryPolicy) LoopOption {
	return func(c *loopConfig) { c.providerRetryPolicy = policy }
}

// WithLLM sets the chat model the loop drives.
func WithLLM(m llm.BaseChatModel) LoopOption {
	return func(c *loopConfig) { c.model = m }
}

// WithSystemPrompt overrides the default system prompt the loop sends to the
// model. A non-empty prompt replaces the tool-aware default entirely; an empty
// prompt leaves the default in place. This is how sub-agents receive their own
// role-specific system prompt.
func WithSystemPrompt(prompt string) LoopOption {
	return func(c *loopConfig) { c.systemPromptOverride = prompt }
}

// WithSystemPromptBuilder sets a SystemPromptBuilder that dynamically assembles
// the system prompt at Run time. When set, the builder takes precedence over
// both the default systemPrompt() function and the systemPromptOverride. When
// nil, the loop falls back to the legacy behavior.
func WithSystemPromptBuilder(b SystemPromptBuilder) LoopOption {
	return func(c *loopConfig) { c.promptBuilder = b }
}

// WithSystemPromptOptions sets the options passed to the SystemPromptBuilder at
// Run time. The Tools field is populated automatically from the tool registry;
// callers need only set Cwd, ContextFiles, Skills, CustomPrompt, and
// AppendPrompt.
func WithSystemPromptOptions(opts SystemPromptOptions) LoopOption {
	return func(c *loopConfig) { c.promptOpts = opts }
}

// WithTools sets the tool registry the loop uses to service tool calls.
func WithTools(tr tools.ToolRegistry) LoopOption {
	return func(c *loopConfig) { c.tools = tr }
}

// WithToolInterceptor adds an interceptor scoped to the LoopAgent being
// constructed. A nil interceptor is ignored.
func WithToolInterceptor(f ToolInterceptor) LoopOption {
	return func(c *loopConfig) {
		if f != nil {
			c.toolInterceptors = append(c.toolInterceptors, f)
		}
	}
}

// WithContextToolInterceptor adds a run-context-aware interceptor to the
// LoopAgent being constructed. A nil interceptor is ignored.
func WithContextToolInterceptor(f ContextToolInterceptor) LoopOption {
	return func(c *loopConfig) {
		if f != nil {
			c.contextToolInterceptors = append(c.contextToolInterceptors, f)
		}
	}
}

// WithMaxIterations bounds the number of ReAct turns. A value of -1
// disables the iteration limit entirely. Zero falls back to the default.
func WithMaxIterations(n int) LoopOption {
	return func(c *loopConfig) {
		c.maxIterations = n
	}
}

// WithMidTurnCompaction wires the request estimator and compaction dependencies
// into a LoopAgent at construction time. It is especially useful for nested
// LoopAgents, such as real sub-agents, that need the same fail-closed request
// envelope preflight as the top-level loop.
func WithMidTurnCompaction(mtc *compaction.MidTurnCompact, compactor compaction.Compactor, estimator compaction.TokenEstimator, maxTokens int) LoopOption {
	return func(c *loopConfig) {
		c.midTurnCompactor = mtc
		c.compactor = compactor
		c.estimator = estimator
		c.maxTokens = maxTokens
	}
}

// WithMultimodalTokenReserve configures a finite conservative token reserve
// for each non-text content block in resolver-backed request preflight. A
// non-positive value leaves multimodal requests unbounded and fail-closed.
func WithMultimodalTokenReserve(tokensPerItem int) LoopOption {
	return func(c *loopConfig) { c.multimodalTokensPerItemReserve = tokensPerItem }
}

// WithSteeringChannel sets the channel the loop drains for steering
// instructions between LLM iterations. When a steering message is pending,
// it is injected into the conversation as a user message before the next LLM
// call. Steering can only happen between iterations, not during generation,
// because the LLM call is a synchronous blocking operation.
func WithSteeringChannel(ch chan string) LoopOption {
	return func(c *loopConfig) { c.steerCh = ch }
}

// WithFollowUpChannel sets the channel the loop drains for follow-up user
// messages between LLM iterations. Like steering, follow-ups are injected as
// user messages before the next LLM call. Follow-ups are drained after
// steering so the model sees steering context first, then the follow-up.
func WithFollowUpChannel(ch chan string) LoopOption {
	return func(c *loopConfig) { c.followUpCh = ch }
}

// WithThinkingConfig sets the thinking configuration applied to every LLM
// Generate/Stream call. When set, the loop appends llm.WithThinking(cfg) to
// the generation options so the provider can enable reasoning according to the
// configured level. When nil, no thinking option is added.
func WithThinkingConfig(cfg llm.ThinkingConfig) LoopOption {
	return func(c *loopConfig) {
		c.thinkingConfig = &cfg
	}
}

// WithProjectPromptCheck checks the provenance of pinned project instructions before model calls.
func WithProjectPromptCheck(check func(context.Context) error) LoopOption {
	return func(c *loopConfig) { c.projectPromptCheck = check }
}

// LoopAgent is the pure ReAct (think -> act -> observe) loop. It is stateless
// with respect to a session: given a Submission it drives a conversation with
// the injected chat model, servicing any tool calls the model requests, and
// returns the events it fired.
type LoopAgent struct {
	postToolActions                PostToolActions
	model                          llm.BaseChatModel
	providerAttemptRecorder        func(llm.ProviderAttemptResult) error
	providerRetryPolicy            llm.RetryPolicy
	finalPIIGuardRepairGate        func(context.Context) bool
	tools                          tools.ToolRegistry
	maxIterations                  int
	allowedToolNames               []string
	preferredTools                 []string
	stableToolPrefix               bool
	modelWrapper                   ModelWrapper
	executionMode                  ExecutionMode
	toolInterceptors               []ToolInterceptor
	contextToolInterceptors        []ContextToolInterceptor
	systemPromptOverride           string
	promptBuilder                  SystemPromptBuilder
	projectPromptCheck             func(context.Context) error
	promptOpts                     SystemPromptOptions
	tracer                         *tracing.Tracer
	steerCh                        chan string
	followUpCh                     chan string
	thinkingConfig                 *llm.ThinkingConfig
	adaptiveThinking               bool
	midTurnCompactor               *compaction.MidTurnCompact
	compactor                      compaction.Compactor
	estimator                      compaction.TokenEstimator
	maxTokens                      int
	multimodalTokensPerItemReserve int
	// toolSearchThreshold is the maximum number of tools to expose to the LLM
	// without filtering. When the tool count exceeds this, tools are
	// dynamically scored and filtered by relevance to the current query.
	// Zero means no filtering (all tools exposed).
	toolSearchThreshold int
	// compactToolVisibility enables the small deterministic base set and
	// trusted run-local search promotions. The complete registry remains live.
	compactToolVisibility bool
	// mu protects runtime mutable fields (model, midTurnCompactor, compactor,
	// estimator, maxTokens, multimodalTokensPerItemReserve, toolSearchThreshold,
	// compactToolVisibility) from data races between
	// concurrent setter calls and Run.
	mu      sync.RWMutex
	pauseMu sync.Mutex
	pauseCh chan struct{}

	// toolDefsCache caches the LLM tool definitions so they are not
	// rebuilt on every Run call. Only identified, versioned catalogs share
	// schemas between runs.
	toolDefsCache      []llm.ToolDefinition
	toolDefsRegistry   tools.ToolRegistry
	toolDefsGeneration string
	toolDefsVersion    int
	toolDefsMu         sync.RWMutex
}

var _ AgentLoop = (*LoopAgent)(nil)

// Pause causes the loop to block at the top of the next iteration until Resume
// is called. It is safe to call from a different goroutine than Run. Calling
// Pause when already paused is a no-op.
func (l *LoopAgent) Pause() {
	l.pauseMu.Lock()
	defer l.pauseMu.Unlock()
	if l.pauseCh == nil {
		l.pauseCh = make(chan struct{})
		slog.Info("core.loop.pause")
	}
}

// Resume unblocks the loop after a Pause. It is safe to call from a different
// goroutine than Run. Calling Resume when not paused is a no-op.
func (l *LoopAgent) Resume() {
	l.pauseMu.Lock()
	defer l.pauseMu.Unlock()
	if l.pauseCh != nil {
		close(l.pauseCh)
		l.pauseCh = nil
		slog.Info("core.loop.resume")
	}
}

// pauseWait blocks until the loop is resumed or the context is canceled. It
// returns nil when resumed, or the context error when canceled.
func (l *LoopAgent) pauseWait(ctx context.Context) error {
	l.pauseMu.Lock()
	pch := l.pauseCh
	l.pauseMu.Unlock()
	if pch == nil {
		return nil
	}
	slog.Info("core.loop.pause_wait")
	select {
	case <-pch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// NewLoopAgent builds a LoopAgent from functional options. Missing optional
// dependencies are left nil and reported at Run time so the loop can fail with
// a clear error rather than panic.
func NewLoopAgent(opts ...LoopOption) *LoopAgent {
	cfg := loopConfig{maxIterations: defaultMaxIterations}
	for _, o := range opts {
		o(&cfg)
	}
	// maxIterations == -1 means unlimited (0 is reserved for "not set",
	// which falls back to the built-in default).
	if cfg.maxIterations == 0 {
		cfg.maxIterations = defaultMaxIterations
	}
	la := &LoopAgent{
		model:                          cfg.model,
		providerAttemptRecorder:        cfg.providerAttemptRecorder,
		providerRetryPolicy:            cfg.providerRetryPolicy,
		finalPIIGuardRepairGate:        cfg.finalPIIGuardRepairGate,
		tools:                          cfg.tools,
		maxIterations:                  cfg.maxIterations,
		allowedToolNames:               append([]string(nil), cfg.allowedToolNames...),
		preferredTools:                 slices.Clone(cfg.preferredTools),
		stableToolPrefix:               cfg.stableToolPrefix,
		modelWrapper:                   cfg.modelWrapper,
		executionMode:                  cfg.executionMode,
		toolInterceptors:               append([]ToolInterceptor(nil), cfg.toolInterceptors...),
		contextToolInterceptors:        append([]ContextToolInterceptor(nil), cfg.contextToolInterceptors...),
		systemPromptOverride:           cfg.systemPromptOverride,
		promptBuilder:                  cfg.promptBuilder,
		projectPromptCheck:             cfg.projectPromptCheck,
		promptOpts:                     cfg.promptOpts,
		tracer:                         cfg.tracer,
		steerCh:                        cfg.steerCh,
		followUpCh:                     cfg.followUpCh,
		thinkingConfig:                 cfg.thinkingConfig,
		adaptiveThinking:               cfg.adaptiveThinking,
		midTurnCompactor:               cfg.midTurnCompactor,
		compactor:                      cfg.compactor,
		estimator:                      cfg.estimator,
		maxTokens:                      cfg.maxTokens,
		multimodalTokensPerItemReserve: cfg.multimodalTokensPerItemReserve,
	}
	slog.Info("core.loop.new",
		"max_iterations", la.maxIterations,
		"model_set", la.model != nil,
		"tools_set", la.tools != nil,
	)
	return la
}

func (l *LoopAgent) newPreToolCallEvent(ctx context.Context, toolName, toolCallID string, args map[string]any) *PreToolCallEvent {
	l.mu.RLock()
	interceptors := append([]ToolInterceptor(nil), l.toolInterceptors...)
	contextInterceptors := append([]ContextToolInterceptor(nil), l.contextToolInterceptors...)
	l.mu.RUnlock()
	if pinned, ok := ctx.Value(runContextToolInterceptorKey{}).(runContextToolInterceptorValue); ok {
		contextInterceptors = nil
		if pinned.interceptor != nil {
			contextInterceptors = []ContextToolInterceptor{pinned.interceptor}
		}
	}

	return &PreToolCallEvent{
		ToolName:            toolName,
		ToolCallID:          toolCallID,
		Args:                cloneStringAnyMap(args),
		ctx:                 ctx,
		interceptors:        interceptors,
		contextInterceptors: contextInterceptors,
	}
}

// WithToolSearchThreshold sets the maximum number of tools exposed to the
// LLM before dynamic filtering kicks in.
func (l *LoopAgent) WithToolSearchThreshold(n int) *LoopAgent {
	l.mu.Lock()
	l.toolSearchThreshold = n
	l.mu.Unlock()
	return l
}

// WithCompactToolVisibility enables deterministic essential schemas and
// bounded trusted search promotions while retaining the complete registry.
func (l *LoopAgent) WithCompactToolVisibility(enabled bool) *LoopAgent {
	l.mu.Lock()
	l.compactToolVisibility = enabled
	l.mu.Unlock()
	return l
}

func (l *LoopAgent) toolRegistryForRun(ctx context.Context) tools.ToolRegistry {
	registry := runToolRegistry(ctx, l.tools)
	if registry != nil && len(l.allowedToolNames) > 0 {
		return newFilteredToolRegistry(registry, l.allowedToolNames)
	}
	return registry
}

// buildToolDefinitions returns detached LLM schemas for the current catalog.
func (l *LoopAgent) buildToolDefinitions(ctx context.Context) ([]llm.ToolDefinition, error) {
	registry := l.toolRegistryForRun(ctx)
	if registry == nil {
		return nil, nil
	}
	definitions, version, err := listToolCatalog(ctx, registry)
	if err != nil {
		return nil, err
	}
	return cloneLLMTools(l.buildToolDefinitionsFor(ctx, registry, version, definitions)), nil
}

func (l *LoopAgent) buildToolDefinitionsFor(ctx context.Context, registry tools.ToolRegistry, version int, definitions []tools.ToolDefinition) []llm.ToolDefinition {
	metadata, _ := RunGenerationMetadataFromContext(ctx)
	_, hasPinnedRegistry := ctx.Value(runToolRegistryKey{}).(tools.ToolRegistry)
	cacheRegistry := registry
	if scoped, ok := registry.(*filteredToolRegistry); ok && len(l.allowedToolNames) > 0 {
		// This wrapper is recreated per run, with the LoopAgent's fixed allowlist.
		cacheRegistry = scoped.inner
	}
	if version <= 0 || !reflect.ValueOf(cacheRegistry).Comparable() || (hasPinnedRegistry && metadata.GenerationID == "") {
		return defsToLLMTools(definitions)
	}

	l.toolDefsMu.RLock()
	cached := l.toolDefsCache
	hit := cached != nil && cacheRegistry == l.toolDefsRegistry && version == l.toolDefsVersion && metadata.GenerationID == l.toolDefsGeneration
	l.toolDefsMu.RUnlock()
	if hit {
		return cached
	}
	llmTools := defsToLLMTools(definitions)

	l.toolDefsMu.Lock()
	l.toolDefsCache = llmTools
	l.toolDefsRegistry = cacheRegistry
	l.toolDefsVersion = version
	l.toolDefsGeneration = metadata.GenerationID
	l.toolDefsMu.Unlock()

	return llmTools
}

// listToolCatalog pairs definitions with the version they came from. A
// refresh overlapping enumeration must not label the old data as current.
func listToolCatalog(ctx context.Context, registry tools.ToolRegistry) ([]tools.ToolDefinition, int, error) {
	versioned, ok := registry.(interface{ Version() int })
	if !ok {
		definitions, err := registry.List(ctx)
		return definitions, 0, err
	}
	for range 3 {
		version := versioned.Version()
		definitions, err := registry.List(ctx)
		if err != nil || versioned.Version() == version {
			return definitions, version, err
		}
	}
	return nil, 0, errors.New("core: tool catalog changed during enumeration")
}

// SetMidTurnCompaction wires the mid-turn compaction guard post-construction.
// This is used when the compactor components are created after NewLoopAgent
// (e.g. in the assemble layer where the compactor factory runs later).
func (l *LoopAgent) SetMidTurnCompaction(mtc *compaction.MidTurnCompact, compactor compaction.Compactor, estimator compaction.TokenEstimator, maxTokens int) {
	l.mu.Lock()
	l.midTurnCompactor = mtc
	l.compactor = compactor
	l.estimator = estimator
	l.maxTokens = maxTokens
	l.mu.Unlock()
}

// SetMultimodalTokenReserve changes the finite per-content-block reserve used
// by subsequent resolver-backed request preflight runs. Non-positive values
// disable the reserve and preserve fail-closed behavior for multimodal input.
func (l *LoopAgent) SetMultimodalTokenReserve(tokensPerItem int) {
	l.mu.Lock()
	l.multimodalTokensPerItemReserve = tokensPerItem
	l.mu.Unlock()
}

// SetModel replaces the LLM model at runtime. The next Run call will use the
// new model. This is used by the /model slash command to switch models
// without restarting the process.
func (l *LoopAgent) SetModel(m llm.BaseChatModel) {
	l.mu.Lock()
	l.model = m
	l.mu.Unlock()
}

// Run executes the ReAct loop for the submission and returns the events fired
// during execution. When stream is non-nil, events are sent in real time as
// they happen (streaming mode); otherwise they are collected into the returned
// slice (batch mode, for backward compatibility).
func (l *LoopAgent) Run(ctx context.Context, submission Submission, stream ...EventStream) ([]AgentEvent, error) {
	result, err := l.RunCanonical(ctx, submission, stream...)
	return result.Events, err
}

// RunCanonical executes one ReAct run and returns a typed transcript delta
// owned by this invocation. Prior submission history remains model context
// only and is never copied into Transcript.
func (l *LoopAgent) RunCanonical(ctx context.Context, submission Submission, stream ...EventStream) (runResult CanonicalRunResult, runErr error) {
	ctx = tools.WithFileContextRun(ctx)
	ctx = withHistoryResultRequest(ctx, nil)
	ctx = withMaterializedArtifactAudit(ctx)
	ctx = tools.WithToolCatalogPins(ctx, nil)
	registry := l.toolRegistryForRun(ctx)
	preferredTools := runPreferredTools(ctx, l.preferredTools)
	stablePrefix := runStableToolPrefix(ctx, l.stableToolPrefix) && (len(l.allowedToolNames) == 0 || slices.Contains(l.allowedToolNames, "tool_search"))
	events := make([]AgentEvent, 0)
	transcript := []TranscriptEntry{{Message: AgentMessage{
		Role:      string(llm.RoleUser),
		Content:   submission.Content,
		InputKind: InputKindUser,
	}}}

	// Snapshot runtime mutable fields under a read lock to avoid data races
	// with concurrent setter calls (SetModel, SetMidTurnCompaction,
	// WithToolSearchThreshold). The local copies are used throughout Run.
	l.mu.RLock()
	model := l.model
	toolSearchThreshold := l.toolSearchThreshold
	compactToolVisibility := l.compactToolVisibility
	midTurnCompactor := l.midTurnCompactor
	compactor := l.compactor
	estimator := l.estimator
	maxTokens := l.maxTokens
	multimodalTokensPerItemReserve := l.multimodalTokensPerItemReserve
	l.mu.RUnlock()
	visibilityLimit := toolSearchThreshold
	pinnedTools := []string{"tool_search"}
	stockTools := ordinaryStockToolNames
	if compactToolVisibility {
		visibilityLimit = compactToolVisibilityLimit
		pinnedTools = compactToolEssentialNames
		stockTools = nil
	}
	disclosure := toolDisclosure{limit: visibilityLimit, pinned: pinnedTools, preferred: preferredTools, stock: stockTools}

	// Inject the Tracer into the context so that all downstream
	// SpanFromContext calls (middleware, loop internals, tools) create real
	// spans sharing the same trace. When l.tracer is nil, SpanFromContext
	// returns noop spans (zero overhead).
	if l.tracer != nil {
		ctx = l.tracer.ContextWithTracer(ctx)
	}

	span, spanCtx := tracing.SpanFromContext(ctx, "loop.run", tracing.SpanKindInternal)
	defer span.End()
	spanCtx = llm.WithRunOperationFactory(spanCtx, &providerOperationFactory{
		record:      l.providerAttemptRecorder,
		retryPolicy: l.providerRetryPolicy,
	})
	logger := tracing.NewTraceLogger(span, nil)
	logger.Info("core.loop.run", "type", submission.Type, "iterations", l.maxIterations)

	var es EventStream
	if len(stream) > 0 {
		es = stream[0]
	}
	consumer, commitErr := newRunCommitConsumer(spanCtx)
	if commitErr != nil {
		span.SetStatus(tracing.SpanStatusError, commitErr.Error())
		return CanonicalRunResult{Transcript: transcript}, commitErr
	}
	if consumer == nil && midTurnCompactor != nil {
		midTurnCompactor = midTurnCompactor.NewRun()
	}
	if consumer != nil {
		spanCtx = withRunCommitLoopScope(spanCtx)
	}
	terminalEligible := false
	if consumer != nil {
		input := pendingRunInput(submission.History, submission.Content, consumer)
		submission.History = input.history
		transcript[0].Message = input.message
		provisional := agentMessagesToTurnItems(submission.History)
		for i := range provisional {
			if provisional[i].Runtime.Source.Kind == llm.SourcePendingRunInput {
				provisional[i].Runtime.Source = consumer.transcriptMetadata(0, provisional[i].Runtime.ReceiptOutcome).Source
			}
		}
		if commitErr = consumer.validateDurableRequest(provisional); commitErr != nil {
			span.SetStatus(tracing.SpanStatusError, commitErr.Error())
			return CanonicalRunResult{Transcript: transcript}, commitErr
		}
		if commitErr = consumer.commitInput(0, transcript[0].Message); commitErr != nil {
			span.SetStatus(tracing.SpanStatusError, commitErr.Error())
			markRunOutcomeUnknown(spanCtx)
			return CanonicalRunResult{Transcript: transcript}, commitErr
		}
		transcript[0].Message.Runtime = consumer.transcriptMetadata(0, transcript[0].Message.ReceiptOutcome)
		terminalEligible = true
		defer func() {
			if !terminalEligible {
				return
			}
			runErr = normalizeLoopDetectedCause(spanCtx, runErr)
			terminalErr := consumer.commitTerminal(runResult.Transcript, consumer.projections, terminalOutcome(spanCtx, runErr))
			if terminalErr != nil {
				markRunOutcomeUnknown(spanCtx)
				runErr = errors.Join(runErr, terminalErr)
				runResult.Events = append(runResult.Events, errEvent(terminalErr))
			}
		}()
		defer func() {
			if errors.Is(context.Cause(spanCtx), ErrLoopDetected) {
				runErr = normalizeLoopDetectedCause(spanCtx, runErr)
			}
		}()
	}

	if model == nil {
		span.SetStatus(tracing.SpanStatusError, errNilModel.Error())
		return CanonicalRunResult{Transcript: transcript}, errNilModel
	}
	selectionSource, _ := llm.CandidateSelectionSourceFromModel(model)

	// Apply the model wrapper (if any) before the first LLM call. The
	// wrapper may add middleware such as retry, cost tracking, etc.
	if l.modelWrapper != nil {
		if wrapped := l.modelWrapper(model); wrapped != nil {
			if m, ok := wrapped.(llm.BaseChatModel); ok {
				model = m
				logger.Info("core.loop.model_wrapped")
			}
		}
	}
	if selectionSource == nil {
		selectionSource, _ = llm.CandidateSelectionSourceFromModel(model)
	}
	resolverBacked := len(llm.ProviderCandidatesFromModel(model)) > 0

	// Build tool definitions for the model from the tool registry so the LLM
	// knows what tools it can invoke. The provider tools, search and system
	// prompt share this run's catalog snapshot.
	toolCatalogVersion := 0
	_, toolCatalogVersioned := registry.(interface{ Version() int })
	var toolDefs []tools.ToolDefinition
	var searchTool tools.TopToolsProvider
	var modelToolSchemas []llm.ToolDefinition
	var schemasByName map[string]llm.ToolDefinition
	var stableCatalog stableToolCatalog
	setModelSchemas := func() {
		if !slices.Contains(disclosure.pinned, tools.HistoryResultToolName) {
			for _, def := range toolDefs {
				if tools.IsHistoryResultTool(def) {
					disclosure.pinned = append(slices.Clone(disclosure.pinned), tools.HistoryResultToolName)
					break
				}
			}
		}
		if stablePrefix {
			stableCatalog = newStableToolCatalog(toolDefs, toolCatalogVersion)
			modelToolSchemas = defsToLLMTools(stableCatalog.visible)
			logger.Info("core.loop.stable_tool_prefix", "declared_tools", len(modelToolSchemas),
				"searchable_tools", len(stableCatalog.searchable), "catalog_version", toolCatalogVersion)
		} else {
			modelToolSchemas = l.buildToolDefinitionsFor(spanCtx, registry, toolCatalogVersion, toolDefs)
			searchTool = toolRankingProvider(toolDefs)
		}
		schemasByName = make(map[string]llm.ToolDefinition, len(modelToolSchemas))
		for _, definition := range modelToolSchemas {
			schemasByName[definition.Name] = definition
		}
	}
	if registry != nil {
		if defs, version, err := listToolCatalog(spanCtx, registry); err == nil {
			toolDefs = defs
			toolCatalogVersion = version
			setModelSchemas()
		} else {
			logger.Warn("core.loop.list_tools_failed", "err", err)
		}
	}
	filterTools := func() bool {
		return !stablePrefix && visibilityLimit > 0 && len(toolDefs) > visibilityLimit && (searchTool != nil || compactToolVisibility)
	}

	eventCoordinates := agentEventCoordinates{runID: RunIDFromContext(spanCtx)}

	// sendEvent emits an event both to the local events slice and (when
	// streaming) to the EventStream in real time.
	sendEvent := func(ev AgentEvent) {
		if ev.Kind != "error" && CheckRunGeneration(spanCtx) != nil {
			return
		}
		ev = stampAgentEvent(eventCoordinates, ev)
		events = append(events, cloneAgentEvent(ev))
		if es != nil {
			_ = es.Send(cloneAgentEvent(ev)) //nolint:errcheck
		}
	}
	sendToolResultEvent := func(content string, isError bool, toolCallID, outcome string, sourceTruncated *bool, receiptClipped ...bool) {
		clipped := len(receiptClipped) > 0 && receiptClipped[0]
		sendEvent(AgentEvent{
			Kind: "tool_result", Content: content, Timestamp: time.Now(), IsError: isError,
			ToolCallID: toolCallID, ReceiptOutcome: outcome,
			SourceTruncated:        cloneOptionalBool(sourceTruncated),
			ReceiptOutputTruncated: clipped,
		})
	}

	// Build the conversation from history (if any) plus the current
	// submission. Prior turns must be included or the LLM loses context and
	// cannot answer questions referencing earlier conversation.
	messages := make([]llm.Message, 0, len(submission.History)+2)

	// System prompt: tell the model it can use tools to help the user.
	// When a SystemPromptBuilder is wired, it takes precedence and assembles
	// the prompt dynamically from structured options. Otherwise fall back to
	// the legacy behavior: a non-empty override (e.g. from a sub-agent config)
	// replaces the tool-aware default entirely.
	buildSystemPrompt := func(definitions []tools.ToolDefinition) string {
		if l.promptBuilder != nil {
			opts := l.promptOpts
			if registry != nil {
				opts.Tools = definitions
			}
			return l.promptBuilder.Build(spanCtx, opts)
		}
		if l.systemPromptOverride != "" {
			return l.systemPromptOverride
		}
		return systemPromptFromDefs(definitions)
	}
	var promptDefs []tools.ToolDefinition
	promptProjected := false
	messages = append(messages, llm.Message{
		Role:    llm.RoleSystem,
		Runtime: llm.RuntimeMetadata{Source: llm.SourceRef{Kind: llm.SourceEphemeral}},
	})

	for _, hm := range submission.History {
		runtime := hm.Runtime
		runtime.FileContextProjected = false
		runtime.FileContextProtected = false
		if consumer != nil && runtime.Source.Kind == llm.SourcePendingRunInput {
			runtime = consumer.transcriptMetadata(0, hm.ReceiptOutcome)
		}
		if runtime.ReceiptOutcome == "" {
			runtime.ReceiptOutcome = hm.ReceiptOutcome
		}
		msg := llm.Message{
			Role:          llm.Role(hm.Role),
			Content:       hm.Content,
			ContentBlocks: hm.ContentBlocks,
			Runtime:       runtime,
		}
		// Forward ToolCalls from assistant messages so the LLM can
		// correlate tool calls with tool results across turns.
		if len(hm.ToolCalls) > 0 {
			msg.ToolCalls = hm.ToolCalls
		}
		// Forward ToolCallID and tool name on tool-result messages so
		// the LLM can match results to their originating calls.
		if hm.ToolCallID != "" {
			msg.ToolCallID = hm.ToolCallID
			msg.Name = hm.ToolName
		}
		messages = append(messages, msg)
	}
	if len(messages) == 0 || messages[len(messages)-1].Role != llm.RoleUser || messages[len(messages)-1].Content != submission.Content {
		message := llm.Message{Role: llm.RoleUser, Content: submission.Content}
		if consumer != nil {
			message.Runtime = consumer.transcriptMetadata(0, "")
		}
		messages = append(messages, message)
	}
	currentSubmissionIndex := len(messages) - 1

	// emitCanceledToolResults synthesizes error tool_result messages for any
	// tool calls in the last assistant message that lack a matching
	// tool_result, and emits corresponding events. This keeps the message
	// history complete when the loop is canceled mid-execution so
	// subsequent LLM requests don't reject the conversation.
	emitCanceledToolResults := func(canceledErr error) {
		var synthCalls []llm.ToolCall
		messages, synthCalls = synthesizeCanceledToolResults(messages, canceledErr)
		errMsg := "tool call canceled"
		if canceledErr != nil {
			errMsg = canceledErr.Error()
		}
		for _, tc := range synthCalls {
			appendTranscriptToolReceipt(&transcript, tc, "Error: "+errMsg, ReceiptOutcomeInterrupted, consumer)
			sendToolResultEvent("Error: "+errMsg, true, tc.ID, ReceiptOutcomeInterrupted, nil)
		}
	}

	var toolSearchPromotions toolSearchPromotionState
	var stableDiscoveries stableToolDiscoveries
	var stableDiscoveryRetry, stableDiscoveryFeedbackPending bool
	var rankedToolDefs []tools.ToolDefinition
	var windowInputs []string
	var windowAnchor string
	var windowInputsReady bool
	var windowQuery string
	var windowQueryReady bool
	toolInputGeneration := 0
	latestToolInput := submission.Content
	var previousQuietWait *completedProcessSessionQuietWait
	var quietWaitRepeats atomic.Int32
	var previousEdit *completedEditForRecovery
	recoveryUsed := false
	recoveryPending := false
	recoveryInputGeneration := 0
	var recoveryMismatch *tools.PreparedEditMismatchEvidence
	var recoveryRead *tools.PreparedReadEvidence
	var historyResults *historyResultProjection
	historyCatalogVersion := -1
	var verification verificationEvidence
	var adaptive adaptiveThinkingState
	adaptiveEnabled := l.adaptiveThinking && l.thinkingConfig == nil
	if adaptiveEnabled {
		adaptive.level = initialThinkingLevel(submission.Content, submission.History, l.promptOpts.ManagedChild)
	}
	for iter := 0; l.maxIterations < 0 || iter < l.maxIterations; iter++ {
		if err := spanCtx.Err(); err != nil {
			span.SetStatus(tracing.SpanStatusError, err.Error())
			logger.Error("core.loop.canceled", "iteration", iter, "err", err)
			sendEvent(errEvent(err))
			return CanonicalRunResult{Events: events, Transcript: transcript}, err
		}
		if fenceErr := CheckRunGeneration(spanCtx); fenceErr != nil {
			return CanonicalRunResult{Events: events, Transcript: transcript}, toolOutcomeUnknownError{cause: fenceErr}
		}

		// Block here if the loop has been paused via Pause(). This allows
		// the user to suspend agent execution between LLM iterations.
		if perr := l.pauseWait(spanCtx); perr != nil {
			span.SetStatus(tracing.SpanStatusError, perr.Error())
			logger.Error("core.loop.canceled_during_pause", "iteration", iter, "err", perr)
			sendEvent(errEvent(perr))
			return CanonicalRunResult{Events: events, Transcript: transcript}, perr
		}

		// Drain any pending steering messages from the steer channel.
		// Steering can only happen between LLM iterations, not during
		// generation, because the LLM call is a synchronous blocking
		// operation. Each steering message is injected as a user message
		// so the model sees it on the next iteration.
		if l.steerCh != nil {
			messageStart := len(messages)
			steeringMessages := drainSteerMessages(l.steerCh, &messages, logger)
			if len(steeringMessages) > 0 {
				toolInputGeneration++
			}
			for index, instruction := range steeringMessages {
				entry := TranscriptEntry{Message: AgentMessage{Role: string(llm.RoleUser), Content: instruction, InputKind: InputKindSteering}}
				entry.Message.Runtime = consumer.transcriptMetadata(uint64(len(transcript)), "")
				if consumer != nil {
					if commitErr := consumer.commitInput(uint64(len(transcript)), entry.Message); commitErr != nil {
						span.SetStatus(tracing.SpanStatusError, commitErr.Error())
						sendEvent(errEvent(commitErr))
						return CanonicalRunResult{Events: events, Transcript: transcript}, commitErr
					}
				}
				messages[messageStart+index].Runtime = entry.Message.Runtime
				transcript = append(transcript, entry)
			}
			if len(messages) > messageStart {
				latestToolInput = lastUserQuery(messages[messageStart:])
			}
		}

		// Drain any pending follow-up messages from the follow-up channel.
		// Follow-ups are injected as user messages after steering so the
		// model sees steering context first, then the follow-up.
		if l.followUpCh != nil {
			messageStart := len(messages)
			followUpMessages := drainFollowUpMessages(l.followUpCh, &messages, logger)
			if len(followUpMessages) > 0 {
				toolInputGeneration++
			}
			for index, content := range followUpMessages {
				entry := TranscriptEntry{Message: AgentMessage{Role: string(llm.RoleUser), Content: content, InputKind: InputKindFollowUp}}
				entry.Message.Runtime = consumer.transcriptMetadata(uint64(len(transcript)), "")
				if consumer != nil {
					if commitErr := consumer.commitInput(uint64(len(transcript)), entry.Message); commitErr != nil {
						span.SetStatus(tracing.SpanStatusError, commitErr.Error())
						sendEvent(errEvent(commitErr))
						return CanonicalRunResult{Events: events, Transcript: transcript}, commitErr
					}
				}
				messages[messageStart+index].Runtime = entry.Message.Runtime
				transcript = append(transcript, entry)
			}
			if len(messages) > messageStart {
				latestToolInput = lastUserQuery(messages[messageStart:])
			}
		}
		recoveryWindow := recoveryPending && recoveryInputGeneration == toolInputGeneration
		if recoveryPending {
			recoveryPending = false
		}

		// Progressive disclosure may only add capabilities from the pinned
		// generation. Capture one catalog between requests, then derive both
		// model schemas and prompt from that same detached definition slice.
		if versioned, ok := registry.(interface{ Version() int }); ok && versioned.Version() != toolCatalogVersion {
			defs, version, listErr := listToolCatalog(spanCtx, registry)
			if listErr != nil {
				return CanonicalRunResult{Events: events, Transcript: transcript}, listErr
			}
			toolDefs = defs
			toolCatalogVersion = version
			setModelSchemas()
			toolSearchPromotions.clear()
			promptProjected = false
			windowQueryReady = false
		}

		// Select tools before preflight so it measures the actual system prompt.
		// Ranking follows delivered user input and is independent of compaction.
		visibleModelSchemas := modelToolSchemas
		searchQuery := latestToolInput
		if toolInputGeneration > 0 && searchQuery != submission.Content && submission.Content != "" {
			searchQuery += "\n" + submission.Content
		}
		searchCtx := tools.WithToolSearchCatalog(spanCtx, toolDefs, toolCatalogVersion, toolCatalogVersioned)
		searchCtx = tools.WithStableToolSearch(searchCtx, nil)
		visibleToolDefs := toolDefs
		if stablePrefix {
			visibleToolDefs = stableCatalog.visible
			searchCtx = tools.WithToolSearchCatalog(searchCtx, stableCatalog.searchable, toolCatalogVersion, toolCatalogVersioned)
			if stableCatalog.search != nil && !recoveryWindow {
				searchCtx = tools.WithStableToolSearch(searchCtx, registry)
			}
		}
		filtering := filterTools()
		if filtering {
			if toolInputGeneration == 0 && !l.promptOpts.ManagedChild {
				if !windowQueryReady {
					if !windowInputsReady {
						windowInputs, windowAnchor = toolWindowUserInputs(submission.History)
						windowInputsReady = true
					}
					windowQuery = tools.ToolSearchWindowQuery(searchCtx, searchTool, windowInputs, windowAnchor, searchQuery)
					windowQueryReady = true
				}
				searchQuery = windowQuery
			}
			changed := toolSearchPromotions.beginRun(RunIDFromContext(spanCtx), toolCatalogVersion, toolInputGeneration, searchQuery)
			if changed || rankedToolDefs == nil {
				rankedToolDefs = toolDefs
				if searchTool != nil && searchQuery != "" {
					filtered, ferr := searchTool.TopTools(searchCtx, searchQuery, visibilityLimit)
					if ferr == nil {
						rankedToolDefs = filtered
					} else {
						logger.Warn("core.loop.tool_search_failed", "err", ferr)
					}
				}
			}
			visibleToolDefs = disclosure.selectDefinitions(rankedToolDefs, toolDefs, toolSearchPromotions.snapshot())
			visibleModelSchemas = projectModelSchemas(schemasByName, visibleToolDefs)
			logger.Info("core.loop.tool_search_filter",
				"query_chars", len(searchQuery),
				"filtered_tools", len(visibleToolDefs),
				"threshold", visibilityLimit,
			)
		}
		if recoveryWindow {
			readDefinitions := recoveryReadDefinitions(toolDefs)
			if len(readDefinitions) == 0 {
				err := errors.New("core: exact edit mismatch recovery requires a registered stock read tool")
				span.SetStatus(tracing.SpanStatusError, err.Error())
				sendEvent(errEvent(err))
				return CanonicalRunResult{Events: events, Transcript: transcript}, err
			}
			visibleToolDefs = readDefinitions
			visibleModelSchemas = projectModelSchemas(schemasByName, readDefinitions)
		}
		if len(messages) > 0 && messages[0].Role == llm.RoleSystem && (!promptProjected ||
			!slices.EqualFunc(promptDefs, visibleToolDefs, func(a, b tools.ToolDefinition) bool { return a.Name() == b.Name() })) {
			messages[0].Content = buildSystemPrompt(visibleToolDefs)
			promptDefs = visibleToolDefs
			promptProjected = true
		}

		historyRequest := historyResultRequestForCatalog(historyResults, registry, toolCatalogVersion, visibleToolDefs)
		if historyRequest != nil && (historyResults == nil || historyCatalogVersion != toolCatalogVersion) {
			historyResults = newHistoryResultProjection()
			if consumer != nil && consumer.source != nil {
				historyResults.scope = consumer.binding.SessionID + "\x00" + consumer.source.BranchID
			}
			historyRequest.state = historyResults
			historyCatalogVersion = toolCatalogVersion
		}
		if historyRequest != nil || resolverBacked && tools.FileContextReadsAvailable(spanCtx) {
			// Candidate admission and the legacy projected view price the request
			// before attempting destructive context compaction.
		} else if consumer != nil {
			compacted, compactedSubmissionIndex, compactErr := preflightDurableRequest(spanCtx, messages, consumer, compactor, estimator, maxTokens, currentSubmissionIndex)
			if compactErr != nil {
				span.SetStatus(tracing.SpanStatusError, compactErr.Error())
				sendEvent(errEvent(compactErr))
				return CanonicalRunResult{Events: events, Transcript: transcript}, compactErr
			}
			messages = compacted
			currentSubmissionIndex = compactedSubmissionIndex
		} else if midTurnCompactor != nil && compactor != nil && estimator != nil && maxTokens > 0 {
			compacted, compactedSubmissionIndex, compactResult, compactErr := preflightNonDurableRequest(
				spanCtx, messages, currentSubmissionIndex, midTurnCompactor, compactor, estimator, maxTokens,
			)
			if compactErr != nil {
				logger.Warn("core.loop.midturn_compact_error", "err", compactErr)
				span.SetStatus(tracing.SpanStatusError, compactErr.Error())
				sendEvent(errEvent(compactErr))
				return CanonicalRunResult{Events: events, Transcript: transcript}, compactErr
			}
			if compactResult.Triggered {
				messagesBefore := len(messages)
				messages = compacted
				currentSubmissionIndex = compactedSubmissionIndex
				logger.Info("core.loop.midturn_compact",
					"reason", compactResult.Reason.String(),
					"messages_before", messagesBefore,
					"messages_after", len(messages),
				)
			}
		}

		assistantIndex := uint64(len(transcript))
		assistantOrdinal := nextAssistantOrdinal(transcript)
		iterationCoordinates := agentEventCoordinates{runID: RunIDFromContext(spanCtx)}
		if iterationCoordinates.runID != "" {
			iterationCoordinates.canonicalTranscriptIndex = &assistantIndex
		}
		eventCoordinates = iterationCoordinates
		iterationCtx := withAgentEventCoordinates(searchCtx, iterationCoordinates)
		iterationCtx = tools.WithToolSearchPromotionObserver(iterationCtx, nil)
		iterationCtx = withHistoryResultRequest(iterationCtx, historyRequest)
		if selectionSource != nil {
			iterationCtx = llm.WithCandidateSelectionSource(iterationCtx, selectionSource)
		}
		if recoveryWindow {
			control := llm.Message{
				Role:    llm.RoleSystem,
				Content: "The previous exact edit failed against a captured file version. This recovery turn is read-only: read the affected file, then continue with corrected evidence or stop. Do not retry the failed edit in this turn.",
				Runtime: llm.RuntimeMetadata{Source: llm.SourceRef{Kind: llm.SourceEphemeral}},
			}
			iterationCtx = context.WithValue(iterationCtx, editLoopRecoveryControlKey{}, control)
		}
		if stableDiscoveryFeedbackPending {
			control := llm.Message{
				Role:    llm.RoleSystem,
				Content: stableToolSearchFeedback,
				Runtime: llm.RuntimeMetadata{Source: llm.SourceRef{Kind: llm.SourceEphemeral}},
			}
			iterationCtx = context.WithValue(iterationCtx, stableToolSearchFeedbackKey{}, control)
			stableDiscoveryFeedbackPending = false
		}
		if recoveryMismatch != nil && recoveryRead != nil {
			iterationCtx = tools.WithPreparedEditRecoveryGate(iterationCtx, recoveryMismatch, recoveryRead)
		}
		var resp *llm.Message
		var err error
		waitScope := quietWaitScope(iterationCtx, toolInputGeneration, toolCatalogVersion)
		generationCtx := iterationCtx
		if resolverBacked && toolCatalogVersioned && !recoveryWindow && previousQuietWait != nil &&
			slices.ContainsFunc(visibleModelSchemas, func(def llm.ToolDefinition) bool { return def.Name == tools.ProcessSessionToolName }) {
			generationCtx = previousQuietWait.permit(iterationCtx, registry, waitScope, &quietWaitRepeats)
		}
		verificationStatus := verification.statusCode()
		verificationOpen := verificationStatus == VerificationFailed || verificationStatus == VerificationUnknown
		if verificationOpen {
			generationCtx = context.WithValue(generationCtx, verificationControlKey{}, verification.feedback())
		}
		if verificationOpen || stablePrefix {
			generationCtx = context.WithValue(generationCtx, deferredAssistantContentKey{}, true)
		}
		thinking := l.thinkingConfig
		if adaptiveEnabled {
			if toolInputGeneration > 0 {
				adaptive.raise(classifyThinkingInput(latestToolInput, l.promptOpts.ManagedChild))
			}
			if verificationOpen || recoveryWindow {
				adaptive.raise(llm.ThinkingHigh)
			}
			selected := llm.ThinkingConfigForLevel(adaptive.level)
			thinking = &selected
			logger.Debug("core.loop.adaptive_thinking", "level", selected.Level, "iteration", iter)
		}
		iterOpts := buildToolOpts(visibleModelSchemas, thinking)
		previousQuietWait = nil
		if resolverBacked || historyRequest != nil {
			var compactedMessages []llm.Message
			resp, compactedMessages, currentSubmissionIndex, err = l.generateWithPreparedContinuation(
				generationCtx, model, messages, currentSubmissionIndex, iterOpts, es, logger,
				consumer, midTurnCompactor, compactor, estimator, maxTokens,
				multimodalTokensPerItemReserve,
			)
			if compactedMessages != nil {
				messages = compactedMessages
			}
		} else {
			resp, err = l.generateWithContinuationAndCompaction(generationCtx, model, messages, iterOpts, es, logger, consumer, compactor, estimator, maxTokens)
		}
		if err != nil {
			repeated := soleRepeatedResponse(err)
			rejection := &editLoopRejection{cause: err, repetition: repeated}
			if repeated != nil && !recoveryUsed && resolverBacked && previousEdit != nil &&
				previousEdit.inputGeneration == toolInputGeneration && previousEdit.catalogVersioned && toolCatalogVersioned &&
				previousEdit.catalogVersion == toolCatalogVersion &&
				(l.maxIterations < 0 || iter+1 < l.maxIterations) &&
				canRecoverEditLoop(iterationCtx, consumer, previousEdit, rejection) &&
				len(recoveryReadDefinitions(toolDefs)) == 1 {
				recoveryUsed = true
				recoveryPending = true
				recoveryInputGeneration = toolInputGeneration
				recoveryMismatch = previousEdit.mismatch
				recoveryRead = nil
				continue
			}
			var providerErr *llm.ProviderError
			if errors.As(err, &providerErr) && providerErr != nil {
				span.SetAttributes(
					tracing.Attribute{Key: "error_type", Value: string(providerErr.ErrorType)},
					tracing.Attribute{Key: "http_status_code", Value: providerErr.StatusCode},
				)
			}
			span.SetStatus(tracing.SpanStatusError, err.Error())
			logger.Error("core.loop.generate_error", "iteration", iter, "err", err)
			sendEvent(errEvent(err))
			return CanonicalRunResult{Events: events, Transcript: transcript}, err
		}
		if resp == nil {
			err := errors.New("core: model returned a nil response")
			span.SetStatus(tracing.SpanStatusError, err.Error())
			logger.Error("core.loop.nil_response", "iteration", iter)
			sendEvent(errEvent(err))
			return CanonicalRunResult{Events: events, Transcript: transcript}, err
		}
		if fenceErr := CheckRunGeneration(iterationCtx); fenceErr != nil {
			return CanonicalRunResult{Events: events, Transcript: transcript}, toolOutcomeUnknownError{cause: fenceErr}
		}
		if verificationOpen {
			if len(resp.ToolCalls) > 0 {
				// Retain the authorized repair calls and their usage. Candidate
				// text could claim completion while checks are still open.
				resp.Content = ""
				resp.ContentBlocks = nil
			} else {
				rejected := AgentEvent{Kind: EventKindVerificationRejected, Timestamp: time.Now(), Usage: resp.Usage, IsError: true, VerificationStatus: verificationStatus}
				if cancelErr := iterationCtx.Err(); cancelErr != nil {
					sendEvent(rejected)
					sendEvent(errEvent(cancelErr))
					return CanonicalRunResult{Events: events, Transcript: transcript}, cancelErr
				}
				moreIterations := !recoveryWindow && (l.maxIterations < 0 || iter+1 < l.maxIterations)
				if moreIterations && (len(l.steerCh) > 0 || len(l.followUpCh) > 0) {
					sendEvent(rejected)
					continue
				}
				firstLine, partial, _ := strings.Cut(strings.TrimSpace(resp.Content), "\n")
				explicitUnresolved := strings.TrimSpace(firstLine) == verificationUnresolved && strings.TrimSpace(partial) != ""
				if !explicitUnresolved && !verification.repairUsed && moreIterations {
					verification.repairUsed = true
					logger.Info("core.loop.verification_repair", "iteration", iter)
					sendEvent(rejected)
					continue
				}
				resp.Content = "Verification remains unresolved.\n\n" + verification.status()
				resp.ContentBlocks = nil
				if explicitUnresolved {
					resp.Content += "\n\n" + strings.TrimSpace(partial)
				}
			}
		}
		if err := validateCompleteToolCalls(resp.ToolCalls); err != nil {
			span.SetStatus(tracing.SpanStatusError, err.Error())
			sendEvent(errEvent(err))
			return CanonicalRunResult{Events: events, Transcript: transcript}, err
		}
		if recoveryWindow && len(resp.ToolCalls) > 0 && (len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Name != "read") {
			err := errors.New("core: edit recovery turn may only issue one read call")
			span.SetStatus(tracing.SpanStatusError, err.Error())
			sendEvent(errEvent(err))
			return CanonicalRunResult{Events: events, Transcript: transcript}, err
		}
		if metadata, pinned := RunGenerationMetadataFromContext(iterationCtx); (stablePrefix || pinned && metadata.GenerationID != "") && len(resp.ToolCalls) > 0 {
			declared := make(map[string]bool, len(visibleModelSchemas))
			for _, definition := range visibleModelSchemas {
				declared[definition.Name] = true
			}
			for _, call := range resp.ToolCalls {
				if !declared[call.Name] {
					err := fmt.Errorf("core: tool %q was not disclosed in this model request", call.Name)
					if stablePrefix {
						sendEvent(AgentEvent{Kind: EventKindToolRouteRejected, Timestamp: time.Now(), Usage: resp.Usage, IsError: true})
					}
					return CanonicalRunResult{Events: events, Transcript: transcript}, err
				}
			}
		}
		if stableCatalog.search != nil && !recoveryWindow {
			var canonicalCalls []llm.ToolCall
			iterationCtx, canonicalCalls, err = stableDiscoveries.route(iterationCtx, stableCatalog, registry, resp.ToolCalls)
			if err != nil {
				retry := errors.Is(err, errStableToolDiscoveryRequired) && !stableDiscoveryRetry && (l.maxIterations < 0 || iter+1 < l.maxIterations)
				logger.Warn("core.loop.tool_route_rejected", "iteration", iter, "retry", retry, "err", err)
				sendEvent(AgentEvent{Kind: EventKindToolRouteRejected, Timestamp: time.Now(), Usage: resp.Usage, IsError: true})
				if retry {
					stableDiscoveryRetry = true
					stableDiscoveryFeedbackPending = true
					continue
				}
				span.SetStatus(tracing.SpanStatusError, err.Error())
				sendEvent(errEvent(err))
				return CanonicalRunResult{Events: events, Transcript: transcript}, err
			}
			resp.ToolCalls = canonicalCalls
		}
		if len(resp.ToolCalls) > 0 && iterationCoordinates.runID != "" {
			iterationCoordinates.assistantTranscriptOrdinal = &assistantOrdinal
			eventCoordinates = iterationCoordinates
			iterationCtx = withAgentEventCoordinates(iterationCtx, iterationCoordinates)
		}
		assistantEntry, err := transcriptAssistantEntry(resp)
		if err != nil {
			span.SetStatus(tracing.SpanStatusError, err.Error())
			sendEvent(errEvent(err))
			return CanonicalRunResult{Events: events, Transcript: transcript}, err
		}
		assistantEntry.Message.Runtime = consumer.transcriptMetadata(assistantIndex, "")
		transcript = append(transcript, assistantEntry)

		logger.Info("core.loop.turn",
			"iteration", iter,
			"tool_calls", len(resp.ToolCalls),
			"content", resp.Content,
		)
		messages = append(messages, llm.Message{
			Role: llm.RoleAssistant, Content: resp.Content, ToolCalls: resp.ToolCalls,
			Runtime: assistantEntry.Message.Runtime,
		})

		// Emit the complete assistant message as a non-incremental event for
		// every LLM response. Downstream consumers (harness result,
		// lastMessageEvent) depend on it. The TUI skips duplicates when
		// incremental streaming has already rendered the content. Pure tool
		// call responses (empty content but non-empty ToolCalls) must also
		// emit a message event so they enter history and subsequent turns
		// retain tool call context.
		if len(resp.ToolCalls) > 0 {
			verificationStatus = ""
		}
		if resp.Content != "" || len(resp.ToolCalls) > 0 || verificationStatus != "" {
			sendEvent(AgentEvent{Kind: "message", Content: resp.Content, Timestamp: time.Now(), Usage: resp.Usage, ToolCalls: resp.ToolCalls, VerificationStatus: verificationStatus})
		}

		if len(resp.ToolCalls) == 0 {
			logger.Info("core.loop.finish", "iterations", iter+1, "messages", len(messages))
			return CanonicalRunResult{Events: events, Transcript: transcript}, nil
		}
		for _, call := range resp.ToolCalls {
			if call.Name == "dispatch_subagent" {
				iterationCtx = withSubagentParentMessages(iterationCtx, messages)
				break
			}
		}
		var mergeSearchBatch func()
		if filtering && !recoveryWindow {
			iterationCtx, mergeSearchBatch = toolSearchPromotions.observeSearchBatch(
				iterationCtx, resp.ToolCalls, registry, toolCatalogVersion, toolDefs, visibleToolDefs, disclosure,
			)
		}
		if stableCatalog.search != nil && !recoveryWindow {
			iterationCtx = stableDiscoveries.observe(iterationCtx, stableCatalog, registry, resp.ToolCalls)
		}
		postToolSourceStart := len(transcript)
		var processEvidence verificationProcessBatch
		iterationCtx = context.WithValue(iterationCtx, verificationProcessBatchKey{}, &processEvidence)
		iterationCtx = tools.WithLocalCommandObserver(iterationCtx, processEvidence.capture)
		if consumer != nil {
			consumer.completedTools = map[string]completedToolAction{}
		} else {
			iterationCtx = withPostToolDispatchTracking(iterationCtx)
		}
		if l.executionMode == ExecutionModeParallel && len(resp.ToolCalls) > 1 {
			// Parallel mode: emit pre-tool-call events, then execute
			// non-canceled tools concurrently, matching results by
			// ToolCallID (not positional index) so that out-of-order
			// completion does not cause mismatched results.
			var activeCalls []llm.ToolCall
			canceledCalls := make(map[string]string)
			for _, tc := range resp.ToolCalls {
				preEv := l.newPreToolCallEvent(iterationCtx, tc.Name, tc.ID, toToolsCall(tc).Args)
				sendEvent(AgentEvent{Kind: EventKindPreToolCall, Timestamp: time.Now(), PreToolCall: preEv})
				if preEv.IsCancelled() {
					logger.Info("core.loop.tool_canceled", "tool", tc.Name, "id", tc.ID)
					sendEvent(AgentEvent{Kind: "tool_canceled", Content: tc.Name, Timestamp: time.Now(), ToolCallID: tc.ID})
					canceledCalls[tc.ID] = toolInterceptionCancellationReceipt(preEv.CancellationError())
					continue
				}
				activeCalls = append(activeCalls, tc)
				sendEvent(AgentEvent{Kind: "tool_call", Content: tc.Name, Timestamp: time.Now(), ToolCallID: tc.ID})
				logger.Info("core.loop.tool_call", "iteration", iter, "tool", tc.Name, "mode", "parallel")
			}
			if consumer != nil {
				startIndex := len(transcript)
				commitErr := consumer.executeParallelGroup(iterationCtx, registry, assistantOrdinal, assistantEntry.Message, resp.ToolCalls, canceledCalls, es, &transcript, &messages)
				for index := startIndex; index < len(transcript); index++ {
					entry := transcript[index]
					message := entry.Message
					if message.Role != string(llm.RoleTool) {
						continue
					}
					sendToolResultEvent(message.Content, message.ReceiptOutcome != ReceiptOutcomeSuccess, message.ToolCallID, message.ReceiptOutcome, entry.SourceTruncated, entry.ReceiptOutputTruncated)
				}
				if commitErr != nil {
					span.SetStatus(tracing.SpanStatusError, commitErr.Error())
					sendEvent(errEvent(commitErr))
					return CanonicalRunResult{Events: events, Transcript: transcript}, commitErr
				}
			} else {
				var parallelErr error
				var unknownToolErr error
				resultsByID := make(map[string]ParallelToolResult, len(activeCalls))
				if len(activeCalls) > 0 {
					results, execErr := executeToolsParallel(iterationCtx, registry, activeCalls, es)
					parallelErr = execErr
					matched, matchErr := matchToolResultsByID(activeCalls, results)
					if matchErr != nil {
						parallelErr = errors.Join(parallelErr, matchErr)
					} else {
						for _, res := range matched {
							resultsByID[res.ID] = res
						}
					}
				}
				for _, tc := range resp.ToolCalls {
					if canceledOutput, canceled := canceledCalls[tc.ID]; canceled {
						sendToolResultEvent(canceledOutput, true, tc.ID, ReceiptOutcomeInterrupted, nil)
						appendToolReceipt(&messages, &transcript, tc, canceledOutput, ReceiptOutcomeInterrupted, consumer)
						continue
					}
					res, ok := resultsByID[tc.ID]
					if !ok {
						missingErr := fmt.Errorf("core: missing or uncorrelated result for tool call %q", tc.ID)
						parallelErr = errors.Join(parallelErr, missingErr)
						unknownToolErr = errors.Join(unknownToolErr, markUnknownToolOutcome(missingErr))
						output := "Error: " + missingErr.Error()
						sendToolResultEvent(output, true, tc.ID, ReceiptOutcomeUnknown, nil)
						appendToolReceipt(&messages, &transcript, tc, output, ReceiptOutcomeUnknown, consumer)
						continue
					}
					if res.Err != nil {
						logger.Warn("core.loop.tool_error", "tool", res.Name, "err", res.Err)
						res.Output = "Error: " + res.Err.Error()
						res.IsError = true
					}
					outcome := toolReceiptOutcome(iterationCtx, res.Err, res.IsError)
					sendToolResultEvent(res.Output, res.IsError, res.ID, outcome, nil)
					appendToolReceipt(&messages, &transcript, tc, res.Output, outcome, consumer, spanCtx)
					attachToolContentBlocks(&messages, &transcript, res.ContentBlocks)
					if outcome == ReceiptOutcomeUnknown && unknownToolErr == nil {
						unknownToolErr = markUnknownToolOutcome(res.Err)
					}
				}
				if parallelErr != nil || unknownToolErr != nil {
					runErr := errors.Join(parallelErr, unknownToolErr)
					span.SetStatus(tracing.SpanStatusError, runErr.Error())
					sendEvent(errEvent(runErr))
					return CanonicalRunResult{Events: events, Transcript: transcript}, runErr
				}
			}
		} else {
			// Sequential mode: execute one tool at a time.
			for callIndex, tc := range resp.ToolCalls {
				if err := spanCtx.Err(); err != nil {
					logger.Error("core.loop.canceled", "err", err)
					if consumer != nil {
						for _, undispatched := range resp.ToolCalls[callIndex:] {
							const skippedOutput = "Tool call canceled before dispatch"
							if commitErr := consumer.commitKnownCall(assistantOrdinal, assistantEntry.Message, "batch-"+newClaimID(), undispatched, uint64(len(transcript)), skippedOutput, ReceiptOutcomeInterrupted, &transcript, &messages); commitErr != nil {
								span.SetStatus(tracing.SpanStatusError, commitErr.Error())
								sendEvent(errEvent(commitErr))
								return CanonicalRunResult{Events: events, Transcript: transcript}, commitErr
							}
							sendToolResultEvent(skippedOutput, true, undispatched.ID, ReceiptOutcomeInterrupted, nil)
						}
						sendEvent(errEvent(err))
						return CanonicalRunResult{Events: events, Transcript: transcript}, err
					}
					emitCanceledToolResults(err)
					sendEvent(errEvent(err))
					return CanonicalRunResult{Events: events, Transcript: transcript}, err
				}

				// Emit a pre-tool-call event so external interceptors
				// can cancel the tool call before it executes.
				preEv := l.newPreToolCallEvent(iterationCtx, tc.Name, tc.ID, toToolsCall(tc).Args)
				sendEvent(AgentEvent{Kind: EventKindPreToolCall, Timestamp: time.Now(), PreToolCall: preEv})
				if preEv.IsCancelled() {
					logger.Info("core.loop.tool_canceled", "tool", tc.Name, "id", tc.ID)
					sendEvent(AgentEvent{Kind: "tool_canceled", Content: tc.Name, Timestamp: time.Now(), ToolCallID: tc.ID, ReceiptOutcome: ReceiptOutcomeInterrupted})
					canceledOutput := toolInterceptionCancellationReceipt(preEv.CancellationError())
					if consumer != nil {
						if commitErr := consumer.commitKnownCall(assistantOrdinal, assistantEntry.Message, "batch-"+newClaimID(), tc, uint64(len(transcript)), canceledOutput, ReceiptOutcomeInterrupted, &transcript, &messages); commitErr != nil {
							span.SetStatus(tracing.SpanStatusError, commitErr.Error())
							sendEvent(errEvent(commitErr))
							return CanonicalRunResult{Events: events, Transcript: transcript}, commitErr
						}
					} else {
						appendToolReceipt(&messages, &transcript, tc, canceledOutput, ReceiptOutcomeInterrupted, consumer)
					}
					sendToolResultEvent(canceledOutput, true, tc.ID, ReceiptOutcomeInterrupted, nil)
					continue
				}

				sendEvent(AgentEvent{Kind: "tool_call", Content: tc.Name, Timestamp: time.Now(), ToolCallID: tc.ID})
				logger.Info("core.loop.tool_call", "iteration", iter, "tool", tc.Name)

				if consumer != nil {
					result, commitErr := consumer.executeSequentialCall(iterationCtx, registry, assistantOrdinal, assistantEntry.Message, tc, es, &transcript, &messages)
					sendToolResultEvent(result.output, result.isError, tc.ID, result.outcome, result.sourceTruncated, result.receiptOutputTruncated)
					if commitErr != nil {
						if !hasUnknownToolOutcome(commitErr) && callIndex+1 < len(resp.ToolCalls) && (errors.Is(commitErr, context.Canceled) || errors.Is(commitErr, context.DeadlineExceeded) || errors.Is(commitErr, ErrRunCommitPreparedInvocationUnavailable) || errors.Is(commitErr, ErrRunCommitChildUnsupported) || errors.Is(commitErr, ErrRunCommitStreamingUnsupported) || errors.Is(commitErr, ErrEditRecoveryStaleRetry)) {
							for _, undispatched := range resp.ToolCalls[callIndex+1:] {
								const skippedOutput = "Tool call not dispatched because a prior tool call stopped the group"
								if suffixErr := consumer.commitKnownCall(assistantOrdinal, assistantEntry.Message, "batch-"+newClaimID(), undispatched, uint64(len(transcript)), skippedOutput, ReceiptOutcomeInterrupted, &transcript, &messages); suffixErr != nil {
									commitErr = errors.Join(commitErr, suffixErr)
									break
								}
								sendToolResultEvent(skippedOutput, true, undispatched.ID, ReceiptOutcomeInterrupted, nil)
							}
						}
						span.SetStatus(tracing.SpanStatusError, commitErr.Error())
						sendEvent(errEvent(commitErr))
						return CanonicalRunResult{Events: events, Transcript: transcript}, commitErr
					}
					continue
				}
				resultText, isErr, imageBlocks, execErr := executeSingleToolWithImages(iterationCtx, registry, toToolsCall(tc), es)
				isError := isErr
				if execErr != nil {
					logger.Warn("core.loop.tool_error", "tool", tc.Name, "err", execErr)
					resultText = "Error: " + execErr.Error()
					isError = true
				}
				outcome := toolReceiptOutcome(iterationCtx, execErr, isError)
				sendToolResultEvent(resultText, isError, tc.ID, outcome, nil)
				appendToolReceipt(&messages, &transcript, tc, resultText, outcome, consumer, spanCtx)
				attachToolContentBlocks(&messages, &transcript, imageBlocks)
				if outcome == ReceiptOutcomeUnknown {
					for _, undispatched := range resp.ToolCalls[callIndex+1:] {
						skippedOutput := "Tool call not dispatched because a prior tool outcome is unknown"
						if spanCtx.Err() != nil {
							skippedOutput = "Tool call canceled because a prior tool outcome is unknown"
						}
						sendToolResultEvent(skippedOutput, true, undispatched.ID, ReceiptOutcomeInterrupted, nil)
						appendToolReceipt(&messages, &transcript, undispatched, skippedOutput, ReceiptOutcomeInterrupted, consumer)
					}
					unknownErr := markUnknownToolOutcome(execErr)
					span.SetStatus(tracing.SpanStatusError, unknownErr.Error())
					sendEvent(errEvent(unknownErr))
					return CanonicalRunResult{Events: events, Transcript: transcript}, unknownErr
				}
				if execErr != nil && spanCtx.Err() != nil {
					span.SetStatus(tracing.SpanStatusError, execErr.Error())
					emitCanceledToolResults(execErr)
					sendEvent(errEvent(execErr))
					return CanonicalRunResult{Events: events, Transcript: transcript}, execErr
				}
				if callIndex+1 < len(resp.ToolCalls) && spanCtx.Err() != nil {
					cancelErr := spanCtx.Err()
					emitCanceledToolResults(cancelErr)
					sendEvent(errEvent(cancelErr))
					return CanonicalRunResult{Events: events, Transcript: transcript}, cancelErr
				}
			}
		}

		// Groups that stopped with an unknown tool outcome return before this
		// boundary; do not add shell side effects while the group is uncertain.
		if err := l.executePostToolActions(iterationCtx, registry, consumer, resp.ToolCalls, postToolSourceStart, func(event AgentEvent, index, ordinal uint64) {
			prior := eventCoordinates
			eventCoordinates = agentEventCoordinates{runID: prior.runID, canonicalTranscriptIndex: &index, assistantTranscriptOrdinal: &ordinal}
			sendEvent(event)
			eventCoordinates = prior
		}, &transcript, &messages); err != nil {
			return CanonicalRunResult{Events: events, Transcript: transcript}, err
		}
		if mergeSearchBatch != nil {
			mergeSearchBatch()
		}
		if adaptiveEnabled {
			adaptive.observe(transcript[postToolSourceStart:])
		}
		verification.observe(transcript[postToolSourceStart:], &processEvidence, l.executionMode == ExecutionModeParallel && len(resp.ToolCalls) > 1)
		if recoveryWindow {
			if consumer == nil || recoveryMismatch == nil || len(resp.ToolCalls) != 1 || len(transcript) != postToolSourceStart+1 {
				err := errors.New("core: edit recovery did not produce one correlated read receipt")
				span.SetStatus(tracing.SpanStatusError, err.Error())
				sendEvent(errEvent(err))
				return CanonicalRunResult{Events: events, Transcript: transcript}, err
			}
			call := resp.ToolCalls[0]
			receipt := transcript[len(transcript)-1]
			action, ok := consumer.completedTools[call.ID]
			if !ok || !validRecoveryRead(consumer, call, action, receipt, assistantOrdinal, recoveryMismatch) {
				err := errors.New("core: edit recovery read lacks a successful same-file stock read proof")
				span.SetStatus(tracing.SpanStatusError, err.Error())
				sendEvent(errEvent(err))
				return CanonicalRunResult{Events: events, Transcript: transcript}, err
			}
			recoveryRead = action.readEvidence
		}
		previousEdit = nil
		if consumer != nil && resp.Content == "" && len(resp.ToolCalls) == 1 && len(transcript) == postToolSourceStart+1 {
			call := resp.ToolCalls[0]
			receipt := transcript[len(transcript)-1].Message
			if resolverBacked && toolCatalogVersioned {
				previousQuietWait = captureCompletedProcessSessionQuietWait(iterationCtx, consumer, resp, receipt, assistantOrdinal, waitScope)
			}
			action := consumer.completedTools[call.ID]
			if call.Name == "edit" && receipt.Role == string(llm.RoleTool) && receipt.ToolCallID == call.ID &&
				receipt.ReceiptOutcome == ReceiptOutcomeError && action.editMismatch != nil && action.ordinal == assistantOrdinal {
				previousEdit = &completedEditForRecovery{
					response: cloneLLMMessage(*resp), action: action, callID: call.ID, ordinal: assistantOrdinal,
					inputGeneration: toolInputGeneration, catalogVersion: toolCatalogVersion,
					catalogVersioned: toolCatalogVersioned, mismatch: action.editMismatch,
				}
			}
		}
	}

	// Iteration budget exhausted.
	span.SetStatus(tracing.SpanStatusError, errMaxIterations.Error())
	logger.Error("core.loop.max_iterations", "max", l.maxIterations)
	sendEvent(errEvent(errMaxIterations))
	return CanonicalRunResult{Events: events, Transcript: transcript}, errMaxIterations
}

func toolInterceptionCancellationReceipt(err error) string {
	if message, ok := SafeToolInterceptionMessage(err); ok {
		return message
	}
	return toolInterceptorCanceledOutput
}

func preflightDurableRequest(
	ctx context.Context,
	messages []llm.Message,
	consumer *runCommitConsumer,
	compactor compaction.Compactor,
	estimator compaction.TokenEstimator,
	maxTokens int,
	currentSubmissionIndex int,
) ([]llm.Message, int, error) {
	items := borrowedMessageTurnItems(messages)
	if err := consumer.validateDurableRequest(items); err != nil {
		return nil, currentSubmissionIndex, err
	}
	if maxTokens <= 0 || estimator == nil || compaction.EstimateTokens(items, estimator) <= maxTokens {
		return messages, currentSubmissionIndex, nil
	}
	if err := compaction.ValidateCompactionEligible(items); err != nil {
		return nil, currentSubmissionIndex, fmt.Errorf("%w: %v", ErrDurableCompactionUnsupported, err)
	}
	if consumer.source == nil || compactor == nil {
		return nil, currentSubmissionIndex, ErrRunCommitCompactionProjectionUnavailable
	}
	currentInput, err := captureDurableCurrentInput(items, consumer.source, consumer.runID)
	if err != nil {
		return nil, currentSubmissionIndex, err
	}
	result, err := compaction.CompactPreservingImages(ctx, compactor, cloneCompactionTurnItems(items), maxTokens, estimator)
	if err != nil {
		if compaction.IsSummaryEssentialInputBudgetError(err) {
			return nil, currentSubmissionIndex, fmt.Errorf("%w: %w", ErrDurableCompactionUnsupported, err)
		}
		return nil, currentSubmissionIndex, err
	}
	projection, err := validateDurableCompactionResult(items, result, consumer.source, consumer.runID)
	if err != nil {
		return nil, currentSubmissionIndex, err
	}
	if err := bindActiveProcessSessionSummary(consumer, &projection, &result, maxTokens, estimator); err != nil {
		return nil, currentSubmissionIndex, err
	}
	if err := validateDurableCurrentInputPreserved(currentInput, result.Items); err != nil {
		return nil, currentSubmissionIndex, err
	}
	compactedSubmissionIndex := -1
	for index, item := range result.Items {
		if item.Runtime.Source == currentInput.Runtime.Source {
			// The preservation check above proves this full typed source is
			// present exactly once, including when tools follow the user input.
			compactedSubmissionIndex = index
			break
		}
	}
	if compactedSubmissionIndex < 0 {
		return nil, currentSubmissionIndex, fmt.Errorf("%w: preserved current input has no position", ErrDurableCompactionUnsupported)
	}
	if err := consumer.commitCompaction(projection, currentInput); err != nil {
		return nil, currentSubmissionIndex, err
	}
	return turnItemsToMessages(result.Items), compactedSubmissionIndex, nil
}

func preflightDurableRequestAt(
	ctx context.Context,
	messages []llm.Message,
	consumer *runCommitConsumer,
	compactor compaction.Compactor,
	estimator compaction.TokenEstimator,
	maxTokens int,
	currentSubmissionIndex int,
) ([]llm.Message, int, error) {
	compacted, index, commit, err := stageDurableRequestAt(ctx, messages, consumer, compactor, estimator, maxTokens, currentSubmissionIndex)
	if err != nil {
		return nil, currentSubmissionIndex, err
	}
	if commit != nil {
		if err := commit(); err != nil {
			return nil, currentSubmissionIndex, err
		}
	}
	return compacted, index, nil
}

func stageDurableRequestAt(
	ctx context.Context,
	messages []llm.Message,
	consumer *runCommitConsumer,
	compactor compaction.Compactor,
	estimator compaction.TokenEstimator,
	maxTokens int,
	currentSubmissionIndex int,
) ([]llm.Message, int, func() error, error) {
	items := borrowedMessageTurnItems(messages)
	if err := consumer.validateDurableRequest(items); err != nil {
		return nil, currentSubmissionIndex, nil, err
	}
	if currentSubmissionIndex < 0 || currentSubmissionIndex >= len(items) {
		return nil, currentSubmissionIndex, nil, &RequestEnvelopeError{Reason: "current submission cannot be preserved during compaction"}
	}
	currentID := items[currentSubmissionIndex].ID
	if maxTokens <= 0 || estimator == nil {
		return messages, currentSubmissionIndex, nil, nil
	}
	if err := compaction.ValidateCompactionEligible(items); err != nil {
		return nil, currentSubmissionIndex, nil, fmt.Errorf("%w: %v", ErrDurableCompactionUnsupported, err)
	}
	if consumer.source == nil || compactor == nil {
		return nil, currentSubmissionIndex, nil, ErrRunCommitCompactionProjectionUnavailable
	}
	currentInput, err := captureDurableCurrentInput(items, consumer.source, consumer.runID)
	if err != nil {
		return nil, currentSubmissionIndex, nil, err
	}
	result, err := compaction.CompactPreservingImages(ctx, compactor, cloneCompactionTurnItems(items), maxTokens, estimator)
	if err != nil {
		if compaction.IsSummaryEssentialInputBudgetError(err) {
			return nil, currentSubmissionIndex, nil, fmt.Errorf("%w: %w", ErrDurableCompactionUnsupported, err)
		}
		return nil, currentSubmissionIndex, nil, err
	}
	projection, err := validateDurableCompactionResult(items, result, consumer.source, consumer.runID)
	if err != nil {
		return nil, currentSubmissionIndex, nil, err
	}
	if err := bindActiveProcessSessionSummary(consumer, &projection, &result, maxTokens, estimator); err != nil {
		return nil, currentSubmissionIndex, nil, err
	}
	if err := validateDurableCurrentInputPreserved(currentInput, result.Items); err != nil {
		return nil, currentSubmissionIndex, nil, err
	}
	compactedSubmissionIndex := -1
	for index, item := range result.Items {
		if item.ID != currentID {
			continue
		}
		if compactedSubmissionIndex >= 0 {
			return nil, currentSubmissionIndex, nil, &RequestEnvelopeError{Reason: "compactor duplicated the current submission"}
		}
		compactedSubmissionIndex = index
	}
	if compactedSubmissionIndex < 0 {
		return nil, currentSubmissionIndex, nil, &RequestEnvelopeError{Reason: "compactor removed the current submission"}
	}
	commit := func() error {
		return consumer.commitCompaction(projection, currentInput)
	}
	return turnItemsToMessages(result.Items), compactedSubmissionIndex, commit, nil
}

func preflightNonDurableRequest(
	ctx context.Context,
	messages []llm.Message,
	currentSubmissionIndex int,
	midTurnCompactor *compaction.MidTurnCompact,
	compactor compaction.Compactor,
	estimator compaction.TokenEstimator,
	maxTokens int,
) ([]llm.Message, int, compaction.CompactResult, error) {
	if currentSubmissionIndex < 0 || currentSubmissionIndex >= len(messages) {
		return nil, currentSubmissionIndex, compaction.CompactResult{}, errCurrentSubmissionNotPreserved
	}
	items := borrowedMessageTurnItems(messages)
	items, err := compaction.NormalizeToolCallGroups(items)
	if err != nil {
		return nil, currentSubmissionIndex, compaction.CompactResult{}, err
	}
	currentSubmissionID := items[currentSubmissionIndex].ID
	compacted, result, err := midTurnCompactor.CompactIfNeeded(ctx, items, maxTokens, estimator, withIsolatedCompactorInput(compactor))
	if err != nil {
		return nil, currentSubmissionIndex, result, err
	}
	if !result.Triggered {
		return messages, currentSubmissionIndex, result, nil
	}
	compactedItems, err := compaction.NormalizeToolCallGroups(compacted.Items)
	if err != nil {
		return nil, currentSubmissionIndex, result, err
	}
	compactedSubmissionIndex := -1
	for index, item := range compactedItems {
		if item.ID != currentSubmissionID {
			continue
		}
		if compactedSubmissionIndex >= 0 {
			return nil, currentSubmissionIndex, result, errCurrentSubmissionNotPreserved
		}
		compactedSubmissionIndex = index
	}
	if compactedSubmissionIndex < 0 {
		return nil, currentSubmissionIndex, result, errCurrentSubmissionNotPreserved
	}
	compactedMessages := turnItemsToMessages(compactedItems)
	if !reflect.DeepEqual(cloneLLMMessage(messages[currentSubmissionIndex]), compactedMessages[compactedSubmissionIndex]) {
		return nil, currentSubmissionIndex, result, errCurrentSubmissionNotPreserved
	}
	return compactedMessages, compactedSubmissionIndex, result, nil
}

type pendingInput struct {
	history []AgentMessage
	message AgentMessage
}

func pendingRunInput(history []AgentMessage, content string, consumer *runCommitConsumer) pendingInput {
	history = cloneAgentMessages(history)
	priorCount := uint64(0)
	if consumer.source != nil {
		priorCount = uint64(len(consumer.source.SourceEntryIDs))
	}
	runID := consumer.runID
	index := -1
	if len(history) > 0 {
		last := history[len(history)-1]
		if last.Role == string(llm.RoleUser) && last.Content == content {
			switch last.Runtime.Source.Kind {
			case llm.SourcePendingRunInput:
				index = len(history) - 1
			case llm.SourceNone:
				if last.InputKind == InputKindUser {
					index = len(history) - 1
				}
			}
		}
	}
	if index < 0 {
		message := AgentMessage{Role: string(llm.RoleUser), Content: content, InputKind: InputKindUser}
		history = append(history, message)
		index = len(history) - 1
	}
	message := history[index]
	message.Runtime.Source = llm.SourceRef{
		Kind: llm.SourcePendingRunInput, RunID: runID, PriorSourceCount: priorCount,
	}
	message.Runtime.ReceiptOutcome = message.ReceiptOutcome
	history[index] = message
	return pendingInput{history: history, message: message}
}

func transcriptAssistantEntry(resp *llm.Message) (TranscriptEntry, error) {
	entry := AgentMessage{Role: string(llm.RoleAssistant), Content: resp.Content}
	if resp.Usage != nil {
		usage := *resp.Usage
		entry.Usage = &usage
	}
	if resp.ContentBlocks != nil {
		entry.ContentBlocks = append([]llm.ContentBlock(nil), resp.ContentBlocks...)
		for i := range entry.ContentBlocks {
			if resp.ContentBlocks[i].ImageURL != nil {
				imageURL := *resp.ContentBlocks[i].ImageURL
				entry.ContentBlocks[i].ImageURL = &imageURL
			}
		}
	}
	if len(resp.ToolCalls) > 0 {
		encoded, err := json.Marshal(resp.ToolCalls)
		if err != nil {
			return TranscriptEntry{}, fmt.Errorf("core: clone assistant tool calls for transcript: %w", err)
		}
		if err := json.Unmarshal(encoded, &entry.ToolCalls); err != nil {
			return TranscriptEntry{}, fmt.Errorf("core: decode cloned assistant tool calls: %w", err)
		}
	}
	return TranscriptEntry{Message: entry}, nil
}

func validateCompleteToolCalls(calls []llm.ToolCall) error {
	if len(calls) > guardedStreamMaxToolCalls {
		return fmt.Errorf("core: response contains more than %d tool calls", guardedStreamMaxToolCalls)
	}
	seen := make(map[string]struct{}, len(calls))
	var payloadBytes int
	for _, call := range calls {
		if call.ViaToolInvoke {
			return errors.New("core: model output contains host tool routing metadata")
		}
		if call.ID == "" || call.Name == "" {
			return errors.New("core: tool call is missing its ID or name")
		}
		if _, exists := seen[call.ID]; exists {
			return fmt.Errorf("core: response contains duplicate tool call ID %q", call.ID)
		}
		seen[call.ID] = struct{}{}
		if call.Args != nil {
			if _, ok := call.Args.(map[string]any); !ok {
				return fmt.Errorf("core: tool call %q has invalid arguments", call.ID)
			}
		}
		encoded, err := json.Marshal(call)
		if err != nil {
			return fmt.Errorf("core: encode tool call %q: %w", call.ID, err)
		}
		if len(encoded) > guardedStreamMaxBytes-payloadBytes {
			return fmt.Errorf("core: tool calls exceed %d-byte payload limit", guardedStreamMaxBytes)
		}
		payloadBytes += len(encoded)
	}
	return nil
}

func appendToolReceipt(messages *[]llm.Message, transcript *[]TranscriptEntry, call llm.ToolCall, content, outcome string, consumer *runCommitConsumer, auditContexts ...context.Context) {
	metadata := consumer.transcriptMetadata(uint64(len(*transcript)), outcome)
	*messages = append(*messages, llm.Message{
		Role:       llm.RoleTool,
		ToolCallID: call.ID,
		Name:       call.Name,
		Content:    content,
		Runtime:    metadata,
	})
	appendTranscriptToolReceipt(transcript, call, content, outcome, consumer, auditContexts...)
}

func appendTranscriptToolReceipt(transcript *[]TranscriptEntry, call llm.ToolCall, content, outcome string, consumer *runCommitConsumer, auditContexts ...context.Context) {
	var auditCtx context.Context
	if consumer != nil {
		auditCtx = consumer.ctx
	}
	if len(auditContexts) > 0 {
		auditCtx = auditContexts[0]
	}
	digest := takeMaterializedArtifact(auditCtx, call.ID)
	*transcript = append(*transcript, TranscriptEntry{Message: AgentMessage{
		Role:                       string(llm.RoleTool),
		Content:                    content,
		ToolCallID:                 call.ID,
		ToolName:                   call.Name,
		MaterializedArtifactDigest: digest,
		ReceiptOutcome:             outcome,
		Runtime:                    consumer.transcriptMetadata(uint64(len(*transcript)), outcome),
	}})
}

func toolReceiptOutcome(ctx context.Context, err error, isError bool) string {
	if err != nil {
		// A private timeout borrowed from a prepared action is not authority
		// for an unprepared legacy/custom dispatch.
		if tools.IsPreparedBashOwnTimeout(err) {
			return ReceiptOutcomeUnknown
		}
		if hasUnknownToolOutcome(err) {
			return ReceiptOutcomeUnknown
		}
		var outcome interface{ OutcomeUnknown() bool }
		if errors.As(err, &outcome) {
			if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return ReceiptOutcomeInterrupted
			}
		}
		if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return ReceiptOutcomeUnknown
		}
		return ReceiptOutcomeError
	}
	if isError {
		return ReceiptOutcomeError
	}
	return ReceiptOutcomeSuccess
}

func hasUnknownToolOutcome(err error) bool {
	var outcome interface{ OutcomeUnknown() bool }
	return errors.As(err, &outcome) && outcome.OutcomeUnknown()
}

// messagesToTurnItems converts []llm.Message to []compaction.TurnItem for the
// mid-turn compaction pipeline. Tool-result messages are mapped to the
// TurnItem.ToolResult field so compactors (e.g. MicroCompactor) can replace
// them with placeholders.
func messagesToTurnItems(messages []llm.Message) []compaction.TurnItem {
	items := borrowedMessageTurnItems(messages)
	for i := range items {
		items[i] = cloneCompactionTurnItem(items[i])
	}
	return items
}

// borrowedMessageTurnItems gives preflight its own item storage. Nested values
// remain read-only until an isolated copy is passed to the compactor.
func borrowedMessageTurnItems(messages []llm.Message) []compaction.TurnItem {
	items := make([]compaction.TurnItem, len(messages))
	var targets map[string]string
	for i, message := range messages {
		items[i] = newMessageTurnItem(i, AgentMessage{
			Role:           string(message.Role),
			Content:        message.Content,
			ContentBlocks:  message.ContentBlocks,
			Usage:          message.Usage,
			ToolCalls:      message.ToolCalls,
			ToolCallID:     message.ToolCallID,
			ToolName:       message.Name,
			ReceiptOutcome: message.Runtime.ReceiptOutcome,
			Runtime:        message.Runtime,
		}, message.FinishReason)
		if message.Role == llm.RoleTool {
			target, routed := targets[message.ToolCallID]
			items[i].ProviderToolInvokeReceipt = routed && target == message.Name
		} else {
			targets = stableToolReceiptTargets(message)
		}
	}
	return items
}

func cloneLLMMessage(message llm.Message) llm.Message {
	cloned := cloneAgentMessage(AgentMessage{
		Role: string(message.Role), Content: message.Content, ContentBlocks: message.ContentBlocks,
		Usage: message.Usage, ToolCalls: message.ToolCalls, ToolCallID: message.ToolCallID,
		ToolName: message.Name, Runtime: message.Runtime,
	})
	message.ContentBlocks = cloned.ContentBlocks
	message.Usage = cloned.Usage
	message.ToolCalls = cloned.ToolCalls
	return message
}

// agentMessagesToTurnItems retains source metadata while preparing the
// canonical Agent history for a durable request preflight.
func agentMessagesToTurnItems(messages []AgentMessage) []compaction.TurnItem {
	items := make([]compaction.TurnItem, len(messages))
	for i, message := range messages {
		items[i] = newMessageTurnItem(i, cloneAgentMessage(message), "")
	}
	return items
}

func newMessageTurnItem(i int, message AgentMessage, finishReason string) compaction.TurnItem {
	item := compaction.TurnItem{
		ID:             "msg-" + strconv.Itoa(i),
		Role:           message.Role,
		ContentBlocks:  message.ContentBlocks,
		Usage:          message.Usage,
		ToolCalls:      message.ToolCalls,
		ToolCallID:     message.ToolCallID,
		ToolName:       message.ToolName,
		ReceiptOutcome: message.ReceiptOutcome,
		Runtime:        message.Runtime,
		FinishReason:   finishReason,
	}
	if message.Role == compaction.RoleTool {
		item.ToolResult = message.Content
	} else {
		item.Content = message.Content
	}
	if message.Role == compaction.RoleUser {
		sourceKind := message.Runtime.Source.Kind
		if sourceKind == llm.SourceRunSummary {
			item.IsCompaction = true
		} else if sourceKind == llm.SourcePriorPublished {
			if raw, ok := compaction.UnwrapUntrustedSummaryContext(item.Content); ok {
				item.Content = raw
				item.IsCompaction = true
			}
		}
		if item.IsCompaction {
			if raw, ok := compaction.UnwrapUntrustedSummaryContext(item.Content); ok {
				item.Content = raw
			}
		}
	}
	return item
}

// turnItemsToMessages converts compacted items back to model history. Summary
// markers are projected as untrusted user content exactly once; runtime source
// coordinates remain private to this invocation and are not provider JSON.
func turnItemsToMessages(items []compaction.TurnItem) []llm.Message {
	messages := make([]llm.Message, len(items))
	for i, item := range items {
		message := llm.Message{
			Role:          llm.Role(item.Role),
			ContentBlocks: item.ContentBlocks,
			ToolCalls:     item.ToolCalls,
			ToolCallID:    item.ToolCallID,
			Name:          item.ToolName,
			Usage:         item.Usage,
			FinishReason:  item.FinishReason,
			Runtime:       item.Runtime,
		}
		if message.Runtime.ReceiptOutcome == "" {
			message.Runtime.ReceiptOutcome = item.ReceiptOutcome
		}
		if item.IsCompaction {
			content := item.Content
			if content == "" {
				content = "[compacted]"
			}
			if raw, ok := compaction.UnwrapUntrustedSummaryContext(content); ok {
				content = raw
			}
			message.Role = llm.RoleUser
			message.Content = compaction.UntrustedSummaryContext(content)
			message.ContentBlocks = nil
			message.ToolCalls = nil
			message.ToolCallID = ""
			message.Name = ""
			message.Usage = nil
			message.FinishReason = ""
		} else if item.Role == compaction.RoleTool {
			message.Content = item.ToolResult
		} else {
			message.Content = item.Content
		}
		messages[i] = message
	}
	return messages
}

// streamGenerate calls the LLM in streaming mode. It consumes chunks from
// model.Stream() in real time, emitting incremental "message" events via the
// EventStream so the TUI can render tokens as they arrive. The complete
// response (with accumulated tool calls) is returned.
func (l *LoopAgent) streamGenerate(ctx context.Context, model llm.BaseChatModel, messages []llm.Message, toolOpts []llm.Option, es EventStream) (*llm.Message, error) {
	return l.streamGenerateWithBudget(ctx, model, messages, toolOpts, es, &guardedStreamBudget{}, true)
}

func (l *LoopAgent) streamGenerateWithPreparedBudget(
	ctx context.Context,
	model llm.BaseChatModel,
	plan *llm.PreparedRequestPlan,
	es EventStream,
	budget *guardedStreamBudget,
	publishIncremental bool,
) (*llm.Message, error) {
	if plan == nil {
		return nil, &RequestEnvelopeError{Reason: "prepared request plan is missing"}
	}
	option, err := llm.OptionFromGenerationOptions(plan.Options())
	if err != nil {
		return nil, &RequestEnvelopeError{Reason: "prepared generation options cannot be copied for dispatch", Cause: err}
	}
	ctx = llm.WithPreparedRequestPlan(ctx, plan)
	return l.streamGenerateProviderView(ctx, model, plan.Messages(), []llm.Option{option}, es, budget, publishIncremental)
}

func (l *LoopAgent) streamGenerateWithBudget(ctx context.Context, model llm.BaseChatModel, messages []llm.Message, toolOpts []llm.Option, es EventStream, budget *guardedStreamBudget, publishIncremental bool) (*llm.Message, error) {
	if _, prepared := llm.PreparedRequestPlanFromContext(ctx); !prepared {
		messages = projectIncrementalFileReads(ctx, messages)
	}
	return l.streamGenerateProviderView(ctx, model, messages, toolOpts, es, budget, publishIncremental)
}

// A candidate may be rejected at completion or during tool routing. Keep it
// out of the live stream until RunCanonical can publish the accepted message.
type deferredAssistantContentKey struct{}

func (l *LoopAgent) streamGenerateProviderView(ctx context.Context, model llm.BaseChatModel, messages []llm.Message, toolOpts []llm.Option, es EventStream, budget *guardedStreamBudget, publishIncremental bool) (*llm.Message, error) {
	publishIncremental = publishIncremental && ctx.Value(deferredAssistantContentKey{}) == nil
	if l.projectPromptCheck != nil {
		if err := l.projectPromptCheck(ctx); err != nil {
			return nil, &RequestEnvelopeError{Reason: "project prompt scope is no longer current", Cause: err}
		}
	}
	streamCtx, cancel := context.WithCancelCause(ctx)
	ch, err := model.Stream(streamCtx, projectStableToolHistory(messages), toolOpts...)
	if err != nil {
		cause := context.Cause(ctx)
		if cause == nil {
			cancel(llm.NewLocalStreamAbortCause(err))
		} else {
			cancel(cause)
		}
		if ch != nil {
			for range ch {
			}
		}
		// Stream failed — propagate the error directly rather than falling
		// back to Generate, because Generate would advance the model's
		// call index a second time and return a different result.
		return nil, err
	}
	if ch == nil {
		err = fmt.Errorf("streamGenerate: nil channel from model")
		cancel(llm.NewLocalStreamAbortCause(err))
		return nil, err
	}
	abortAndDrain := func(failure error) {
		cause := context.Cause(ctx)
		if cause == nil {
			cancel(llm.NewLocalStreamAbortCause(failure))
		} else {
			cancel(cause)
		}
		for range ch {
		}
	}

	var contentBuf strings.Builder
	var toolCalls []llm.ToolCall
	var finishReason string
	var usage *llm.Usage
	finalSeen := false

	for {
		var chunk llm.MessageChunk
		var ok bool
		select {
		case <-streamCtx.Done():
			cause := context.Cause(ctx)
			if cause == nil {
				cause = context.Cause(streamCtx)
			}
			if cause == nil {
				cause = streamCtx.Err()
			}
			abortAndDrain(cause)
			return nil, fmt.Errorf("core: stream canceled: %w", cause)
		case chunk, ok = <-ch:
		}
		if !ok {
			break
		}
		if fenceErr := CheckRunGeneration(ctx); fenceErr != nil {
			abortAndDrain(fenceErr)
			return nil, toolOutcomeUnknownError{cause: fenceErr}
		}
		// Record text carried on the chunk before its error path returns. A
		// rejected response is not a clean empty-content edit result even when
		// the provider attaches partial assistant text to the error chunk.
		if budget != nil && chunk.Content != "" {
			budget.assistantText = true
		}
		if chunk.Error != nil {
			abortAndDrain(chunk.Error)
			return nil, chunk.Error
		}
		if ctx.Err() != nil {
			cause := context.Cause(ctx)
			if cause == nil {
				cause = ctx.Err()
			}
			abortAndDrain(cause)
			return nil, fmt.Errorf("core: stream canceled: %w", cause)
		}
		if finalSeen {
			err = errors.New("core: stream emitted data after its final chunk")
			abortAndDrain(err)
			return nil, err
		}
		if budget != nil {
			if err := budget.accountChunk(chunk); err != nil {
				abortAndDrain(err)
				return nil, err
			}
		}
		if !chunk.Final && len(chunk.ToolCalls) > 0 {
			err = errors.New("core: stream emitted tool calls before the final chunk")
			abortAndDrain(err)
			return nil, err
		}
		if chunk.Content != "" {
			contentBuf.WriteString(chunk.Content)
			// Send incremental events only to the EventStream (real-time
			// streaming for TUI consumers), not to the returned events slice.
			// The complete non-incremental "message" event is emitted by the
			// loop once the response finishes.
			if publishIncremental && es != nil {
				if budget != nil {
					budget.visible = true
				}
				_ = es.Send(stampAgentEvent(agentEventCoordinatesFromContext(ctx), AgentEvent{ //nolint:errcheck
					Kind:        "message",
					Content:     chunk.Content,
					Timestamp:   time.Now(),
					Incremental: true,
				}))
			}
		}
		if chunk.Final {
			finalSeen = true
			if len(chunk.ToolCalls) > 0 {
				toolCalls = chunk.ToolCalls
			}
			if chunk.FinishReason != "" {
				finishReason = chunk.FinishReason
			}
		}
		// Track the last non-nil Usage so it propagates to the returned
		// Message. Providers set Usage on the Final chunk.
		if chunk.Usage != nil {
			usage = chunk.Usage
		}
	}

	if ctx.Err() != nil {
		cause := context.Cause(ctx)
		if cause == nil {
			cause = ctx.Err()
		}
		abortAndDrain(cause)
		return nil, fmt.Errorf("core: stream canceled: %w", cause)
	}
	if !finalSeen {
		err = errors.New("core: stream ended without a final chunk")
		abortAndDrain(err)
		return nil, err
	}

	response := &llm.Message{
		Role:         llm.RoleAssistant,
		Content:      contentBuf.String(),
		ToolCalls:    toolCalls,
		FinishReason: finishReason,
		Usage:        usage,
	}
	if budget != nil {
		candidateBytes, sizeErr := candidatePayloadBytes(response)
		if sizeErr != nil {
			cancel(llm.NewLocalStreamAbortCause(sizeErr))
			return nil, sizeErr
		}
		if candidateBytes > guardedStreamMaxBytes {
			err = fmt.Errorf("core: response segment exceeds %d-byte candidate limit", guardedStreamMaxBytes)
			cancel(llm.NewLocalStreamAbortCause(err))
			return nil, err
		}
	}
	cancel(nil)
	acceptIncrementalFileReads(ctx, messages)
	return response, nil
}

// generateWithContinuation wraps streamGenerate with automatic truncation
// detection and continuation. When the model's finish_reason is "length"
// (output cut off by max_tokens), the partial assistant response is appended
// to the conversation and the model is asked to continue. The continuation
// content is merged into the original response. Tool calls from a truncated
// response are partial (JSON args cut off) and are dropped before execution;
// only tool calls from a non-truncated (finish_reason != "length") response
// are kept. At most maxContinuationAttempts retries are issued; if the output
// is still truncated after that, the candidate is rejected and no complete
// assistant turn is returned.
func (l *LoopAgent) generateWithContinuation(ctx context.Context, model llm.BaseChatModel, messages []llm.Message, toolOpts []llm.Option, es EventStream, logger *slog.Logger) (*llm.Message, error) {
	return l.generateWithContinuationAndCompaction(ctx, model, messages, toolOpts, es, logger, nil, nil, nil, 0)
}

func (l *LoopAgent) generateWithContinuationAndCompaction(
	ctx context.Context,
	model llm.BaseChatModel,
	messages []llm.Message,
	toolOpts []llm.Option,
	es EventStream,
	logger *slog.Logger,
	consumer *runCommitConsumer,
	compactor compaction.Compactor,
	estimator compaction.TokenEstimator,
	maxTokens int,
) (*llm.Message, error) {
	return l.generateWithContinuationAndCompactionState(ctx, model, messages, len(messages)-1, toolOpts, es, logger, consumer, nil, compactor, estimator, maxTokens, 0, nil)
}

type preparedLoopRequestState struct {
	messages               []llm.Message
	currentSubmissionIndex int
	completedCandidate     llm.ResolvedCandidateHandle
}

const finalPIIGuardRepairFeedback = "Your previous response was withheld by the output safety check. Produce a concise final status using safe artifact paths, aggregate results, checks actually performed, and unresolved issues. Omit personal values and secrets. Do not call tools or claim new actions."

func (l *LoopAgent) generateWithPreparedContinuation(
	ctx context.Context,
	model llm.BaseChatModel,
	messages []llm.Message,
	currentSubmissionIndex int,
	toolOpts []llm.Option,
	es EventStream,
	logger *slog.Logger,
	consumer *runCommitConsumer,
	midTurnCompactor *compaction.MidTurnCompact,
	compactor compaction.Compactor,
	estimator compaction.TokenEstimator,
	maxTokens int,
	multimodalTokensPerItemReserve int,
) (*llm.Message, []llm.Message, int, error) {
	state := &preparedLoopRequestState{messages: messages, currentSubmissionIndex: currentSubmissionIndex}
	response, err := l.generateWithContinuationAndCompactionState(ctx, model, messages, currentSubmissionIndex, toolOpts, es, logger, consumer, midTurnCompactor, compactor, estimator, maxTokens, multimodalTokensPerItemReserve, state)
	var denied *completeResponseDenied
	if errors.As(err, &denied) && denied.code == CandidateOutputRejectionPII && denied.terminal && state.completedCandidate != nil && l.finalPIIGuardRepairGate != nil {
		allowed := l.finalPIIGuardRepairGate(ctx)
		if ctx.Err() != nil {
			return nil, state.messages, state.currentSubmissionIndex, ctx.Err()
		}
		if allowed && ctx.Value(editLoopRecoveryControlKey{}) == nil {
			response, err = l.repairFinalPIIGuardDenial(ctx, model, state, toolOpts, es, consumer, estimator, maxTokens, multimodalTokensPerItemReserve)
		}
	}
	return response, state.messages, state.currentSubmissionIndex, err
}

func (l *LoopAgent) generateWithContinuationAndCompactionState(
	ctx context.Context,
	model llm.BaseChatModel,
	messages []llm.Message,
	currentSubmissionIndex int,
	toolOpts []llm.Option,
	es EventStream,
	logger *slog.Logger,
	consumer *runCommitConsumer,
	midTurnCompactor *compaction.MidTurnCompact,
	compactor compaction.Compactor,
	estimator compaction.TokenEstimator,
	maxTokens int,
	multimodalTokensPerItemReserve int,
	state *preparedLoopRequestState,
) (*llm.Message, error) {
	if consumer != nil {
		if err := consumer.validateDurableRequest(messagesToTurnItems(messages)); err != nil {
			return nil, err
		}
	}
	guard, guarded := model.(CompleteResponseGuard)
	if guarded {
		if guard.MaxCandidateBytes() != guardedStreamMaxBytes {
			return nil, fmt.Errorf("core: complete-response guard must advertise the %d-byte candidate limit", guardedStreamMaxBytes)
		}
		ctx = llm.WithLoopOwnedContinuation(ctx)
		sendAssistantGenerationLifecycleEvent(ctx, es, EventKindAssistantGenerationStarted)
		defer sendAssistantGenerationLifecycleEvent(ctx, es, EventKindAssistantGenerationFinished)
	}
	mainCtx, operationActive, operationErr := providerOperationContext(ctx, model, llm.OperationMainRequest)
	if operationErr != nil {
		return nil, operationErr
	}
	resp, messages, currentSubmissionIndex, budget, err := l.runMainProviderOperation(
		mainCtx, model, messages, toolOpts, es, guarded, operationActive,
		consumer, midTurnCompactor, compactor, estimator, maxTokens,
		multimodalTokensPerItemReserve, currentSubmissionIndex,
	)
	if state != nil {
		state.messages = messages
		state.currentSubmissionIndex = currentSubmissionIndex
		if err == nil && operationActive && guarded && l.finalPIIGuardRepairGate != nil {
			state.completedCandidate = successfulResolvedCandidate(mainCtx)
		}
	}
	if err != nil {
		return nil, err
	}
	if resp == nil {
		return nil, errors.New("core: provider operation returned a nil response")
	}

	// Lazily create a continuation span only when the response is truncated.
	// The span is a child of the loop.run span (ctx carries it). When tracing
	// is disabled, SpanFromContext returns a noop span with zero overhead.
	var contSpan tracing.TraceSpan
	var droppedCount int
	var attemptCount int
	if resp.FinishReason == "length" {
		contSpan, _ = tracing.SpanFromContext(ctx, "loop.continuation", tracing.SpanKindInternal)
	}
	defer func() {
		if contSpan == nil {
			return
		}
		contSpan.SetAttributes(
			tracing.Attribute{Key: "attempts", Value: attemptCount},
			tracing.Attribute{Key: "partial_tool_calls_dropped", Value: droppedCount},
			tracing.Attribute{Key: "finish_reason", Value: resp.FinishReason},
		)
		if resp.FinishReason == "length" {
			contSpan.SetStatus(tracing.SpanStatusError,
				"max continuation attempts exceeded with truncated output")
		}
		contSpan.End()
	}()

	for attempt := 0; attempt < maxContinuationAttempts && resp.FinishReason == "length"; attempt++ {
		attemptCount = attempt + 1

		// When the response is truncated by max_tokens, any tool calls in it
		// are partial (JSON args cut off, fields missing) and must not be
		// executed. Drop them before building the continuation request.
		if resp.FinishReason == "length" && len(resp.ToolCalls) > 0 {
			logger.Warn("partial_tool_calls_dropped", "count", len(resp.ToolCalls))
			if contSpan != nil {
				contSpan.AddEvent("partial_tool_calls_dropped",
					tracing.Attribute{Key: "count", Value: len(resp.ToolCalls)})
			}
			droppedCount += len(resp.ToolCalls)
			resp.ToolCalls = nil
		}

		// Build a continuation conversation: the original messages plus the
		// partial assistant response so the model picks up where it left off.
		continuationHistory := projectIncrementalFileReads(ctx, messages)
		if request := historyResultRequestFrom(ctx); request != nil {
			continuationHistory = request.state.project(ctx, continuationHistory, request.allowed, false, 0, estimator).messages
		}
		contMsgs := make([]llm.Message, len(continuationHistory), len(continuationHistory)+1)
		copy(contMsgs, continuationHistory)
		if control, ok := ctx.Value(stableToolSearchFeedbackKey{}).(llm.Message); ok {
			contMsgs = append(contMsgs, control)
		} else if control, ok := ctx.Value(verificationControlKey{}).(llm.Message); ok {
			contMsgs = append(contMsgs, control)
		}
		contMsgs = append(contMsgs, llm.Message{
			Role:         llm.RoleAssistant,
			Content:      resp.Content,
			ToolCalls:    resp.ToolCalls,
			FinishReason: resp.FinishReason,
		})

		logger.Info("core.loop.continuation", "attempt", attempt+1)

		contCtx := llm.WithContinuationNoReplay(ctx)
		contCtx, _, operationErr = providerOperationContext(contCtx, model, llm.OperationContinuation)
		if operationErr != nil {
			return nil, operationErr
		}
		contResp, contErr := l.streamGenerateProviderView(contCtx, model, contMsgs, isolateToolOptions(toolOpts), es, budget, !guarded)
		if contErr != nil {
			return nil, fmt.Errorf("core: continuation %d failed: %w", attempt+1, contErr)
		}
		if contResp == nil {
			return nil, fmt.Errorf("core: continuation %d returned a nil response", attempt+1)
		}

		// Merge the continuation into the original response. Content is
		// concatenated; tool calls are replaced (not appended) because any
		// previous tool calls were partial and have been dropped.
		resp.Content += contResp.Content
		resp.FinishReason = contResp.FinishReason
		resp.ToolCalls = contResp.ToolCalls
		resp.Usage = llm.MergeContinuationUsage(resp.Usage, contResp.Usage)
		candidateBytes, candidateErr := candidatePayloadBytes(resp)
		if candidateErr != nil {
			return nil, candidateErr
		}
		if candidateBytes > guardedStreamMaxBytes {
			return nil, fmt.Errorf("core: complete response exceeds %d-byte candidate limit", guardedStreamMaxBytes)
		}
	}

	// A still-truncated response is not a complete assistant turn and must not
	// be exposed as a successful answer or dispatched as a tool call.
	if resp.FinishReason == "length" {
		slog.WarnContext(ctx, "core.loop.truncation_max_attempts",
			"max_attempts", maxContinuationAttempts)
		return nil, fmt.Errorf("core: response remains truncated after %d continuation attempts", maxContinuationAttempts)
	}

	candidateBytes, candidateErr := candidatePayloadBytes(resp)
	if candidateErr != nil {
		return nil, candidateErr
	}
	if candidateBytes > guardedStreamMaxBytes {
		return nil, fmt.Errorf("core: complete response exceeds %d-byte candidate limit", guardedStreamMaxBytes)
	}
	if guarded {
		if err := validateCompleteToolCalls(resp.ToolCalls); err != nil {
			return nil, fmt.Errorf("core: reject invalid guarded tool candidate: %w", err)
		}
		checked, checkErr := guard.CheckCandidate(ctx, resp.Content)
		if checkErr != nil {
			return nil, fmt.Errorf("core: check complete response: %w", checkErr)
		}
		if checked == nil {
			return nil, errors.New("core: complete-response guard returned nil result")
		}
		if checked.Sanitized != "" {
			resp.Content = checked.Sanitized
		} else if !checked.Allowed {
			return nil, &completeResponseDenied{
				code:     checked.RejectionCode,
				terminal: llm.IsNormalFinishReason(resp.FinishReason) && len(resp.ToolCalls) == 0 && resp.Content != "" && attemptCount == 0 && budget != nil && !budget.visible,
			}
		}
		if len(resp.Content) > guard.MaxCandidateBytes() {
			return nil, fmt.Errorf("core: guarded response exceeds %d-byte candidate limit", guard.MaxCandidateBytes())
		}
		candidateBytes, candidateErr = candidatePayloadBytes(resp)
		if candidateErr != nil {
			return nil, candidateErr
		}
		if candidateBytes > guard.MaxCandidateBytes() {
			return nil, fmt.Errorf("core: guarded response payload exceeds %d-byte candidate limit", guard.MaxCandidateBytes())
		}
		if es != nil && resp.Content != "" && ctx.Value(deferredAssistantContentKey{}) == nil {
			budget.visible = true
			_ = es.Send(stampAgentEvent(agentEventCoordinatesFromContext(ctx), AgentEvent{Kind: "message", Content: resp.Content, Timestamp: time.Now(), Incremental: true})) //nolint:errcheck
		}
	}

	return resp, nil
}

func sendAssistantGenerationLifecycleEvent(ctx context.Context, es EventStream, kind string) {
	if es == nil {
		return
	}
	event := AgentEvent{Kind: kind, Timestamp: time.Now()}
	_ = es.Send(stampAgentEvent(agentEventCoordinatesFromContext(ctx), event)) //nolint:errcheck
}

// successfulResolvedCandidate reads only the operation owner's completed
// attempt metadata; denied candidate payloads never enter the repair state.
func successfulResolvedCandidate(ctx context.Context) llm.ResolvedCandidateHandle {
	authority, ok := llm.OperationDispatchAuthorityFromContext(ctx)
	if !ok {
		return nil
	}
	owner, ok := authority.(*providerOperationAuthority)
	if !ok {
		return nil
	}
	owner.mu.Lock()
	defer owner.mu.Unlock()
	result, exists := owner.finished[owner.lastFinished]
	if !exists || result.Outcome != llm.AttemptSuccess || result.Failure != llm.FailureNone {
		return nil
	}
	candidate := owner.candidates[result.Identity.Candidate]
	if candidate == nil || candidate.Identity() != result.Identity {
		return nil
	}
	return candidate
}

func (l *LoopAgent) repairFinalPIIGuardDenial(
	ctx context.Context,
	model llm.BaseChatModel,
	state *preparedLoopRequestState,
	toolOpts []llm.Option,
	es EventStream,
	consumer *runCommitConsumer,
	estimator compaction.TokenEstimator,
	maxTokens, multimodalTokensPerItemReserve int,
) (response *llm.Message, repairErr error) {
	span, spanCtx := tracing.SpanFromContext(ctx, "core.output_guard.repair", tracing.SpanKindInternal)
	span.SetAttributes(tracing.Attribute{Key: "code", Value: "pii"}, tracing.Attribute{Key: "max_dispatches", Value: 1})
	defer func() {
		if repairErr != nil {
			span.SetAttributes(tracing.Attribute{Key: "result", Value: "failed"})
			span.SetStatus(tracing.SpanStatusError, "final PII repair failed")
		} else {
			span.SetAttributes(tracing.Attribute{Key: "result", Value: "accepted"})
			span.SetStatus(tracing.SpanStatusOK, "")
		}
		span.End()
	}()
	ctx = spanCtx
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := CheckRunGeneration(ctx); err != nil {
		return nil, err
	}
	guard, guarded := model.(CompleteResponseGuard)
	if !guarded || state == nil || state.completedCandidate == nil {
		return nil, errors.New("core: final PII repair requires a completed guarded provider attempt")
	}
	if consumer != nil {
		if err := consumer.validateDurableRequest(messagesToTurnItems(state.messages)); err != nil {
			return nil, err
		}
	}
	factory, ok := llm.RunOperationFactoryFromContext(ctx)
	if !ok {
		return nil, llm.ErrOperationAuthorityRequired
	}
	ctx = llm.WithContinuationNoReplay(llm.WithLoopOwnedContinuation(ctx))
	authority, err := factory.NewOperation(ctx, llm.OperationMainRequest, 1, llm.ProviderCandidatesFromModel(model))
	if err != nil {
		return nil, fmt.Errorf("core: create final PII repair operation: %w", err)
	}
	ctx = llm.WithOperationDispatchAuthority(ctx, authority)
	proposal, err := initialMainCandidateProposal(ctx, model)
	if err != nil {
		return nil, err
	}
	if proposal.Candidate != state.completedCandidate {
		return nil, &RequestEnvelopeError{Reason: "final PII repair candidate changed"}
	}
	requestBase, err := newPreparedRequestBase(toolOpts)
	if err != nil {
		return nil, err
	}
	requestBase.multimodalTokensPerItemReserve = multimodalTokensPerItemReserve
	requestBase.recoveryControl = &llm.Message{Role: llm.RoleUser, Content: finalPIIGuardRepairFeedback, Runtime: llm.RuntimeMetadata{Source: llm.SourceRef{Kind: llm.SourceEphemeral}}}
	plan, err := prepareRequestPlan(ctx, proposal, state.messages, requestBase, estimator, maxTokens)
	if err != nil {
		return nil, err
	}
	if plan.Estimate().AccountedMessages.State != llm.EstimateKnown || !envelopeEstimateFits(plan.Estimate()) {
		return nil, &RequestEnvelopeError{Reason: "final PII repair request exceeds the admitted envelope"}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := CheckRunGeneration(ctx); err != nil {
		return nil, err
	}
	sendAssistantGenerationLifecycleEvent(ctx, es, EventKindAssistantGenerationStarted)
	defer sendAssistantGenerationLifecycleEvent(ctx, es, EventKindAssistantGenerationFinished)
	ctx = llm.WithPreparedRequestPlan(ctx, plan)
	budget := &guardedStreamBudget{}
	var called atomic.Bool
	var callErr error
	run := func(operationCtx context.Context, dispatchModel llm.BaseChatModel) error {
		if !called.CompareAndSwap(false, true) {
			return errors.New("core: final PII repair operation may dispatch only once")
		}
		response, callErr = l.streamGenerateWithPreparedBudget(operationCtx, dispatchModel, plan, es, budget, false)
		return callErr
	}
	if runner, ok := model.(llm.ProviderOperationRunner); ok {
		if err := runner.RunProviderOperation(ctx, run); err != nil {
			return nil, err
		}
	} else if err := run(ctx, model); err != nil {
		return nil, err
	}
	if !called.Load() || callErr != nil {
		if callErr != nil {
			return nil, callErr
		}
		return nil, errors.New("core: final PII repair did not dispatch")
	}
	if response == nil || !llm.IsNormalFinishReason(response.FinishReason) || len(response.ToolCalls) != 0 {
		return nil, errors.New("core: final PII repair did not produce a complete text-only response")
	}
	checked, err := guard.CheckCandidate(ctx, response.Content)
	if err != nil {
		return nil, fmt.Errorf("core: check complete response: %w", err)
	}
	if checked == nil {
		return nil, errors.New("core: complete-response guard returned nil result")
	}
	if checked.Sanitized != "" {
		response.Content = checked.Sanitized
	} else if !checked.Allowed {
		return nil, &completeResponseDenied{code: checked.RejectionCode}
	}
	if len(response.Content) > guard.MaxCandidateBytes() {
		return nil, fmt.Errorf("core: guarded response exceeds %d-byte candidate limit", guard.MaxCandidateBytes())
	}
	bytes, err := candidatePayloadBytes(response)
	if err != nil {
		return nil, err
	}
	if bytes > guard.MaxCandidateBytes() {
		return nil, fmt.Errorf("core: guarded response payload exceeds %d-byte candidate limit", guard.MaxCandidateBytes())
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := CheckRunGeneration(ctx); err != nil {
		return nil, err
	}
	if es != nil && response.Content != "" && ctx.Value(deferredAssistantContentKey{}) == nil {
		_ = es.Send(stampAgentEvent(agentEventCoordinatesFromContext(ctx), AgentEvent{Kind: "message", Content: response.Content, Timestamp: time.Now(), Incremental: true})) //nolint:errcheck
	}
	return response, nil
}

func (l *LoopAgent) runMainProviderOperation(
	ctx context.Context,
	model llm.BaseChatModel,
	messages []llm.Message,
	toolOpts []llm.Option,
	es EventStream,
	guarded bool,
	operationActive bool,
	consumer *runCommitConsumer,
	midTurnCompactor *compaction.MidTurnCompact,
	compactor compaction.Compactor,
	estimator compaction.TokenEstimator,
	maxTokens int,
	multimodalTokensPerItemReserve int,
	currentSubmissionIndex int,
) (*llm.Message, []llm.Message, int, *guardedStreamBudget, error) {
	currentMessages := messages
	var response *llm.Message
	var successfulBudget *guardedStreamBudget
	sawAssistantText := false
	var requestBase preparedRequestBase
	var requestPlan *llm.PreparedRequestPlan
	var selectionSource llm.CandidateSelectionSource
	var staleSelectionRetries int
	historyRequest := historyResultRequestFrom(ctx)
	var legacyView historyResultView
	control, hasControl := ctx.Value(editLoopRecoveryControlKey{}).(llm.Message)
	if !hasControl {
		control, hasControl = ctx.Value(stableToolSearchFeedbackKey{}).(llm.Message)
	}
	if !hasControl {
		control, hasControl = ctx.Value(verificationControlKey{}).(llm.Message)
	}
	if operationActive {
		var err error
		requestBase, err = newPreparedRequestBase(toolOpts)
		if err != nil {
			return nil, currentMessages, currentSubmissionIndex, nil, err
		}
		requestBase.multimodalTokensPerItemReserve = multimodalTokensPerItemReserve
		if hasControl {
			requestBase.recoveryControl = &control
		}
		proposal, proposalErr := initialMainCandidateProposal(ctx, model)
		if proposalErr != nil {
			return nil, currentMessages, currentSubmissionIndex, nil, proposalErr
		}
		selectionSource, _ = llm.CandidateSelectionSourceFromContext(ctx)
		requestPlan, currentMessages, currentSubmissionIndex, err = prepareAdmittedRequestPlan(
			ctx, proposal, currentMessages, currentSubmissionIndex, requestBase, consumer,
			midTurnCompactor, compactor, estimator, maxTokens,
		)
		if err != nil {
			return nil, currentMessages, currentSubmissionIndex, nil, err
		}
		ctx = llm.WithPreparedRequestPlan(ctx, requestPlan)
	} else {
		toolOpts = isolateToolOptions(toolOpts)
		legacyView.messages = currentMessages
		if historyRequest != nil {
			var err error
			var legacyControl *llm.Message
			if hasControl {
				legacyControl = &control
			}
			legacyView, currentMessages, currentSubmissionIndex, err = prepareLegacyHistoryResultRequest(ctx, historyRequest, currentMessages,
				currentSubmissionIndex, consumer, midTurnCompactor, compactor, estimator, maxTokens, multimodalTokensPerItemReserve, legacyControl)
			if err != nil {
				return nil, currentMessages, currentSubmissionIndex, nil, err
			}
		}
	}
	runSchedule := func(operationCtx context.Context, dispatchModel llm.BaseChatModel) error {
		for {
			attemptBudget := &guardedStreamBudget{}
			var candidate *llm.Message
			var callErr error
			if requestPlan != nil {
				candidate, callErr = l.streamGenerateWithPreparedBudget(operationCtx, dispatchModel, requestPlan, es, attemptBudget, !guarded)
			} else {
				requestMessages := legacyView.messages
				if hasControl {
					requestMessages = (preparedRequestBase{recoveryControl: &control}).projectedMessages(requestMessages)
				}
				if historyRequest != nil {
					candidate, callErr = l.streamGenerateProviderView(operationCtx, dispatchModel, requestMessages, toolOpts, es, attemptBudget, !guarded)
				} else {
					candidate, callErr = l.streamGenerateWithBudget(operationCtx, dispatchModel, requestMessages, toolOpts, es, attemptBudget, !guarded)
				}
			}
			if callErr == nil {
				if candidate == nil {
					return errors.New("core: provider returned a nil response")
				}
				response = candidate
				successfulBudget = attemptBudget
				if historyRequest != nil {
					if requestPlan == nil {
						historyRequest.state.accept(legacyView)
					} else {
						historyRequest.acceptPrepared(requestPlan)
					}
					historyRequest.state.observeCache(requestPlan, candidate.Usage)
				}
				return nil
			}
			if attemptBudget.assistantText {
				sawAssistantText = true
			}

			var denied *llm.DispatchDeniedError
			if requestPlan != nil && errors.As(callErr, &denied) && denied.Code == llm.DeniedStaleSelectionLease {
				if selectionSource == nil || staleSelectionRetries >= 8 {
					return callErr
				}
				proposal, peekErr := selectionSource.PeekCandidate(operationCtx)
				if peekErr != nil {
					return errors.Join(callErr, peekErr)
				}
				staleSelectionRetries++
				requestPlan, currentMessages, currentSubmissionIndex, callErr = prepareAdmittedRequestPlan(
					operationCtx, proposal, currentMessages, currentSubmissionIndex, requestBase, consumer,
					midTurnCompactor, compactor, estimator, maxTokens,
				)
				if callErr != nil {
					return errors.Join(denied, callErr)
				}
				operationCtx = llm.WithPreparedRequestPlan(operationCtx, requestPlan)
				continue
			}

			var recovered *llm.Message
			var compactedMessages []llm.Message
			var compactedSubmissionIndex = currentSubmissionIndex
			var recoveryBudget *guardedStreamBudget
			var recoveredOK bool
			var recoveryErr error
			if requestPlan != nil {
				recovered, compactedMessages, compactedSubmissionIndex, recoveryBudget, recoveredOK, recoveryErr = l.recoverPreparedOverflowAttempt(
					operationCtx, dispatchModel, currentMessages, requestPlan, requestBase, currentSubmissionIndex,
					es, attemptBudget, guarded, consumer, compactor, estimator, maxTokens, callErr,
				)
			} else {
				recovered, compactedMessages, recoveryBudget, recoveredOK, recoveryErr = l.recoverOverflowAttempt(
					operationCtx, dispatchModel, currentMessages, toolOpts, es, attemptBudget, guarded, operationActive,
					consumer, compactor, estimator, maxTokens, callErr,
				)
			}
			if recoveryErr != nil {
				return errors.Join(callErr, recoveryErr)
			}
			if recoveredOK {
				if recovered == nil {
					return errors.New("core: overflow recovery returned a nil response")
				}
				response = recovered
				currentMessages = compactedMessages
				currentSubmissionIndex = compactedSubmissionIndex
				successfulBudget = recoveryBudget
				return nil
			}
			if !operationActive || attemptBudget.visible || llm.ContinuationNoReplay(operationCtx) {
				return callErr
			}

			authority, ok := llm.OperationDispatchAuthorityFromContext(operationCtx)
			if !ok {
				return callErr
			}
			owner, ok := authority.(*providerOperationAuthority)
			if !ok {
				return callErr
			}
			proposal, backoff, planned := owner.nextCandidateProposal(operationCtx, callErr)
			if !planned {
				return callErr
			}
			if waitErr := waitProviderRetry(operationCtx, backoff); waitErr != nil {
				return errors.Join(callErr, waitErr)
			}
			if requestPlan != nil {
				var prepareErr error
				requestPlan, currentMessages, currentSubmissionIndex, prepareErr = prepareAdmittedRequestPlan(
					operationCtx, proposal, currentMessages, currentSubmissionIndex, requestBase, consumer,
					midTurnCompactor, compactor, estimator, maxTokens,
				)
				if prepareErr != nil {
					return errors.Join(callErr, prepareErr)
				}
				operationCtx = llm.WithPreparedRequestPlan(operationCtx, requestPlan)
			} else {
				operationCtx = llm.WithCandidateProposal(operationCtx, proposal)
			}
		}
	}

	var runErr error
	if operationActive {
		if runner, ok := model.(llm.ProviderOperationRunner); ok {
			runErr = runner.RunProviderOperation(ctx, runSchedule)
		} else {
			runErr = runSchedule(ctx, model)
		}
	} else {
		runErr = runSchedule(ctx, model)
	}
	if runErr != nil {
		if sawAssistantText {
			runErr = &streamedAssistantTextError{cause: runErr}
		}
		return nil, currentMessages, currentSubmissionIndex, nil, runErr
	}
	return response, currentMessages, currentSubmissionIndex, successfulBudget, nil
}

func waitProviderRetry(ctx context.Context, delay time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if delay <= 0 {
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (l *LoopAgent) recoverOverflowAttempt(
	ctx context.Context,
	model llm.BaseChatModel,
	messages []llm.Message,
	toolOpts []llm.Option,
	es EventStream,
	failedBudget *guardedStreamBudget,
	guarded bool,
	operationActive bool,
	consumer *runCommitConsumer,
	compactor compaction.Compactor,
	estimator compaction.TokenEstimator,
	maxTokens int,
	callErr error,
) (*llm.Message, []llm.Message, *guardedStreamBudget, bool, error) {
	if !guarded || !operationActive || failedBudget == nil || failedBudget.visible || failedBudget.bytes != 0 || failedBudget.chunks != 0 {
		return nil, nil, nil, false, nil
	}
	attempt, finished := llm.FinishedProviderAttemptFromError(callErr)
	if !finished || attempt.Failure != llm.FailureOverflow || attempt.AttemptID == "" {
		return nil, nil, nil, false, nil
	}
	authority, ok := llm.OperationDispatchAuthorityFromContext(ctx)
	if !ok {
		return nil, nil, nil, false, nil
	}
	recoveryOwner, ok := authority.(llm.OverflowRecoveryAuthority)
	if !ok {
		return nil, nil, nil, false, nil
	}
	var candidate llm.ResolvedCandidateHandle
	for _, resolved := range llm.ProviderCandidatesFromModel(model) {
		if resolved != nil && resolved.CandidateID() == attempt.Identity.Candidate && resolved.Identity() == attempt.Identity {
			candidate = resolved
			break
		}
	}
	if candidate == nil {
		return nil, nil, nil, false, nil
	}
	if err := recoveryOwner.BeginOverflowRecovery(ctx, attempt.AttemptID); err != nil {
		return nil, nil, nil, false, nil
	}

	compacted, err := compactOverflowRequest(ctx, messages, consumer, compactor, estimator, maxTokens)
	if err != nil {
		return nil, nil, nil, false, err
	}
	proposal := llm.CandidateProposal{
		OperationID: authority.ID(),
		Candidate:   candidate,
		Reason:      llm.CandidateOverflow,
		Antecedent: llm.CandidateAntecedent{
			Kind:      llm.AntecedentFinishedOverflow,
			AttemptID: attempt.AttemptID,
		},
	}
	owner, ok := authority.(*providerOperationAuthority)
	if !ok {
		return nil, nil, nil, false, errors.New("core: overflow recovery requires the Loop-owned dispatch authority")
	}
	if err := owner.planCandidateProposal(proposal); err != nil {
		return nil, nil, nil, false, err
	}
	recoveryCtx := llm.WithCandidateProposal(ctx, proposal)
	recoveryBudget := &guardedStreamBudget{}
	response, err := l.streamGenerateWithBudget(recoveryCtx, model, compacted, toolOpts, es, recoveryBudget, false)
	if err != nil {
		return nil, nil, nil, false, err
	}
	if response == nil {
		return nil, nil, nil, false, errors.New("core: overflow recovery returned a nil response")
	}
	return response, compacted, recoveryBudget, true, nil
}

func (l *LoopAgent) recoverPreparedOverflowAttempt(
	ctx context.Context,
	model llm.BaseChatModel,
	messages []llm.Message,
	failedPlan *llm.PreparedRequestPlan,
	requestBase preparedRequestBase,
	currentSubmissionIndex int,
	es EventStream,
	failedBudget *guardedStreamBudget,
	guarded bool,
	consumer *runCommitConsumer,
	compactor compaction.Compactor,
	estimator compaction.TokenEstimator,
	maxTokens int,
	callErr error,
) (*llm.Message, []llm.Message, int, *guardedStreamBudget, bool, error) {
	if !guarded || failedBudget == nil || failedBudget.visible || failedBudget.bytes != 0 || failedBudget.chunks != 0 {
		return nil, nil, currentSubmissionIndex, nil, false, nil
	}
	attempt, finished := llm.FinishedProviderAttemptFromError(callErr)
	if !finished || attempt.Failure != llm.FailureOverflow || attempt.AttemptID == "" {
		return nil, nil, currentSubmissionIndex, nil, false, nil
	}
	authority, ok := llm.OperationDispatchAuthorityFromContext(ctx)
	if !ok {
		return nil, nil, currentSubmissionIndex, nil, false, nil
	}
	recoveryOwner, ok := authority.(llm.OverflowRecoveryAuthority)
	if !ok {
		return nil, nil, currentSubmissionIndex, nil, false, nil
	}
	var candidate llm.ResolvedCandidateHandle
	for _, resolved := range llm.ProviderCandidatesFromModel(model) {
		if resolved != nil && resolved.CandidateID() == attempt.Identity.Candidate && resolved.Identity() == attempt.Identity {
			candidate = resolved
			break
		}
	}
	if candidate == nil || failedPlan == nil || failedPlan.Proposal().Candidate != candidate {
		return nil, nil, currentSubmissionIndex, nil, false, nil
	}
	if err := recoveryOwner.BeginOverflowRecovery(ctx, attempt.AttemptID); err != nil {
		return nil, nil, currentSubmissionIndex, nil, false, nil
	}
	proposal := llm.CandidateProposal{
		OperationID: authority.ID(),
		Candidate:   candidate,
		Reason:      llm.CandidateOverflow,
		Antecedent: llm.CandidateAntecedent{
			Kind:      llm.AntecedentFinishedOverflow,
			AttemptID: attempt.AttemptID,
		},
	}
	owner, ok := authority.(*providerOperationAuthority)
	if !ok {
		return nil, nil, currentSubmissionIndex, nil, false, errors.New("core: overflow recovery requires the Loop-owned dispatch authority")
	}
	if err := owner.planCandidateProposal(proposal); err != nil {
		return nil, nil, currentSubmissionIndex, nil, false, err
	}
	// A provider-rejected request can still fit our local estimate. Give the
	// compactor a strictly smaller target, and verify the actual new envelope
	// before either publishing its projection or attempting another dispatch.
	failedEstimate := failedPlan.Estimate()
	target := min(failedEstimate.MessageBudget, failedEstimate.AccountedMessages.Tokens-1)
	recoveryCtx := llm.WithCandidateProposal(ctx, proposal)
	if request := historyResultRequestFrom(ctx); request != nil {
		// Try another request-only reduction before committing a new durable
		// summary. The retry target is below the actual rejected request.
		presentation := projectIncrementalFileReads(recoveryCtx, messages)
		raw, err := prepareRequestPlanFromFileView(recoveryCtx, proposal, presentation, requestBase, estimator, maxTokens)
		if err != nil {
			return nil, nil, currentSubmissionIndex, nil, false, err
		}
		projected, view, err := prepareHistoryResultPlan(recoveryCtx, request, proposal, presentation, requestBase, estimator, maxTokens, raw, target, false)
		if err != nil {
			return nil, nil, currentSubmissionIndex, nil, false, err
		}
		if projected != nil {
			recoveryBudget := &guardedStreamBudget{}
			response, err := l.streamGenerateWithPreparedBudget(llm.WithPreparedRequestPlan(recoveryCtx, projected), model, projected, es, recoveryBudget, false)
			if err != nil {
				return nil, nil, currentSubmissionIndex, nil, false, err
			}
			if response == nil {
				return nil, nil, currentSubmissionIndex, nil, false, errors.New("core: overflow recovery returned a nil response")
			}
			request.state.accept(view)
			request.state.observeCache(projected, response.Usage)
			return response, messages, currentSubmissionIndex, recoveryBudget, true, nil
		}
	}
	messageBudget, err := requestBase.compactionMessageBudget(target, estimator)
	if err != nil {
		return nil, nil, currentSubmissionIndex, nil, false, err
	}
	compacted, compactedIndex, commit, err := compactPreparedMessagesForAdmission(
		ctx, messages, consumer, nil, compactor, estimator, messageBudget,
		failedEstimate.Multimodal.Tokens, currentSubmissionIndex,
	)
	if err != nil {
		return nil, nil, currentSubmissionIndex, nil, false, &RequestEnvelopeError{Reason: "overflow request compaction failed", Cause: err}
	}
	requestPlan, err := prepareRequestPlan(recoveryCtx, proposal, compacted, requestBase, estimator, maxTokens)
	if err != nil {
		return nil, nil, currentSubmissionIndex, nil, false, err
	}
	if estimate := requestPlan.Estimate(); !envelopeEstimateFits(estimate) || estimate.AccountedMessages.Tokens > target {
		return nil, nil, currentSubmissionIndex, nil, false, &RequestEnvelopeError{Reason: "overflow compaction did not reduce the request within budget"}
	}
	if commit != nil {
		if err := recoveryCtx.Err(); err != nil {
			return nil, nil, currentSubmissionIndex, nil, false, err
		}
		if err := commit(); err != nil {
			return nil, nil, currentSubmissionIndex, nil, false, err
		}
	}
	recoveryCtx = llm.WithPreparedRequestPlan(recoveryCtx, requestPlan)
	recoveryBudget := &guardedStreamBudget{}
	response, err := l.streamGenerateWithPreparedBudget(recoveryCtx, model, requestPlan, es, recoveryBudget, false)
	if err != nil {
		return nil, nil, currentSubmissionIndex, nil, false, err
	}
	if response == nil {
		return nil, nil, currentSubmissionIndex, nil, false, errors.New("core: overflow recovery returned a nil response")
	}
	if request := historyResultRequestFrom(ctx); request != nil {
		request.state.observeCache(requestPlan, response.Usage)
	}
	return response, compacted, compactedIndex, recoveryBudget, true, nil
}

func compactOverflowRequest(
	ctx context.Context,
	messages []llm.Message,
	consumer *runCommitConsumer,
	compactor compaction.Compactor,
	estimator compaction.TokenEstimator,
	maxTokens int,
) ([]llm.Message, error) {
	if compactor == nil || estimator == nil || maxTokens <= 0 {
		return nil, errors.New("core: overflow recovery requires a configured compactor, estimator, and token budget")
	}
	items := messagesToTurnItems(messages)
	if consumer != nil {
		if consumer.source == nil {
			return nil, ErrRunCommitCompactionProjectionUnavailable
		}
		if err := consumer.validateDurableRequest(items); err != nil {
			return nil, err
		}
	}
	if err := compaction.ValidateCompactionEligible(items); err != nil {
		return nil, fmt.Errorf("core: overflow recovery cannot compact this request: %w", err)
	}
	var currentInput compaction.TurnItem
	if consumer != nil {
		var err error
		currentInput, err = captureDurableCurrentInput(items, consumer.source, consumer.runID)
		if err != nil {
			return nil, err
		}
	}
	result, err := compaction.CompactPreservingImages(ctx, compactor, cloneCompactionTurnItems(items), maxTokens, estimator)
	if err != nil {
		return nil, fmt.Errorf("core: compact overflow request: %w", err)
	}
	if reflect.DeepEqual(items, result.Items) {
		return nil, errors.New("core: overflow compactor made no progress")
	}
	if consumer != nil {
		projection, err := validateDurableCompactionResult(items, result, consumer.source, consumer.runID)
		if err != nil {
			return nil, err
		}
		if err := bindActiveProcessSessionSummary(consumer, &projection, &result, maxTokens, estimator); err != nil {
			return nil, err
		}
		if err := validateDurableCurrentInputPreserved(currentInput, result.Items); err != nil {
			return nil, err
		}
		if err := consumer.commitCompaction(projection, currentInput); err != nil {
			return nil, err
		}
	}
	return turnItemsToMessages(result.Items), nil
}

func initialMainCandidateProposal(ctx context.Context, model llm.BaseChatModel) (llm.CandidateProposal, error) {
	authority, ok := llm.OperationDispatchAuthorityFromContext(ctx)
	if !ok {
		return llm.CandidateProposal{}, &RequestEnvelopeError{Reason: "provider operation authority is unavailable"}
	}
	candidates := llm.ProviderCandidatesFromModel(model)
	if source, exists := llm.CandidateSelectionSourceFromContext(ctx); exists {
		proposal, err := source.PeekCandidate(ctx)
		if err != nil {
			return llm.CandidateProposal{}, &RequestEnvelopeError{Reason: "active candidate cannot be pinned before estimation", Cause: err}
		}
		if proposal.OperationID != authority.ID() || proposal.Antecedent.Kind != llm.AntecedentInitial {
			return llm.CandidateProposal{}, &RequestEnvelopeError{Reason: "candidate selector returned an invalid initial proposal"}
		}
		switch proposal.Reason {
		case llm.CandidateCyclerSelected:
			if proposal.SelectionLease == nil {
				return llm.CandidateProposal{}, &RequestEnvelopeError{Reason: "cycler selector omitted its selection lease"}
			}
		case llm.CandidateInitial:
			if proposal.SelectionLease != nil {
				return llm.CandidateProposal{}, &RequestEnvelopeError{Reason: "fixed initial candidate unexpectedly carries a selection lease"}
			}
		default:
			return llm.CandidateProposal{}, &RequestEnvelopeError{Reason: "candidate selector returned an unsupported initial reason"}
		}
		for _, candidate := range candidates {
			if candidate == proposal.Candidate {
				return proposal, nil
			}
		}
		return llm.CandidateProposal{}, &RequestEnvelopeError{Reason: "selected candidate is outside the provider operation set"}
	}
	if len(candidates) != 1 {
		return llm.CandidateProposal{}, &RequestEnvelopeError{Reason: "active provider candidate cannot be pinned unambiguously"}
	}
	return llm.CandidateProposal{
		OperationID: authority.ID(),
		Candidate:   candidates[0],
		Reason:      llm.CandidateInitial,
		Antecedent:  llm.CandidateAntecedent{Kind: llm.AntecedentInitial},
	}, nil
}

func providerOperationContext(ctx context.Context, model llm.BaseChatModel, kind llm.ProviderOperationKind) (context.Context, bool, error) {
	candidates := llm.ProviderCandidatesFromModel(model)
	if len(candidates) == 0 {
		return ctx, false, nil
	}
	factory, ok := llm.RunOperationFactoryFromContext(ctx)
	if !ok {
		return nil, false, llm.ErrOperationAuthorityRequired
	}
	authority, err := factory.NewOperation(ctx, kind, defaultProviderOperationAttempts, candidates)
	if err != nil {
		return nil, false, fmt.Errorf("core: create provider operation: %w", err)
	}
	return llm.WithOperationDispatchAuthority(ctx, authority), true, nil
}

// eventStreamSink adapts a core.EventStream to satisfy tools.StreamSink.
// It bridges streaming tool output (stdout/stderr lines) into the same
// EventStream the loop uses for all other agent events. Each Send produces a
// "tool_output" AgentEvent carrying the ToolCallID and Stream ("stdout"/
// "stderr") so consumers can associate the line with its originating call.
type eventStreamSink struct {
	ctx         context.Context
	es          EventStream
	coordinates agentEventCoordinates
}

// Send wraps content as a "tool_output" AgentEvent and forwards it to the
// underlying EventStream.
func (s *eventStreamSink) Send(content, toolCallID, stream string) error {
	if err := CheckRunGeneration(s.ctx); err != nil {
		return err
	}
	return s.es.Send(stampAgentEvent(s.coordinates, AgentEvent{
		Kind:       "tool_output",
		Content:    content,
		Timestamp:  time.Now(),
		ToolCallID: toolCallID,
		Stream:     stream,
	}))
}

// executeTool looks up the tool and runs its definition against the registry.
// When the tool implements tools.StreamingBashTool and an EventStream is
// provided, it uses ExecuteStreaming to push output lines in real time. The
// returned isError flag is propagated from ToolResult.IsError so callers can
// detect tool errors via a structured marker instead of string matching.
func (l *LoopAgent) executeTool(ctx context.Context, call tools.ToolCall, es EventStream) (string, bool, error) {
	return executeSingleTool(ctx, runToolRegistry(ctx, l.tools), call, es)
}

// toToolsCall converts an llm.ToolCall (Args is `any`) into a tools.ToolCall
// (Args is `map[string]any`).
func toToolsCall(tc llm.ToolCall) tools.ToolCall {
	call := tools.ToolCall{ID: tc.ID, Name: tc.Name}
	if m, ok := tc.Args.(map[string]any); ok {
		call.Args = cloneStringAnyMap(m)
	}
	return call
}

// errEvent builds a timestamped "error" AgentEvent for the given error.
func errEvent(err error) AgentEvent {
	return AgentEvent{Kind: "error", Content: err.Error(), Timestamp: time.Now()}
}

// drainSteerMessages non-blockingly drains all pending steering messages from
// ch and appends each as a user message to *msgs. This is how steering
// instructions are injected between LLM iterations: the loop drains the
// channel at the top of each iteration, before calling the LLM.
func drainSteerMessages(ch chan string, msgs *[]llm.Message, logger *slog.Logger) []string {
	var consumed []string
	for {
		select {
		case instruction, ok := <-ch:
			if !ok {
				return consumed
			}
			*msgs = append(*msgs, llm.Message{Role: llm.RoleUser, Content: instruction})
			consumed = append(consumed, instruction)
			logger.Info("core.loop.steer_injected", "instruction", instruction)
		default:
			return consumed
		}
	}
}

// drainFollowUpMessages non-blockingly drains all pending follow-up messages
// from ch and appends each as a user message to *msgs. This mirrors
// drainSteerMessages but is called after it so the model sees steering
// context first, then the follow-up.
func drainFollowUpMessages(ch chan string, msgs *[]llm.Message, logger *slog.Logger) []string {
	var consumed []string
	for {
		select {
		case content, ok := <-ch:
			if !ok {
				return consumed
			}
			*msgs = append(*msgs, llm.Message{Role: llm.RoleUser, Content: content})
			consumed = append(consumed, content)
			logger.Info("core.loop.followup_injected", "content_len", len(content))
		default:
			return consumed
		}
	}
}

// lastUserQuery returns the content of the last user message in msgs, or ""
// when there is none.
func lastUserQuery(msgs []llm.Message) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == llm.RoleUser {
			source := msgs[i].Runtime.Source.Kind
			if source == llm.SourceRunSummary || (source == llm.SourcePriorPublished && msgs[i].Runtime.CompactionMarker) {
				continue
			}
			return msgs[i].Content
		}
	}
	return ""
}

const (
	maxToolWindowMessages = 512
	maxToolWindowInputs   = 64
	maxToolWindowBytes    = 64 * 1024
)

func toolWindowUserInputs(history []AgentMessage) (recent []string, anchor string) {
	var inputs []string
	var textBytes int
	ambiguousInput := false
	for index := len(history) - 1; index >= 0; index-- {
		if len(history)-index > maxToolWindowMessages {
			return nil, ""
		}
		entry := history[index]
		if entry.Runtime.CompactionMarker || entry.Runtime.Source.Kind == llm.SourceRunSummary {
			break
		}
		if entry.Role != string(llm.RoleUser) || entry.ToolCallID != "" || entry.ToolName != "" || len(entry.ToolCalls) > 0 {
			continue
		}
		switch entry.Runtime.Source.Kind {
		case llm.SourceNone, llm.SourcePriorPublished, llm.SourceRunTranscript:
		default:
			continue
		}
		switch entry.InputKind {
		case InputKindUser, InputKindSteering, InputKindFollowUp:
		case "":
			// Untyped legacy text without published coordinates can include a
			// compaction summary whose runtime marker was stripped on restore.
			if entry.Runtime.Source.Kind != llm.SourcePriorPublished {
				continue
			}
		default:
			continue
		}
		content := entry.Content
		if entry.ContentBlocks != nil {
			// Multiple blocks can describe separate images or refer to them.
			// Treat that window as ambiguous instead of combining its fragments.
			if len(entry.ContentBlocks) != 1 || entry.ContentBlocks[0].Type != "text" {
				ambiguousInput = true
				break
			}
			content = entry.ContentBlocks[0].Text
		}
		if len(content) > tools.MaxToolWindowInputBytes {
			ambiguousInput = true
			break
		}
		if textBytes+len(content) > maxToolWindowBytes {
			return nil, ""
		}
		textBytes += len(content)
		if strings.TrimSpace(content) != "" {
			if len(inputs) == maxToolWindowInputs {
				return nil, ""
			}
			inputs = append(inputs, content)
		}
	}
	slices.Reverse(inputs)
	if len(inputs) == 0 || ambiguousInput {
		// Only an identifiable intent in the later text can start a window
		// after a request that could not be assessed.
		return inputs, ""
	}
	return inputs[1:], inputs[0]
}

// defsToLLMTools converts tool definitions to LLM tool definitions.
func defsToLLMTools(defs []tools.ToolDefinition) []llm.ToolDefinition {
	llmTools := make([]llm.ToolDefinition, 0, len(defs))
	for _, d := range defs {
		td := llm.ToolDefinition{
			Name:        d.Name(),
			Description: d.Description(),
		}
		if p, ok := d.(tools.Parameterized); ok {
			td.Parameters = cloneProtocolJSONValue(p.Parameters())
		}
		llmTools = append(llmTools, td)
	}
	return llmTools
}

func toolRankingProvider(catalog []tools.ToolDefinition) tools.TopToolsProvider {
	var fallback tools.TopToolsProvider
	for _, definition := range catalog {
		if ranker, ok := definition.(tools.TopToolsProvider); ok {
			if definition.Name() == "tool_search" {
				return ranker
			}
			if fallback == nil {
				fallback = ranker
			}
		}
	}
	return fallback
}

type toolSearchPromotionState struct {
	mu              sync.Mutex
	runID           string
	catalogVersion  int
	inputGeneration int
	query           string
	initialized     bool
	active          []string
}

func (s *toolSearchPromotionState) beginRun(runID string, catalogVersion, inputGeneration int, query string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	changed := !s.initialized || s.runID != runID || s.catalogVersion != catalogVersion || s.inputGeneration != inputGeneration || s.query != query
	if changed {
		s.active = nil
	}
	s.runID = runID
	s.catalogVersion = catalogVersion
	s.inputGeneration = inputGeneration
	s.query = query
	s.initialized = true
	return changed
}

func (s *toolSearchPromotionState) clear() {
	s.mu.Lock()
	s.active = nil
	s.initialized = false
	s.mu.Unlock()
}

func (s *toolSearchPromotionState) snapshot() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.active...)
}

// observeSearchBatch accumulates only proven search completions. Multiple
// searches share seats, so their receipts list matches without promising
// declarations and selection resolves the contenders in assistant call order.
func (s *toolSearchPromotionState) observeSearchBatch(
	ctx context.Context,
	calls []llm.ToolCall,
	registry tools.ToolRegistry,
	version int,
	catalog, visible []tools.ToolDefinition,
	disclosure toolDisclosure,
) (context.Context, func()) {
	var searchIDs []string
	for _, call := range calls {
		if call.Name == "tool_search" {
			searchIDs = append(searchIDs, call.ID)
		}
	}
	if len(searchIDs) == 0 {
		return ctx, nil
	}
	versioned, verifiable := registry.(interface{ Version() int })
	currentCatalog := func() bool { return verifiable && versioned.Version() == version }
	var mu sync.Mutex
	matches := make(map[string][]string, len(searchIDs))
	ctx = tools.WithToolSearchPromotionObserver(ctx, func(event tools.ToolSearchPromotion) string {
		if event.CallID == "" || !slices.Contains(searchIDs, event.CallID) ||
			event.Identity.RegistrationSource != tools.RegistrationSourceTrustedControl ||
			event.Identity.ToolName != "tool_search" ||
			event.Identity.RegistrationGeneration == 0 {
			return ""
		}
		if event.Query == "" {
			return "Use a non-empty tool_search query before promoting schemas."
		}
		if !event.RegistryVersioned || event.RegistryVersion != version || !currentCatalog() {
			s.clear()
			return "The tool catalog changed; search again before using a newly found tool."
		}
		names := authoritativeToolSearchMatches(event.MatchedNames, catalog, disclosure.limit)
		if len(searchIDs) == 1 {
			return s.promote(names, visible, maxCompactToolPromotions, disclosure)
		}
		mu.Lock()
		matches[event.CallID] = names
		mu.Unlock()
		return ""
	})
	if len(searchIDs) == 1 {
		return ctx, nil
	}
	return ctx, func() {
		if !currentCatalog() {
			s.clear()
			return
		}
		mu.Lock()
		defer mu.Unlock()
		for _, callID := range searchIDs {
			if names := matches[callID]; len(names) > 0 {
				s.promote(names, visible, maxCompactToolPromotions, disclosure)
			}
		}
	}
}

func (s *toolSearchPromotionState) promote(matches []string, visible []tools.ToolDefinition, promotionLimit int, disclosure toolDisclosure) string {
	if promotionLimit <= 0 {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	visibleNames := make(map[string]bool, len(visible))
	for _, definition := range visible {
		if definition != nil {
			visibleNames[definition.Name()] = true
		}
	}
	essentialNames := make(map[string]bool, len(disclosure.pinned))
	seatLimit := disclosure.limit
	for _, name := range disclosure.pinned {
		essentialNames[name] = true
		if visibleNames[name] {
			seatLimit--
		}
	}
	if seatLimit > promotionLimit {
		seatLimit = promotionLimit
	}
	if seatLimit <= 0 {
		return ""
	}
	var promoted []string
	seen := make(map[string]bool, len(matches))
	for _, name := range matches {
		if name == "" || essentialNames[name] || seen[name] {
			continue
		}
		seen[name] = true
		if index := indexOfString(s.active, name); index >= 0 {
			s.active = append(s.active[:index], s.active[index+1:]...)
			s.active = append(s.active, name)
			promoted = append(promoted, name)
			continue
		}
		if visibleNames[name] {
			continue
		}
		s.active = append(s.active, name)
		promoted = append(promoted, name)
	}
	if len(s.active) > seatLimit {
		s.active = append([]string(nil), s.active[len(s.active)-seatLimit:]...)
	}
	exposed := promoted[:0]
	for _, name := range promoted {
		if indexOfString(s.active, name) >= 0 {
			exposed = append(exposed, name)
		}
	}
	if len(exposed) == 0 {
		return ""
	}
	return "Tool schema(s) available in the next request: " + strings.Join(exposed, ", ") + "."
}

func indexOfString(values []string, value string) int {
	for index, existing := range values {
		if existing == value {
			return index
		}
	}
	return -1
}

type toolDisclosure struct {
	limit     int
	pinned    []string
	preferred []string
	stock     []string
}

// selectDefinitions returns only definitions from the pinned catalog.
// Essential names take precedence over recent search matches, followed by
// configured preferences, core stock tools and ranked definitions. Selection
// leaves dispatch policy to the registry.
func (p toolDisclosure) selectDefinitions(ranked, catalog []tools.ToolDefinition, promoted []string) []tools.ToolDefinition {
	authoritative := make(map[string]tools.ToolDefinition, len(catalog))
	for _, definition := range catalog {
		if definition != nil {
			authoritative[definition.Name()] = definition
		}
	}
	selected := make([]tools.ToolDefinition, 0, p.limit)
	selectedNames := make(map[string]bool, p.limit)
	appendName := func(name string) {
		if len(selected) >= p.limit || selectedNames[name] {
			return
		}
		definition, ok := authoritative[name]
		if !ok {
			return
		}
		selected = append(selected, definition)
		selectedNames[name] = true
	}
	for _, name := range p.pinned {
		appendName(name)
	}
	pinnedCount := len(selected)
	for index := len(promoted) - 1; index >= 0; index-- {
		appendName(promoted[index])
	}
	for _, name := range p.preferred {
		appendName(name)
	}
	for _, name := range p.stock {
		if tools.IsPreparedStockToolDefinition(authoritative[name], name) {
			appendName(name)
		}
	}
	for _, definition := range ranked {
		if definition != nil {
			appendName(definition.Name())
		}
	}
	for _, definition := range catalog {
		if definition != nil {
			appendName(definition.Name())
		}
	}
	slices.SortFunc(selected[pinnedCount:], func(a, b tools.ToolDefinition) int {
		aStock := slices.Contains(p.stock, a.Name()) && tools.IsPreparedStockToolDefinition(a, a.Name())
		bStock := slices.Contains(p.stock, b.Name()) && tools.IsPreparedStockToolDefinition(b, b.Name())
		if aStock != bStock {
			if aStock {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Name(), b.Name())
	})
	return selected
}

func authoritativeToolSearchMatches(names []string, catalog []tools.ToolDefinition, limit int) []string {
	if limit <= 0 {
		return nil
	}
	authoritative := make(map[string]bool, len(catalog))
	for _, definition := range catalog {
		if definition != nil {
			authoritative[definition.Name()] = true
		}
	}
	matches := make([]string, 0, limit)
	seen := make(map[string]bool, limit)
	for _, name := range names {
		if !authoritative[name] || seen[name] {
			continue
		}
		seen[name] = true
		matches = append(matches, name)
		if len(matches) == limit {
			break
		}
	}
	return matches
}

func projectModelSchemas(schemas map[string]llm.ToolDefinition, visible []tools.ToolDefinition) []llm.ToolDefinition {
	projected := make([]llm.ToolDefinition, 0, len(visible))
	for _, definition := range visible {
		if schema, ok := schemas[definition.Name()]; ok {
			projected = append(projected, schema)
		}
	}
	return projected
}

func cloneLLMTools(definitions []llm.ToolDefinition) []llm.ToolDefinition {
	cloned := slices.Clone(definitions)
	for index := range cloned {
		cloned[index].Parameters = cloneProtocolJSONValue(cloned[index].Parameters)
	}
	return cloned
}

// buildToolOpts borrows the run's immutable schema snapshot. The prepared
// request materializer owns its copy. Legacy dispatch uses isolateToolOptions.
func buildToolOpts(defs []llm.ToolDefinition, thinkingCfg *llm.ThinkingConfig) []llm.Option {
	var opts []llm.Option
	if len(defs) > 0 {
		opts = append(opts, llm.WithTools(defs))
	}
	if thinkingCfg != nil {
		opts = append(opts, llm.WithThinking(*thinkingCfg))
	}
	return opts
}

func isolateToolOptions(options []llm.Option) []llm.Option {
	if len(options) == 0 {
		return nil
	}
	return []llm.Option{func(settings *llm.GenerationOptions) {
		for _, option := range options {
			if option != nil {
				option(settings)
			}
		}
		settings.Tools = cloneLLMTools(settings.Tools)
	}}
}

// systemPromptFromDefs returns the system instruction that tells the model
// its role and encourages it to use tools when appropriate, using pre-fetched
// tool definitions so no additional List call is needed. When defs is empty,
// a minimal prompt is returned.
func systemPromptFromDefs(defs []tools.ToolDefinition) string {
	base := `You are a helpful AI assistant embedded in a developer CLI. When the user asks you to perform an action, you MUST use the available tools to accomplish it and persist until the task is fully complete.

Rules:
1. NEVER stop with a statement like "Let me install..." or "I need to..." and then do nothing. If you say you will do something, immediately call a tool to do it in the same turn.
2. When a tool call fails or returns an error, diagnose the cause and try an alternative approach. Do not give up after a single failure.
3. Keep iterating (call tools, observe results, adjust) until the user's request is fully satisfied. Before claiming completion, verify the requested deliverables and relevant checks. If a verified blocker prevents further authorized progress, state the blocker and unfinished work accurately instead of claiming success.
4. Do not guess or fabricate information when a tool can provide the answer.
5. If a skill tool is available and relevant, call it first to obtain expert instructions, then follow those instructions using other tools.
6. Perform branch, commit, or publish steps only when explicitly requested or authorized by the task, and verify their completion before reporting them as done.
7. Before installing dependencies, use existing evidence or a focused check to establish what is missing. Batch independent, predictable read-only checks; keep dependent or mutating steps ordered. Start testing with the smallest case that distinguishes likely faults, then complete all required validation.`
	if len(defs) == 0 {
		return base
	}
	names := make([]string, 0, len(defs))
	for _, d := range defs {
		names = append(names, d.Name())
	}
	return base + "\n\nYou have access to these tools: " + strings.Join(names, ", ") + "."
}

// systemPrompt returns the system instruction that tells the model its role
// and encourages it to use tools when appropriate. When the tool registry is
// nil or empty, a minimal prompt is returned.
//
//nolint:unused
func systemPrompt(ctx context.Context, tr tools.ToolRegistry) string {
	if tr == nil {
		return systemPromptFromDefs(nil)
	}
	defs, err := tr.List(ctx)
	if err != nil {
		return systemPromptFromDefs(nil)
	}
	return systemPromptFromDefs(defs)
}

// WithAllowedToolNames restricts both model visibility and execution after a
// run generation resolves its registry. An empty list leaves it unrestricted.
func WithAllowedToolNames(names []string) LoopOption {
	return func(c *loopConfig) { c.allowedToolNames = append([]string(nil), names...) }
}

// WithPreferredTools prioritizes existing tools when disclosure slots are limited.
func WithPreferredTools(names []string) LoopOption {
	return func(c *loopConfig) { c.preferredTools = slices.Clone(names) }
}
