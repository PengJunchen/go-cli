package core

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/pengjunchen/go-cli/internal/capability"
	"github.com/pengjunchen/go-cli/internal/llm"
	"github.com/pengjunchen/go-cli/internal/tools"
)

var stableToolPrefixNames = []string{
	"read", "write", "edit", "bash", "grep", "find", "ls", tools.ProcessSessionToolName,
	"ask_user", "dispatch_subagent", "mcp_list", "mcp_discover", "history_result", "tool_search",
}

// WithStableToolPrefix opts in to a fixed set of model declarations with search
// and invocation of authorized, discovered tools through a single schema.
func WithStableToolPrefix(enabled bool) LoopOption {
	return func(c *loopConfig) { c.stableToolPrefix = enabled }
}

// WithRunStableToolPrefix pins the disclosure mode of a dynamic runtime plan.
func WithRunStableToolPrefix(ctx context.Context, enabled bool) context.Context {
	return context.WithValue(ctx, runStableToolPrefixKey{}, enabled)
}

type runStableToolPrefixKey struct{}
type stableToolSearchFeedbackKey struct{}

var errStableToolDiscoveryRequired = errors.New("core: current tool discovery required")

const stableToolSearchFeedback = "Rediscover the needed tool. The previous tool batch was discarded before dispatch. Use tool_search to obtain a current schema before calling tool_invoke. If the tool is unavailable, report that limitation."

func runStableToolPrefix(ctx context.Context, fallback bool) bool {
	if enabled, present := ctx.Value(runStableToolPrefixKey{}).(bool); present {
		return enabled
	}
	return fallback
}

// StableToolPrefixDefinitions projects the fixed declarations from a scoped
// catalog. Discovery is included only with the trusted search control.
func StableToolPrefixDefinitions(catalog []tools.ToolDefinition) []tools.ToolDefinition {
	byName := make(map[string]tools.ToolDefinition, len(catalog))
	for _, definition := range catalog {
		if definition != nil {
			byName[definition.Name()] = definition
		}
	}
	searchable := tools.IsPreparedToolSearchDefinition(byName["tool_search"])
	if !searchable {
		delete(byName, "tool_search")
	}
	visible := make([]tools.ToolDefinition, 0, len(stableToolPrefixNames)+1)
	for _, name := range stableToolPrefixNames {
		if definition := byName[name]; definition != nil {
			visible = append(visible, definition)
		}
	}
	if searchable {
		visible = append(visible, tools.StableToolInvokeDefinition{})
	}
	return visible
}

type stableToolCatalog struct {
	visible    []tools.ToolDefinition
	searchable []tools.ToolDefinition
	byName     map[string]tools.ToolDefinition
	version    int
	search     tools.ToolDefinition
}

func newStableToolCatalog(catalog []tools.ToolDefinition, version int) stableToolCatalog {
	visible := StableToolPrefixDefinitions(catalog)
	result := stableToolCatalog{visible: visible, version: version}
	if len(visible) == 0 || visible[len(visible)-1].Name() != tools.StableToolInvokeName {
		return result
	}
	if version <= 0 {
		result.visible = visible[:len(visible)-2] // the search control and gateway require a versioned catalog
		return result
	}
	result.search = visible[len(visible)-2]
	result.byName = make(map[string]tools.ToolDefinition)
	for _, definition := range catalog {
		if !tools.IsDiscoverableToolDefinition(definition) || definition.Name() == tools.StableToolInvokeName || slices.Contains(stableToolPrefixNames, definition.Name()) {
			continue
		}
		result.searchable = append(result.searchable, definition)
		result.byName[definition.Name()] = definition
	}
	return result
}

type stableToolDiscoveries struct {
	mu      sync.Mutex
	version int
	names   map[string]bool
}

