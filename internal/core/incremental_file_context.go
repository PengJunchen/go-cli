package core

import (
	"context"
	"fmt"
	"strings"

	"github.com/pengjunchen/go-cli/internal/llm"
	"github.com/pengjunchen/go-cli/internal/tools"
	"github.com/pengjunchen/go-cli/internal/tracing"
)

const (
	fileDeltaMaxSourceBytes = 128 << 10
	fileDeltaMaxBytes       = 8 << 10
	fileDeltaMaxLines       = 32
)

type fileContextReceipt struct {
	index int
	read  tools.FileContextRead
}

// fileContextGroups admits only complete stock-read exchanges after the most
// recent user input. Reused IDs cannot associate an old receipt with a read
// observation. A projected receipt is trusted only inside the provider view.
func fileContextGroups(ctx context.Context, messages []llm.Message, presented bool, visit func([]fileContextReceipt)) {
	if !tools.FileContextReadsAvailable(ctx) {
		return
	}
	start := 0
	ids := make(map[string]int)
	for index, message := range messages {
		if message.Role == llm.RoleUser && !message.Runtime.CompactionMarker &&
			message.Runtime.Source.Kind != llm.SourceEphemeral {
			start = index + 1
		}
		if message.Role == llm.RoleTool {
			ids[message.ToolCallID]++
		}
	}
	runID := RunIDFromContext(ctx)
	for i := start; i < len(messages); i++ {
		request := messages[i]
		if request.Role != llm.RoleAssistant || len(request.ToolCalls) == 0 ||
			len(request.ToolCalls) > len(messages)-i-1 {
			continue
		}
		end := i + 1 + len(request.ToolCalls)
		if historyResultRichExchange(messages[i:end]) {
			continue
		}
		var group []fileContextReceipt
		for j, call := range request.ToolCalls {
			index := i + 1 + j
			message := messages[index]
			if message.Role != llm.RoleTool || message.ToolCallID != call.ID {
				group = nil
				break
			}
			if !fileContextReadCall(call) || ids[call.ID] != 1 || message.Runtime.CompactionMarker ||
				message.Runtime.ReceiptOutcome != ReceiptOutcomeSuccess {
				continue
			}
			source := message.Runtime.Source
			if source.Kind == llm.SourcePriorPublished || (source.Kind == llm.SourceRunTranscript && source.RunID != runID) {
				continue
			}
			read, ok := tools.FileContextReadFor(ctx, call.ID)
			if !ok {
				continue
			}
			if presented && message.Runtime.FileContextProjected {
				ok = read.MatchesPresentation(message.Content)
			} else {
				ok = read.MatchesReceipt(message.Content)
			}
			if ok {
				group = append(group, fileContextReceipt{index: index, read: read})
			}
		}
		if len(group) != 0 {
			visit(group)
		}
	}
}

func fileContextReadCall(call llm.ToolCall) bool {
	name := call.Name
	if name == tools.StableToolInvokeName {
		arguments, _ := call.Args.(map[string]any)
		name, _ = arguments["name"].(string)
	}
	return name == "read" || name == "read_file"
}

