package core

import (
	"context"
	"crypto/sha256"
	"encoding/base32"
	"encoding/binary"
	"encoding/json"
	"io"
	"reflect"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/pengjunchen/go-cli/internal/compaction"
	"github.com/pengjunchen/go-cli/internal/llm"
	"github.com/pengjunchen/go-cli/internal/tools"
)

const (
	historyDuplicateMinBytes = 512
	historyLargeMinBytes     = 4 << 10
	historyPreviewBytes      = 192
	historyRecentExchanges   = 3
	historyReferenceMaxCount = 4096
	historyReferenceMaxBytes = 16 << 20
)

type historyResultID struct{ tool, callID string }

type historyResultKey struct {
	historyResultID
	text string
}

type historyResultMarker struct {
	Kind         string `json:"kind"`
	Reference    string `json:"reference"`
	Bytes        int    `json:"bytes"`
	SameAsCallID string `json:"same_as_call_id,omitempty"`
	Head         string `json:"head,omitempty"`
	Tail         string `json:"tail,omitempty"`
}

type historyResultPatch struct {
	key       historyResultKey
	reference string
	content   string
	sameAs    string
}

type historyResultView struct {
	messages []llm.Message
	seen     []historyResultID
	patches  []historyResultPatch
}

// History presented to the model is a projection of canonical records. The
// original receipt strings are retained only for published references and
// bounded by both count and bytes, independently of the canonical transcript.
type historyResultProjection struct {
	mu         sync.RWMutex
	seen       map[historyResultID]struct{}
	patches    map[historyResultID]historyResultPatch
	references map[string]historyResultKey
	bytes      int
	scope      string
	lastCache  historyCacheObservation
}

type historyCacheObservation struct {
	valid     bool
	identity  llm.AttemptIdentity
	cacheRead int
	tools     []llm.ToolDefinition
}

func newHistoryResultProjection() *historyResultProjection {
	return &historyResultProjection{
		seen: make(map[historyResultID]struct{}), patches: make(map[historyResultID]historyResultPatch),
		references: make(map[string]historyResultKey),
	}
}

type historyResultAllows func(context.Context, string) bool

type historyResultRequestKey struct{}

type historyResultRequest struct {
	state       *historyResultProjection
	allowed     historyResultAllows
	pendingPlan *llm.PreparedRequestPlan
	pendingView historyResultView
}

func (request *historyResultRequest) stage(plan *llm.PreparedRequestPlan, view historyResultView) {
	request.pendingPlan, request.pendingView = plan, view
}

func (request *historyResultRequest) acceptPrepared(plan *llm.PreparedRequestPlan) {
	if request.pendingPlan == plan {
		request.state.accept(request.pendingView)
		request.pendingPlan, request.pendingView = nil, historyResultView{}
	}
}

func historyResultRequestFrom(ctx context.Context) *historyResultRequest {
	request, _ := ctx.Value(historyResultRequestKey{}).(*historyResultRequest)
	return request
}

func withHistoryResultRequest(ctx context.Context, request *historyResultRequest) context.Context {
	ctx = context.WithValue(ctx, historyResultRequestKey{}, request)
	if request == nil {
		return tools.WithHistoryResultLookup(ctx, nil)
	}
	return tools.WithHistoryResultLookup(ctx, func(callCtx context.Context, reference string) (string, bool) {
		return request.state.lookup(callCtx, reference, request.allowed)
	})
}

func historyResultRequestForCatalog(state *historyResultProjection, registry tools.ToolRegistry, version int, defs []tools.ToolDefinition) *historyResultRequest {
	var historyDef tools.ToolDefinition
	for _, def := range defs {
		if def.Name() == tools.HistoryResultToolName {
			historyDef = def
			break
		}
	}
	if !tools.IsHistoryResultTool(historyDef) {
		return nil
	}
	indices := make(map[string]struct{}, len(defs))
	for _, def := range defs {
		indices[def.Name()] = struct{}{}
	}
	return &historyResultRequest{
		state: state,
		allowed: func(ctx context.Context, name string) bool {
			if _, visible := indices[name]; !visible || ctx.Err() != nil || CheckRunGeneration(ctx) != nil {
				return false
			}
			if versioned, ok := registry.(interface{ Version() int }); ok && versioned.Version() != version {
				return false
			}
			return tools.HistoryResultSourceAllowed(historyDef, name)
		},
	}
}

