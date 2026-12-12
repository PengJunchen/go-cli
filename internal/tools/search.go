package tools

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/pengjunchen/go-cli/internal/tracing"
)

// toolCategory is a coarse classification used by tool_search's category filter.
type toolCategory string

const (
	// toolCategoryFile covers tools that read/write/edit/list/search files.
	toolCategoryFile toolCategory = "file"
	// toolCategoryNetwork covers tools that make network requests.
	toolCategoryNetwork toolCategory = "network"
	// toolCategoryShell covers tools that run external shell commands.
	toolCategoryShell toolCategory = "shell"
	// toolCategoryOther is the fallback for tools that fit no known category.
	toolCategoryOther toolCategory = "other"
)

// categorizeTool assigns a tool to a category based on heuristic keyword
// matching against its name and description.
func categorizeTool(def ToolDefinition) toolCategory {
	text := strings.ToLower(def.Name() + " " + def.Description())

	fileKeywords := []string{"read", "write", "edit", "grep", "find", "ls", "file", "glob", "path", "directory"}
	for _, kw := range fileKeywords {
		if strings.Contains(text, kw) {
			return toolCategoryFile
		}
	}
	networkKeywords := []string{"http", "network", "fetch", "url", "request", "rest", "web"}
	for _, kw := range networkKeywords {
		if strings.Contains(text, kw) {
			return toolCategoryNetwork
		}
	}
	shellKeywords := []string{"bash", "shell", "sh ", "exec", "command", "terminal"}
	for _, kw := range shellKeywords {
		if strings.Contains(text, kw) {
			return toolCategoryShell
		}
	}
	return toolCategoryOther
}

// ToolSearchTool searches an underlying registry's tools by name and
// description keyword, optionally filtered by category. It implements the
// ToolDefinition interface.
type ToolSearchTool struct {
	reg ToolRegistry // dependency held by interface.
}

const toolSearchPromotionMatchLimit = 12

// ToolSearchPromotion contains structured matches from one successful,
// prepared execution of the trusted built-in tool_search registration.
type ToolSearchPromotion struct {
	CallID            string
	Identity          TrustedToolIdentitySnapshot
	RegistryVersion   int
	RegistryVersioned bool
	Query             string
	MatchedNames      []string
}

// ToolSearchPromotionObserver receives trusted search matches after prepared
// dispatch proves the built-in search pipeline joined successfully.
type ToolSearchPromotionObserver func(ToolSearchPromotion) string

type toolSearchPromotionObserverKey struct{}
type toolSearchResultCaptureKey struct{}
type toolSearchCatalogKey struct{}

type toolSearchCatalog struct {
	definitions []ToolDefinition
	version     int
	versioned   bool
}

// WithToolSearchCatalog attaches the catalog selected by the host for a model
// request. Search and ranking use this snapshot without widening the run's scope.
func WithToolSearchCatalog(ctx context.Context, definitions []ToolDefinition, version int, versioned bool) context.Context {
	return context.WithValue(ctx, toolSearchCatalogKey{}, toolSearchCatalog{definitions: definitions, version: version, versioned: versioned})
}

type toolSearchResultCapture struct {
	callID            string
	registryVersion   int
	registryVersioned bool
	query             string
	matchedNames      []string
	stableOutput      string
	recorded          bool
}

// WithToolSearchPromotionObserver attaches a run-local observer. It does not
// grant execution authority or change the registered tool catalog.
func WithToolSearchPromotionObserver(ctx context.Context, observer ToolSearchPromotionObserver) context.Context {
	return context.WithValue(ctx, toolSearchPromotionObserverKey{}, observer)
}

func toolSearchPromotionObserverFromContext(ctx context.Context) ToolSearchPromotionObserver {
	if ctx == nil {
		return nil
	}
	observer, _ := ctx.Value(toolSearchPromotionObserverKey{}).(ToolSearchPromotionObserver)
	return observer
}

func withToolSearchResultCapture(ctx context.Context, capture *toolSearchResultCapture) context.Context {
	return context.WithValue(ctx, toolSearchResultCaptureKey{}, capture)
}

