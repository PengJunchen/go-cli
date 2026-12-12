package compaction

import (
	"errors"
	"fmt"

	"github.com/pengjunchen/go-cli/internal/llm"
)

var errMalformedToolGroup = errors.New("compaction: malformed tool-call group")

type itemGroup struct {
	start  int
	end    int
	system bool
}

// NormalizeToolCallGroups validates that every assistant tool call has one
// matching terminal receipt and returns a defensive copy with legacy receipt
// names filled in when uniquely inferable.
func NormalizeToolCallGroups(items []TurnItem) ([]TurnItem, error) {
	normalized, _, err := groupTurnItems(items)
	if err != nil {
		return nil, err
	}
	return normalized, nil
}

// VisitProviderToolGroups validates the closure of tool exchanges and visits
// each completed group by its half-open message range, without copying message
// payloads. A caller must discard its staged work if validation fails.
func VisitProviderToolGroups(messages []llm.Message, visit func(start, end int)) error {
	for i := 0; i < len(messages); {
		message := messages[i]
		if message.Role == llm.RoleTool {
			return malformedToolGroup(i, "receipt has no open assistant call group")
		}
		if message.Role != llm.RoleAssistant || len(message.ToolCalls) == 0 {
			i++
			continue
		}
		err := validateToolReceipts(message.ToolCalls, i, func(index int) toolGroupReceipt {
			if index >= len(messages) {
				return toolGroupReceipt{}
			}
			message := messages[index]
			return toolGroupReceipt{isTool: message.Role == llm.RoleTool, id: message.ToolCallID, name: message.Name}
		}, nil)
		if err != nil {
			return err
		}
		end := i + 1 + len(message.ToolCalls)
		visit(i, end)
		i = end
	}
	return nil
}

// groupTurnItems validates tool-call closure in the current assistant-message
// scope and returns a copy with uniquely inferable receipt names filled in.
// ToolCallIDs are intentionally not tracked across closed groups.
func groupTurnItems(items []TurnItem) ([]TurnItem, []itemGroup, error) {
	normalized := append([]TurnItem(nil), items...)
	groups := make([]itemGroup, 0, len(normalized))
	for i := 0; i < len(normalized); {
		item := &normalized[i]
		if item.Role == RoleSystem && item.IsCompaction {
			// Older persisted summaries are derived context, never mandatory instructions.
			item.Role = RoleUser
		}
		if item.Role == RoleTool {
			return nil, nil, malformedToolGroup(i, "receipt has no open assistant call group")
		}

		if item.Role != RoleAssistant || len(item.ToolCalls) == 0 {
			groups = append(groups, itemGroup{start: i, end: i + 1, system: item.Role == RoleSystem && !item.IsCompaction})
			i++
			continue
		}

		err := validateToolReceipts(item.ToolCalls, i, func(index int) toolGroupReceipt {
			if index >= len(normalized) {
				return toolGroupReceipt{}
			}
			receipt := normalized[index]
			return toolGroupReceipt{isTool: receipt.Role == RoleTool, id: receipt.ToolCallID, name: receipt.ToolName}
		}, func(index int, name string) {
			normalized[index].ToolName = name
		})
		if err != nil {
			return nil, nil, err
		}
		end := i + 1 + len(item.ToolCalls)
		groups = append(groups, itemGroup{start: i, end: end})
		i = end
	}

	return normalized, groups, nil
}

type toolGroupReceipt struct {
	id, name string
	isTool   bool
}

func validateToolReceipts(calls []llm.ToolCall, start int, receiptAt func(int) toolGroupReceipt, fillName func(int, string)) error {
	if len(calls) == 1 {
		call := calls[0]
		if call.ID == "" {
			return malformedToolGroup(start, "assistant call has an empty ID")
		}
		if call.Name == "" {
			return malformedToolGroup(start, "assistant call has an empty tool name")
		}
		index := start + 1
		receipt := receiptAt(index)
		if err := validateToolReceipt(receipt, start, index); err != nil {
			return err
		}
		if receipt.id != call.ID {
			return malformedToolGroup(index, "receipt ID does not belong to the current assistant group")
		}
		return validateToolReceiptName(receipt, call.Name, index, fillName)
	}
	callNames := make(map[string]string, len(calls))
	for _, call := range calls {
		if call.ID == "" {
			return malformedToolGroup(start, "assistant call has an empty ID")
		}
		if _, exists := callNames[call.ID]; exists {
			return malformedToolGroup(start, "assistant call group repeats an ID")
		}
		if call.Name == "" {
			return malformedToolGroup(start, "assistant call has an empty tool name")
		}
		callNames[call.ID] = call.Name
	}

	for index := start + 1; index <= start+len(calls); index++ {
		receipt := receiptAt(index)
		if err := validateToolReceipt(receipt, start, index); err != nil {
			return err
		}
		callName, exists := callNames[receipt.id]
		if !exists {
			return malformedToolGroup(index, "receipt ID does not belong to the current assistant group")
		}
		if callName == "" {
			return malformedToolGroup(index, "assistant call group has duplicate receipts")
		}
		if err := validateToolReceiptName(receipt, callName, index, fillName); err != nil {
			return err
		}
		callNames[receipt.id] = ""
	}
	return nil
}

func validateToolReceipt(receipt toolGroupReceipt, start, index int) error {
	if !receipt.isTool {
		return malformedToolGroup(start, "assistant call group is missing a terminal receipt")
	}
	if receipt.id == "" {
		return malformedToolGroup(index, "receipt has an empty ToolCallID")
	}
	return nil
}

func validateToolReceiptName(receipt toolGroupReceipt, callName string, index int, fillName func(int, string)) error {
	if receipt.name == "" {
		if fillName != nil {
			fillName(index, callName)
		}
	} else if receipt.name != callName {
		return malformedToolGroup(index, "receipt tool name conflicts with its assistant call")
	}
	return nil
}

func malformedToolGroup(itemIndex int, reason string) error {
	return fmt.Errorf("%w at item %d: %s", errMalformedToolGroup, itemIndex, reason)
}
