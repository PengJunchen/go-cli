package config

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAdaptiveThinkingConfigurationIsOptInAndSupportsDisabling(t *testing.T) {
	base := defaultConfig()
	require.Nil(t, base.Runtime.AdaptiveThinking)
	var override Config
	require.NoError(t, UnmarshalConfig([]byte("runtime:\n  adaptive_thinking: true\n"), ConfigFormatYAML, &override))
	base = mergeConfigs(base, &override)
	require.True(t, *base.Runtime.AdaptiveThinking)
	require.NoError(t, UnmarshalConfig([]byte(`{"runtime":{"adaptive_thinking":false}}`), ConfigFormatJSON, &override))
	require.False(t, *mergeConfigs(base, &override).Runtime.AdaptiveThinking)
}
