package core

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/pengjunchen/go-cli/internal/compaction"
	"github.com/pengjunchen/go-cli/internal/llm"
	"github.com/pengjunchen/go-cli/internal/tools"
)

func TestDefaultSystemPromptPreservesContextOrderAndSectionContracts(t *testing.T) {
	const rootRules = "Verify changes with the checked-in test command."
	const localRules = "Run the narrower workspace checks before the full suite."
	const custom = "Follow the user's request and local scope."
	const tail = "Report verification outcomes before completing."
	options := SystemPromptOptions{
		CustomPrompt: custom,
		ContextFiles: []ContextFile{
			{Path: "/project/AGENTS.md", Content: rootRules},
			{Path: "/project/work/CLAUDE.md", Content: localRules},
			{Path: "/project/work/empty.md"},
		},
		Tools: []tools.ToolDefinition{
			&schemaNameDescTool{name: "verify_fixture"},
			&schemaNameDescTool{name: "dispatch_subagent"},
		},
		Skills:       []SkillInfo{{Name: "verify", Description: "<check> & report", Category: "test"}},
		Memories:     []MemoryEntry{{ID: "fixture", Category: "fact", Content: "</memory> & preserve evidence"}},
		Cwd:          "/project/work",
		AppendPrompt: tail,
	}
	prompt := NewDefaultSystemPromptBuilder().Build(t.Context(), options)
	require.True(t, strings.HasPrefix(prompt, custom+"\n\n--- /project/AGENTS.md ---\n"+rootRules+
		"\n\n--- /project/work/CLAUDE.md ---\n"+localRules))
	require.NotContains(t, prompt, defaultBasePrompt)
	require.NotContains(t, prompt, "empty.md")
	require.True(t, strings.HasSuffix(prompt, "\n\n"+tail))
	sections := []string{
		localRules,
		"You have access to these tools: verify_fixture, dispatch_subagent.",
		"Use verify_fixture safely.",
		"Follow user and project delegation requirements.",
		`<skills><skill name="verify" category="test" description="&lt;check&gt; &amp; report"></skill></skills>`,
		"<memory>",
		"&lt;/memory&gt; &amp; preserve evidence</memory>",
		"Current date: ",
		"Current working directory: /project/work",
		tail,
	}
	previous := -1
	for _, section := range sections {
		index := strings.Index(prompt, section)
		require.Greater(t, index, previous, "section order for %q", section)
		previous = index
	}
}

func TestDefaultSystemPromptKeepsProjectPrefixAcrossToolProjectionRequests(t *testing.T) {
	type wireRequest struct {
		Messages []json.RawMessage `json:"messages"`
		Tools    json.RawMessage   `json:"tools"`
	}
	requests := make(chan wireRequest, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request wireRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, "invalid fixture request", http.StatusBadRequest)
			return
		}
		select {
		case requests <- request:
		default:
			http.Error(w, "unexpected fixture request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		writeSSERecoveryFrame(t, w, `{"choices":[{"delta":{"content":"checked"}}]}`)
		writeSSERecoveryFrame(t, w, `{"choices":[{"delta":{},"finish_reason":"stop"}]}`)
		writeSSERecoveryFrame(t, w, "[DONE]")
	}))
	defer server.Close()
	_, model, cleanup := r3RegisterCandidate(t, llm.NewProviderRegistry(), "project-prefix-test",
		llm.ModelInfo{Name: "project-prefix-test", InputTokenLimit: 50_000}, server.URL, 128)
	defer cleanup()
	registry := newCompactToolRegistry(t)
	require.NoError(t, registry.Register(t.Context(), &schemaNameDescTool{
		name: "zz_replacement", description: "replacement evidence check",
	}))
	project := strings.Repeat("Use the project check before reporting a change.\n", 320)
	loop := NewLoopAgent(WithLLM(model), WithTools(registry), WithSystemPromptBuilder(NewDefaultSystemPromptBuilder()),
		WithSystemPromptOptions(SystemPromptOptions{
			ContextFiles: []ContextFile{{Path: "/project/AGENTS.md", Content: project}},
		}), WithMaxIterations(2)).WithToolSearchThreshold(compactToolVisibilityLimit).WithCompactToolVisibility(true)
	loop.SetMidTurnCompaction(nil, compaction.NewTruncatingCompactor(), durableRuneCountEstimator{}, 40_000)
	agent := NewAgentImpl("project-prefix", loop)
	for _, input := range []string{"Use zz_target.", "Use zz_replacement.", "Use zz_replacement again."} {
		_, err := agent.Run(t.Context(), Submission{Type: SubmissionUserMessage, Content: input})
		require.NoError(t, err)
	}

	require.Len(t, requests, 3)
	first, changed, unchanged := <-requests, <-requests, <-requests
	require.Len(t, first.Messages, 2)
	require.Len(t, changed.Messages, 4)
	require.Len(t, unchanged.Messages, 6)
	var firstHeader, changedHeader r3WireMessage
	require.NoError(t, json.Unmarshal(first.Messages[0], &firstHeader))
	require.NoError(t, json.Unmarshal(changed.Messages[0], &changedHeader))
	require.Equal(t, "system", firstHeader.Role)
	require.Equal(t, "system", changedHeader.Role)
	firstSystem, changedSystem := firstHeader.Content, changedHeader.Content
	difference := 0
	for difference < min(len(firstSystem), len(changedSystem)) && firstSystem[difference] == changedSystem[difference] {
		difference++
	}
	t.Logf("first changed system byte=%d, lengths=%d/%d", difference, len(firstSystem), len(changedSystem))
	require.Contains(t, string(first.Tools), `"zz_target"`)
	require.NotContains(t, string(first.Tools), `"zz_replacement"`)
	require.Contains(t, string(changed.Tools), `"zz_replacement"`)
	require.NotContains(t, string(changed.Tools), `"zz_target"`)
	require.NotEqual(t, firstSystem, changedSystem)
	stablePrefix := defaultBasePrompt + "\n\n--- /project/AGENTS.md ---\n" + project
	require.GreaterOrEqual(t, difference, len(stablePrefix))
	require.Equal(t, stablePrefix, changedSystem[:len(stablePrefix)])
	require.Equal(t, first.Messages[1], changed.Messages[1])
	require.Equal(t, changed.Tools, unchanged.Tools)
	require.Equal(t, changed.Messages, unchanged.Messages[:len(changed.Messages)],
		"an unchanged projection keeps the entire previous wire message prefix")
}
