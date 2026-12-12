package compaction

import (
	"errors"
	"fmt"

	"github.com/pengjunchen/go-cli/internal/llm"
)

// DurableTruncationMarker describes an omission, never a factual summary. A
// durable truncating projection may carry only this fixed body.
const DurableTruncationMarker = "[Earlier conversation omitted to fit the context budget; no semantic summary was generated.]"

func truncateDurablePrefix(items []TurnItem, groups []itemGroup, maxTokens, tokensBefore int, estimator TokenEstimator, headroom bool) (CompactionResult, error) {
	if tokensBefore <= maxTokens {
		return CompactionResult{Items: items, Strategy: StrategyTruncating}, nil
	}
	runID := currentRunID(items)
	if runID == "" {
		return CompactionResult{Items: items}, fmt.Errorf("%w: truncation requires current run source identity", ErrInvalidRunRequestHistory)
	}
	currentIndex := -1
	for index, item := range items {
		source := item.Runtime.Source
		if source.Kind == llm.SourceRunTranscript && source.RunID == runID && source.TranscriptIndex == 0 {
			currentIndex = index
			break
		}
	}
	if currentIndex < 0 {
		return CompactionResult{Items: items}, fmt.Errorf("%w: truncation requires the original current input", ErrInvalidRunRequestHistory)
	}
	// Price each closed group once, then find the smallest removable prefix.
	// Revalidating and rebuilding every candidate would be quadratic for a
	// large imported history. Only the winning boundary needs a source cursor.
	suffixTokens := make([]int, len(groups)+1)
	for index := len(groups) - 1; index >= 0; index-- {
		group := groups[index]
		suffixTokens[index] = saturatingTokenAdd(suffixTokens[index+1], estimateTokens(items[group.start:group.end], estimator))
	}
	marker := TurnItem{Role: RoleUser, Content: DurableTruncationMarker, IsCompaction: true,
		Runtime: llm.RuntimeMetadata{Source: llm.SourceRef{Kind: llm.SourceRunSummary, RunID: runID}}}
	markerTokens := estimateTokens([]TurnItem{marker}, estimator)
	prefixSystemTokens := 0
	prefixHasSource := false
	prefixAdvances := false
	for groupIndex, group := range groups {
		cut := group.end
		if cut > currentIndex {
			break
		}
		for _, item := range items[group.start:group.end] {
			kind := item.Runtime.Source.Kind
			if kind != llm.SourceNone && kind != llm.SourceEphemeral {
				prefixHasSource = true
				prefixAdvances = kind != llm.SourceRunSummary
			}
		}
		if group.system {
			if items[group.start].Runtime.Source.Kind != llm.SourceEphemeral {
				return CompactionResult{Items: items}, fmt.Errorf("%w: truncation cannot cover source-backed system instructions", ErrRunHistoryNotCompactionEligible)
			}
			prefixSystemTokens = saturatingTokenAdd(prefixSystemTokens, estimateTokens(items[group.start:group.end], estimator))
		}
		if !prefixHasSource || !prefixAdvances || saturatingTokenAdd(saturatingTokenAdd(prefixSystemTokens, markerTokens), suffixTokens[groupIndex+1]) > maxTokens {
			continue
		}
		if err := validateImageGroupCut(items, groups, cut); err != nil {
			if errors.Is(err, ErrImageCompactionBlocked) {
				return truncateRetainingImageExchanges(items, groups, currentIndex, runID, maxTokens, estimator)
			}
			return CompactionResult{Items: items}, err
		}
		old := items[:cut]
		through, _, err := sourceThroughForPrefix(old)
		if err != nil {
			return CompactionResult{Items: items}, err
		}
		kept := make([]TurnItem, 0, len(items)-cut+2)
		for _, item := range old {
			if item.Role == RoleSystem && !item.IsCompaction {
				kept = append(kept, item)
			}
		}
		marker.Runtime.Source.Through = through
		kept = append(kept, marker)
		kept = append(kept, items[cut:]...)
		if estimateTokens(kept, estimator) > maxTokens {
			return CompactionResult{Items: items}, fmt.Errorf("%w: truncation result exceeds its estimated budget", ErrRequiresTruncating)
		}
		return CompactionResult{Items: kept, Strategy: StrategyTruncating, NewProjection: &NewProjection{Summary: DurableTruncationMarker, Through: through}}, nil
	}

	return truncateWithRetainedInput(items, groups, currentIndex, runID, maxTokens, estimator, suffixTokens, markerTokens, headroom)
}