func recordToolSearchResults(ctx context.Context, callID string, registry ToolRegistry, query string, matchedNames []string, stableOutput string) {
	if ctx == nil {
		return
	}
	capture, _ := ctx.Value(toolSearchResultCaptureKey{}).(*toolSearchResultCapture)
	if capture == nil || capture.callID == "" || capture.callID != callID {
		return
	}
	capture.query = query
	if len(matchedNames) > toolSearchPromotionMatchLimit {
		matchedNames = matchedNames[:toolSearchPromotionMatchLimit]
	}
	capture.matchedNames = append([]string(nil), matchedNames...)
	capture.stableOutput = stableOutput
	if catalog, ok := ctx.Value(toolSearchCatalogKey{}).(toolSearchCatalog); ok {
		capture.registryVersion = catalog.version
		capture.registryVersioned = catalog.versioned
	} else if versioned, ok := registry.(interface{ Version() int }); ok {
		capture.registryVersion = versioned.Version()
		capture.registryVersioned = true
	}
	capture.recorded = true
}

var _ TopToolsProvider = (*ToolSearchTool)(nil)

var _ ToolDefinition = (*ToolSearchTool)(nil)
var _ Parameterized = (*ToolSearchTool)(nil)

// NewToolSearchTool returns a ToolSearchTool backed by the given registry,
// which must be non-nil.
func NewToolSearchTool(reg ToolRegistry) *ToolSearchTool {
	return &ToolSearchTool{reg: reg}
}

// Name returns the tool name.
func (t *ToolSearchTool) Name() string { return "tool_search" }

// Description returns a brief description of the tool.
func (t *ToolSearchTool) Description() string {
	return "tool_search: lists available tools matching a keyword query, optionally filtered by category. Args: query (string, optional), category (string, optional: file|network|shell|other)."
}

// Parameters returns the JSON Schema for searching the tool registry.
func (*ToolSearchTool) Parameters() any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"query":    map[string]any{"type": "string"},
			"category": map[string]any{"type": "string", "enum": []string{"", "file", "network", "shell", "other"}},
		},
		"required":             []string{},
		"additionalProperties": false,
	}
}

// searchResult is a single matched tool rendered deterministically.
type searchResult struct {
	Name        string
	Description string
	definition  ToolDefinition
}

