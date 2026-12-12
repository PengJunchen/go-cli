package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pengjunchen/go-cli/internal/core"
	"github.com/pengjunchen/go-cli/internal/llm"
	"github.com/pengjunchen/go-cli/internal/tools"
)

func TestAssembleAgentExtraToolSchemasReachLoopModel(t *testing.T) {
	ctx := context.Background()
	assembly, err := AssembleAgent(ctx, newAssembleTestConfig(t), "openai", "schema-fixture", io.Discard, WithApproveMode(ApproveAuto))
	require.NoError(t, err)
	t.Cleanup(assembly.Cleanup)
	require.NotNil(t, assembly.ToolRegistry)
	require.NotNil(t, assembly.LoopAgent)

	wantNames := []string{
		"todo_write", "task_create", "task_update", "goal_create", "goal_update", "git_pr_create",
		"task_get", "task_list", "goal_list", "goal_get", "ask_user", "tool_search",
		"web_fetch",
	}
	wantByName := make(map[string]bool, len(wantNames))
	for _, name := range wantNames {
		wantByName[name] = true
	}

	definitions, err := assembly.ToolRegistry.List(ctx)
	require.NoError(t, err)
	_, err = assembly.ToolRegistry.Get(ctx, "web_search")
	require.ErrorIs(t, err, tools.ErrToolNotFound, "an unconfigured provider must not register an unusable tool")
	registrySchemas := make(map[string]any, len(wantNames))
	for _, definition := range definitions {
		if !wantByName[definition.Name()] {
			continue
		}
		parameterized, ok := definition.(tools.Parameterized)
		require.Truef(t, ok, "%s must retain Parameterized through the real assembly registry", definition.Name())
		registrySchemas[definition.Name()] = parameterized.Parameters()
	}
	require.Len(t, registrySchemas, len(wantNames), "the assembly registry must expose all fixed extra tools")
	for _, name := range wantNames {
		assert.Contains(t, registrySchemas, name)
	}
	searchProxy, err := assembly.ToolRegistry.Get(ctx, "tool_search")
	require.NoError(t, err)
	topTools, ok := searchProxy.(tools.TopToolsProvider)
	require.True(t, ok, "tool_search must retain ranked-subset capability through protected assembly proxies")
	ranked, err := topTools.TopTools(ctx, "read_file", 3)
	require.NoError(t, err)
	require.NotEmpty(t, ranked)

	model := &r4SchemaRecordingModel{}
	assembly.LoopAgent.SetModel(model)
	assembly.LoopAgent.WithToolSearchThreshold(1000)
	_, err = assembly.LoopAgent.Run(ctx, core.Submission{Content: "show the available tool schemas"})
	require.NoError(t, err)

	modelTools := model.capturedTools()
	for _, definition := range modelTools {
		assert.NotEqual(t, "web_search", definition.Name, "an unconfigured provider must not be offered to the model")
	}
	modelSchemas := make(map[string]any, len(modelTools))
	for _, definition := range modelTools {
		if wantByName[definition.Name] {
			modelSchemas[definition.Name] = definition.Parameters
		}
	}
	require.Len(t, modelSchemas, len(wantNames), "Loop must forward all fixed extras to the model when filtering is disabled")
	for _, name := range wantNames {
		assert.Equalf(t, registrySchemas[name], modelSchemas[name], "%s Parameters copied from its protected registry proxy", name)
	}

	// Send those exact Loop-produced definitions through the real
	// OpenAI-compatible HTTP serializer and inspect the request received by a
	// local endpoint.
	requestBodies := make(chan []byte, 1)
	providerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, readErr := io.ReadAll(r.Body)
		if readErr != nil {
			http.Error(w, readErr.Error(), http.StatusBadRequest)
			return
		}
		requestBodies <- body
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	}))
	t.Cleanup(providerServer.Close)
	providerModel, providerCleanup, err := llm.NewEinoProvider(llm.WithBaseURL(providerServer.URL)).Build(ctx, llm.ModelConfig{Model: "schema-fixture"})
	require.NoError(t, err)
	t.Cleanup(providerCleanup)
	_, err = providerModel.Generate(ctx, []llm.Message{{Role: llm.RoleUser, Content: "inspect schemas"}}, llm.WithTools(modelTools))
	require.NoError(t, err)
	body := <-requestBodies
	var openAIRequest struct {
		Tools []struct {
			Function struct {
				Name       string         `json:"name"`
				Parameters map[string]any `json:"parameters"`
			} `json:"function"`
		} `json:"tools"`
	}
	require.NoError(t, json.Unmarshal(body, &openAIRequest))
	providerSchemas := make(map[string]any, len(wantNames))
	for _, toolDefinition := range openAIRequest.Tools {
		if wantByName[toolDefinition.Function.Name] {
			providerSchemas[toolDefinition.Function.Name] = toolDefinition.Function.Parameters
		}
	}
	require.Len(t, providerSchemas, len(wantNames), "OpenAI-compatible request must serialize all fixed extra schemas")
	for _, name := range wantNames {
		wantJSON, marshalErr := json.Marshal(modelSchemas[name])
		require.NoError(t, marshalErr)
		gotJSON, marshalErr := json.Marshal(providerSchemas[name])
		require.NoError(t, marshalErr)
		assert.JSONEqf(t, string(wantJSON), string(gotJSON), "%s schema survives provider request serialization", name)
	}
}

