package main

import (
	"fmt"

	"github.com/pengjunchen/go-cli/internal/config"
)

// learningOverrides layers the process-local experiment settings over the
// already verified configuration. It grants no project-source authority.
func learningOverrides(base *config.Config, lookup func(string) string) (*config.Config, error) {
	stableKey := "GO_CLI_RUNTIME_STABLE_TOOL_PREFIX"
	historyKey := "GO_CLI_RUNTIME_HISTORY_RESULT_PROJECTION"
	incrementalKey := "GO_CLI_RUNTIME_INCREMENTAL_FILE_CONTEXT"
	stable, history, incremental := lookup(stableKey), lookup(historyKey), lookup(incrementalKey)
	if stable == "" && history == "" && incremental == "" {
		return base, nil
	}
	result := *base
	for _, override := range []struct {
		key, value string
		field      **bool
	}{
		{stableKey, stable, &result.Runtime.StableToolPrefix},
		{historyKey, history, &result.Runtime.HistoryResultProjection},
		{incrementalKey, incremental, &result.Runtime.IncrementalFileContext},
	} {
		switch override.value {
		case "true", "false":
			enabled := override.value == "true"
			*override.field = &enabled
		case "":
		default:
			return nil, fmt.Errorf("%s must be true or false", override.key)
		}
	}
	return &result, nil
}
