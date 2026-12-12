package cli

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/pengjunchen/go-cli/internal/config"
)

func TestReloadRequiresRestartForAssemblyScopedRuntimePolicies(t *testing.T) {
	for name, policy := range map[string]func(*config.RuntimeConfig) **bool{
		"adaptive thinking":         func(c *config.RuntimeConfig) **bool { return &c.AdaptiveThinking },
		"history result projection": func(c *config.RuntimeConfig) **bool { return &c.HistoryResultProjection },
		"incremental file context":  func(c *config.RuntimeConfig) **bool { return &c.IncrementalFileContext },
	} {
		t.Run(name, func(t *testing.T) {
			before, after := &config.Config{}, &config.Config{}
			enabled, disabled := true, false
			*policy(&after.Runtime) = &disabled
			require.False(t, coldConfigurationChanged(before, after), "unset and explicit false have identical runtime behavior")
			*policy(&after.Runtime) = &enabled
			require.True(t, coldConfigurationChanged(before, after), "the existing assembly cannot publish a changed policy through reload")
		})
	}
}
