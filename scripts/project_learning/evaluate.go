package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
)

const (
	baselinePolicy    = "baseline"
	stablePolicy      = "stable-tool-prefix"
	historyPolicy     = "history-result-projection"
	incrementalPolicy = "incremental-file-context"
	minFamilies       = 3
)

var safeID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)

type report struct {
	Binding     trialBinding `json:"binding"`
	Decision    string       `json:"decision"`
	Candidate   string       `json:"frozen_candidate,omitempty"`
	Development cohort       `json:"development"`
	Suggestions []suggestion `json:"suggestions,omitempty"`
	Holdout     *comparison  `json:"holdout,omitempty"`
	CostCeiling int64        `json:"canary_uncached_token_ceiling,omitempty"`
}

type cohort struct {
	Tasks               int            `json:"tasks"`
	VerificationFailed  int            `json:"verification_failed"`
	VerificationUnknown int            `json:"verification_unknown"`
	Incomplete          int            `json:"incomplete"`
	MeasuredTasks       int            `json:"measured_tasks"`
	ObservedUncached    int64          `json:"observed_uncached_input_tokens"`
	ToolErrors          int            `json:"tool_errors"`
	ToolCalls           map[string]int `json:"tool_calls"`
	LargeResults        int            `json:"large_results"`
	DuplicateResults    int            `json:"duplicate_results"`
	RejectedResponses   int            `json:"rejected_responses"`
	RepeatedFiles       int            `json:"repeated_file_reads"`
	MultiToolTasks      int            `json:"multi_tool_tasks"`
}

type suggestion struct {
	Area     string `json:"area"`
	Signal   int    `json:"signal_count"`
	Guidance string `json:"guidance"`
}

type comparison struct {
	Decision          string `json:"decision"`
	Reason            string `json:"reason,omitempty"`
	Pairs             int    `json:"pairs"`
	Families          int    `json:"families"`
	UnverifiedPairs   int    `json:"unverified_pairs"`
	UsageUnknownPairs int    `json:"usage_unknown_pairs"`
	Regressions       int    `json:"regressions"`
	BaselineUncached  int64  `json:"baseline_uncached_input_tokens"`
	CandidateUncached int64  `json:"candidate_uncached_input_tokens"`
	CostCeiling       int64  `json:"canary_uncached_token_ceiling,omitempty"`
	ToolErrorCeiling  int    `json:"canary_tool_error_ceiling,omitempty"`
	RejectionCeiling  int    `json:"canary_rejected_response_ceiling,omitempty"`
}

func validSHA(value string) bool {
	_, err := hex.DecodeString(value)
	return len(value) == 64 && err == nil && value == strings.ToLower(value)
}

func validCase(c experimentCase) bool {
	return safeID.MatchString(c.Task) && safeID.MatchString(c.Family) && validSHA(c.Workload) && validSHA(c.Prompt)
}

func supported(variant string) bool {
	return variant == stablePolicy || variant == historyPolicy || variant == incrementalPolicy
}

func validateObservation(row observation) error {
	if row.Version != schemaVersion || !safeID.MatchString(row.Project) || !validCase(row.Case) ||
		!validSHA(row.Binding.Root) || !validSHA(row.Binding.Setup) || !validSHA(row.Binding.Binary) ||
		(row.Variant != baselinePolicy && !supported(row.Variant)) {
		return errors.New("invalid observation identity, binding, or variant")
	}
	m := row.Metrics
	if m.Verification != "passed" && m.Verification != "failed" && m.Verification != "unknown" {
		return errors.New("invalid verification status")
	}
	if !validSHA(m.CaptureSHA) || m.Responses < 0 || m.Responses > maxObservedEvents || m.CacheKnownResponses < 0 ||
		m.CacheKnownResponses > m.Responses || m.RejectedResponses < 0 || m.RejectedResponses > m.Responses || m.ToolResults < 0 || m.ToolResults > maxObservedEvents ||
		m.ToolErrors < 0 || m.ToolErrors > m.ToolResults || m.LargeResults < 0 || m.LargeResults > m.ToolResults ||
		m.DuplicateResults < 0 || m.DuplicateResults > m.ToolResults || m.RepeatedFiles < 0 || m.RepeatedFiles > m.Tools["read"] ||
		(m.Completed && m.Responses == 0) || (!m.Completed && m.Verification != "unknown") ||
		(m.Uncached != nil && (!m.Completed || m.CacheKnownResponses != m.Responses || *m.Uncached < 0 || *m.Uncached > maxMeasuredTokens)) {
		return errors.New("inconsistent trace counters or usage coverage")
	}
	for tool, count := range m.Tools {
		if (tool != "other" && !knownTool(tool)) || count < 1 || count > maxObservedEvents {
			return errors.New("non-allowlisted tool or invalid count")
		}
	}
	return nil
}