// Execute searches the underlying registry for tools whose name or
// description contains the query keyword, optionally restrained to a category.
// An empty query returns all tools. Results are sorted by name for
// determinism.
func (t *ToolSearchTool) Execute(ctx context.Context, call ToolCall) (*ToolResult, error) {
	if synchronousToolSearchRegistry(t.reg) {
		defer reportPreparedNoProcessCompletion(ctx)
	}
	span, _ := tracing.SpanFromContext(ctx, "tool.call", tracing.SpanKindClient)
	logger := tracing.NewTraceLogger(span, slog.Default())
	defer span.End()

	start := time.Now()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if t.reg == nil {
		span.SetAttributes(tracing.Attribute{Key: "success", Value: false})
		return nil, errors.New("tool_search: nil registry")
	}

	query := strings.ToLower(strings.TrimSpace(getStringArg(call, "query")))

	var category toolCategory
	explicitCategory := false
	if raw := strings.ToLower(strings.TrimSpace(getStringArg(call, "category"))); raw != "" {
		switch raw {
		case "file", "network", "shell", "other":
			category = toolCategory(raw)
			explicitCategory = true
		default:
			span.SetAttributes(tracing.Attribute{Key: "success", Value: false})
			logger.Error("tool_search.invalid_category", "tool", "tool_search", "category", raw)
			return nil, fmt.Errorf("tool_search: invalid category %q (expected file, network, shell or other)", raw)
		}
	}

	defs, err := t.catalogDefinitions(ctx)
	if err != nil {
		span.SetAttributes(tracing.Attribute{Key: "success", Value: false})
		logger.Error("tool_search.list_failed", "tool", "tool_search", "err", err)
		return nil, fmt.Errorf("tool_search: %w", err)
	}

	var results []searchResult
	for _, def := range defs {
		if def == nil {
			continue
		}
		lowerName := strings.ToLower(def.Name())
		lowerDesc := strings.ToLower(def.Description())
		matched := query == "" || strings.Contains(lowerName, query) || strings.Contains(lowerDesc, query)
		if !matched {
			continue
		}
		if explicitCategory && categorizeTool(def) != category {
			continue
		}
		results = append(results, searchResult{Name: def.Name(), Description: def.Description(), definition: def})
	}

	// Deterministic ordering: sort by name, then by description.
	sort.Slice(results, func(i, j int) bool {
		if results[i].Name != results[j].Name {
			return results[i].Name < results[j].Name
		}
		return results[i].Description < results[j].Description
	})

	span.SetAttributes(
		tracing.Attribute{Key: "query", Value: query},
		tracing.Attribute{Key: "category", Value: string(category)},
		tracing.Attribute{Key: "matches", Value: len(results)},
		tracing.Attribute{Key: "success", Value: true},
	)
	logger.Info("tool_search.done",
		"tool", "tool_search",
		"query", query,
		"category", string(category),
		"matches", len(results),
		"duration_ms", time.Since(start).Milliseconds())
	if scope, _ := ctx.Value(stableToolSearchKey{}).(stableToolSearchScope); scope.registry != nil {
		output, names, err := stableToolSearchResult(query, results)
		if err != nil {
			return nil, fmt.Errorf("tool_search: encode tool schemas: %w", err)
		}
		if err := scope.checkCatalog(ctx); err != nil {
			return nil, err
		}
		recordToolSearchResults(ctx, call.ID, t.reg, query, names, output)
		return &ToolResult{Output: output, Metadata: map[string]any{"query": query, "category": string(category), "matches": len(names)}}, nil
	}
	var sb strings.Builder
	matchedNames := make([]string, len(results))
	for index, result := range results {
		sb.WriteString(result.Name)
		sb.WriteString("\t")
		sb.WriteString(result.Description)
		sb.WriteString("\n")
		matchedNames[index] = result.Name
	}
	recordToolSearchResults(ctx, call.ID, t.reg, query, matchedNames, "")

	return &ToolResult{
		Output:   strings.TrimSuffix(sb.String(), "\n"),
		Metadata: map[string]any{"query": query, "category": string(category), "matches": len(results)},
	}, nil
}

// synchronousToolSearchRegistry permits completion authority only for the
// reviewed in-process registry chain. Arbitrary List implementations retain
// unknown completion, including wrappers embedding one of these registries.
func synchronousToolSearchRegistry(reg ToolRegistry) bool {
	if reg == nil {
		return true // Execute rejects a nil dependency before acquiring resources.
	}
	seen := make(map[ToolRegistry]bool)
	for reg != nil {
		var inner ToolRegistry
		switch typed := reg.(type) {
		case *DefaultToolRegistry:
			return typed != nil
		case *MiddlewareToolRegistry:
			if typed == nil {
				return false
			}
			inner = typed.inner
		case *DeferredToolRegistryAdapter:
			if typed == nil || typed.DefaultDeferredToolRegistry == nil {
				return false
			}
			inner = typed.underlying
		default:
			return false
		}
		if seen[reg] || inner == nil {
			return false
		}
		seen[reg] = true
		reg = inner
	}
	return false
}

// Score ranks a tool's relevance to a query using weighted keyword matching.
// Name matches weight 3, Description matches weight 2, Category matches weight 1.
// Higher score means more relevant.
func (t *ToolSearchTool) Score(query string, def ToolDefinition) float64 {
	if query == "" {
		return 0
	}
	q := strings.ToLower(query)
	name := strings.ToLower(def.Name())
	desc := strings.ToLower(def.Description())
	cat := string(categorizeTool(def))

	var score float64
	// Name match (highest weight)
	if strings.Contains(name, q) || queryNamesTool(q, name) {
		score += 3.0
	} else {
		// Partial word matching
		queryWords := strings.Fields(q)
		for _, w := range queryWords {
			if strings.Contains(name, w) {
				score += 3.0 / float64(len(queryWords))
			}
		}
	}
	// Description match
	if strings.Contains(desc, q) {
		score += 2.0
	} else {
		queryWords := strings.Fields(q)
		for _, w := range queryWords {
			if strings.Contains(desc, w) {
				score += 2.0 / float64(len(queryWords))
			}
		}
	}
	// Category match
	if strings.Contains(cat, q) {
		score += 1.0
	}
	return score
}

