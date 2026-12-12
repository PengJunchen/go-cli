package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
)

var (
	// ErrDispatchFenceChanged indicates that prepared state no longer matches
	// the registry, approval, and Plan generations captured for the call.
	ErrDispatchFenceChanged = errors.New("tools: prepared dispatch state changed")
	// ErrDispatchFenceUnavailable indicates that a prepared dispatch has no
	// shared generation fence.
	ErrDispatchFenceUnavailable = errors.New("tools: dispatch fence is unavailable")
	// ErrInvalidDispatchFenceDomain indicates an unsupported generation domain.
	ErrInvalidDispatchFenceDomain = errors.New("tools: invalid dispatch fence domain")
	// ErrPreparedInvocationConsumed indicates that a prepared call has already
	// been dispatched or scheduled.
	ErrPreparedInvocationConsumed = errors.New("tools: prepared invocation already consumed")
	// ErrPreparedInvocationUnavailable indicates that the captured executor is
	// not available for this invocation.
	ErrPreparedInvocationUnavailable = errors.New("tools: prepared executor is unavailable")
	// ErrPreparedDispatchLeaseUnavailable indicates that a generation lease
	// could not be acquired or did not return its release function.
	ErrPreparedDispatchLeaseUnavailable = errors.New("tools: prepared dispatch lease is unavailable")
	// ErrPreparedValueNotJSON indicates that a call or schema contains a value
	// outside the supported JSON protocol tree.
	ErrPreparedValueNotJSON = errors.New("tools: prepared value is not JSON-compatible")
	// ErrPreparedToolPolicyUnavailable indicates that a controlled registry has
	// no complete prepared policy and execution-stage configuration.
	ErrPreparedToolPolicyUnavailable = errors.New("tools: prepared tool policy is unavailable")
	// ErrPreparedToolPolicyDenied indicates that the prepared policy rejected
	// the normalized call.
	ErrPreparedToolPolicyDenied = errors.New("tools: prepared tool policy denied the call")
	// ErrPreparedCallMutation indicates that an execution decorator attempted
	// to change the normalized call after policy approval.
	ErrPreparedCallMutation = errors.New("tools: execution decorator changed the frozen tool call")
	// ErrPreparedProxyNameMismatch indicates that a protected definition proxy
	// was asked to execute a different tool than the one it represents.
	ErrPreparedProxyNameMismatch = errors.New("tools: protected tool proxy name does not match the call")
	// ErrPreparedProxyRegistrationStale indicates that the registry changed
	// after the protected proxy captured its executor snapshot.
	ErrPreparedProxyRegistrationStale = errors.New("tools: protected tool proxy registration is stale")
	// ErrPreparedSchemaInvalid indicates that a registered parameter schema is
	// malformed or uses syntax the prepared validator cannot safely enforce.
	ErrPreparedSchemaInvalid = errors.New("tools: prepared parameter schema is invalid or unsupported")
	// ErrPreparedMutationQueueUnavailable indicates that a mutation queue does
	// not support captured prepared invocations.
	ErrPreparedMutationQueueUnavailable = errors.New("tools: prepared mutation queue is unavailable")
	// ErrPreparedNormalizerUnsupported indicates that a configured preparer is
	// not a reviewed pure normalizer and cannot run before the policy callback.
	ErrPreparedNormalizerUnsupported = errors.New("tools: prepared argument normalizer is unsupported")
	// ErrPreparedOpaqueWrapperUnsupported indicates that a legacy wrapper has
	// not been assigned to a reviewed prepared stage and cannot be bypassed.
	ErrPreparedOpaqueWrapperUnsupported = errors.New("tools: opaque legacy tool wrapper is unsupported for prepared dispatch")
	// ErrPreparedTerminalObserverFailed identifies a sanitized terminal-observer
	// callback failure without exposing callback error text.
	ErrPreparedTerminalObserverFailed = errors.New("tools: prepared terminal observer failed")
)

// DispatchFenceDomain identifies a shared mutable state source that can
// invalidate a prepared tool decision.
type DispatchFenceDomain uint8

const (
	// DispatchFenceRegistry tracks tool registration replacements.
	DispatchFenceRegistry DispatchFenceDomain = iota + 1
	// DispatchFenceApproval tracks approval mode and reusable approval changes.
	DispatchFenceApproval
	// DispatchFencePlan tracks Plan Mode transitions.
	DispatchFencePlan
	// DispatchFenceDecision invalidates prepared decisions after an explicit
	// refusal without replacing the runtime permission policy.
	DispatchFenceDecision
)

// DispatchFenceSnapshot is the generation tuple captured by one prepared
// decision. All domains are compared together before a write or dispatch.
type DispatchFenceSnapshot struct {
	Registry uint64
	Approval uint64
	Plan     uint64
	// PlanRestriction is an ancestor-only revocation epoch, never child policy authority.
	PlanRestriction uint64
	Decision        uint64
}

// DispatchFence serializes the short state publications and final dispatch
// checks shared by tool registration, approval, and Plan Mode. Never hold its
// lock while waiting for user input, syncing a journal, queueing work, or
// invoking a tool.
type DispatchFence struct {
	mu              sync.RWMutex
	generations     DispatchFenceSnapshot
	planRestriction atomic.Pointer[DispatchFence]
}

// NewDispatchFence returns a shared generation fence for one tool runtime.
func NewDispatchFence() *DispatchFence { return &DispatchFence{} }

// Snapshot returns the current registry, approval, and Plan generations.
func (f *DispatchFence) Snapshot() DispatchFenceSnapshot {
	var snapshot DispatchFenceSnapshot
	_ = f.read(func(current DispatchFenceSnapshot) { snapshot = current })
	return snapshot
}

