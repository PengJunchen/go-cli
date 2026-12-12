package tools

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"

	"github.com/pengjunchen/go-cli/internal/capability"
)

// StableToolInvokeName is the model-facing name for a discovered-tool call.
const StableToolInvokeName = capability.ToolInvokeName

// StableToolInvokeDefinition describes a Loop-owned protocol entry point. The
// Loop resolves calls before dispatch, so this definition is never registered.
type StableToolInvokeDefinition struct{}

// Name returns the provider-facing tool name.
func (StableToolInvokeDefinition) Name() string { return StableToolInvokeName }

// Description explains when a discovered tool may be called.
func (StableToolInvokeDefinition) Description() string {
	return "Invoke a tool whose schema was returned by tool_search in this run. Pass the exact tool name and a JSON object matching its parameters."
}

// Parameters returns the stable invocation envelope schema.
func (StableToolInvokeDefinition) Parameters() any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"name":      map[string]any{"type": "string"},
			"arguments": map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": true},
		},
		"required":             []string{"name", "arguments"},
		"additionalProperties": false,
	}
}

// PromptGuidelines describes discovery and invocation to the model.
func (StableToolInvokeDefinition) PromptGuidelines() []string {
	return []string{"Use tool_search with a specific name or keyword for capabilities outside the declared tools. Follow the returned parameters and guidelines, then use tool_invoke with that exact name. Search again if a previously found tool becomes unavailable. When mcp_discover is available, use it to activate a configured server before searching for its tools."}
}

// Execute rejects direct execution of this declaration-only entry.
func (StableToolInvokeDefinition) Execute(context.Context, ToolCall) (*ToolResult, error) {
	return nil, errors.New("tools: tool_invoke must resolve before dispatch")
}

// IsPreparedToolSearchDefinition reports whether the catalog entry is a
// protected view of the trusted first-party search control.
func IsPreparedToolSearchDefinition(definition ToolDefinition) bool {
	core := stablePreparedDefinition(definition)
	if core == nil || core.pin.identity.RegistrationSource() != RegistrationSourceTrustedControl {
		return false
	}
	search, ok := core.def.(*ToolSearchTool)
	return ok && search != nil && synchronousToolSearchRegistry(search.reg)
}

// IsDiscoverableToolDefinition reports whether a schema can be tied to a
// concrete prepared registration. Deferred name-only stubs cannot be invoked
// from a search receipt.
func IsDiscoverableToolDefinition(definition ToolDefinition) bool {
	return stablePreparedDefinition(definition) != nil
}

func stablePreparedDefinition(definition ToolDefinition) *preparedToolDefinition {
	view, ok := definition.(interface {
		preparedToolCore() *preparedToolDefinition
	})
	if !ok || view == nil {
		return nil
	}
	core := view.preparedToolCore()
	if core == nil || core.registry == nil || core.pin.registryGeneration == 0 {
		return nil
	}
	return core
}

type stableToolSearchKey struct{}
type stableToolSearchScope struct{ registry ToolRegistry }

// WithStableToolSearch switches the trusted built-in search to schema output.
// Its catalog must already be narrowed to this request's discoverable tools.
func WithStableToolSearch(ctx context.Context, registry ToolRegistry) context.Context {
	if registry == nil && ctx.Value(stableToolSearchKey{}) == nil {
		return ctx
	}
	return context.WithValue(ctx, stableToolSearchKey{}, stableToolSearchScope{registry: registry})
}

func (scope stableToolSearchScope) checkCatalog(ctx context.Context) error {
	catalog, present := ctx.Value(toolSearchCatalogKey{}).(toolSearchCatalog)
	versioned, ok := scope.registry.(interface{ Version() int })
	if !present || !catalog.versioned || !ok || versioned.Version() != catalog.version {
		return errors.New("tools: tool search catalog changed; search again")
	}
	return nil
}

type toolCatalogPinsKey struct{}

// WithToolCatalogPins ties call IDs to the prepared registrations from their
// catalog snapshot. The registry verifies pins before schema validation and
// policy authorization.
func WithToolCatalogPins(ctx context.Context, definitions map[string]ToolDefinition) context.Context {
	if len(definitions) == 0 && ctx.Value(toolCatalogPinsKey{}) == nil {
		return ctx
	}
	pins := make(map[string]*preparedToolDefinition, len(definitions))
	for id, definition := range definitions {
		pins[id] = stablePreparedDefinition(definition)
	}
	return context.WithValue(ctx, toolCatalogPinsKey{}, pins)
}

func (r *MiddlewareToolRegistry) validateToolCatalogPin(ctx context.Context, call ToolCall, snapshot registeredToolSnapshot) error {
	pins, _ := ctx.Value(toolCatalogPinsKey{}).(map[string]*preparedToolDefinition)
	pin, routed := pins[call.ID]
	if !routed {
		return nil
	}
	if pin == nil || pin.registry != r || pin.pin.identity != snapshot.identity || pin.pin.registryGeneration != snapshot.generations.Registry {
		return ErrPreparedProxyRegistrationStale
	}
	return nil
}

const stableToolSearchMaxBytes = 12 * 1024

type discoveredToolSchema struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Parameters  any      `json:"parameters"`
	Guidelines  []string `json:"guidelines,omitempty"`
}

func stableToolSearchResult(query string, matches []searchResult) (string, []string, error) {
	if query == "" {
		return `{"tools":[],"message":"Use a non-empty name or keyword to discover tool schemas."}`, nil, nil
	}
	// Keep lexical ordering for broad keywords but place an exact match first.
	sort.SliceStable(matches, func(i, j int) bool {
		return strings.EqualFold(matches[i].Name, query) && !strings.EqualFold(matches[j].Name, query)
	})
	entries := make([]json.RawMessage, 0, min(len(matches), toolSearchPromotionMatchLimit))
	names := make([]string, 0, cap(entries))
	bytesUsed := len(`{"tools":[],"omitted":}`) + 32
	for _, match := range matches {
		if len(entries) >= toolSearchPromotionMatchLimit {
			break
		}
		if !IsDiscoverableToolDefinition(match.definition) {
			continue
		}
		entry := discoveredToolSchema{
			Name:        match.Name,
			Description: match.Description,
			Parameters:  map[string]any{"type": "object"},
		}
		if schema, ok := match.definition.(Parameterized); ok {
			entry.Parameters = schema.Parameters()
		}
		if guidelines, ok := match.definition.(PromptGuideliner); ok {
			entry.Guidelines = guidelines.PromptGuidelines()
		}
		encoded, err := json.Marshal(entry)
		if err != nil {
			return "", nil, err
		}
		if bytesUsed+len(encoded)+1 > stableToolSearchMaxBytes {
			continue
		}
		bytesUsed += len(encoded) + 1
		entries = append(entries, encoded)
		names = append(names, match.Name)
	}
	encoded, err := json.Marshal(struct {
		Tools   []json.RawMessage `json:"tools"`
		Omitted int               `json:"omitted,omitempty"`
	}{Tools: entries, Omitted: len(matches) - len(entries)})
	return string(encoded), names, err
}