type r4SchemaRecordingModel struct {
	mu    sync.Mutex
	tools []llm.ToolDefinition
}

type r4CompactVisibilityCall struct {
	messages []llm.Message
	tools    []llm.ToolDefinition
}

type r4CompactVisibilityRecordingModel struct {
	mu    sync.Mutex
	calls []r4CompactVisibilityCall
}

func (m *r4CompactVisibilityRecordingModel) Generate(_ context.Context, messages []llm.Message, opts ...llm.Option) (*llm.Message, error) {
	m.capture(messages, opts)
	return &llm.Message{Role: llm.RoleAssistant, Content: "schemas captured", FinishReason: "stop"}, nil
}

func (m *r4CompactVisibilityRecordingModel) Stream(_ context.Context, messages []llm.Message, opts ...llm.Option) (<-chan llm.MessageChunk, error) {
	m.capture(messages, opts)
	chunks := make(chan llm.MessageChunk, 1)
	chunks <- llm.MessageChunk{Role: llm.RoleAssistant, Content: "schemas captured", Final: true, FinishReason: "stop"}
	close(chunks)
	return chunks, nil
}

func (m *r4CompactVisibilityRecordingModel) capture(messages []llm.Message, opts []llm.Option) {
	options := &llm.GenerationOptions{}
	for _, option := range opts {
		option(options)
	}
	call := r4CompactVisibilityCall{
		messages: append([]llm.Message(nil), messages...),
		tools:    append([]llm.ToolDefinition(nil), options.Tools...),
	}
	m.mu.Lock()
	m.calls = append(m.calls, call)
	m.mu.Unlock()
}

func (m *r4CompactVisibilityRecordingModel) snapshot() []r4CompactVisibilityCall {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]r4CompactVisibilityCall(nil), m.calls...)
}

func (m *r4SchemaRecordingModel) Generate(_ context.Context, _ []llm.Message, opts ...llm.Option) (*llm.Message, error) {
	m.capture(opts)
	return &llm.Message{Role: llm.RoleAssistant, Content: "schemas captured", FinishReason: "stop"}, nil
}

func (m *r4SchemaRecordingModel) Stream(_ context.Context, _ []llm.Message, opts ...llm.Option) (<-chan llm.MessageChunk, error) {
	m.capture(opts)
	chunks := make(chan llm.MessageChunk, 1)
	chunks <- llm.MessageChunk{Role: llm.RoleAssistant, Content: "schemas captured", Final: true, FinishReason: "stop"}
	close(chunks)
	return chunks, nil
}

func (m *r4SchemaRecordingModel) capture(opts []llm.Option) {
	options := &llm.GenerationOptions{}
	for _, option := range opts {
		option(options)
	}
	m.mu.Lock()
	m.tools = append([]llm.ToolDefinition(nil), options.Tools...)
	m.mu.Unlock()
}

func (m *r4SchemaRecordingModel) capturedTools() []llm.ToolDefinition {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]llm.ToolDefinition(nil), m.tools...)
}

