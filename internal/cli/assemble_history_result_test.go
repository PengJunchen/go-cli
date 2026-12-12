package cli

import (
	"io"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/pengjunchen/go-cli/internal/config"
	"github.com/pengjunchen/go-cli/internal/tools"
)

func TestAssembleAgentHistoryResultProjectionIsOptIn(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		cfg := newAssembleTestConfig(t)
		if enabled {
			var overlay config.Config
			require.NoError(t, config.UnmarshalConfig([]byte("runtime:\n  history_result_projection: true\n"), config.ConfigFormatYAML, &overlay))
			cfg.Runtime = overlay.Runtime
		}
		assembly, err := AssembleAgent(t.Context(), cfg, "openai", "test-model", io.Discard)
		require.NoError(t, err)
		t.Cleanup(assembly.Cleanup)
		definition, err := assembly.ToolRegistry.Get(t.Context(), tools.HistoryResultToolName)
		if enabled {
			require.NoError(t, err)
			require.True(t, tools.IsHistoryResultTool(definition))
			require.True(t, tools.HistoryResultSourceAllowed(definition, "bash"))
			require.NoError(t, assembly.PlanCtrl.Enter(t.Context(), "test source scope"))
			require.False(t, tools.HistoryResultSourceAllowed(definition, "bash"))
			require.True(t, tools.HistoryResultSourceAllowed(definition, "read"))
		} else {
			require.Error(t, err)
		}
	}
}