func truncateWithRetainedInput(items []TurnItem, groups []itemGroup, currentIndex int, runID string, maxTokens int, estimator TokenEstimator, suffixTokens []int, markerTokens int, headroom bool) (CompactionResult, error) {
	anchor := items[currentIndex]
	if anchor.Role != RoleUser || anchor.IsCompaction || anchor.Runtime.Source.Kind != llm.SourceRunTranscript || anchor.Runtime.Source.TranscriptIndex != 0 {
		return CompactionResult{Items: items}, fmt.Errorf("%w: truncation requires the original user input", ErrInvalidRunRequestHistory)
	}
	anchorTokens := estimateTokens(items[currentIndex:currentIndex+1], estimator)
	softBudget, softCutLimit := maxTokens, len(items)
	if headroom {
		softBudget, softCutLimit = durableGrowthTarget(items, groups, suffixTokens, currentIndex, maxTokens, saturatingTokenAdd(anchorTokens, markerTokens))
	}
	var systemTokens, selectedCut int
	var selectedThrough llm.SourceThrough
	var previous llm.SourceThrough
	for _, item := range items {
		if item.Runtime.Source.Kind == llm.SourceRunSummary {
			previous = item.Runtime.Source.Through
		}
	}
	for groupIndex, group := range groups {
		if group.system {
			if items[group.start].Runtime.Source.Kind != llm.SourceEphemeral {
				return CompactionResult{Items: items}, fmt.Errorf("%w: truncation cannot cover source-backed system instructions", ErrRunHistoryNotCompactionEligible)
			}
			systemTokens = saturatingTokenAdd(systemTokens, estimateTokens(items[group.start:group.end], estimator))
		}
		cut := group.end
		retainedTokens := saturatingTokenAdd(saturatingTokenAdd(saturatingTokenAdd(systemTokens, anchorTokens), markerTokens), suffixTokens[groupIndex+1])
		if selectedCut != 0 && cut > softCutLimit {
			break
		}
		if cut <= currentIndex+1 || retainedTokens > maxTokens || (selectedCut != 0 && retainedTokens > softBudget) {
			continue
		}
		if err := validateImageGroupCut(items, groups, cut); err != nil {
			if errors.Is(err, ErrImageCompactionBlocked) {
				return truncateRetainingImageExchanges(items, groups, currentIndex, runID, maxTokens, estimator)
			}
			return CompactionResult{Items: items}, err
		}
		through, _, err := sourceThroughForPrefix(items[:cut])
		if err != nil {
			return CompactionResult{Items: items}, err
		}
		if through.TranscriptCount < 2 || through.PriorHistoryCount < previous.PriorHistoryCount || through.TranscriptCount < previous.TranscriptCount || through == previous {
			continue
		}
		selectedCut, selectedThrough = cut, through
		if retainedTokens <= softBudget || cut >= softCutLimit {
			break
		}
	}
	if selectedCut != 0 {
		kept := make([]TurnItem, 0, len(items)-selectedCut+3)
		for _, item := range items[:selectedCut] {
			if item.Runtime.Source.Kind == llm.SourceEphemeral {
				if item.Role != RoleSystem || item.IsCompaction {
					return CompactionResult{Items: items}, fmt.Errorf("%w: truncation cannot omit ephemeral non-system input", ErrRunHistoryNotCompactionEligible)
				}
				kept = append(kept, item)
			}
		}
		kept = append(kept, anchor, TurnItem{
			Role: RoleUser, Content: DurableTruncationMarker, IsCompaction: true,
			Runtime: llm.RuntimeMetadata{CompactionMarker: true, Source: llm.SourceRef{
				Kind: llm.SourceRunSummary, RunID: runID, Through: selectedThrough, RetainCurrentInput: true,
			}},
		})
		kept = append(kept, items[selectedCut:]...)
		if err := ValidateRunRequestIntegrity(kept); err != nil {
			return CompactionResult{Items: items}, err
		}
		if estimateTokens(kept, estimator) > maxTokens {
			return CompactionResult{Items: items}, fmt.Errorf("%w: anchored truncation exceeds its estimated budget", ErrRequiresTruncating)
		}
		return CompactionResult{Items: kept, Strategy: StrategyTruncating, NewProjection: &NewProjection{
			Summary: DurableTruncationMarker, Through: selectedThrough, RetainCurrentInput: true,
		}}, nil
	}
	for _, group := range groups {
		for _, item := range items[group.start:group.end] {
			if itemHasImage(item) && group.start != currentIndex {
				return truncateRetainingImageExchanges(items, groups, currentIndex, runID, maxTokens, estimator)
			}
		}
	}
	return CompactionResult{Items: items}, fmt.Errorf("%w: truncation cannot fit the omission marker, mandatory systems and protected current input within budget", ErrRequiresTruncating)
}

