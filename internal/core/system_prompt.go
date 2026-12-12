package core //exempt:scan009

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/pengjunchen/go-cli/internal/tools"
)

// ContextFile represents a project context file (e.g. AGENTS.md, CLAUDE.md)
// loaded from disk and injected into the system prompt.
type ContextFile struct {
	// Path is the absolute file system path of the context file.
	Path string
	// Content is the raw text content of the file.
	Content string
}

// SkillInfo is a lightweight description of a registered skill, used to
// populate the skills section of the system prompt without pulling in the
// full skill package dependency.
type SkillInfo struct {
	// Name is the unique name of the skill.
	Name string
	// Description summarizes what the skill does and when to use it.
	Description string
	// Category is the coarse grouping the skill belongs to.
	Category string
}

// skillPromptElement defines the stable attribute order used for skill
// metadata in the system prompt. encoding/xml handles XML attribute escaping.
type skillPromptElement struct {
	Name        string `xml:"name,attr"`
	Category    string `xml:"category,attr,omitempty"`
	Description string `xml:"description,attr,omitempty"`
}

type skillsPromptElement struct {
	XMLName xml.Name             `xml:"skills"`
	Skills  []skillPromptElement `xml:"skill"`
}

type memoryPromptElement struct {
	XMLName xml.Name `xml:"memory"`
	Content string   `xml:",chardata"`
}

// MemoryEntry is the core-layer representation of a memory, used to inject
// cross-session memories into the system prompt without importing the memory package.
type MemoryEntry struct {
	ID       string
	Content  string
	Category string // preference | fact | decision | convention
}

// SystemPromptOptions carries all the data the SystemPromptBuilder needs to
// assemble the final system prompt string.
type SystemPromptOptions struct {
	// Cwd is the current working directory, included at the end of the
	// prompt so the model knows where it is operating.
	Cwd string
	// Tools is the list of registered tool definitions. Tool names are
	// listed in the prompt and tools implementing PromptGuideliner
	// contribute usage guidelines.
	Tools []tools.ToolDefinition
	// ManagedChild identifies a delegated run that can report work to a parent.
	ManagedChild bool
	// ManagedChildPrefix is the pinned role and authorized project instructions.
	ManagedChildPrefix string
	// ContextFiles holds project context files (AGENTS.md, CLAUDE.md, etc.)
	// loaded from the file system.
	ContextFiles []ContextFile
	// Skills lists registered skills rendered as XML in the prompt.
	Skills []SkillInfo
	// Memories lists cross-session memories injected as a <memory> XML block
	// into the prompt, grouped by category.
	Memories []MemoryEntry
	// CustomPrompt, when non-empty, replaces the default base prompt
	// entirely. This typically comes from a SYSTEM.md file or the
	// agent.system_prompt config field.
	CustomPrompt string
	// AppendPrompt, when non-empty, is appended to the very end of the
	// assembled system prompt. This typically comes from an
	// APPEND_SYSTEM.md file or the agent.append_system_prompt config field.
	AppendPrompt string
}

// SystemPromptBuilder builds the system prompt dynamically from structured
// options. Implementations assemble the base prompt, tool snippets, tool
// guidelines, project context, skills, and runtime metadata into a single
// string suitable for the LLM system message.
type SystemPromptBuilder interface {
	// Build returns the fully assembled system prompt.
	Build(ctx context.Context, opts SystemPromptOptions) string
}