// queryNamesTool recognizes ASCII tool identifiers next to Chinese text or
// punctuation without matching names inside other English identifiers.
func queryNamesTool(query, name string) bool {
	if name == "" {
		return false
	}
	for identifier := range toolQueryIdentifiers(query) {
		if identifier == name {
			return true
		}
	}
	return false
}

func toolQueryIdentifiers(query string) iter.Seq[string] {
	return strings.FieldsFuncSeq(query, func(r rune) bool {
		return !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '-')
	})
}

// ToolSearchWindowQuery reuses the first request's ranking query for weak
// follow-ups. Only the protected stock selector may use prior input this way.
// Its catalog is the current request's scoped snapshot; the returned text is
// for ranking and conveys no dispatch authority or search promotions.
func ToolSearchWindowQuery(ctx context.Context, ranker TopToolsProvider, prior []string, anchor, current string) string {
	view, ok := ranker.(interface {
		preparedToolCore() *preparedToolDefinition
	})
	if !ok || (len(prior) == 0 && anchor == "") || len(current) > MaxToolWindowInputBytes || strings.TrimSpace(current) == "" {
		return current
	}
	core := view.preparedToolCore()
	if core == nil || core.pin.identity.RegistrationSource() != RegistrationSourceTrustedControl || core.pin.registryGeneration == 0 {
		return current
	}
	search, ok := core.def.(*ToolSearchTool)
	catalog, scoped := ctx.Value(toolSearchCatalogKey{}).(toolSearchCatalog)
	if !ok || search == nil || search.reg == nil || !scoped || !synchronousToolSearchRegistry(search.reg) {
		return current
	}
	if !isWeakToolFollowUp(current) {
		return normalizeToolWindowQuery(current, catalog.definitions)
	}
	for index := len(prior) - 1; index >= 0; index-- {
		if text := prior[index]; !isWeakToolFollowUp(text) && !unavailableNamedToolIntent(text, catalog.definitions) {
			return normalizeToolWindowQuery(text, catalog.definitions)
		}
	}
	if anchor != "" && !unavailableNamedToolIntent(anchor, catalog.definitions) {
		return anchor
	}
	return current
}

// MaxToolWindowInputBytes limits one input for window reuse. Oversized
// current requests still go through ordinary tool ranking.
const MaxToolWindowInputBytes = 32 * 1024

// A standalone compound name after "use" can refer to a tool from a prior
// scope. A missing tool gives the follow-up no reusable ranking intent.
func unavailableNamedToolIntent(text string, catalog []ToolDefinition) bool {
	name, ok := strings.CutPrefix(strings.ToLower(strings.TrimSpace(text)), "use ")
	name = strings.Trim(strings.TrimSpace(name), "\x60.!?")
	if !ok || !strings.ContainsAny(name, "_-") || !queryNamesTool(name, name) {
		return false
	}
	for _, definition := range catalog {
		if definition != nil && strings.EqualFold(definition.Name(), name) {
			return false
		}
	}
	return true
}

// Normal ranking receives complete natural-language requests unchanged. This
// fallback repairs one punctuation-marked word or an unsegmented non-Latin
// run when exactly one current description supports the spelling.
func normalizeToolWindowQuery(query string, catalog []ToolDefinition) string {
	text := strings.ToLower(strings.TrimSpace(query))
	term := strings.TrimFunc(text, unicode.IsPunct)
	if len(term) < 4 || len(term) > 96 || strings.ContainsFunc(term, func(r rune) bool { return !unicode.IsLetter(r) }) {
		return query
	}
	var forms []string
	if term != text {
		forms = append(forms, term)
	}
	if !strings.ContainsFunc(term, func(r rune) bool { return unicode.Is(unicode.Latin, r) }) {
		const phraseWidth = 4
		chars := []rune(term)
		for i := phraseWidth; i <= len(chars); i++ {
			forms = append(forms, string(chars[i-phraseWidth:i]))
		}
	}
	if len(forms) == 0 {
		return query
	}
	var match string
	for _, definition := range catalog {
		if definition == nil || definition.Name() == "tool_search" {
			continue
		}
		summary := definition.Description()
		summary, _, _ = strings.Cut(summary[:min(512, len(summary))], "\n")
		summary = strings.ToLower(summary)
		if strings.Contains(summary, text) {
			return query
		}
		for _, form := range forms {
			if strings.Contains(summary, form) {
				if match != "" {
					return query
				}
				match = definition.Name()
				break
			}
		}
	}
	if match != "" {
		return query + "\n" + match
	}
	return query
}