// read captures local registration state and all ancestor Plan restrictions in
// ancestor-to-child lock order. No foreign registry or approval state is used.
func (f *DispatchFence) read(callback func(DispatchFenceSnapshot)) error {
	if f == nil {
		return ErrDispatchFenceUnavailable
	}
	if callback == nil {
		return errors.New("tools: dispatch fence reader is nil")
	}
	return f.withPlanRestriction(func(parentPlan uint64) error {
		f.mu.RLock()
		defer f.mu.RUnlock()
		callback(f.snapshotWithParentPlan(parentPlan))
		return nil
	})
}

// WithSnapshot runs only a short callback under the local fence and inherited
// Plan restrictions. It must not wait for a process, network response or user.
func (f *DispatchFence) WithSnapshot(callback func(DispatchFenceSnapshot) error) error {
	if f == nil {
		return ErrDispatchFenceUnavailable
	}
	if callback == nil {
		return errors.New("tools: dispatch fence callback is nil")
	}
	return f.withPlanRestriction(func(parentPlan uint64) error {
		f.mu.RLock()
		defer f.mu.RUnlock()
		return callback(f.snapshotWithParentPlan(parentPlan))
	})
}

// Publish advances this runtime's own state while the ancestor Plan boundaries
// stay stable. A complete captured tuple includes every ancestor Plan epoch.
func (f *DispatchFence) Publish(domain DispatchFenceDomain, expected *DispatchFenceSnapshot, update func()) (DispatchFenceSnapshot, error) {
	if f == nil {
		return DispatchFenceSnapshot{}, ErrDispatchFenceUnavailable
	}
	if update == nil {
		return DispatchFenceSnapshot{}, errors.New("tools: dispatch fence update is nil")
	}
	if domain != DispatchFenceRegistry && domain != DispatchFenceApproval && domain != DispatchFencePlan && domain != DispatchFenceDecision {
		return DispatchFenceSnapshot{}, ErrInvalidDispatchFenceDomain
	}
	var snapshot DispatchFenceSnapshot
	err := f.withPlanRestriction(func(parentPlan uint64) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		snapshot = f.snapshotWithParentPlan(parentPlan)
		if expected != nil && snapshot != *expected {
			return ErrDispatchFenceChanged
		}
		update()
		switch domain {
		case DispatchFenceRegistry:
			f.generations.Registry++
		case DispatchFenceApproval:
			f.generations.Approval++
		case DispatchFencePlan:
			f.generations.Plan++
		case DispatchFenceDecision:
			f.generations.Decision++
		}
		snapshot = f.snapshotWithParentPlan(parentPlan)
		return nil
	})
	return snapshot, err
}

// PublishApprovalGrant publishes a monotonic grant without advancing the local
// approval epoch. Parent Plan transitions still invalidate the captured tuple.
func (f *DispatchFence) PublishApprovalGrant(expected DispatchFenceSnapshot, update func()) (DispatchFenceSnapshot, error) {
	if f == nil {
		return DispatchFenceSnapshot{}, ErrDispatchFenceUnavailable
	}
	if update == nil {
		return DispatchFenceSnapshot{}, errors.New("tools: approval grant update is nil")
	}
	var snapshot DispatchFenceSnapshot
	err := f.withPlanRestriction(func(parentPlan uint64) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		snapshot = f.snapshotWithParentPlan(parentPlan)
		if snapshot != expected {
			return ErrDispatchFenceChanged
		}
		update()
		return nil
	})
	return snapshot, err
}

// commit linearizes only a private one-use permit, never executor work. Its
// ancestor read boundaries make a parent Plan transition atomic with admission.
func (f *DispatchFence) commit(expected DispatchFenceSnapshot, mark func()) error {
	if f == nil {
		return ErrDispatchFenceUnavailable
	}
	if mark == nil {
		return errors.New("tools: dispatch commit marker is nil")
	}
	return f.withPlanRestriction(func(parentPlan uint64) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.snapshotWithParentPlan(parentPlan) != expected {
			return ErrDispatchFenceChanged
		}
		mark()
		return nil
	})
}

// TrustedToolEffect describes a reviewed effect boundary. A registration
// boundary in this package mints effect sets; tool arguments and extension
// metadata cannot construct or change a TrustedEffectSet.
type TrustedToolEffect string

const (
	// EffectWorkspaceRead describes a bounded read of workspace data.
	EffectWorkspaceRead TrustedToolEffect = "workspace_read"
	// EffectWorkspaceWrite describes a workspace mutation.
	EffectWorkspaceWrite TrustedToolEffect = "workspace_write"
	// EffectGitMutation describes a Git state mutation.
	EffectGitMutation TrustedToolEffect = "git_mutation"
	// EffectNetworkRead describes an external network read.
	EffectNetworkRead TrustedToolEffect = "network_read"
	// EffectNetworkWrite describes an external network mutation.
	EffectNetworkWrite TrustedToolEffect = "network_write"
	// EffectExternal describes an external side effect.
	EffectExternal TrustedToolEffect = "external_effect"
	// EffectControl describes an explicitly registered control-plane action.
	EffectControl TrustedToolEffect = "control"
	// EffectUnknown describes an unreviewed or composite execution path.
	EffectUnknown TrustedToolEffect = "unknown"
)

// TrustedEffectSet is an immutable set minted from registration provenance.
// Its zero value is treated as unknown.
type TrustedEffectSet struct {
	values []TrustedToolEffect
}

// Values returns a defensive copy of the trusted effects.
func (s TrustedEffectSet) Values() []TrustedToolEffect {
	if len(s.values) == 0 {
		return []TrustedToolEffect{EffectUnknown}
	}
	return append([]TrustedToolEffect(nil), s.values...)
}

// Contains reports whether the set contains effect.
func (s TrustedEffectSet) Contains(effect TrustedToolEffect) bool {
	if len(s.values) == 0 {
		return effect == EffectUnknown
	}
	for _, value := range s.values {
		if value == effect {
			return true
		}
	}
	return false
}

func unknownTrustedEffects() TrustedEffectSet {
	return TrustedEffectSet{values: []TrustedToolEffect{EffectUnknown}}
}