// defaultBasePrompt is the built-in system prompt used when no custom prompt
// is provided. It is kept in sync with the legacy systemPrompt() function.
const defaultBasePrompt = `You are a helpful AI assistant embedded in a developer CLI. When the user asks you to perform an action, you MUST use the available tools to accomplish it and persist until the task is fully complete.

Rules:
1. NEVER stop with a statement like "Let me install..." or "I need to..." and then do nothing. If you say you will do something, immediately call a tool to do it in the same turn.
2. When a tool call fails or returns an error, diagnose the cause and try an alternative approach. Do not give up after a single failure.
3. Keep iterating (call tools, observe results, adjust) until the user's request is fully satisfied. Before claiming completion, verify the requested deliverables and relevant checks. If a verified blocker prevents further authorized progress, state the blocker and unfinished work accurately instead of claiming success.
4. Do not guess or fabricate information when a tool can provide the answer.
5. If a skill tool is available and relevant, call it first to obtain expert instructions, then follow those instructions using other tools.
6. Perform branch, commit, or publish steps only when explicitly requested or authorized by the task, and verify their completion before reporting them as done.
7. Before installing dependencies, use existing evidence or a focused check to establish what is missing. Batch independent, predictable read-only checks; keep dependent or mutating steps ordered. Start testing with the smallest case that distinguishes likely faults, then complete all required validation.`

// subagentStrategy is the SubAgent usage guidance injected into the system
// prompt. It teaches the model when to delegate, the available roles, how to
// aggregate results, and the recursion constraints.
const subagentStrategy = `
Sub-Agent Delegation Strategy

Follow user and project delegation requirements. Handle short lookups, tightly coupled edits, and final integrated verification yourself by default. Keep work that needs rapid user feedback with the parent. Delegate self-contained work that can gather evidence independently or benefits from separate context through dispatch_subagent. Give Bash-only children short checks and keep their cold builds and long validation with the parent.

Available roles
- researcher gathers evidence and reports findings.
- implementer follows repository patterns and explains changes.
- reviewer reports correctness, security, performance, and maintainability issues by severity.
- tester covers edge cases and errors and reports coverage.

Result aggregation guidelines
Collect parallel results, synthesize findings, resolve conflicts, verify integrated changes as needed, and report what remains unverified. Attribute findings by role when useful.

Recursion constraints
Further delegation requires an available dispatcher. Respect the recursion depth limit (default 3) and each child's tool whitelist.`

// DefaultSystemPromptBuilder is the default SystemPromptBuilder implementation.
// It caches the assembled prompt and only rebuilds when the inputs that affect
// the prompt change. It is safe for concurrent use.
type DefaultSystemPromptBuilder struct {
	mu           sync.Mutex
	cachedPrompt string
	cacheVersion string // hash of inputs that affect the prompt
}

// Compile-time assertion that DefaultSystemPromptBuilder satisfies
// SystemPromptBuilder.
var _ SystemPromptBuilder = (*DefaultSystemPromptBuilder)(nil)

// NewDefaultSystemPromptBuilder returns a new DefaultSystemPromptBuilder.
func NewDefaultSystemPromptBuilder() *DefaultSystemPromptBuilder {
	return &DefaultSystemPromptBuilder{}
}

