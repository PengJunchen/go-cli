package main

import (
	"testing"

	"github.com/pengjunchen/go-cli/internal/config"
)

func TestLearningOverridesAreProcessLocalAndExplicit(t *testing.T) {
	on, off := true, false
	source := &config.Config{
		Runtime: config.RuntimeConfig{
			StableToolPrefix: &on, HistoryResultProjection: &off, IncrementalFileContext: &on, PreferredTools: []string{"read"},
		},
		Approval: config.ApprovalConfig{Mode: "deny"},
	}
	overrides := map[string]string{
		"GO_CLI_RUNTIME_STABLE_TOOL_PREFIX":        "false",
		"GO_CLI_RUNTIME_HISTORY_RESULT_PROJECTION": "true",
		"GO_CLI_RUNTIME_INCREMENTAL_FILE_CONTEXT":  "false",
	}
	cfg, err := learningOverrides(source, func(key string) string { return overrides[key] })
	if err != nil {
		t.Fatal(err)
	}
	if *cfg.Runtime.StableToolPrefix || !*cfg.Runtime.HistoryResultProjection || *cfg.Runtime.IncrementalFileContext ||
		!*source.Runtime.StableToolPrefix || *source.Runtime.HistoryResultProjection || !*source.Runtime.IncrementalFileContext ||
		cfg.Approval.Mode != source.Approval.Mode || cfg.Runtime.PreferredTools[0] != "read" {
		t.Fatalf("override changed unrelated configuration or failed to select its booleans: %+v", cfg.Runtime)
	}
	if unchanged, err := learningOverrides(source, func(string) string { return "" }); err != nil || unchanged != source {
		t.Fatalf("absent override changed the configuration: %v", err)
	}
	if _, err := learningOverrides(source, func(string) string { return "unexpected" }); err == nil {
		t.Fatal("invalid override accepted")
	}
}