func newTrustedEffectSet(effects ...TrustedToolEffect) TrustedEffectSet {
	if len(effects) == 0 {
		return unknownTrustedEffects()
	}
	seen := make(map[TrustedToolEffect]struct{}, len(effects))
	values := make([]TrustedToolEffect, 0, len(effects))
	for _, effect := range effects {
		if effect == "" {
			effect = EffectUnknown
		}
		if _, ok := seen[effect]; ok {
			continue
		}
		seen[effect] = struct{}{}
		values = append(values, effect)
	}
	sort.Slice(values, func(i, j int) bool { return values[i] < values[j] })
	return TrustedEffectSet{values: values}
}

// TrustedToolScope is a non-secret identity for the workspace or endpoint
// scope captured at registration. Its fingerprint is opaque to consumers.
type TrustedToolScope struct {
	fingerprint [32]byte
}

// Fingerprint returns the opaque scope fingerprint.
func (s TrustedToolScope) Fingerprint() [32]byte { return s.fingerprint }

func newTrustedToolScope(nonSecretScope string) TrustedToolScope {
	if nonSecretScope == "" {
		return TrustedToolScope{}
	}
	return TrustedToolScope{fingerprint: sha256.Sum256([]byte(nonSecretScope))}
}

// TrustedToolIdentity binds a tool to the registration provenance, executor
// instance generation, and non-secret scope captured by the registry.
type TrustedToolIdentity struct {
	registrationSource     string
	toolName               string
	registrationGeneration uint64
	executorFingerprint    [32]byte
	scope                  TrustedToolScope
}

// TrustedToolIdentitySnapshot is a JSON-safe description of a trusted
// registration for durable audit facts. A snapshot is not dispatch authority
// and cannot be converted back into TrustedToolIdentity.
type TrustedToolIdentitySnapshot struct {
	RegistrationSource     string `json:"registration_source"`
	ToolName               string `json:"tool_name"`
	RegistrationGeneration uint64 `json:"registration_generation"`
	ExecutorFingerprint    string `json:"executor_fingerprint"`
	ScopeFingerprint       string `json:"scope_fingerprint"`
}

// RegistrationSource returns the source label minted by the registration
// boundary.
func (i TrustedToolIdentity) RegistrationSource() string { return i.registrationSource }

// ToolName returns the registered tool name.
func (i TrustedToolIdentity) ToolName() string { return i.toolName }

// RegistrationGeneration returns the per-name registration generation.
func (i TrustedToolIdentity) RegistrationGeneration() uint64 {
	return i.registrationGeneration
}

// ExecutorFingerprint returns the opaque fingerprint of the captured executor.
func (i TrustedToolIdentity) ExecutorFingerprint() [32]byte { return i.executorFingerprint }

// Scope returns the opaque workspace or endpoint scope identity.
func (i TrustedToolIdentity) Scope() TrustedToolScope { return i.scope }

// Snapshot returns a JSON-safe description of this identity. Fingerprints
// are lowercase hexadecimal facts; the snapshot cannot mint runtime trust.
func (i TrustedToolIdentity) Snapshot() TrustedToolIdentitySnapshot {
	return TrustedToolIdentitySnapshot{
		RegistrationSource:     i.registrationSource,
		ToolName:               i.toolName,
		RegistrationGeneration: i.registrationGeneration,
		ExecutorFingerprint:    hex.EncodeToString(i.executorFingerprint[:]),
		ScopeFingerprint:       hex.EncodeToString(i.scope.fingerprint[:]),
	}
}

func newTrustedToolIdentity(source, name string, generation uint64, executorFingerprint [32]byte, scope TrustedToolScope) TrustedToolIdentity {
	return TrustedToolIdentity{
		registrationSource:     source,
		toolName:               name,
		registrationGeneration: generation,
		executorFingerprint:    executorFingerprint,
		scope:                  scope,
	}
}

// FrozenToolCall is a defensive snapshot of a normalized JSON tool call.
type FrozenToolCall struct {
	id     string
	name   string
	args   map[string]any
	digest [32]byte
}

// FrozenPreparedAttempt is the immutable identity and argument digest captured
// for one registered call after normalization and validation but before policy.
// It deliberately excludes the provider-supplied call ID and raw arguments.
type FrozenPreparedAttempt struct {
	identity       TrustedToolIdentity
	argumentDigest [32]byte
}

// ToolIdentity returns the registered tool identity captured for the attempt.
func (attempt FrozenPreparedAttempt) ToolIdentity() TrustedToolIdentity { return attempt.identity }

// ArgumentDigest returns the digest of the normalized frozen arguments.
func (attempt FrozenPreparedAttempt) ArgumentDigest() [32]byte { return attempt.argumentDigest }

// PreparedAttemptObserver observes one frozen, registered attempt before
// approval policy runs. Returning an error rejects preparation and never
// creates a PreparedInvocation or enters the executor.
type PreparedAttemptObserver func(context.Context, FrozenPreparedAttempt) error

// ToolCall returns a deep copy of the frozen call.
func (c FrozenToolCall) ToolCall() ToolCall {
	return ToolCall{ID: c.id, Name: c.name, Args: cloneFrozenMap(c.args)}
}

// Digest returns the canonical digest of the normalized arguments.
func (c FrozenToolCall) Digest() [32]byte { return c.digest }

func freezeToolCall(call ToolCall) (FrozenToolCall, error) {
	var args map[string]any
	if call.Args != nil {
		cloned, err := cloneProtocolJSON(call.Args)
		if err != nil {
			return FrozenToolCall{}, fmt.Errorf("tools: freeze tool arguments: %w", err)
		}
		var ok bool
		args, ok = cloned.(map[string]any)
		if !ok {
			return FrozenToolCall{}, ErrPreparedValueNotJSON
		}
	}
	encoded, err := json.Marshal(args)
	if err != nil {
		return FrozenToolCall{}, fmt.Errorf("tools: digest tool arguments: %w", err)
	}
	return FrozenToolCall{
		id:     call.ID,
		name:   call.Name,
		args:   args,
		digest: sha256.Sum256(encoded),
	}, nil
}