func readEvidence(input io.Reader, project, rootSHA string) ([]observation, string, error) {
	var rows []observation
	err := scanLines(input, maxEvidenceBytes, maxEventBytes, maxEvidenceRows, func(line []byte) error {
		var row observation
		dec := json.NewDecoder(bytes.NewReader(line))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&row); err != nil {
			return errors.New("invalid sanitized observation")
		}
		if dec.Decode(new(any)) != io.EOF {
			return errors.New("trailing observation data")
		}
		if err := validateObservation(row); err != nil {
			return err
		}
		if row.Project != project || row.Binding.Root != rootSHA {
			return errors.New("observation belongs to a different project or canonical root")
		}
		rows = append(rows, row)
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	slices.SortFunc(rows, func(a, b observation) int {
		if a.Case.Task != b.Case.Task {
			return strings.Compare(a.Case.Task, b.Case.Task)
		}
		return strings.Compare(a.Variant, b.Variant)
	})
	raw, err := json.Marshal(rows)
	if err != nil {
		return nil, "", fmt.Errorf("encode evidence: %w", err)
	}
	return rows, digest(raw), nil
}

func caseKeys(c experimentCase) []string {
	return []string{digest([]byte("task:" + c.Task)), digest([]byte("family:" + c.Family)),
		digest([]byte("workload:" + c.Workload)), digest([]byte("prompt:" + c.Prompt))}
}

func captureKey(sha string) string { return digest([]byte("capture:" + sha)) }

// A case ID and workload may repeat only for the two arms of the same pair.
// Families can include multiple cases inside a split but never cross splits
// or enter another round of the campaign.
func splitFingerprints(dev, holdout []observation, prior map[string]bool) (map[string]bool, error) {
	added := make(map[string]bool)
	for _, rows := range [][]observation{dev, holdout} {
		tasks := make(map[string]experimentCase)
		workloads, prompts := make(map[string]string), make(map[string]string)
		split := make(map[string]bool)
		for _, row := range rows {
			c := row.Case
			if old, exists := tasks[c.Task]; exists && old != c {
				return nil, errors.New("task identity changes between arms")
			}
			if old, exists := workloads[c.Workload]; exists && old != c.Task {
				return nil, errors.New("workload aliases more than one task")
			}
			if old, exists := prompts[c.Prompt]; exists && old != c.Task {
				return nil, errors.New("same prompt is labeled as multiple tasks")
			}
			tasks[c.Task], workloads[c.Workload], prompts[c.Prompt] = c, c.Task, c.Task
			capture := captureKey(row.Metrics.CaptureSHA)
			if split[capture] {
				return nil, errors.New("the same trace was used for multiple observations")
			}
			for _, key := range append(caseKeys(c), capture) {
				if prior[key] || added[key] {
					return nil, errors.New("task, family, or workload reused across splits or rounds")
				}
				split[key] = true
			}
		}
		addKeys(added, split)
	}
	return added, nil
}

func addKeys(to, from map[string]bool) {
	for key := range from {
		to[key] = true
	}
}

func developmentReport(rows []observation) report {
	total := cohort{Tasks: len(rows), ToolCalls: make(map[string]int)}
	for _, row := range rows {
		m := row.Metrics
		if !m.Completed {
			total.Incomplete++
		}
		switch m.Verification {
		case "failed":
			total.VerificationFailed++
		case "unknown":
			total.VerificationUnknown++
		}
		if m.Uncached != nil {
			total.MeasuredTasks++
			total.ObservedUncached += *m.Uncached
		}
		total.ToolErrors += m.ToolErrors
		total.LargeResults += m.LargeResults
		total.DuplicateResults += m.DuplicateResults
		total.RepeatedFiles += m.RepeatedFiles
		total.RejectedResponses += m.RejectedResponses
		for name, count := range m.Tools {
			total.ToolCalls[name] += count
		}
		if len(m.Tools) >= 3 {
			total.MultiToolTasks++
		}
	}
	result := report{
		Decision: "suggestions_only", Candidate: selectCandidate(rows), Development: total,
		Suggestions: []suggestion{
			{"tool priority", total.ToolCalls["tool_search"], "Use audited task/tool requirements in the preference lab to test exact-name priorities. Discovery calls and failures alone cannot identify which schemas were hidden."},
			{"compaction", total.LargeResults + total.DuplicateResults + total.RepeatedFiles, "Investigate history-result projection for large or repeated receipts and incremental file context for repeated file reads. Measure verification and uncached input before adoption."},
			{"delegation", total.MultiToolTasks, "Review whether recurring multi-tool tasks contain independent read-only investigations suitable for bounded delegation."},
			{"verification order", total.VerificationFailed + total.VerificationUnknown, "Run the cheapest relevant check before broad checks, and rerun affected checks after changing the workspace."},
		},
	}
	if result.Candidate != "" {
		result.Decision = "awaiting_holdout"
	}
	return result
}

func selectCandidate(rows []observation) string {
	stable, history, incremental := make(map[string]bool), make(map[string]bool), make(map[string]bool)
	for _, row := range rows {
		m := row.Metrics
		if m.Uncached == nil || *m.Uncached == 0 {
			continue
		}
		if m.Tools["tool_search"] > 0 {
			stable[row.Case.Family] = true
		}
		if m.LargeResults > 0 || m.DuplicateResults > 0 {
			history[row.Case.Family] = true
		}
		if m.RepeatedFiles > 0 {
			incremental[row.Case.Family] = true
		}
	}
	switch {
	case len(incremental) >= 2 && len(incremental) >= max(len(stable), len(history)):
		return incrementalPolicy
	case len(stable) >= 2 && len(stable) >= len(history):
		return stablePolicy
	case len(history) >= 2:
		return historyPolicy
	default:
		return ""
	}
}

func validateDevelopment(rows []observation, binding trialBinding) error {
	families := make(map[string]bool)
	tasks := make(map[string]bool)
	for _, row := range rows {
		if row.Variant != baselinePolicy || row.Binding != binding || tasks[row.Case.Task] {
			return errors.New("development requires unique baseline cases under one experiment binding")
		}
		families[row.Case.Family] = true
		tasks[row.Case.Task] = true
	}
	if len(families) < minFamilies {
		return fmt.Errorf("development requires at least %d independent task families", minFamilies)
	}
	return nil
}

func measureHoldout(candidate string, rows []observation) comparison {
	result := comparison{Decision: "rejected"}
	if !supported(candidate) {
		result.Reason = "no supported candidate was frozen"
		return result
	}
	baselines, candidates := make(map[string]metrics), make(map[string]metrics)
	families := make(map[string]bool)
	for _, row := range rows {
		var arm map[string]metrics
		switch row.Variant {
		case baselinePolicy:
			arm = baselines
		case candidate:
			arm = candidates
		default:
			result.Reason = "holdout contains a variant outside the frozen experiment"
			return result
		}
		if _, exists := arm[row.Case.Task]; exists {
			result.Reason = "duplicate holdout arm"
			return result
		}
		arm[row.Case.Task] = row.Metrics
		families[row.Case.Family] = true
	}
	result.Families = len(families)
	if len(baselines) != len(candidates) || len(families) < minFamilies {
		result.Reason = "holdout requires paired cases across at least three independent task families"
		return result
	}
	for task := range baselines {
		if _, paired := candidates[task]; !paired {
			result.Reason = "holdout contains an unmatched case"
			return result
		}
	}
	for task, prior := range baselines {
		next := candidates[task]
		result.Pairs++
		if !prior.Completed || !next.Completed || prior.Verification != "passed" || next.Verification != "passed" {
			result.UnverifiedPairs++
		}
		if prior.Uncached == nil || next.Uncached == nil {
			result.UsageUnknownPairs++
			continue
		}
		result.BaselineUncached += *prior.Uncached
		result.CandidateUncached += *next.Uncached
		result.CostCeiling = max(result.CostCeiling, *prior.Uncached)
		result.ToolErrorCeiling = max(result.ToolErrorCeiling, prior.ToolErrors)
		result.RejectionCeiling = max(result.RejectionCeiling, prior.RejectedResponses)
		if *next.Uncached > *prior.Uncached || next.ToolErrors > prior.ToolErrors || next.RejectedResponses > prior.RejectedResponses {
			result.Regressions++
		}
	}
	switch {
	case result.UnverifiedPairs > 0 || result.UsageUnknownPairs > 0:
		result.Reason = "complete paired verification and cache evidence are required"
	case result.Regressions > 0:
		result.Reason = "one or more pairs regressed in uncached input, tool errors, or rejected responses"
	case result.BaselineUncached == 0 || result.CandidateUncached*10 > result.BaselineUncached*9:
		result.Reason = "aggregate uncached input improvement below ten percent"
	default:
		result.Decision = "eligible"
	}
	return result
}