// isWeakToolFollowUp requires a continuation action and otherwise only accepts
// words that refer back to the existing work. Unfamiliar text keeps its own
// ordinary ranking, including requests with an explicit tool or new action.
func isWeakToolFollowUp(text string) bool {
	if len(text) > 256 || strings.ContainsAny(text, "`_-/") {
		return false
	}
	continues := false
	words := strings.FieldsFuncSeq(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r)
	})
	for word := range words {
		switch word {
		case "continue", "proceed", "resume", "keep", "finish", "complete", "working", "go", "going", "do":
			continues = true
		case "please", "can", "could", "you", "me", "with", "on", "and", "the", "this", "that", "it",
			"same", "current", "task", "goal", "approach", "job", "thread", "next", "report", "back",
			"tell", "what", "found", "thanks", "thank", "still", "read", "following":
		default:
			valid, follows := weakChineseToolFollowUp(word)
			if !valid {
				return false
			}
			continues = continues || follows
		}
	}
	return continues
}

func weakChineseToolFollowUp(word string) (valid, follows bool) {
	for word != "" {
		if rest, ok := strings.CutPrefix(word, "继续"); ok {
			word, follows = rest, true
			continue
		}
		if rest, ok := strings.CutPrefix(word, "接着"); ok {
			word, follows = rest, true
			continue
		}
		var consumed bool
		for _, part := range []string{"完成", "处理", "当前", "这个", "那个", "任务", "目标", "一下", "请", "先", "把", "它", "做", "完"} {
			if rest, ok := strings.CutPrefix(word, part); ok {
				word, consumed = rest, true
				break
			}
		}
		if !consumed {
			return false, false
		}
	}
	return true, follows
}

// TopTools returns the top-K tools ranked by Score against the query.
// When query is empty, returns the first K tools unsorted.
func (t *ToolSearchTool) TopTools(ctx context.Context, query string, k int) ([]ToolDefinition, error) {
	defs, err := t.catalogDefinitions(ctx)
	if err != nil {
		return nil, err
	}
	if len(defs) <= k {
		return defs, nil
	}
	// Score and sort
	type scored struct {
		def   ToolDefinition
		score float64
	}
	scoredItems := make([]scored, len(defs))
	for i, d := range defs {
		scoredItems[i] = scored{def: d, score: t.Score(query, d)}
	}
	sort.Slice(scoredItems, func(i, j int) bool {
		if scoredItems[i].score != scoredItems[j].score {
			return scoredItems[i].score > scoredItems[j].score
		}
		return scoredItems[i].def.Name() < scoredItems[j].def.Name()
	})
	// Return top K
	if k > len(scoredItems) {
		k = len(scoredItems)
	}
	out := make([]ToolDefinition, k)
	for i := 0; i < k; i++ {
		out[i] = scoredItems[i].def
	}
	return out, nil
}

func (t *ToolSearchTool) catalogDefinitions(ctx context.Context) ([]ToolDefinition, error) {
	if catalog, ok := ctx.Value(toolSearchCatalogKey{}).(toolSearchCatalog); ok {
		return catalog.definitions, nil
	}
	return t.reg.List(ctx)
}

// getStringArg returns the string value of Args[key], or "" when absent or not
// a string.
func getStringArg(call ToolCall, key string) string {
	if v, ok := call.Args[key].(string); ok {
		return v
	}
	return ""
}