// ToolSchemaSnapshot is an immutable JSON schema captured with a registration.
type ToolSchemaSnapshot struct {
	present bool
	schema  any
	digest  [32]byte
}

// Present reports whether a schema was captured.
func (s ToolSchemaSnapshot) Present() bool { return s.present }

// Schema returns a defensive copy of the captured schema.
func (s ToolSchemaSnapshot) Schema() any { return cloneFrozenJSON(s.schema) }

// Digest returns the canonical digest of the captured schema.
func (s ToolSchemaSnapshot) Digest() [32]byte { return s.digest }

func freezeToolSchema(schema any) (ToolSchemaSnapshot, error) {
	if schema == nil {
		return ToolSchemaSnapshot{}, nil
	}
	cloned, err := cloneProtocolJSON(schema)
	if err != nil {
		return ToolSchemaSnapshot{}, fmt.Errorf("tools: freeze tool schema: %w", err)
	}
	encoded, err := json.Marshal(cloned)
	if err != nil {
		return ToolSchemaSnapshot{}, fmt.Errorf("tools: digest tool schema: %w", err)
	}
	return ToolSchemaSnapshot{present: true, schema: cloned, digest: sha256.Sum256(encoded)}, nil
}

func cloneProtocolJSON(value any) (any, error) {
	cloned, err := cloneProtocolJSONValue(reflect.ValueOf(value))
	if err != nil {
		return nil, err
	}
	if !cloned.IsValid() {
		return nil, nil
	}
	result := cloned.Interface()
	if _, err := json.Marshal(result); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrPreparedValueNotJSON, err)
	}
	return result, nil
}

func cloneFrozenJSON(value any) any {
	cloned, err := cloneProtocolJSON(value)
	if err != nil {
		return nil
	}
	return cloned
}

func cloneFrozenMap(value map[string]any) map[string]any {
	if value == nil {
		return nil
	}
	cloned, err := cloneProtocolJSON(value)
	if err != nil {
		return nil
	}
	clonedMap, ok := cloned.(map[string]any)
	if !ok {
		return nil
	}
	return clonedMap
}

var jsonMarshalerType = reflect.TypeOf((*json.Marshaler)(nil)).Elem()
var jsonNumberType = reflect.TypeOf(json.Number(""))

const maxPreparedJSONDepth = 128

func cloneProtocolJSONValue(value reflect.Value) (reflect.Value, error) {
	return cloneProtocolJSONValueAtDepth(value, 0)
}

func cloneProtocolJSONValueAtDepth(value reflect.Value, depth int) (reflect.Value, error) {
	if !value.IsValid() {
		return value, nil
	}
	if depth > maxPreparedJSONDepth {
		return reflect.Value{}, ErrPreparedValueNotJSON
	}
	if value.Type() != jsonNumberType && value.Type().Implements(jsonMarshalerType) {
		return reflect.Value{}, ErrPreparedValueNotJSON
	}

	switch value.Kind() {
	case reflect.Interface:
		if value.IsNil() {
			return reflect.Zero(value.Type()), nil
		}
		cloned, err := cloneProtocolJSONValueAtDepth(value.Elem(), depth)
		if err != nil {
			return reflect.Value{}, err
		}
		result := reflect.New(value.Type()).Elem()
		result.Set(cloned)
		return result, nil
	case reflect.Map:
		if value.IsNil() {
			return reflect.Zero(value.Type()), nil
		}
		if value.Type().Key().Kind() != reflect.String {
			return reflect.Value{}, ErrPreparedValueNotJSON
		}
		result := reflect.MakeMapWithSize(value.Type(), value.Len())
		iterator := value.MapRange()
		for iterator.Next() {
			cloned, err := cloneProtocolJSONValueAtDepth(iterator.Value(), depth+1)
			if err != nil {
				return reflect.Value{}, err
			}
			result.SetMapIndex(iterator.Key(), cloned)
		}
		return result, nil
	case reflect.Slice:
		if value.IsNil() {
			return reflect.Zero(value.Type()), nil
		}
		result := reflect.MakeSlice(value.Type(), value.Len(), value.Len())
		for index := 0; index < value.Len(); index++ {
			cloned, err := cloneProtocolJSONValueAtDepth(value.Index(index), depth+1)
			if err != nil {
				return reflect.Value{}, err
			}
			result.Index(index).Set(cloned)
		}
		return result, nil
	case reflect.Array:
		result := reflect.New(value.Type()).Elem()
		for index := 0; index < value.Len(); index++ {
			cloned, err := cloneProtocolJSONValueAtDepth(value.Index(index), depth+1)
			if err != nil {
				return reflect.Value{}, err
			}
			result.Index(index).Set(cloned)
		}
		return result, nil
	case reflect.Bool, reflect.String,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64:
		return value, nil
	default:
		return reflect.Value{}, ErrPreparedValueNotJSON
	}
}

// PreparedPolicyRequest is the immutable policy input for one normalized tool
// call. The callback can authorize this call but cannot replace its identity,
// effects, schema, or normalized arguments.
type PreparedPolicyRequest struct {
	Call        FrozenToolCall
	Identity    TrustedToolIdentity
	Effects     TrustedEffectSet
	Schema      ToolSchemaSnapshot
	Generations DispatchFenceSnapshot
	Fence       *DispatchFence
}

// PreparedTerminalError* constants are the finite categories emitted by the
// prepared terminal outcome hook.
const (
	PreparedTerminalErrorSuccess         = "success"
	PreparedTerminalErrorDispatchReject  = "dispatch_rejected"
	PreparedTerminalErrorCleanupPending  = "cleanup_pending"
	PreparedTerminalErrorContextCanceled = "context_canceled"
	PreparedTerminalErrorExecutor        = "executor_error"
	PreparedTerminalErrorResult          = "result_error"
	PreparedTerminalErrorUnknown         = "unknown_error"
)