func (d *stableToolDiscoveries) observe(ctx context.Context, catalog stableToolCatalog, registry tools.ToolRegistry, calls []llm.ToolCall) context.Context {
	searchIDs := make(map[string]bool)
	for _, call := range calls {
		if call.Name == "tool_search" {
			searchIDs[call.ID] = true
		}
	}
	if len(searchIDs) == 0 {
		return ctx
	}
	return tools.WithToolSearchPromotionObserver(ctx, func(event tools.ToolSearchPromotion) string {
		if !searchIDs[event.CallID] || event.Identity.RegistrationSource != tools.RegistrationSourceTrustedControl ||
			event.Identity.ToolName != "tool_search" || event.Identity.RegistrationGeneration == 0 ||
			!event.RegistryVersioned || event.RegistryVersion != catalog.version || !catalog.current(registry) {
			return ""
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.version < catalog.version {
			d.names = make(map[string]bool)
			d.version = catalog.version
		}
		if d.version == catalog.version {
			for _, name := range event.MatchedNames {
				if tools.IsDiscoverableToolDefinition(catalog.byName[name]) {
					d.names[name] = true
				}
			}
		}
		return ""
	})
}

func (catalog stableToolCatalog) current(registry tools.ToolRegistry) bool {
	versioned, ok := registry.(interface{ Version() int })
	return ok && versioned.Version() == catalog.version
}

func (d *stableToolDiscoveries) route(ctx context.Context, catalog stableToolCatalog, registry tools.ToolRegistry, calls []llm.ToolCall) (context.Context, []llm.ToolCall, error) {
	var canonical []llm.ToolCall
	pins := make(map[string]tools.ToolDefinition)
	for index, call := range calls {
		if call.Name != tools.StableToolInvokeName && call.Name != "tool_search" {
			continue
		}
		if !catalog.current(registry) {
			return ctx, nil, fmt.Errorf("%w: tool catalog changed; call tool_search again", errStableToolDiscoveryRequired)
		}
		if call.Name == "tool_search" {
			pins[call.ID] = catalog.search
			continue
		}
		envelope, _ := call.Args.(map[string]any)
		name, nameOK := envelope["name"].(string)
		arguments, argsOK := envelope["arguments"].(map[string]any)
		if len(envelope) != 2 || !nameOK || name == "" || !argsOK || arguments == nil {
			return ctx, nil, errors.New("core: tool_invoke requires a tool name and an arguments object")
		}
		definition := catalog.byName[name]
		d.mu.Lock()
		found := d.names[name]
		current := d.version == catalog.version
		d.mu.Unlock()
		if !tools.IsDiscoverableToolDefinition(definition) {
			if found && !current {
				return ctx, nil, fmt.Errorf("%w: the previously discovered tool is unavailable", errStableToolDiscoveryRequired)
			}
			return ctx, nil, errors.New("core: tool_invoke target is unavailable")
		}
		if !found || !current {
			return ctx, nil, fmt.Errorf("%w: use tool_search to search for the tool %q", errStableToolDiscoveryRequired, name)
		}
		if canonical == nil {
			canonical = slices.Clone(calls)
		}
		canonical[index] = llm.ToolCall{ID: call.ID, Name: name, Args: arguments, ViaToolInvoke: true}
		pins[call.ID] = definition
	}
	if canonical == nil {
		canonical = calls
	}
	if len(pins) > 0 {
		ctx = tools.WithToolCatalogPins(ctx, pins)
	}
	return ctx, canonical, nil
}

// projectStableToolHistory rebuilds the provider's original tool-call group
// without changing canonical names, receipts, call IDs or other message data.
func projectStableToolHistory(messages []llm.Message) []llm.Message {
	var projected []llm.Message
	var targets map[string]string
	for index, message := range messages {
		if message.Role == llm.RoleTool {
			if target, routed := targets[message.ToolCallID]; routed && target == message.Name {
				projected[index].Name = tools.StableToolInvokeName
			}
			continue
		}
		targets = stableToolReceiptTargets(message)
		if len(targets) == 0 {
			continue
		}
		if projected == nil {
			projected = slices.Clone(messages)
		}
		projected[index].ToolCalls = slices.Clone(message.ToolCalls)
		for callIndex, call := range message.ToolCalls {
			if !call.ViaToolInvoke {
				continue
			}
			projected[index].ToolCalls[callIndex] = llm.ToolCall{
				ID: call.ID, Name: tools.StableToolInvokeName,
				Args: capability.ToolInvokeArguments(call.Name, call.Args),
			}
		}
	}
	if projected == nil {
		return messages
	}
	return projected
}

func stableToolReceiptTargets(message llm.Message) map[string]string {
	if message.Role != llm.RoleAssistant {
		return nil
	}
	var targets map[string]string
	for _, call := range message.ToolCalls {
		if call.ViaToolInvoke {
			if targets == nil {
				targets = make(map[string]string)
			}
			targets[call.ID] = call.Name
		}
	}
	return targets
}
