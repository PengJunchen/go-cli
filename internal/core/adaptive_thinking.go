package core

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/pengjunchen/go-cli/internal/llm"
)

// WithAdaptiveThinking selects the reasoning effort from the run's evidence.
// A fixed thinking configuration, when present, takes precedence.
func WithAdaptiveThinking(enabled bool) LoopOption {
	return func(c *loopConfig) { c.adaptiveThinking = enabled }
}

type adaptiveThinkingState struct {
	level    llm.ThinkingLevel
	receipts int
}

func (a *adaptiveThinkingState) raise(level llm.ThinkingLevel) {
	a.level = max(a.level, level)
}

func (a *adaptiveThinkingState) observe(entries []TranscriptEntry) {
	for _, entry := range entries {
		if entry.Message.Role != string(llm.RoleTool) || entry.Message.ReceiptOutcome == ReceiptOutcomeInterrupted {
			continue
		}
		a.receipts++
		if entry.Message.ReceiptOutcome == ReceiptOutcomeError || entry.Message.ReceiptOutcome == ReceiptOutcomeUnknown {
			a.raise(llm.ThinkingHigh)
		}
	}
	if a.receipts >= 4 {
		a.raise(llm.ThinkingHigh)
	} else if a.receipts > 0 {
		a.raise(llm.ThinkingMedium)
	}
}

var simpleArithmetic = regexp.MustCompile(`^(?:(?:what is|calculate|compute|evaluate)\s+)?-?\d{1,9}\s*[-+*/×÷]\s*-?\d{1,9}\s*(?:=|等于多少)?[?.？。!！]?$`)

func classifyThinkingInput(input string, managed bool) llm.ThinkingLevel {
	if managed {
		var references string
		input, references = splitDelegatedTask(input)
		if len(references) > 2048 {
			return llm.ThinkingHigh
		}
	}
	input = strings.ToLower(strings.TrimSpace(input))
	if utf8.RuneCountInString(input) >= 320 || strings.Count(input, "\n") >= 4 || containsThinkingCue(input,
		"root cause", "regression", "deadlock", "race condition", "intermittent", "concurren", "invariant", "migrat", "refactor", "across multiple", "trade-off", "multi-step", "diagnose", "end-to-end", "全链路", "全量", "根因", "回归", "死锁", "并发", "重构", "迁移", "权衡", "端到端", "分阶段", "多步骤") {
		return llm.ThinkingHigh
	}
	switch strings.TrimRight(input, "?!.？。！") {
	case "hi", "hello", "hey", "thanks", "thank you", "你好", "您好", "谢谢", "多谢":
		return llm.ThinkingLow
	}
	if simpleArithmetic.MatchString(input) || (utf8.RuneCountInString(input) <= 48 &&
		(strings.HasPrefix(input, "define ") || strings.HasPrefix(input, "what does ") || strings.HasPrefix(input, "spell ") || strings.HasPrefix(input, "where is the definition of ")) &&
		!containsThinkingCue(input, " and ", " then ", " versus ", ";", "\n")) {
		return llm.ThinkingLow
	}
	return llm.ThinkingMedium
}

func initialThinkingLevel(input string, history []AgentMessage, managed bool) llm.ThinkingLevel {
	level := classifyThinkingInput(input, managed)
	current := input
	if managed {
		input, _ = splitDelegatedTask(input)
	}
	if !continuesThinkingTask(input, level) {
		return level
	}
	// Walk only the current task: stop at the last self-contained request.
	// Restore observed tool complexity from canonical history after a short
	// follow-up, including when this is a distinct submitted turn.
	var previous adaptiveThinkingState
	for index := len(history) - 1; index >= 0; index-- {
		message := history[index]
		if message.Runtime.Source.Kind == llm.SourceRunSummary {
			previous.raise(llm.ThinkingHigh)
			break
		}
		if message.Role == string(llm.RoleTool) {
			previous.observe([]TranscriptEntry{{Message: message}})
			continue
		}
		if message.Role != string(llm.RoleUser) {
			continue
		}
		if index == len(history)-1 && message.Content == current {
			continue
		}
		prior := classifyThinkingInput(message.Content, managed)
		previous.raise(prior)
		if !continuesThinkingTask(message.Content, prior) {
			break
		}
	}
	return max(level, previous.level)
}

func continuesThinkingTask(input string, level llm.ThinkingLevel) bool {
	if level != llm.ThinkingMedium {
		return false
	}
	input = strings.ToLower(strings.TrimFunc(input, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsPunct(r) }))
	switch input {
	case "why", "how", "yes", "ok", "okay", "sure", "go", "please do", "go ahead", "fix", "rerun", "verify", "run tests", "为什么", "怎么做", "是", "好", "可以", "再来", "验证":
		return true
	}
	for _, prefix := range []string{"continue", "keep going", "go on", "proceed", "finish", "retry", "try again", "still", "what next", "what now", "what else", "what about", "now ", "also ", "and ", "then ", "do it", "fix it", "test it", "run it", "check again", "继续", "再试", "接着", "仍然", "然后", "还有", "现在", "下一步", "完成它"} {
		if strings.HasPrefix(input, prefix) {
			return true
		}
	}
	return utf8.RuneCountInString(input) <= 20 && containsThinkingCue(input, " it", " that", " this", " why", "为什么", "怎么样", "这", "那")
}

func containsThinkingCue(input string, cues ...string) bool {
	for _, cue := range cues {
		if strings.Contains(input, cue) {
			return true
		}
	}
	return false
}
