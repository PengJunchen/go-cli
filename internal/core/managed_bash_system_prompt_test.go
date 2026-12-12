package core

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/pengjunchen/go-cli/internal/tools"
)

func TestManagedBashPromptDefersColdAndUnknownVerification(t *testing.T) {
	ctx := t.Context()
	manager, err := tools.NewLocalProcessSessionManager(ctx, tools.ProcessSessionManagerConfig{
		OwnerID: "owner", WorkspaceID: "workspace", Workdir: t.TempDir(), Sandbox: tools.AllowAllSandbox{},
		ScopeResolver: func(_ context.Context) (tools.ProcessSessionScope, error) {
			return tools.ProcessSessionScope{OwnerID: "owner", WorkspaceID: "workspace", RunID: "run"}, nil
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, manager.Close(context.Background())) })
	registry := tools.NewMiddlewareToolRegistry(tools.NewDefaultToolRegistry())
	require.NoError(t, tools.RegisterDefaults(ctx, registry,
		tools.WithRegisteredBuiltinWhitelist([]string{"bash", tools.ProcessSessionToolName}),
		tools.WithRegisteredProcessSessionManager(manager),
	))
	require.NoError(t, registry.SetPreparedToolPolicy(func(context.Context, tools.PreparedPolicyRequest) (tools.PreparedPolicyDecision, error) {
		return tools.PreparedPolicyDecision{}, tools.ErrPreparedToolPolicyDenied
	}))
	require.NoError(t, registry.SetPreparedToolStages(tools.PreparedToolStages{}))
	bash, err := registry.Get(ctx, "bash")
	require.NoError(t, err)
	process, err := registry.Get(ctx, tools.ProcessSessionToolName)
	require.NoError(t, err)
	require.True(t, tools.IsPreparedStockToolDefinition(bash, "bash"))
	require.True(t, tools.IsPreparedStockToolDefinition(process, tools.ProcessSessionToolName))
	builder := NewDefaultSystemPromptBuilder()
	for _, tc := range []struct {
		name    string
		tools   []tools.ToolDefinition
		managed bool
		want    bool
	}{
		{name: "managed foreground Bash", tools: []tools.ToolDefinition{bash}, managed: true, want: true},
		{name: "parent foreground Bash", tools: []tools.ToolDefinition{bash}},
		{name: "managed trusted session", tools: []tools.ToolDefinition{bash, process}, managed: true},
		{name: "managed untrusted session", tools: []tools.ToolDefinition{bash, &nameDescTool{name: tools.ProcessSessionToolName}}, managed: true, want: true},
		{name: "managed untrusted Bash", tools: []tools.ToolDefinition{&nameDescTool{name: "bash"}}, managed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prompt := builder.Build(t.Context(), SystemPromptOptions{Tools: tc.tools, ManagedChild: tc.managed})
			if !tc.want {
				require.NotContains(t, prompt, "first builds and first tests")
				require.NotContains(t, prompt, "return longer verification to the parent")
				return
			}
			for _, phrase := range []string{
				"Keep Bash checks in the foreground and within its synchronous window",
				"first builds and first tests as cold starts, even for a single test",
				"trusted recent evidence shows the same target finished quickly",
				"cold builds, longer checks, or unknown runtimes",
				"return longer verification to the parent before starting",
				"exact command, working directory, expected evidence, and unverified status",
				"Report timeouts as incomplete",
			} {
				require.Contains(t, prompt, phrase)
			}
		})
	}
}
