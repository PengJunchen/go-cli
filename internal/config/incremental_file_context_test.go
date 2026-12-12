package config

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIncrementalFileContextCanBeDisabledByAnOverlay(t *testing.T) {
	base := defaultConfig()
	require.Nil(t, base.Runtime.IncrementalFileContext)
	var enabled Config
	require.NoError(t, UnmarshalConfig([]byte("runtime:\n  incremental_file_context: true\n"), ConfigFormatYAML, &enabled))
	base = mergeConfigs(base, &enabled)
	require.True(t, *base.Runtime.IncrementalFileContext)
	var disabled Config
	require.NoError(t, UnmarshalConfig([]byte(`{"runtime":{"incremental_file_context":false}}`), ConfigFormatJSON, &disabled))
	require.False(t, *mergeConfigs(base, &disabled).Runtime.IncrementalFileContext)
}