// durableGrowthTarget uses the three newest completed exchanges to estimate the
// next growth interval. A modest reserve must still leave the latest user
// input and those exchanges untouched. Rich content keeps the existing plan.
func durableGrowthTarget(items []TurnItem, groups []itemGroup, suffixTokens []int, currentIndex, hardBudget, minimumTokens int) (int, int) {
	const sampleGroups = 3
	const minimumGroups = 2 * sampleGroups
	if len(groups) < minimumGroups+2 || suffixTokens[0] == maxTokenEstimate {
		return hardBudget, len(items)
	}
	protected, latestUser, exchanges, recentTokens := len(groups), len(groups), 0, 0
	runID := items[currentIndex].Runtime.Source.RunID
	for index := len(groups) - 1; index >= 0; index-- {
		group := groups[index]
		for _, item := range items[group.start:group.end] {
			if item.Runtime.Source.Kind == llm.SourceEphemeral && !group.system {
				return hardBudget, len(items)
			}
			for _, block := range item.ContentBlocks {
				if block.Type != "text" {
					return hardBudget, len(items)
				}
			}
		}
		groupTokens := suffixTokens[index] - suffixTokens[index+1]
		if group.system {
			minimumTokens = saturatingTokenAdd(minimumTokens, groupTokens)
		}
		first := items[group.start]
		source := first.Runtime.Source
		if group.start <= currentIndex || source.Kind != llm.SourceRunTranscript || source.RunID != runID {
			continue
		}
		if first.Role == RoleUser && latestUser == len(groups) {
			latestUser = index
		}
		if first.Role == RoleAssistant && len(first.ToolCalls) > 0 {
			exchanges++
			if exchanges <= sampleGroups {
				protected = index
				recentTokens = saturatingTokenAdd(recentTokens, groupTokens)
			}
		}
	}
	if exchanges < minimumGroups || recentTokens <= 0 || minimumTokens >= hardBudget {
		return hardBudget, len(items)
	}
	protected = min(protected, latestUser)
	reserve := min(recentTokens, hardBudget/8, (hardBudget-minimumTokens)/4)
	if reserve < max(1, recentTokens/sampleGroups) || saturatingTokenAdd(minimumTokens, suffixTokens[protected]) > hardBudget-reserve {
		return hardBudget, len(items)
	}
	return hardBudget - reserve, groups[protected].start
}
