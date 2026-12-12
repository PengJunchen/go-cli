package tools

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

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

func recordToolSearchResults(ctx context.Context, callID string, registry ToolRegistry, query string, matchedNames []string) {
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
		results = append(results, searchResult{Name: def.Name(), Description: def.Description()})
	}

	// Deterministic ordering: sort by name, then by description.
	sort.Slice(results, func(i, j int) bool {
		if results[i].Name != results[j].Name {
			return results[i].Name < results[j].Name
		}
		return results[i].Description < results[j].Description
	})

	var sb strings.Builder
	for _, r := range results {
		sb.WriteString(r.Name)
		sb.WriteString("\t")
		sb.WriteString(r.Description)
		sb.WriteString("\n")
	}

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
	matchedNames := make([]string, len(results))
	for index, result := range results {
		matchedNames[index] = result.Name
	}
	recordToolSearchResults(ctx, call.ID, t.reg, query, matchedNames)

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
func ToolSearchWindowQuery(ctx context.Context, ranker TopToolsProvider, pinned, prior []string, anchor, current string) string {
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
	names := make(map[string]bool, len(catalog.definitions))
	for _, definition := range catalog.definitions {
		if definition != nil {
			name := definition.Name()
			// An isolated name or code span is explicit. In prose, avoid giving
			// fixed coding tools such as read a second meaning as ordinary verbs.
			names[strings.ToLower(name)] = !slices.Contains(pinned, name) && !IsPreparedStockToolDefinition(definition, name)
		}
	}
	var topics *toolTopicIndex
	seenQueries := make(map[string]bool)
	for i := len(prior); i >= 0; i-- {
		query := current
		if i < len(prior) {
			query = prior[i]
		}
		if len(query) > MaxToolWindowInputBytes {
			return current
		}
		if seenQueries[query] {
			continue
		}
		seenQueries[query] = true
		lower := strings.ToLower(strings.TrimSpace(query))
		for identifier := range toolQueryIdentifiers(lower) {
			plain, exists := names[identifier]
			if exists && (plain || identifier == lower || strings.ContainsAny(identifier, "_-") || strings.Contains(lower, "`"+identifier+"`")) {
				return query
			}
		}
		words := toolTopicTerms(lower)
		if len(words) == 0 {
			continue
		}
		if topics == nil {
			topics = indexToolTopics(catalog.definitions)
		}
		if selected, strong := topics.match(words); strong {
			if selected >= 0 {
				// Give the ordinary ranker the supported tool's exact name. The
				// hint is local to ranking and is never added to a user message.
				return query + "\n" + catalog.definitions[selected].Name()
			}
			return query
		}
	}
	if anchor != "" {
		return anchor
	}
	return current
}

const (
	// MaxToolWindowInputBytes limits analysis of one input for window reuse.
	// Oversized current requests still go through ordinary tool ranking.
	MaxToolWindowInputBytes      = 32 * 1024
	maxToolTopicDescriptionBytes = 512
	maxSpecificToolTopicMatches  = 4
)

func toolTopicWords(text string) []string {
	return strings.FieldsFunc(text, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) })
}

// toolTopicTerms provides overlapping trigrams for non-Latin text so a short
// phrase can match inside a longer word run without a language dictionary.
func toolTopicTerms(text string) []string {
	words := toolTopicWords(text)
	for _, word := range words {
		if utf8.RuneCountInString(word) == len(word) {
			continue
		}
		runes := []rune(word)
		for end := 3; end <= len(runes); end++ {
			part := runes[end-3 : end]
			if unicode.Is(unicode.Latin, part[0]) || unicode.Is(unicode.Latin, part[1]) || unicode.Is(unicode.Latin, part[2]) {
				continue
			}
			words = append(words, string(part))
		}
	}
	return words
}

type toolTopicIndex struct {
	names     map[string][]int
	summaries map[string][]int
	text      []string
}

func indexToolTopics(definitions []ToolDefinition) *toolTopicIndex {
	index := &toolTopicIndex{names: make(map[string][]int), summaries: make(map[string][]int), text: make([]string, len(definitions))}
	for i, definition := range definitions {
		if definition == nil || definition.Name() == "tool_search" {
			continue
		}
		indexToolTopicParts(index.names, toolTopicWords(strings.ToLower(definition.Name())), i)
		description := definition.Description()
		description = description[:min(len(description), maxToolTopicDescriptionBytes)]
		// Keep the signal in short tool summaries. Long argument examples
		// or usage notes carry common vocabulary unrelated to tool choice.
		description, _, _ = strings.Cut(description, "\n")
		description, _, _ = strings.Cut(description, "Args:")
		index.text[i] = strings.ToLower(description)
		indexToolTopicParts(index.summaries, toolTopicTerms(index.text[i]), i)
	}
	return index
}

func indexToolTopicParts(index map[string][]int, words []string, tool int) {
	for _, word := range words {
		postings := index[word]
		if len(word) >= 4 && len(postings) <= maxSpecificToolTopicMatches && (len(postings) == 0 || postings[len(postings)-1] != tool) {
			index[word] = append(postings, tool)
		}
	}
}

// named matches whole tool-name components or a shorter component at the
// beginning of a query word. The length cap bounds prefix probes for long words.
func (topics *toolTopicIndex) named(word string) []int {
	for size := len(word); size >= 4 && size <= 32; size-- {
		if postings := topics.names[word[:size]]; len(postings) > 0 {
			if len(postings) <= maxSpecificToolTopicMatches {
				return postings
			}
			break
		}
	}
	return nil
}

type toolTopicEvidence struct {
	nameParts int
	summary   int
	nameWord  string
	specific  bool
}

func (topics *toolTopicIndex) match(words []string) (int, bool) {
	seen := make(map[string]bool)
	matched := make(map[int]toolTopicEvidence)
	for _, word := range words {
		if seen[word] || len(word) < 4 {
			continue
		}
		seen[word] = true
		for _, tool := range topics.named(word) {
			evidence := matched[tool]
			evidence.nameParts++
			evidence.nameWord = word
			matched[tool] = evidence
		}
		postings := topics.summaries[word]
		if len(postings) <= maxSpecificToolTopicMatches {
			for _, tool := range postings {
				evidence := matched[tool]
				evidence.summary++
				evidence.specific = evidence.specific || (len(postings) == 1 && utf8.RuneCountInString(word) >= 8)
				matched[tool] = evidence
			}
		}
	}
	best, bestScore := -1, 0
	for tool, evidence := range matched {
		if evidence.nameParts == 1 && evidence.summary < 2 {
			// A common verb can corroborate a single grounded name part. It
			// cannot independently mark a domain or propose another tool.
			for _, word := range toolTopicWords(topics.text[tool]) {
				if len(word) >= 4 && word != evidence.nameWord && seen[word] {
					evidence.summary = 2
					break
				}
			}
		}
		if evidence.nameParts < 2 && evidence.summary < 2 && !evidence.specific {
			continue
		}
		score := 3*evidence.nameParts + evidence.summary
		switch {
		case score > bestScore:
			best, bestScore = tool, score
		case score == bestScore:
			best = -1
		}
	}
	return best, bestScore > 0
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