const (
	preparedTerminalIdentityMaxBytes  = 128
	preparedTerminalToolNameRedacted  = "[redacted]"
	preparedTerminalToolNameOversized = "[redacted:oversized]"
)

// PreparedTerminalOutcome contains a fixed-size call-ID fingerprint, a
// sanitized bounded tool name, dispatch status, and result flags. It
// deliberately excludes arguments, output, and raw errors. CleanupPending
// means Dispatch returned while a joined resource completion signal remained
// open; it must not be recorded as success.
type PreparedTerminalOutcome struct {
	ToolCallID        string
	ToolName          string
	DispatchCommitted bool
	ResultPresent     bool
	ResultIsError     bool
	ErrorClass        string
}

// PreparedTerminalObserver records one caller-visible prepared dispatch
// outcome. If it returns an error, the observer owner must expose that failure
// through its own readable health or error channel; dispatch preserves the
// already completed tool result and never retries or rolls back execution.
type PreparedTerminalObserver func(PreparedTerminalOutcome) error

// PreparedPolicyDecision contains the authorization result, the generation
// snapshot against which it was made, and an optional observer for the final
// caller-visible outcome. It cannot grant effects or change tool identity.
type PreparedPolicyDecision struct {
	Allowed          bool
	Generations      DispatchFenceSnapshot
	TerminalObserver PreparedTerminalObserver
}

// PreparedToolPolicy evaluates approval and Plan policy for a frozen
// registration and normalized call. Always-allow cache writes must use the
// request fence with its expected snapshot and return the resulting snapshot.
type PreparedToolPolicy func(context.Context, PreparedPolicyRequest) (PreparedPolicyDecision, error)

// ToolCallPreparer prepares a tool call without invoking its executor. Callers
// must keep call.Args stable until preparation returns; the resulting
// invocation owns a defensive snapshot and is independent afterward.
type ToolCallPreparer interface {
	toolCallPreparerCapability()
	PrepareToolCall(context.Context, ToolCall) (PreparedInvocation, error)
}

// StreamingToolCallPreparer is an optional capability for preparing a streamed
// call with one exact host-attested synchronous sink. Existing ToolCallPreparer
// implementations remain valid and do not gain proof for arbitrary sinks.
type StreamingToolCallPreparer interface {
	PrepareStreamingToolCall(context.Context, ToolCall, SynchronousStreamSink) (PreparedStreamingInvocation, error)
}

// PreparedInvocation is the one-use dispatch capability returned after schema
// validation and policy approval.
type PreparedInvocation interface {
	preparedInvocationCapability()
	ToolIdentity() TrustedToolIdentity
	EffectSet() TrustedEffectSet
	SchemaDigest() [32]byte
	NormalizedCall() ToolCall
	ArgumentDigest() [32]byte
	// DispatchCommitted reports whether this invocation crossed its final
	// generation-fence commit. It is runtime state, never restored from a
	// durable snapshot, and distinguishes a known pre-dispatch rejection from
	// executor errors that may reuse public error values.
	DispatchCommitted() bool
	// CompletionSignal returns this action's captured local completion/join
	// signal, if available. A closed Done channel alone is not positive proof;
	// callers must check Proof for the same invocation before clearing a marker.
	CompletionSignal() PreparedCompletionSignal
	Dispatch(context.Context) (*ToolResult, error)
}

// PreparedStreamingInvocation is a prepared capability for an executor that
// supports streamed output. Dispatch and DispatchStreaming share one-use state.
type PreparedStreamingInvocation interface {
	PreparedInvocation
	DispatchStreaming(context.Context, StreamSink) (*ToolResult, error)
}

type preparedInvocationConfig struct {
	fence                       *DispatchFence
	generations                 DispatchFenceSnapshot
	definition                  ToolDefinition
	identity                    TrustedToolIdentity
	effects                     TrustedEffectSet
	projectTrustBinding         ProjectTrustBinding
	dispatchLease               PreparedDispatchLease
	canonicalWorkspaceRoot      string
	workspaceReadWhitelist      []string
	scopedReadProofEligible     bool
	managedDelegation           bool
	schema                      ToolSchemaSnapshot
	call                        FrozenToolCall
	execute                     func(context.Context, ToolCall) (*ToolResult, error)
	schedule                    func(context.Context, *preparedInvocation) (*ToolResult, error)
	completionProof             PreparedCompletionProof
	toolSearchPromotionEligible bool
	streamingSink               *synchronousStreamSink
	terminalObserver            PreparedTerminalObserver
}

type preparedInvocation struct {
	fence                       *DispatchFence
	generations                 DispatchFenceSnapshot
	definition                  ToolDefinition
	identity                    TrustedToolIdentity
	effects                     TrustedEffectSet
	projectTrustBinding         ProjectTrustBinding
	dispatchLease               PreparedDispatchLease
	canonicalWorkspaceRoot      string
	workspaceReadWhitelist      []string
	scopedReadProofEligible     bool
	managedDelegation           bool
	schema                      ToolSchemaSnapshot
	call                        FrozenToolCall
	execute                     func(context.Context, ToolCall) (*ToolResult, error)
	schedule                    func(context.Context, *preparedInvocation) (*ToolResult, error)
	completionProof             PreparedCompletionProof
	toolSearchPromotionEligible bool
	completion                  *preparedCompletionState
	terminalObserver            PreparedTerminalObserver
	consumed                    atomic.Bool
	committed                   atomic.Bool
	terminalObserved            atomic.Bool
	scopedReadProofIssued       atomic.Bool
	delegationProofIssued       atomic.Bool
}

var _ PreparedInvocation = (*preparedInvocation)(nil)