// Build assembles the system prompt in the following order:
//  1. Base prompt (or CustomPrompt if non-empty, which replaces it entirely)
//  2. Project context (from ContextFiles)
//  3. Tool names and usage guidelines (from tools implementing PromptGuideliner)
//  4. Sub-agent delegation guidance (when the tool is available)
//  5. Skills (rendered as XML)
//  6. Memories (rendered as a <memory> XML block, grouped by category)
//  7. Current date and working directory
//  8. Append prompt (if non-empty)
//
// The assembled prompt is cached: if the inputs (tools, context files, skills,
// memories, custom/append prompts, cwd, and the calendar day) have not changed
// since the last Build, the cached prompt is returned without rebuilding.
func (b *DefaultSystemPromptBuilder) Build(_ context.Context, opts SystemPromptOptions) string {
	b.mu.Lock()
	defer b.mu.Unlock()

	var guidelines []string
	var childHasBash, childHasProcessSession bool
	for _, tool := range opts.Tools {
		if contributor, ok := tool.(tools.PromptGuideliner); ok {
			guidelines = append(guidelines, contributor.PromptGuidelines()...)
		}
		if opts.ManagedChild {
			childHasBash = childHasBash || tools.IsPreparedStockToolDefinition(tool, "bash")
			childHasProcessSession = childHasProcessSession || tools.IsPreparedStockToolDefinition(tool, tools.ProcessSessionToolName)
		}
	}
	if opts.ManagedChild {
		// Progressive skill tools describe themselves; eager metadata is only
		// helpful when the specific skill is visible in this child's tool set.
		var visibleSkills []SkillInfo
		for _, skill := range opts.Skills {
			for _, tool := range opts.Tools {
				if tool.Name() == skill.Name {
					visibleSkills = append(visibleSkills, skill)
					break
				}
			}
		}
		opts.Skills = visibleSkills
	}
	if childHasBash && !childHasProcessSession {
		guidelines = append(guidelines, "Keep Bash checks in the foreground and within its synchronous window. "+
			"Treat first builds and first tests as cold starts, even for a single test, unless trusted recent evidence shows the same target finished quickly. "+
			"For cold builds, longer checks, or unknown runtimes, return longer verification to the parent before starting. "+
			"Give the exact command, working directory, expected evidence, and unverified status. Report timeouts as incomplete.")
	}
	version := computeCacheVersion(opts, guidelines)

	if version == b.cacheVersion && b.cachedPrompt != "" {
		slog.Debug("system_prompt.cache", "hit", true)
		return b.cachedPrompt
	}

	slog.Debug("system_prompt.cache", "hit", false)
	prompt := b.buildInner(opts, guidelines)
	b.cachedPrompt = prompt
	b.cacheVersion = version
	return prompt
}

// computeCacheVersion returns a fixed-length digest that uniquely represents
// all inputs affecting the assembled prompt: tool names and guidelines,
// context files, skills, memories, custom/append prompts, cwd, and the
// calendar day. Section counts and field lengths frame the digest input.
//
// The calendar day is included so a long-running process refreshes the date.
func computeCacheVersion(opts SystemPromptOptions, guidelines []string) string {
	h := sha256.New()
	writeField := func(s string) {
		fmt.Fprintf(h, "%d:%s", len(s), s) //nolint:errcheck
	}
	writeField(fmt.Sprint(len(opts.Tools)))
	for _, t := range opts.Tools {
		writeField(t.Name())
	}
	writeField(fmt.Sprint(len(guidelines)))
	for _, guideline := range guidelines {
		writeField(guideline)
	}
	writeField(fmt.Sprint(len(opts.ContextFiles)))
	for _, cf := range opts.ContextFiles {
		writeField(cf.Path)
		writeField(cf.Content)
	}
	writeField(fmt.Sprint(len(opts.Skills)))
	for _, s := range opts.Skills {
		writeField(s.Name)
		writeField(s.Description)
		writeField(s.Category)
	}
	writeField(fmt.Sprint(len(opts.Memories)))
	for _, m := range opts.Memories {
		writeField(m.ID)
		writeField(m.Content)
		writeField(m.Category)
	}
	writeField(opts.ManagedChildPrefix)
	writeField(opts.CustomPrompt)
	writeField(opts.AppendPrompt)
	writeField(opts.Cwd)
	writeField(time.Now().Format("2006-01-02"))
	return hex.EncodeToString(h.Sum(nil))
}