func projectIncrementalFileReads(ctx context.Context, messages []llm.Message) []llm.Message {
	if !tools.FileContextReadsAvailable(ctx) || ctx.Err() != nil {
		return messages
	}
	view := messages
	cloned := false
	clone := func() {
		if !cloned {
			view = append([]llm.Message(nil), messages...)
			cloned = true
		}
	}
	prior := make(map[string]int)
	latestGroup := len(messages) - 1
	for latestGroup >= 0 && (messages[latestGroup].Role != llm.RoleAssistant || len(messages[latestGroup].ToolCalls) == 0) {
		latestGroup--
	}
	replaced, savedBytes := 0, 0
	fileContextGroups(ctx, messages, false, func(group []fileContextReceipt) {
		for _, receipt := range group {
			base, found := prior[receipt.read.Path]
			if receipt.read.ForceFull || !receipt.read.WholeText {
				if receipt.index > latestGroup {
					clone()
					view[receipt.index].Runtime.FileContextProtected = true
				}
				continue
			}
			if !found {
				continue
			}
			before, after := messages[base], messages[receipt.index]
			marker := fileChangeNotice(before.ToolCallID, before.Content, after.Content)
			if marker == "" || len(marker) >= len(after.Content) {
				continue
			}
			clone()
			view[base].Runtime.FileContextProtected = true
			view[receipt.index].Runtime.FileContextProtected = true
			view[receipt.index].Runtime.FileContextProjected = true
			view[receipt.index].Content = marker
			tools.RecordFileContextPresentation(ctx, after.ToolCallID, receipt.read, marker)
			replaced++
			savedBytes += len(after.Content) - len(marker)
		}
		// Every member of a parallel group sees only a prior group as its
		// base. All receipts in this group are visible to the following group.
		for _, receipt := range group {
			if receipt.read.WholeText {
				prior[receipt.read.Path] = receipt.index
			}
		}
	})
	if replaced > 0 {
		span, _ := tracing.SpanFromContext(ctx, "compaction.file_context_projection", tracing.SpanKindInternal)
		span.SetAttributes(tracing.Attribute{Key: "file_receipts_replaced", Value: replaced}, tracing.Attribute{Key: "source_bytes_saved", Value: savedBytes})
		span.End()
	}
	return view
}

func acceptIncrementalFileReads(ctx context.Context, messages []llm.Message) {
	fileContextGroups(ctx, messages, true, func(group []fileContextReceipt) {
		for _, receipt := range group {
			tools.AcceptFileContextRead(ctx, receipt.read)
		}
	})
}

func fileChangeNotice(baseID, before, after string) string {
	if before == after {
		return fmt.Sprintf("[read: unchanged from receipt %q; set full=true for source text]", baseID)
	}
	if len(before) > fileDeltaMaxSourceBytes || len(after) > fileDeltaMaxSourceBytes {
		return ""
	}
	oldLines, newLines := sourceDiffLines(before), sourceDiffLines(after)
	var patch strings.Builder
	fmt.Fprintf(&patch, "[read: diff against receipt %q; set full=true for source text]\n", baseID)
	remainingLines := fileDeltaMaxLines
	emit := func(old, new []string, start int) bool {
		remainingLines -= len(old) + len(new)
		if remainingLines < 0 {
			return false
		}
		// Unified patch line ranges count from one. A zero-length range
		// names the line before the insertion or removal.
		oldStart, newStart := start, start
		if len(old) != 0 {
			oldStart++
		}
		if len(new) != 0 {
			newStart++
		}
		fmt.Fprintf(&patch, "@@ -%d,%d +%d,%d @@\n", oldStart, len(old), newStart, len(new))
		for _, side := range []struct {
			prefix byte
			lines  []string
		}{{'-', old}, {'+', new}} {
			for _, line := range side.lines {
				if len(line)+patch.Len() >= fileDeltaMaxBytes {
					return false
				}
				patch.WriteByte(side.prefix)
				patch.WriteString(line)
				if !strings.HasSuffix(line, "\n") {
					patch.WriteString("\n\\ No newline at end of file\n")
				}
			}
		}
		return patch.Len() <= fileDeltaMaxBytes
	}
	if len(oldLines) == len(newLines) {
		for start := 0; start < len(oldLines); {
			if oldLines[start] == newLines[start] {
				start++
				continue
			}
			end := start + 1
			for end < len(oldLines) && oldLines[end] != newLines[end] {
				end++
			}
			if !emit(oldLines[start:end], newLines[start:end], start) {
				return ""
			}
			start = end
		}
		return patch.String()
	}

	start := 0
	for start < min(len(oldLines), len(newLines)) && oldLines[start] == newLines[start] {
		start++
	}
	oldEnd, newEnd := len(oldLines), len(newLines)
	for oldEnd > start && newEnd > start && oldLines[oldEnd-1] == newLines[newEnd-1] {
		oldEnd--
		newEnd--
	}
	if !emit(oldLines[start:oldEnd], newLines[start:newEnd], start) {
		return ""
	}
	return patch.String()
}

func sourceDiffLines(source string) []string {
	lines := strings.SplitAfter(source, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}