func (*preparedInvocation) preparedInvocationCapability() {}

func newPreparedInvocation(config preparedInvocationConfig) *preparedInvocation {
	return &preparedInvocation{
		fence:                       config.fence,
		generations:                 config.generations,
		definition:                  config.definition,
		identity:                    config.identity,
		effects:                     newTrustedEffectSet(config.effects.Values()...),
		projectTrustBinding:         config.projectTrustBinding,
		dispatchLease:               config.dispatchLease,
		canonicalWorkspaceRoot:      config.canonicalWorkspaceRoot,
		workspaceReadWhitelist:      append([]string(nil), config.workspaceReadWhitelist...),
		scopedReadProofEligible:     config.scopedReadProofEligible,
		managedDelegation:           config.managedDelegation,
		schema:                      config.schema,
		call:                        config.call,
		execute:                     config.execute,
		schedule:                    config.schedule,
		completionProof:             config.completionProof,
		toolSearchPromotionEligible: config.toolSearchPromotionEligible,
		terminalObserver:            config.terminalObserver,
		completion:                  newPreparedCompletionState(),
	}
}

// ToolIdentity returns the captured trusted registration identity.
func (p *preparedInvocation) ToolIdentity() TrustedToolIdentity { return p.identity }

// EffectSet returns the captured trusted effect set.
func (p *preparedInvocation) EffectSet() TrustedEffectSet {
	return newTrustedEffectSet(p.effects.Values()...)
}

// SchemaDigest returns the digest of the captured schema.
func (p *preparedInvocation) SchemaDigest() [32]byte { return p.schema.Digest() }

// NormalizedCall returns a defensive copy of the captured normalized call.
func (p *preparedInvocation) NormalizedCall() ToolCall { return p.call.ToolCall() }

// ArgumentDigest returns the digest of the captured normalized arguments.
func (p *preparedInvocation) ArgumentDigest() [32]byte { return p.call.Digest() }

// DispatchCommitted reports whether the final shared-fence commit marker ran.
func (p *preparedInvocation) DispatchCommitted() bool {
	return p != nil && p.committed.Load()
}

// CompletionSignal returns the completion state owned by this sealed
// invocation. Its channel may be attached during dispatch or queue acceptance.
func (p *preparedInvocation) CompletionSignal() PreparedCompletionSignal {
	if p == nil {
		return PreparedCompletionSignal{}
	}
	return p.completion.signal()
}

func (p *preparedInvocation) invalidateCompletionProof() {
	if p != nil {
		p.completion.invalidateProof()
	}
}

// Dispatch consumes the invocation and runs the captured executor outside the
// shared fence after its generation check and linearization marker complete.
func (p *preparedInvocation) Dispatch(ctx context.Context) (result *ToolResult, err error) {
	if p == nil {
		return nil, ErrPreparedInvocationUnavailable
	}
	defer func() {
		panicValue := recover()
		p.observeTerminal(result, err, panicValue != nil)
		if panicValue != nil {
			panic(panicValue)
		}
	}()
	if err := p.admit(); err != nil {
		return nil, err
	}
	if p.execute == nil {
		return nil, ErrPreparedInvocationUnavailable
	}
	if err := validatePreparedContext(ctx); err != nil {
		return nil, err
	}
	observer := toolSearchPromotionObserverFromContext(ctx)
	var capture *toolSearchResultCapture
	if p.toolSearchPromotionEligible && observer != nil {
		capture = &toolSearchResultCapture{callID: p.call.id}
		ctx = withToolSearchResultCapture(ctx, capture)
	}
	if p.schedule != nil {
		result, err = p.schedule(ctx, p)
	} else {
		result, err = p.commitAndInvoke(ctx)
	}
	p.observeToolSearchPromotion(ctx, observer, capture, result, err)
	return result, err
}

func (p *preparedInvocation) observeToolSearchPromotion(ctx context.Context, observer ToolSearchPromotionObserver, capture *toolSearchResultCapture, result *ToolResult, dispatchErr error) {
	if observer == nil || capture == nil || !capture.recorded || dispatchErr != nil || result == nil || result.IsError || ctx == nil || ctx.Err() != nil {
		return
	}
	if capture.stableOutput != "" && result.Output != capture.stableOutput {
		return // a rewritten receipt no longer proves delivery of these schemas
	}
	if p.completionProof != CompletionInlinePipelineJoined {
		return
	}
	signal := p.completion.signal()
	done := signal.Done()
	if done == nil {
		return
	}
	select {
	case <-done:
	default:
		return
	}
	if signal.Proof() != CompletionInlinePipelineJoined || ctx.Err() != nil {
		return
	}
	defer func() {
		if recover() != nil {
			slog.Warn("tools.prepared_tool_search_promotion.observer_panicked")
		}
	}()
	notice := observer(ToolSearchPromotion{
		CallID:            p.call.id,
		Identity:          p.identity.Snapshot(),
		RegistryVersion:   capture.registryVersion,
		RegistryVersioned: capture.registryVersioned,
		Query:             capture.query,
		MatchedNames:      append([]string(nil), capture.matchedNames...),
	})
	if notice != "" {
		if result.Output != "" {
			result.Output += "\n\n"
		}
		result.Output += notice
	}
}

func (p *preparedInvocation) observeTerminal(result *ToolResult, dispatchErr error, panicked bool) {
	if p == nil || p.terminalObserver == nil || !p.terminalObserved.CompareAndSwap(false, true) {
		return
	}
	outcome := PreparedTerminalOutcome{
		ToolCallID:        preparedTerminalCallIDFingerprint(p.call.id),
		ToolName:          preparedTerminalSafeToolName(p.identity.ToolName()),
		DispatchCommitted: p.committed.Load(),
		ResultPresent:     result != nil,
		ResultIsError:     result != nil && result.IsError,
	}
	if outcome.ToolName == "" {
		outcome.ToolName = preparedTerminalSafeToolName(p.call.name)
	}
	outcome.ErrorClass = preparedTerminalErrorClass(p, result, dispatchErr, panicked)
	callbackErr := callPreparedTerminalObserver(p.terminalObserver, outcome)
	if callbackErr != nil {
		class := "callback_error"
		if errors.Is(callbackErr, ErrPreparedTerminalObserverFailed) {
			class = "callback_panic"
		}
		slog.Error("tools.prepared_terminal_observer.failed", "error_class", class)
	}
}