func (state *historyResultProjection) observeCache(plan *llm.PreparedRequestPlan, usage *llm.Usage) {
	state.mu.Lock()
	defer state.mu.Unlock()
	state.lastCache = historyCacheObservation{}
	if plan == nil || usage == nil || !usage.CacheReadInputTokensReported || usage.InputTokens <= 0 ||
		usage.CacheReadInputTokens < 0 || usage.CacheReadInputTokens > usage.InputTokens {
		return
	}
	state.lastCache = historyCacheObservation{
		valid: true, identity: plan.Proposal().Candidate.Identity(),
		cacheRead: usage.CacheReadInputTokens, tools: plan.Options().Tools,
	}
}

func (state *historyResultProjection) forecastBudget(plan *llm.PreparedRequestPlan, messages []llm.Message, estimator compaction.TokenEstimator, target int) int {
	state.mu.RLock()
	cache := state.lastCache
	state.mu.RUnlock()
	if !cache.valid || cache.cacheRead != 0 || cache.identity != plan.Proposal().Candidate.Identity() ||
		!reflect.DeepEqual(cache.tools, plan.Options().Tools) {
		return target
	}
	return target - historyResultGrowthReserve(messages, estimator, target)
}

func historyResultGrowthReserve(messages []llm.Message, estimator compaction.TokenEstimator, budget int) int {
	total, exchanges := 0, 0
	for i := len(messages) - 1; i >= 0 && exchanges < historyRecentExchanges; i-- {
		message := messages[i]
		if message.Role == llm.RoleUser && !message.Runtime.CompactionMarker {
			break
		}
		if message.Role != llm.RoleAssistant || len(message.ToolCalls) == 0 {
			continue
		}
		end := i + 1 + len(message.ToolCalls)
		if end > len(messages) || historyResultRichExchange(messages[i:end]) {
			return 0
		}
		tokens, _, err := estimateProviderMessages(messages[i:end], estimator, 0)
		if err != nil {
			return 0
		}
		var ok bool
		total, ok = checkedTokenAdd(total, tokens)
		if !ok {
			return 0
		}
		exchanges++
	}
	if exchanges < historyRecentExchanges {
		return 0
	}
	return min(budget/8, total)
}

func prepareLegacyHistoryResultRequest(ctx context.Context, request *historyResultRequest, messages []llm.Message, currentIndex int,
	consumer *runCommitConsumer, midTurn *compaction.MidTurnCompact, compactor compaction.Compactor, estimator compaction.TokenEstimator, budget, mediaReserve int, control *llm.Message,
) (historyResultView, []llm.Message, int, error) {
	presentation := projectIncrementalFileReads(ctx, messages)
	view := historyResultView{messages: presentation}
	if estimator == nil || budget <= 0 {
		return view, messages, currentIndex, nil
	}
	if control != nil {
		var err error
		base := preparedRequestBase{recoveryControl: control, multimodalTokensPerItemReserve: mediaReserve}
		budget, err = base.compactionMessageBudget(budget, estimator)
		if err != nil {
			return view, messages, currentIndex, err
		}
	}
	text, media, err := estimateProviderMessages(presentation, estimator, mediaReserve)
	if err != nil {
		return view, messages, currentIndex, err
	}
	tokens, known, err := accountedMessageEstimate(text, media)
	if err != nil {
		return view, messages, currentIndex, err
	}
	if known {
		need := max(0, tokens-budget)
		view = request.state.project(ctx, presentation, request.allowed, need > 0, need, estimator)
		if len(presentation) != 0 && &view.messages[0] != &presentation[0] {
			projectedText, _, err := estimateProviderMessages(view.messages, estimator, mediaReserve)
			if err != nil {
				return view, messages, currentIndex, err
			}
			tokens -= text - projectedText
		}
		if tokens <= budget {
			return view, messages, currentIndex, nil
		}
	}
	var compacted []llm.Message
	compactedIndex := currentIndex
	if consumer != nil {
		compacted, compactedIndex, err = preflightDurableRequest(ctx, messages, consumer, compactor, estimator, budget, currentIndex)
	} else if midTurn != nil && compactor != nil {
		compacted, compactedIndex, _, err = preflightNonDurableRequest(ctx, messages, currentIndex, midTurn, compactor, estimator, budget)
	}
	if err != nil {
		return historyResultView{}, messages, currentIndex, err
	}
	if compacted != nil {
		messages, currentIndex = compacted, compactedIndex
	}
	return request.state.project(ctx, projectIncrementalFileReads(ctx, messages), request.allowed, false, 0, estimator), messages, currentIndex, nil
}

