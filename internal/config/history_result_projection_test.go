package config

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHistoryResultProjectionCanBeDisabledByAnOverlay(t *testing.T) {
	base := defaultConfig()
	require.Nil(t, base.Runtime.HistoryResultProjection)
	var enabled Config
	require.NoError(t, UnmarshalConfig([]byte("runtime:\n  history_result_projection: true\n"), ConfigFormatYAML, &enabled))
	base = mergeConfigs(base, &enabled)
	require.True(t, *base.Runtime.HistoryResultProjection)
	var disabled Config
	require.NoError(t, UnmarshalConfig([]byte(`{"runtime":{"history_result_projection":false}}`), ConfigFormatJSON, &disabled))
	require.False(t, *mergeConfigs(base, &disabled).Runtime.HistoryResultProjection)
}