func preparedTerminalCallIDFingerprint(callID string) string {
	digest := sha256.Sum256([]byte(callID))
	return "sha256:" + hex.EncodeToString(digest[:])
}

func preparedTerminalSafeToolName(toolName string) string {
	if len(toolName) > preparedTerminalIdentityMaxBytes {
		return preparedTerminalToolNameOversized
	}
	if containsPreparedTerminalSensitiveMarker(toolName) {
		return preparedTerminalToolNameRedacted
	}

	var sanitized strings.Builder
	sanitized.Grow(len(toolName))
	for _, value := range toolName {
		if value >= 'a' && value <= 'z' || value >= 'A' && value <= 'Z' || value >= '0' && value <= '9' || strings.ContainsRune("_.:-", value) {
			sanitized.WriteRune(value)
			continue
		}
		sanitized.WriteByte('_')
	}
	return sanitized.String()
}

func containsPreparedTerminalSensitiveMarker(value string) bool {
	lowerValue := strings.ToLower(value)
	if strings.Contains(lowerValue, "=") {
		return true
	}
	for _, marker := range [...]string{"secret", "token", "password", "passwd", "credential", "api_key", "api-key", "authorization", "bearer"} {
		if strings.Contains(lowerValue, marker) {
			return true
		}
	}
	return false
}

func callPreparedTerminalObserver(observer PreparedTerminalObserver, outcome PreparedTerminalOutcome) (err error) {
	if observer == nil {
		return nil
	}
	defer func() {
		if recover() != nil {
			err = ErrPreparedTerminalObserverFailed
		}
	}()
	return observer(outcome)
}

func preparedTerminalErrorClass(p *preparedInvocation, result *ToolResult, dispatchErr error, panicked bool) string {
	committed := p != nil && p.committed.Load()
	if committed && preparedCleanupPending(p, dispatchErr) {
		return PreparedTerminalErrorCleanupPending
	}
	if dispatchErr != nil && (errors.Is(dispatchErr, context.Canceled) || errors.Is(dispatchErr, context.DeadlineExceeded)) {
		return PreparedTerminalErrorContextCanceled
	}
	if !committed {
		if dispatchErr != nil || panicked {
			return PreparedTerminalErrorDispatchReject
		}
		return PreparedTerminalErrorUnknown
	}
	if panicked {
		return PreparedTerminalErrorUnknown
	}
	if dispatchErr != nil {
		return PreparedTerminalErrorExecutor
	}
	if result == nil {
		return PreparedTerminalErrorUnknown
	}
	if result.IsError {
		return PreparedTerminalErrorResult
	}
	return PreparedTerminalErrorSuccess
}

func preparedCleanupPending(p *preparedInvocation, dispatchErr error) bool {
	if p == nil || !p.committed.Load() {
		return false
	}
	if done := p.completion.signal().Done(); done != nil {
		select {
		case <-done:
		default:
			return true
		}
	}
	var pending PendingExecutionError
	if errors.As(dispatchErr, &pending) {
		resourceDone := pending.ExecutionDone()
		if resourceDone == nil {
			return true
		}
		select {
		case <-resourceDone:
		default:
			return true
		}
	}
	return false
}

// commitAndInvoke is also the only prepared execution entrypoint used by a
// queued worker after dequeue-time generation validation.
func (p *preparedInvocation) commitAndInvoke(ctx context.Context) (*ToolResult, error) {
	if p == nil || p.execute == nil {
		return nil, ErrPreparedInvocationUnavailable
	}
	if err := validatePreparedContext(ctx); err != nil {
		return nil, err
	}
	release, err := p.acquireDispatchLease()
	if err != nil {
		return nil, err
	}
	leaseTransferredToCompletion := false
	if release != nil {
		defer func() {
			if !leaseTransferredToCompletion {
				release()
			}
		}()
	}
	if err := p.commit(ctx); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	executeCtx := p.withEffectStartGuard(ctx)
	executeCtx = withPreparedBashInvocation(executeCtx, p)
	executeCtx = withPreparedEditInvocation(executeCtx, p)
	executeCtx = withPreparedReadInvocation(executeCtx, p)
	executeCtx = withPreparedProcessSessionReadInvocation(executeCtx, p)
	if p.completionProof == CompletionOwnedProcessGroupJoined || p.completionProof == completionScopedSearchJoined || p.completionProof == completionLocalProcessOrPrestartNoProcessJoined {
		executeCtx = withPreparedCompletionReporter(executeCtx, func(proof PreparedCompletionProof, done <-chan struct{}) {
			p.completion.attach(proof, done)
		})
		done := p.completion.begin(p.completionProof)
		if done == nil {
			return nil, ErrPreparedInvocationUnavailable
		}
		if release != nil {
			p.completion.addDoneCallback(done, release)
			leaseTransferredToCompletion = true
		}
		completed := false
		defer func() { p.completion.finish(done, completed) }()
		result, err := p.execute(executeCtx, p.call.ToolCall())
		completed = true
		return result, err
	}
	if p.completionProof == CompletionInlinePipelineJoined || p.completionProof == CompletionMCPRequestJoined || p.completionProof == CompletionWorkerRequestJoined {
		done := p.completion.begin(p.completionProof)
		if done == nil {
			return nil, ErrPreparedInvocationUnavailable
		}
		completed := false
		var pendingDone <-chan struct{}
		defer func() { p.completion.finishAfterPending(done, completed, pendingDone) }()
		result, err := p.execute(executeCtx, p.call.ToolCall())
		completed = completionOutcomeKnown(err)
		var pending PendingExecutionError
		if errors.As(err, &pending) {
			pendingDone = pending.ExecutionDone()
			if pendingDone != nil && release != nil {
				p.completion.addDoneCallback(done, release)
				leaseTransferredToCompletion = true
			}
		}
		return result, err
	}
	return p.execute(executeCtx, p.call.ToolCall())
}