func TestRuntimeDynamicCompactsWireSchemasAndToolGuidelines(t *testing.T) {
	t.Chdir(t.TempDir())
	ctx := context.Background()
	run := func(dynamic bool, prompt string) (r4CompactVisibilityCall, bool) {
		cfg := newAssembleTestConfig(t)
		cfg.Runtime.Dynamic = dynamic
		assembly, err := AssembleAgent(ctx, cfg, "openai", "compact-schema-fixture", io.Discard, WithApproveMode(ApproveAuto))
		require.NoError(t, err)
		t.Cleanup(assembly.Cleanup)
		allDefinitions, err := assembly.ToolRegistry.List(ctx)
		require.NoError(t, err)
		require.Greater(t, len(allDefinitions), compactToolVisibilityLimitForTest)
		registered := make(map[string]bool, len(allDefinitions))
		for _, definition := range allDefinitions {
			registered[definition.Name()] = true
		}
		model := &r4CompactVisibilityRecordingModel{}
		assembly.LoopAgent.SetModel(model)
		_, err = assembly.LoopAgent.Run(ctx, core.Submission{Content: prompt})
		require.NoError(t, err)
		calls := model.snapshot()
		require.Len(t, calls, 1)
		return calls[0], registered["process_session"]
	}
	legacy, _ := run(false, "perform generic work")
	compact, processSessionRegistered := run(true, "perform generic work")
	compactRepeat, _ := run(true, "perform generic work")
	legacySchemaBytes := r4ToolSchemaBytes(t, legacy.tools)
	compactSchemaBytes := r4ToolSchemaBytes(t, compact.tools)
	legacyPromptBytes := len(legacy.messages[0].Content)
	compactPromptBytes := len(compact.messages[0].Content)
	t.Logf("dynamic=false schemas=%d schema_bytes=%d system_prompt_bytes=%d", len(legacy.tools), legacySchemaBytes, legacyPromptBytes)
	t.Logf("dynamic=true schemas=%d schema_bytes=%d system_prompt_bytes=%d", len(compact.tools), compactSchemaBytes, compactPromptBytes)
	require.Len(t, legacy.tools, 30, "Dynamic=false keeps the existing default threshold behavior")
	require.Len(t, compact.tools, compactToolVisibilityLimitForTest)
	require.Less(t, compactSchemaBytes, legacySchemaBytes)
	require.Less(t, compactSchemaBytes+compactPromptBytes, legacySchemaBytes+legacyPromptBytes)
	assert.Equal(t, compact.tools, compactRepeat.tools, "the initial schema set is deterministic across identical runs")
	assert.Equal(t, compact.messages[0].Content, compactRepeat.messages[0].Content, "the initial system prompt is a stable cacheable prefix")

	visible := make(map[string]bool, len(compact.tools))
	for _, definition := range compact.tools {
		visible[definition.Name] = true
	}
	for _, required := range []string{"read", "write", "edit", "bash", "grep", "find", "ls", "tool_search", "dispatch_subagent"} {
		require.Truef(t, visible[required], "%s must remain visible", required)
	}
	if processSessionRegistered {
		require.True(t, visible["process_session"], "process_session must remain visible when registered")
	}
	for _, task := range []struct {
		name   string
		prompt string
	}{
		{name: "repository_review", prompt: "Inspect git_diff and git_status before reviewing changes."},
		{name: "network_docs", prompt: "Use web_fetch to read current HTTP documentation, then summarize the result."},
	} {
		t.Run(task.name, func(t *testing.T) {
			for _, dynamic := range []bool{false, true} {
				request, _ := run(dynamic, task.prompt)
				schemaBytes := r4ToolSchemaBytes(t, request.tools)
				t.Logf("dynamic=%t schemas=%d schema_bytes=%d system_prompt_bytes=%d", dynamic, len(request.tools), schemaBytes, len(request.messages[0].Content))
			}
		})
	}
	for _, task := range []struct {
		name   string
		prompt string
		guide  string
	}{
		{"short_lookup", "Find the default size of the result cache.", "Handle short lookups"},
		{"coupled_change", "Fix the table parser and its shared helper, then run the full validation suite.", "tightly coupled edits, and final integrated verification yourself"},
		{"independent_evidence", "Investigate error propagation in the CLI and library independently, then compare the evidence.", "Delegate self-contained work that can gather evidence independently or benefits from separate context"},
		{"explicit_delegation", "Delegate the compatibility audit to a reviewer before changing the parser.", "Follow user and project delegation requirements"},
	} {
		t.Run(task.name, func(t *testing.T) {
			for _, dynamic := range []bool{false, true} {
				request, _ := run(dynamic, task.prompt)
				assert.Contains(t, request.messages[0].Content, task.guide)
				assert.Contains(t, request.messages[0].Content, "report what remains unverified")
				var delegationDescription string
				for _, definition := range request.tools {
					if definition.Name == "dispatch_subagent" {
						delegationDescription = definition.Description
						break
					}
				}
				require.Contains(t, delegationDescription, "other children take exclusive turns")
				t.Logf("dynamic=%t schemas=%d schema_bytes=%d system_prompt_bytes=%d guidance=%q", dynamic, len(request.tools), r4ToolSchemaBytes(t, request.tools), len(request.messages[0].Content), task.guide)
			}
		})
	}
}

