package config

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPreferredToolsOverlayCanClearTheInheritedList(t *testing.T) {
	base := defaultConfig()
	base.Runtime.PreferredTools = []string{"read", "mcp__docs__lookup"}
	for _, test := range []struct {
		name   string
		input  string
		format ConfigFormat
		want   []string
	}{
		{"omitted", "runtime:\n  dynamic: true\n", ConfigFormatYAML, base.Runtime.PreferredTools},
		{"override", "runtime:\n  preferred_tools:\n    - git_status\n", ConfigFormatYAML, []string{"git_status"}},
		{"clear YAML", "runtime:\n  preferred_tools: []\n", ConfigFormatYAML, []string{}},
		{"clear spaced YAML", "runtime:\n  preferred_tools: [ ]\n", ConfigFormatYAML, []string{}},
		{"clear JSON", `{"runtime":{"preferred_tools":[]}}`, ConfigFormatJSON, []string{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var overlay Config
			require.NoError(t, UnmarshalConfig([]byte(test.input), test.format, &overlay))
			require.Equal(t, test.want, mergeConfigs(base, &overlay).Runtime.PreferredTools)
		})
	}
}

func TestPreferredToolsValidation(t *testing.T) {
	cfg := defaultConfig()
	cfg.Runtime.PreferredTools = []string{"git_status", "mcp__docs__lookup"}
	require.NoError(t, NewDefaultValidator().Validate(*cfg))
	for _, preferred := range [][]string{
		{"mcp__docs__*"},
		{"read", "read"},
		{""},
		make([]string, 17),
	} {
		cfg.Runtime.PreferredTools = preferred
		require.ErrorContains(t, NewDefaultValidator().Validate(*cfg), "runtime.preferred_tools")
	}
}

func TestEmptyYAMLFlowListMaintainsScalarAndExistingListSemantics(t *testing.T) {
	base := defaultConfig()
	base.Tools.Builtin = []string{"read"}
	var overlay Config
	require.NoError(t, UnmarshalConfig([]byte("agent:\n  system_prompt: '[]'\ntools:\n  builtin: []\n"), ConfigFormatYAML, &overlay))
	require.Equal(t, "[]", overlay.Agent.SystemPrompt)
	require.Equal(t, []string{}, overlay.Tools.Builtin)
	require.Equal(t, base.Tools.Builtin, mergeConfigs(base, &overlay).Tools.Builtin)
	for _, quoted := range []string{"'[]'", `"[]"`, "'[ ]'"} {
		require.ErrorContains(t, UnmarshalConfig([]byte("runtime:\n  preferred_tools: "+quoted+"\n"), ConfigFormatYAML, &overlay), "preferred_tools")
	}
}
