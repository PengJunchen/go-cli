package cli

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pengjunchen/go-cli/internal/approval"
	"github.com/pengjunchen/go-cli/internal/config"
	"github.com/pengjunchen/go-cli/internal/core"
	"github.com/pengjunchen/go-cli/internal/llm"
	"github.com/pengjunchen/go-cli/internal/mock"
)

func TestTrustedProjectToolPreferencesReachDefaultAndEdgeRequests(t *testing.T) {
	for _, profile := range []string{"default", "edge"} {
		t.Run(profile, func(t *testing.T) {
			root, home := t.TempDir(), t.TempDir()
			t.Chdir(root)
			t.Setenv("HOME", home)
			writeProjectSkill(t, filepath.Join(root, ".go-cli.yaml"), "runtime:\n  profile: "+profile+"\n  preferred_tools:\n    - web_fetch\n    - nonexistent_tool\n")
			trustPath := filepath.Join(home, ".config", "go-cli", "trust.json")
			require.NoError(t, os.MkdirAll(filepath.Dir(trustPath), 0o700))
			manager := approval.NewDefaultTrustManager(approval.NewFileTrustStore(trustPath))
			ctx := context.Background()
			untrusted, err := config.LoadTrustedWithManager(ctx, manager)
			require.NoError(t, err)
			require.Empty(t, untrusted.Runtime.PreferredTools)
			snapshot := untrusted.CapturedProjectSourcesForGrant()
			require.NotNil(t, snapshot)
			frozen, ok := manager.(approval.FrozenProjectSourceTrust)
			require.True(t, ok)
			require.NoError(t, frozen.TrustProjectSourceSnapshot(ctx, snapshot))
			cfg, err := config.LoadTrustedWithManager(ctx, manager)
			require.NoError(t, err)
			require.Equal(t, []string{"web_fetch", "nonexistent_tool"}, cfg.Runtime.PreferredTools)
			base := newAssembleTestConfig(t)
			cfg.Provider = base.Provider
			isolateCLITestStorage(cfg, root)
			assembly, err := AssembleAgent(ctx, cfg, "openai", "preferred-tool-fixture", io.Discard, WithApproveMode(ApproveAuto))
			require.NoError(t, err)
			t.Cleanup(assembly.Cleanup)
			if assembly.dynamicRuntime != nil {
				var lease core.RunGenerationLease
				ctx, lease, err = assembly.dynamicRuntime.AcquireRun(ctx)
				require.NoError(t, err)
				defer lease.Release()
			}
			selection := capturePreferredToolRequest(ctx, t, assembly, "captured trusted project tool selection")
			require.Contains(t, selection, "tool_search")
			require.Contains(t, selection, "web_fetch")
			require.NotContains(t, selection, "nonexistent_tool")
			if profile == "edge" {
				require.Len(t, selection, compactToolVisibilityLimitForTest)
			} else {
				require.Len(t, selection, 30)
			}
		})
	}
}

func TestDynamicToolPreferencesPublishOnlyAtAnIdleBoundary(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Chdir(t.TempDir())
	cfg := newAssembleTestConfig(t)
	cfg.Runtime.Profile = "edge"
	cfg.Runtime.PreferredTools = []string{"web_fetch"}
	current := cfg
	ctx := WithRuntimeConfigLoader(context.Background(), func(context.Context) (*config.Config, error) { return current, nil })
	assembly, err := AssembleAgent(ctx, cfg, "openai", "preferred-tool-refresh", io.Discard, WithApproveMode(ApproveAuto))
	require.NoError(t, err)
	t.Cleanup(assembly.Cleanup)
	before, err := assembly.CapabilityStatus(ctx)
	require.NoError(t, err)
	pinned, lease, err := assembly.dynamicRuntime.AcquireRun(ctx)
	require.NoError(t, err)
	defer lease.Release()
	require.Contains(t, capturePreferredToolRequest(pinned, t, assembly, "initial preference captured"), "web_fetch")
	next := *cfg
	next.Runtime.PreferredTools = []string{"git_revert"}
	current = &next
	deadline, cancel := context.WithTimeout(ctx, time.Millisecond)
	defer cancel()
	require.ErrorIs(t, assembly.ReloadCapabilities(deadline), context.DeadlineExceeded)
	require.Contains(t, capturePreferredToolRequest(pinned, t, assembly, "pinned preference captured"), "web_fetch")
	lease.Release()
	require.NoError(t, assembly.ReloadCapabilities(ctx))
	after, err := assembly.CapabilityStatus(ctx)
	require.NoError(t, err)
	require.NotEqual(t, before.Generation, after.Generation)
	nextRun, nextLease, err := assembly.dynamicRuntime.AcquireRun(ctx)
	require.NoError(t, err)
	defer nextLease.Release()
	selected := capturePreferredToolRequest(nextRun, t, assembly, "reloaded preference captured")
	require.Contains(t, selected, "git_revert")
	require.NotContains(t, selected, "web_fetch")
}

func capturePreferredToolRequest(ctx context.Context, t *testing.T, assembly *AgentAssembly, reply string) []string {
	t.Helper()
	model := mock.NewMockLLMServer(mock.NewConversationTemplate("tool-preferences", "capture preferred tool schemas",
		mock.ConversationTurn{AssistantContent: reply},
	))
	assembly.LoopAgent.SetModel(model)
	_, err := assembly.LoopAgent.Run(ctx, core.Submission{Content: "perform generic work"})
	require.NoError(t, err)
	requests := model.CallLog()
	require.Len(t, requests, 1)
	options := llm.GenerationOptions{}
	for _, option := range requests[0].Options {
		option(&options)
	}
	names := make([]string, 0, len(options.Tools))
	for _, definition := range options.Tools {
		names = append(names, definition.Name)
	}
	return names
}