const compactToolVisibilityLimitForTest = 12

type coldBuildCatalogEntry struct {
	name string
}

func (entry coldBuildCatalogEntry) Name() string { return entry.name }
func (coldBuildCatalogEntry) Description() string {
	return "Run a clean compilation and full verification from a cold cache."
}
func (coldBuildCatalogEntry) Execute(context.Context, tools.ToolCall) (*tools.ToolResult, error) {
	return nil, fmt.Errorf("catalog fixture must not be executed")
}

func TestDefaultCLIProjectsEligibleProcessSessionForColdBuilds(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, permitted := range []bool{true, false} {
		t.Run(map[bool]string{true: "permitted", false: "excluded"}[permitted], func(t *testing.T) {
			ctx := t.Context()
			cfg := newAssembleTestConfig(t)
			if !permitted {
				cfg.Tools.Builtin = []string{"read", "bash", "git_status"}
			}
			cfg.Runtime.PreferredTools = []string{"git_status"}
			assembly, err := AssembleAgent(ctx, cfg, "openai", "cold-build-disclosure", io.Discard, WithApproveMode(ApproveAuto))
			require.NoError(t, err)
			t.Cleanup(assembly.Cleanup)
			for index := range 35 {
				require.NoError(t, assembly.ToolRegistry.Register(ctx, coldBuildCatalogEntry{name: fmt.Sprintf("a_similar_%02d", index)}))
			}
			model := &r4CompactVisibilityRecordingModel{}
			assembly.LoopAgent.SetModel(model)
			_, err = assembly.LoopAgent.Run(ctx, core.Submission{Content: coldBuildCatalogEntry{}.Description()})
			require.NoError(t, err)
			calls := model.snapshot()
			require.Len(t, calls, 1)
			require.Len(t, calls[0].tools, 30)
			visible := make(map[string]bool, 30)
			for _, definition := range calls[0].tools {
				visible[definition.Name] = true
			}
			require.True(t, visible["git_status"], "explicit preference retains its seat")
			require.Equal(t, permitted, visible[tools.ProcessSessionToolName])
			prompt := calls[0].messages[0].Content
			if permitted {
				require.Contains(t, prompt, "process_session start for cold builds")
				require.Contains(t, prompt, "wait_ms")
				require.Contains(t, prompt, "exit_code")
			} else {
				require.NotContains(t, prompt, tools.ProcessSessionToolName)
			}
		})
	}
}