func (state *historyResultProjection) lookup(ctx context.Context, reference string, allowed historyResultAllows) (string, bool) {
	state.mu.RLock()
	key, found := state.references[reference]
	state.mu.RUnlock()
	if !found || !allowed(ctx, key.tool) {
		return "", false
	}
	return key.text, true
}

func (state *historyResultProjection) accept(view historyResultView) {
	state.mu.Lock()
	defer state.mu.Unlock()
	clear(state.seen)
	for _, key := range view.seen {
		if len(state.seen) < historyReferenceMaxCount {
			state.seen[key] = struct{}{}
		}
	}
	for _, patch := range view.patches {
		if _, exists := state.references[patch.reference]; exists ||
			len(state.references) >= historyReferenceMaxCount || len(patch.key.text) > historyReferenceMaxBytes-state.bytes {
			continue
		}
		state.patches[patch.key.historyResultID] = patch
		state.references[patch.reference] = patch.key
		state.bytes += len(patch.key.text)
	}
}

type historyResultCandidate struct {
	index int
	key   historyResultKey
}

func historyResultReference(scope string, key historyResultKey) string {
	hash := sha256.New()
	var size [8]byte
	for _, value := range []string{scope, key.tool, key.callID, key.text} {
		binary.BigEndian.PutUint64(size[:], uint64(len(value)))
		_, _ = hash.Write(size[:])
		_, _ = io.WriteString(hash, value)
	}
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(hash.Sum(nil)[:16])
}

