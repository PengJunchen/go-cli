package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
)

const (
	schemaVersion        = 1
	maxEventBytes        = 1 << 20
	maxTraceBytes        = 32 << 20
	maxEvidenceBytes     = 1 << 20
	maxEvidenceRows      = 128
	maxObservedEvents    = 10_000
	maxMeasuredTokens    = 1_000_000_000
	largeToolResultBytes = 4 << 10
)

type experimentCase struct {
	Task     string `json:"task"`
	Family   string `json:"family"`
	Workload string `json:"workload_sha256"`
	Prompt   string `json:"prompt_sha256"`
}

type trialBinding struct {
	Root   string `json:"canonical_root_sha256"`
	Setup  string `json:"setup_sha256"`
	Binary string `json:"cli_sha256"`
}

type observation struct {
	Version int            `json:"schema_version"`
	Project string         `json:"project"`
	Case    experimentCase `json:"case"`
	Binding trialBinding   `json:"binding"`
	Variant string         `json:"variant"`
	Metrics metrics        `json:"metrics"`
}

type metrics struct {
	CaptureSHA          string         `json:"capture_sha256"`
	Completed           bool           `json:"completed"`
	Verification        string         `json:"verification"`
	RejectedResponses   int            `json:"rejected_responses"`
	Responses           int            `json:"responses"`
	CacheKnownResponses int            `json:"cache_known_responses"`
	Uncached            *int64         `json:"observed_uncached_input_tokens,omitempty"`
	Tools               map[string]int `json:"tools,omitempty"`
	ToolErrors          int            `json:"tool_errors"`
	ToolResults         int            `json:"tool_results"`
	LargeResults        int            `json:"large_results"`
	DuplicateResults    int            `json:"duplicate_results"`
	RepeatedFiles       int            `json:"repeated_file_reads"`
}

type promptEvent struct {
	Kind                   string  `json:"kind"`
	Content                string  `json:"content"`
	Incremental            bool    `json:"incremental"`
	IsError                bool    `json:"is_error"`
	ReceiptOutcome         string  `json:"receipt_outcome"`
	SourceTruncated        bool    `json:"source_truncated"`
	ReceiptOutputTruncated bool    `json:"receipt_output_truncated"`
	Verification           string  `json:"verification_status"`
	RunID                  string  `json:"run_id"`
	TranscriptIndex        *uint64 `json:"canonical_transcript_index"`
	ToolCalls              []struct {
		Name string          `json:"name"`
		Args json.RawMessage `json:"args"`
	} `json:"tool_calls"`
	Usage *struct {
		Input      *int64 `json:"input_tokens"`
		CacheRead  int64  `json:"cache_read_input_tokens"`
		CacheKnown bool   `json:"cache_read_input_tokens_reported"`
		Primary    string `json:"primary_coverage"`
	} `json:"usage"`
}

func (e promptEvent) matchesGeneration(other promptEvent, rejected bool) bool {
	if e.RunID != other.RunID {
		return false
	}
	// The CLI stamps rejected responses with their run ID but can omit the
	// transcript index because the rejected response never enters history.
	if e.TranscriptIndex == nil {
		return rejected || other.TranscriptIndex == nil
	}
	return other.TranscriptIndex != nil && *e.TranscriptIndex == *other.TranscriptIndex
}

func knownTool(name string) bool {
	switch name {
	case "read", "write", "edit", "bash", "grep", "find", "ls",
		"tool_search", "tool_invoke", "history_result", "process_session", "dispatch_subagent":
		return true
	default:
		return false
	}
}