func TestDefaultCLIProjectsCoreToolsForGeneralWork(t *testing.T) {
	t.Chdir(t.TempDir())
	const feature = "Add a small command to export per-run statistics, follow existing CLI conventions, update help, test default and explicit flags, and keep existing users working."
	for _, work := range []struct {
		name       string
		prompt     string
		preference []string
		required   []string
	}{
		{
			name: "bugfix", prompt: "Trace an intermittent failure in the configuration loader, reproduce it with a focused regression test, fix the smallest cause and then run the affected package and broader checks.",
			required: []string{"read", "edit", "write", "bash", "grep"},
		},
		{
			name: "review", prompt: "Review the changes on this branch for compatibility and error handling. Compare the changes with the base revision, inspect affected call sites, and verify findings with focused tests. Report reproducible findings.",
			required: []string{"read", "bash", "grep", "git_diff", "git_status"},
		},
		{
			name: "feature", prompt: feature,
			required: []string{"read", "edit", "write", "bash", "grep"},
		},
		{
			name: "feature with preference", prompt: feature, preference: []string{"git_diff"},
			required: []string{"read", "edit", "bash", "grep", "git_diff"},
		},
	} {
		t.Run(work.name, func(t *testing.T) {
			cfg := newAssembleTestConfig(t)
			cfg.Runtime.PreferredTools = work.preference
			ctx := t.Context()
			assembly, err := AssembleAgent(ctx, cfg, "openai", "stock-selection-fixture", io.Discard, WithApproveMode(ApproveAuto))
			require.NoError(t, err)
			t.Cleanup(assembly.Cleanup)
			model := &r4CompactVisibilityRecordingModel{}
			assembly.LoopAgent.SetModel(model)
			_, err = assembly.LoopAgent.Run(ctx, core.Submission{Content: work.prompt})
			require.NoError(t, err)
			calls := model.snapshot()
			require.Len(t, calls, 1)
			require.Len(t, calls[0].tools, 30)
			names := make([]string, 0, len(calls[0].tools))
			for _, definition := range calls[0].tools {
				names = append(names, definition.Name)
			}
			t.Logf("schemas=%d schema_bytes=%d system_prompt_bytes=%d names=%v", len(names), r4ToolSchemaBytes(t, calls[0].tools), len(calls[0].messages[0].Content), names)
			require.Contains(t, names, "tool_search")
			for _, name := range work.required {
				require.Contains(t, names, name)
			}
		})
	}
}

func TestManagedChildGuidesVerificationWithinItsVisibleTools(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, test := range []struct {
		name        string
		toolNames   []string
		shortChecks bool
		process     bool
	}{
		{name: "synchronous", toolNames: []string{"read", "bash", "grep"}, shortChecks: true},
		{name: "process session", toolNames: []string{"bash", "process_session"}, process: true},
		{name: "read only", toolNames: []string{"read", "grep"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			cfg := newAssembleTestConfig(t)
			cfg.MCP.Loading = "lazy"
			assembly, err := AssembleAgent(ctx, cfg, "openai", "child-guidance-fixture", io.Discard, WithApproveMode(ApproveAuto), func(c *assembleConfig) {
				c.childToolNames = test.toolNames
				c.managedChild = true
			})
			require.NoError(t, err)
			t.Cleanup(assembly.Cleanup)
			ctx, lease, err := assembly.dynamicRuntime.AcquireRun(ctx)
			require.NoError(t, err)
			defer lease.Release()
			model := &r4CompactVisibilityRecordingModel{}
			assembly.LoopAgent.SetModel(model)
			_, err = assembly.LoopAgent.Run(ctx, core.Submission{Content: "Verify the change and report the evidence."})
			require.NoError(t, err)
			calls := model.snapshot()
			require.Len(t, calls, 1)
			names := make([]string, 0, len(calls[0].tools))
			for _, definition := range calls[0].tools {
				names = append(names, definition.Name)
			}
			require.ElementsMatch(t, test.toolNames, names)
			prompt := calls[0].messages[0].Content
			require.NotContains(t, prompt, "dispatch_subagent", "the restricted prompt must not advertise missing tools")
			if test.shortChecks {
				require.Contains(t, prompt, "return longer verification to the parent")
				require.Contains(t, prompt, "cold builds")
				require.NotContains(t, prompt, "process_session")
			} else {
				require.NotContains(t, prompt, "return longer verification to the parent")
			}
			if test.process {
				require.Contains(t, prompt, "process_session start for cold builds")
				require.Contains(t, prompt, "exit_code")
			}
		})
	}
}

func r4ToolSchemaBytes(t *testing.T, definitions []llm.ToolDefinition) int {
	t.Helper()
	encoded, err := json.Marshal(definitions)
	require.NoError(t, err)
	return len(encoded)
}