func (p *preparedInvocation) acquireDispatchLease() (func(), error) {
	if p == nil || isNilPreparedDispatchLease(p.dispatchLease) {
		return nil, nil
	}
	release, err := p.dispatchLease.Acquire()
	if err != nil {
		if release != nil {
			release()
		}
		return nil, fmt.Errorf("%w: %w", ErrPreparedDispatchLeaseUnavailable, err)
	}
	if release == nil {
		return nil, ErrPreparedDispatchLeaseUnavailable
	}
	var once sync.Once
	return func() { once.Do(release) }, nil
}

func validatePreparedContext(ctx context.Context) error {
	if ctx == nil {
		return errors.New("tools: prepared dispatch context is nil")
	}
	return ctx.Err()
}

func (p *preparedInvocation) admit() error {
	if !p.consumed.CompareAndSwap(false, true) {
		return ErrPreparedInvocationConsumed
	}
	return nil
}

func (p *preparedInvocation) commit(ctx context.Context) error {
	if p == nil || p.fence == nil {
		return ErrDispatchFenceUnavailable
	}
	mark := func() error {
		var contextErr error
		err := p.fence.commit(p.generations, func() {
			contextErr = ctx.Err()
			if contextErr == nil {
				p.committed.Store(true)
			}
		})
		if err != nil {
			return err
		}
		return contextErr
	}
	if p.projectTrustBinding != nil {
		return p.projectTrustBinding.CommitIfCurrent(ctx, mark)
	}
	return mark()
}

type preparedStreamingInvocation struct {
	*preparedInvocation
	executeStreaming func(context.Context, ToolCall, StreamSink) (*ToolResult, error)
	streamingSink    *synchronousStreamSink
}

var _ PreparedStreamingInvocation = (*preparedStreamingInvocation)(nil)

func newPreparedStreamingInvocation(config preparedInvocationConfig, executeStreaming func(context.Context, ToolCall, StreamSink) (*ToolResult, error)) *preparedStreamingInvocation {
	return &preparedStreamingInvocation{
		preparedInvocation: newPreparedInvocation(config),
		executeStreaming:   executeStreaming,
		streamingSink:      config.streamingSink,
	}
}

// DispatchStreaming consumes the same one-use state as Dispatch and invokes
// the captured streaming executor with the caller's sink.
func (p *preparedStreamingInvocation) DispatchStreaming(ctx context.Context, sink StreamSink) (result *ToolResult, err error) {
	if p == nil || p.preparedInvocation == nil {
		return nil, ErrPreparedInvocationUnavailable
	}
	defer func() {
		panicValue := recover()
		p.preparedInvocation.observeTerminal(result, err, panicValue != nil)
		if panicValue != nil {
			panic(panicValue)
		}
	}()
	if err := p.admit(); err != nil {
		return nil, err
	}
	if p.executeStreaming == nil {
		return nil, ErrPreparedInvocationUnavailable
	}
	if p.streamingSink != nil {
		if !isCapturedSynchronousStreamSink(p.streamingSink, sink) {
			return nil, ErrPreparedStreamSinkMismatch
		}
		sink = p.streamingSink
	}
	if err := validatePreparedContext(ctx); err != nil {
		return nil, err
	}
	release, err := p.acquireDispatchLease()
	if err != nil {
		return nil, err
	}
	leaseTransferredToCompletion := false
	if release != nil {
		defer func() {
			if !leaseTransferredToCompletion {
				release()
			}
		}()
	}
	if err := p.commit(ctx); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	executeCtx := p.withEffectStartGuard(ctx)
	executeCtx = withPreparedBashInvocation(executeCtx, p)
	completionProof := p.completionProof
	if p.streamingSink == nil {
		completionProof = ""
	}
	if completionProof == CompletionOwnedProcessGroupJoined || completionProof == completionScopedSearchJoined || completionProof == completionLocalProcessOrPrestartNoProcessJoined {
		executeCtx = withPreparedCompletionReporter(executeCtx, func(proof PreparedCompletionProof, done <-chan struct{}) {
			p.completion.attach(proof, done)
		})
		done := p.completion.begin(completionProof)
		if done == nil {
			return nil, ErrPreparedInvocationUnavailable
		}
		if release != nil {
			p.completion.addDoneCallback(done, release)
			leaseTransferredToCompletion = true
		}
		completed := false
		defer func() { p.completion.finish(done, completed) }()
		result, err := p.executeStreaming(executeCtx, p.call.ToolCall(), sink)
		completed = true
		return result, err
	}
	if completionProof == CompletionInlinePipelineJoined || completionProof == CompletionMCPRequestJoined || completionProof == CompletionWorkerRequestJoined {
		done := p.completion.begin(completionProof)
		if done == nil {
			return nil, ErrPreparedInvocationUnavailable
		}
		completed := false
		var pendingDone <-chan struct{}
		defer func() { p.completion.finishAfterPending(done, completed, pendingDone) }()
		result, err := p.executeStreaming(executeCtx, p.call.ToolCall(), sink)
		completed = completionOutcomeKnown(err)
		var pending PendingExecutionError
		if errors.As(err, &pending) {
			pendingDone = pending.ExecutionDone()
			if pendingDone != nil && release != nil {
				p.completion.addDoneCallback(done, release)
				leaseTransferredToCompletion = true
			}
		}
		return result, err
	}
	return p.executeStreaming(executeCtx, p.call.ToolCall(), sink)
}