func (state *historyResultProjection) project(ctx context.Context, messages []llm.Message, allowed historyResultAllows, pressure bool, savingsNeeded int, estimator compaction.TokenEstimator) historyResultView {
	view := historyResultView{messages: messages}
	if len(messages) == 0 || estimator == nil || allowed == nil || ctx.Err() != nil {
		return view
	}
	receiptCounts := make(map[string]int)
	var exchanges int
	for _, message := range messages {
		switch message.Role {
		case llm.RoleAssistant:
			if len(message.ToolCalls) != 0 {
				exchanges++
			}
		case llm.RoleTool:
			receiptCounts[message.ToolCallID]++
		}
	}
	expiredBefore := max(0, exchanges-historyRecentExchanges)
	state.mu.RLock()
	defer state.mu.RUnlock()
	type resultContent struct{ tool, text string }
	firstSource := make(map[resultContent]historyResultCandidate)
	originals := make(map[string]historyResultCandidate)
	required := make(map[int]bool)
	access := make(map[string]bool)
	var candidates []historyResultCandidate
	var projected bool
	apply := func(index int, content string) {
		if !projected {
			view.messages = append([]llm.Message(nil), messages...)
			projected = true
		}
		view.messages[index].Content = content
	}
	bytesRetained := state.bytes
	stage := func(candidate historyResultCandidate, marker historyResultMarker) bool {
		key := candidate.key
		if required[candidate.index] || (projected && view.messages[candidate.index].Content != key.text) ||
			len(state.references)+len(view.patches) >= historyReferenceMaxCount || len(key.text) > historyReferenceMaxBytes-bytesRetained ||
			!utf8.ValidString(key.text) {
			return false
		}
		marker.Reference = historyResultReference(state.scope, key)
		if _, retained := state.references[marker.Reference]; retained {
			return false
		}
		marker.Bytes = len(key.text)
		body, err := json.Marshal(marker)
		if err != nil {
			return false
		}
		before, beforeErr := estimator.Estimate(key.text)
		text := string(body)
		after, afterErr := estimator.Estimate(text)
		if beforeErr != nil || afterErr != nil || after < 0 || before <= after {
			return false
		}
		apply(candidate.index, text)
		view.patches = append(view.patches, historyResultPatch{key: key, reference: marker.Reference, content: text, sameAs: marker.SameAsCallID})
		bytesRetained += len(key.text)
		savingsNeeded = max(0, savingsNeeded-(before-after))
		return true
	}
	group := 0
	err := compaction.VisitProviderToolGroups(messages, func(start, end int) {
		expired := group < expiredBefore
		group++
		if historyResultRichExchange(messages[start:end]) {
			return
		}
		for index := start + 1; index < end; index++ {
			message := messages[index]
			name := message.Name
			if name == "" {
				for _, call := range messages[start].ToolCalls {
					if call.ID == message.ToolCallID {
						name = call.Name
						break
					}
				}
			}
			if message.Runtime.ReceiptOutcome != ReceiptOutcomeSuccess || message.Runtime.FileContextProtected || historyResultPreservesOutput(name) ||
				receiptCounts[message.ToolCallID] != 1 || len(message.Content) < historyDuplicateMinBytes {
				continue
			}
			if _, checked := access[name]; !checked {
				access[name] = allowed(ctx, name)
			}
			if !access[name] {
				continue
			}
			id := historyResultID{tool: name, callID: message.ToolCallID}
			key := historyResultKey{historyResultID: id, text: message.Content}
			content := resultContent{tool: name, text: message.Content}
			canTrack := len(view.seen) < historyReferenceMaxCount
			if canTrack {
				view.seen = append(view.seen, id)
			}
			patch, cached := state.patches[id]
			anchor, anchored := originals[patch.sameAs]
			if cached && patch.key == key && (patch.sameAs == "" || anchored && anchor.key.tool == name && anchor.key.text == key.text) {
				if anchored {
					required[anchor.index] = true
				}
				apply(index, patch.content)
				if savingsNeeded > 0 {
					before, beforeErr := estimator.Estimate(key.text)
					after, afterErr := estimator.Estimate(patch.content)
					if beforeErr == nil && afterErr == nil && after >= 0 && before > after {
						savingsNeeded = max(0, savingsNeeded-(before-after))
					}
				}
				continue
			}
			candidate := historyResultCandidate{index: index, key: key}
			first, duplicate := firstSource[content]
			if _, wasSent := state.seen[id]; !wasSent && canTrack && duplicate &&
				stage(candidate, historyResultMarker{Kind: "duplicate_tool_result", SameAsCallID: first.key.callID}) {
				required[first.index] = true
				continue
			}
			originals[key.callID] = candidate
			if !duplicate {
				firstSource[content] = candidate
			}
			if pressure && expired && len(key.text) >= historyLargeMinBytes {
				candidates = append(candidates, candidate)
			}
		}
	})
	if err != nil {
		return historyResultView{messages: messages}
	}
	// Start near the suffix so the maximum earlier prefix remains byte-stable.
	// Apply only as much reduction as required by this admission/forecast.
	for i := len(candidates) - 1; i >= 0 && savingsNeeded > 0; i-- {
		candidate := candidates[i]
		head, tail := historyResultPreviews(candidate.key.text)
		stage(candidate, historyResultMarker{Kind: "older_tool_result", Head: head, Tail: tail})
	}
	return view
}

func historyResultPreservesOutput(name string) bool {
	switch name {
	case tools.HistoryResultToolName, tools.ProcessSessionToolName, "dispatch_subagent", "ask_user", "tool_search", "mcp_discover":
		return true
	default:
		return false
	}
}

func historyResultRichExchange(messages []llm.Message) bool {
	for _, message := range messages {
		if message.ContentBlocks != nil {
			return true
		}
	}
	return false
}

func historyResultPreviews(text string) (string, string) {
	head := historyPreviewBytes
	for !utf8.RuneStart(text[head]) {
		head--
	}
	tail := len(text) - historyPreviewBytes
	for !utf8.RuneStart(text[tail]) {
		tail++
	}
	return strings.TrimSpace(text[:head]), strings.TrimSpace(text[tail:])
}
