package config

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStableToolPrefixIsOptInAndCanBeDisabledByAnOverlay(t *testing.T) {
	base := defaultConfig()
	require.Nil(t, base.Runtime.StableToolPrefix)
	var enabled Config
	require.NoError(t, UnmarshalConfig([]byte("runtime:\n  stable_tool_prefix: true\n"), ConfigFormatYAML, &enabled))
	base = mergeConfigs(base, &enabled)
	require.True(t, *base.Runtime.StableToolPrefix)
	var disabled Config
	require.NoError(t, UnmarshalConfig([]byte(`{"runtime":{"stable_tool_prefix":false}}`), ConfigFormatJSON, &disabled))
	require.False(t, *mergeConfigs(base, &disabled).Runtime.StableToolPrefix)
	require.ErrorContains(t, UnmarshalConfig([]byte(`{"runtime":{"stable_tool_prefix":"true"}}`), ConfigFormatJSON, &disabled), "stable_tool_prefix")
}