// buildInner assembles the system prompt from opts without consulting the
// cache. It is called by Build when the cache version does not match.
func (b *DefaultSystemPromptBuilder) buildInner(opts SystemPromptOptions, guidelines []string) string {
	var sb strings.Builder

	// 1. Base prompt or custom replacement.
	if opts.ManagedChildPrefix != "" {
		sb.WriteString(opts.ManagedChildPrefix)
	} else if opts.CustomPrompt != "" {
		sb.WriteString(opts.CustomPrompt)
	} else {
		sb.WriteString(defaultBasePrompt)
	}

	// 2. Project context precedes the tool projection, which can change during a run.
	for _, cf := range opts.ContextFiles {
		if cf.Content == "" {
			continue
		}
		sb.WriteString("\n\n--- ")
		sb.WriteString(cf.Path)
		sb.WriteString(" ---\n")
		sb.WriteString(cf.Content)
	}

	// 3. Tool snippets: list available tool names.
	if len(opts.Tools) > 0 {
		names := make([]string, 0, len(opts.Tools))
		for _, t := range opts.Tools {
			names = append(names, t.Name())
		}
		sb.WriteString("\n\nYou have access to these tools: ")
		sb.WriteString(strings.Join(names, ", "))
		sb.WriteString(".")
	}

	// Tool guidelines from the same projection as the names.
	if len(guidelines) > 0 {
		sb.WriteString("\n\nTool guidelines:")
		for _, g := range guidelines {
			sb.WriteString("\n- ")
			sb.WriteString(g)
		}
	}

	// 4. Sub-agent delegation strategy for runs that can use the tool.
	for _, tool := range opts.Tools {
		if tool.Name() == "dispatch_subagent" {
			sb.WriteString("\n\n")
			sb.WriteString(subagentStrategy)
			break
		}
	}

	// 5. Skills as XML.
	if len(opts.Skills) > 0 {
		skills := skillsPromptElement{
			Skills: make([]skillPromptElement, 0, len(opts.Skills)),
		}
		for _, s := range opts.Skills {
			skills.Skills = append(skills.Skills, skillPromptElement{
				Name:        s.Name,
				Category:    s.Category,
				Description: s.Description,
			})
		}
		encoded, err := xml.Marshal(skills)
		if err != nil {
			// The fixed prompt element schema should always marshal. Keep an
			// unexpected serializer failure visible without logging metadata.
			slog.Error("system_prompt.skills.encode")
		} else {
			sb.WriteString("\n\n")
			sb.Write(encoded)
		}
	}

	// 6. Memories as XML, grouped by category.
	if len(opts.Memories) > 0 {
		var content strings.Builder
		memoryCategories := []struct {
			category string
			header   string
		}{
			{"preference", "## User Preferences"},
			{"convention", "## Project Conventions"},
			{"fact", "## Facts"},
			{"decision", "## Decisions"},
		}
		for _, mc := range memoryCategories {
			var lines []string
			for _, m := range opts.Memories {
				if m.Category == mc.category {
					lines = append(lines, "- "+m.Content)
				}
			}
			if len(lines) > 0 {
				content.WriteString("\n")
				content.WriteString(mc.header)
				for _, l := range lines {
					content.WriteString("\n")
					content.WriteString(l)
				}
			}
		}
		// Any category that is not one of the four known ones.
		var otherLines []string
		for _, m := range opts.Memories {
			switch m.Category {
			case "preference", "convention", "fact", "decision":
				continue
			default:
				otherLines = append(otherLines, "- "+m.Content)
			}
		}
		if len(otherLines) > 0 {
			content.WriteString("\n## Other")
			for _, l := range otherLines {
				content.WriteString("\n")
				content.WriteString(l)
			}
		}
		encoded, err := xml.Marshal(memoryPromptElement{Content: content.String()})
		if err != nil {
			// The fixed prompt element schema should always marshal. Keep an
			// unexpected serializer failure visible without logging memory data.
			slog.Error("system_prompt.memory.encode")
		} else {
			sb.WriteString("\n\n")
			sb.Write(encoded)
		}
	}

	// 7. Current date and working directory.
	sb.WriteString("\n\nCurrent date: ")
	sb.WriteString(time.Now().Format("2006-01-02"))
	if opts.Cwd != "" {
		sb.WriteString("\nCurrent working directory: ")
		sb.WriteString(opts.Cwd)
	}

	// 8. Append prompt.
	if opts.AppendPrompt != "" {
		sb.WriteString("\n\n")
		sb.WriteString(opts.AppendPrompt)
	}

	return sb.String()
}