// collect keeps only typed counters and allowlisted names. Message content,
// tool arguments, and raw data or hashes from tool output never leave it.
func collect(input io.Reader) (metrics, error) {
	var data metrics
	data.Tools = make(map[string]int)
	data.Verification = "unknown"
	seenResults := make(map[[sha256.Size]byte]bool)
	seenFiles := make(map[[sha256.Size]byte]bool)
	trace := sha256.New()
	var observedUncached int64
	var runID string
	var generation promptEvent
	var generationStarted, awaitingResponse, invalidLifecycle bool
	var pairedResponses int
	var failed, done, final bool
	err := scanLines(input, maxTraceBytes, maxEventBytes, maxObservedEvents, func(row []byte) error {
		_, _ = trace.Write(row)
		_, _ = trace.Write([]byte{'\n'})
		var event promptEvent
		if err := json.Unmarshal(row, &event); err != nil {
			return errors.New("invalid JSON prompt event")
		}
		if event.Kind == "" {
			// An optional process-session handoff can follow the terminal
			// event. The invocation is not a bounded canary if it handed off.
			failed = true
			return nil
		}
		// A terminal delivery gap can be measured only after the stream has
		// closed. It invalidates the capture even if "done" was delivered.
		if event.Kind == "event_gap" {
			failed = true
			return nil
		}
		if event.RunID != "" {
			if runID != "" && runID != event.RunID {
				return errors.New("more than one run in a prompt capture")
			}
			runID = event.RunID
		}
		if done {
			return errors.New("prompt event followed terminal event")
		}
		isRejected := event.Kind == "tool_route_rejected" || event.Kind == "verification_rejected"
		if isRejected || (event.Kind == "message" && !event.Incremental) {
			if awaitingResponse && event.matchesGeneration(generation, isRejected) {
				pairedResponses++
			}
			awaitingResponse = false
			data.Responses++
			if usage := event.Usage; usage != nil && usage.Input != nil && usage.Primary == "complete" &&
				usage.CacheKnown && usage.CacheRead >= 0 && usage.CacheRead <= *usage.Input &&
				*usage.Input <= maxMeasuredTokens {
				data.CacheKnownResponses++
				observedUncached += *usage.Input - usage.CacheRead
			}
		}
		if isRejected {
			data.RejectedResponses++
			final, data.Verification = false, "unknown"
			return nil
		}
		switch event.Kind {
		case "error":
			failed = true
		case "assistant_generation_started":
			invalidLifecycle = invalidLifecycle || generationStarted || awaitingResponse
			generationStarted, generation = true, event
		case "assistant_generation_finished":
			invalidLifecycle = invalidLifecycle || !generationStarted || !event.matchesGeneration(generation, false)
			generationStarted, awaitingResponse = false, true
		case "done":
			done = true
		case "message":
			if event.Incremental {
				return nil
			}
			final = len(event.ToolCalls) == 0
			data.Verification = "unknown"
			if final && (event.Verification == "passed" || event.Verification == "failed") {
				data.Verification = event.Verification
			}
			for _, call := range event.ToolCalls {
				name := call.Name
				if !knownTool(name) {
					name = "other"
				}
				data.Tools[name]++
				if name == "read" {
					var args struct {
						Path string `json:"path"`
					}
					if json.Unmarshal(call.Args, &args) == nil && args.Path != "" {
						key := sha256.Sum256([]byte(filepath.Clean(args.Path)))
						if seenFiles[key] {
							data.RepeatedFiles++
						}
						seenFiles[key] = true
					}
				}
			}
		case "tool_result":
			data.ToolResults++
			if event.IsError || (event.ReceiptOutcome != "" && event.ReceiptOutcome != "success") {
				data.ToolErrors++
			}
			if len(event.Content) >= largeToolResultBytes || event.SourceTruncated || event.ReceiptOutputTruncated {
				data.LargeResults++
			}
			if len(event.Content) >= 512 {
				key := sha256.Sum256([]byte(event.Content))
				if seenResults[key] {
					data.DuplicateResults++
				}
				seenResults[key] = true
			}
		}
		return nil
	})
	if err != nil {
		return metrics{}, err
	}
	data.CaptureSHA = hex.EncodeToString(trace.Sum(nil))
	if runID != "" {
		data.CaptureSHA = digest([]byte("go-cli-run:" + runID))
	}
	data.Completed = done && final && !failed
	if !data.Completed {
		data.Verification = "unknown"
	}
	lifecycleComplete := !invalidLifecycle && !generationStarted && !awaitingResponse && (generation.Kind == "" || pairedResponses == data.Responses)
	if data.Completed && lifecycleComplete && data.CacheKnownResponses == data.Responses && observedUncached <= maxMeasuredTokens {
		data.Uncached = &observedUncached
	}
	return data, nil
}

func scanLines(input io.Reader, limit int64, maxLine, maxRows int, read func([]byte) error) error {
	reader := &io.LimitedReader{R: input, N: limit + 1}
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 4096), maxLine)
	lines := 0
	for scanner.Scan() {
		row := bytes.TrimSpace(scanner.Bytes())
		if len(row) == 0 {
			continue
		}
		lines++
		if lines > maxRows {
			return errors.New("too many NDJSON records")
		}
		if err := read(row); err != nil {
			return fmt.Errorf("NDJSON record %d: %w", lines, err)
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("scan NDJSON: %w", err)
	}
	if reader.N == 0 || lines == 0 {
		return errors.New("NDJSON capture empty or exceeds size limit")
	}
	return nil
}

func digest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func writeJSON(output io.Writer, value any) error {
	if err := json.NewEncoder(output).Encode(value); err != nil {
		return fmt.Errorf("write JSON: %w", err)
	}
	return nil
}
