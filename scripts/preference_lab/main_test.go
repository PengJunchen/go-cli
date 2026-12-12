package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRunMeasuresRealWireSchemasAndHoldsBackUnvalidatedCandidates(t *testing.T) {
	root := t.TempDir()
	previousCWD, err := os.Getwd()
	require.NoError(t, err)
	canonicalRoot, err := filepath.EvalSymlinks(root)
	require.NoError(t, err)
	t.Setenv("HOME", t.TempDir())
	input := writeScenarioFile(t, root, scenarioFile{
		SchemaVersion: 1,
		ProjectID:     "fixture-project",
		Profile:       "edge",
		Baseline:      []string{"git_push", "git_stash_pop"},
		Development: []task{
			{ID: "dev-a", Prompt: "Review the repository and describe available recovery options.", RequiredTools: []string{"git_revert"}},
			{ID: "dev-b", Prompt: "Provide a short repository assessment before any change.", RequiredTools: []string{"git_revert"}},
			{ID: "dev-c", Prompt: "Summarize how an earlier committed change could be undone.", RequiredTools: []string{"git_revert"}},
		},
		Holdout: []task{
			{ID: "hold-a", Prompt: "Explain how an approved earlier commit could be undone.", RequiredTools: []string{"git_revert"}},
			{ID: "hold-b", Prompt: "Give a safe recovery plan for the last committed change.", RequiredTools: []string{"git_revert"}},
			{ID: "hold-c", Prompt: "Describe reverting an unwanted commit without changing files now.", RequiredTools: []string{"git_revert"}},
		},
	})
	campaign := filepath.Join(root, "evidence")

	result, err := run(context.Background(), options{Root: root, Scenarios: input, Campaign: campaign})
	require.NoError(t, err)
	require.Equal(t, hashBytes([]byte(canonicalRoot)), result.WorkspaceSHA256)
	currentCWD, err := os.Getwd()
	require.NoError(t, err)
	require.Equal(t, previousCWD, currentCWD, "workspace binding must restore the caller directory")
	require.Equal(t, decisionAccepted, result.Decision)
	require.Equal(t, 12, result.VisibilityLimit)
	require.Equal(t, []string{"git_revert", "git_push", "git_stash_pop"}, result.Recommended)
	require.Greater(t, result.Development.Coverage, result.BaselineDevelopment.Coverage)
	require.NotNil(t, result.Holdout)
	require.Greater(t, result.Holdout.Coverage, result.BaselineHoldout.Coverage)
	require.NotEmpty(t, result.CatalogSHA256)
	require.Len(t, result.Development.Tasks, 3)
	require.Len(t, result.Holdout.Tasks, 3)
	for _, measured := range append(result.BaselineDevelopment.Tasks, result.Holdout.Tasks...) {
		require.Equal(t, 12, measured.SchemaCount)
		require.Greater(t, measured.SchemaBytes, 0)
		require.NotEmpty(t, measured.SchemaSHA256)
	}

	config, err := os.ReadFile(filepath.Join(campaign, "round-001", "recommendation.yaml"))
	require.NoError(t, err)
	require.Contains(t, string(config), "git_revert")
	rollback, err := os.ReadFile(filepath.Join(campaign, "round-001", "rollback.yaml"))
	require.NoError(t, err)
	require.Contains(t, string(rollback), "git_push")
	data, err := os.ReadFile(filepath.Join(campaign, "round-001", "report.json"))
	require.NoError(t, err)
	var persisted report
	require.NoError(t, json.Unmarshal(data, &persisted))
	require.Equal(t, result, persisted)
	require.NotContains(t, string(data), "Review the repository")

	reused := readScenarioFromFile(t, input)
	reused.Baseline = result.Recommended
	reused.Development = repeatedTasks("new-dev", "a fresh repository recovery scenario", "git_revert", 3)
	input = writeScenarioFile(t, root, reused)
	_, err = run(context.Background(), options{Root: root, Scenarios: input, Campaign: campaign})
	require.ErrorContains(t, err, "holdout has already been used")
}

func TestRunRejectsIncompleteOrInvalidEvidenceBeforeCreatingCampaign(t *testing.T) {
	for _, test := range []struct {
		name string
		data scenarioFile
		want string
	}{
		{
			name: "missing holdout",
			data: scenarioFile{SchemaVersion: 1, ProjectID: "p", Profile: "default", Development: repeatedTasks("dev", "inspect", "read", 3)},
			want: "at least 3 holdout tasks are required",
		},
		{
			name: "overlapping task IDs",
			data: scenarioFile{
				SchemaVersion: 1, ProjectID: "p", Profile: "default",
				Development: repeatedTasks("dev", "inspect one", "read", 3),
				Holdout:     []task{{ID: "deva", Prompt: "inspect duplicate", RequiredTools: []string{"read"}}, {ID: "hold-b", Prompt: "inspect two", RequiredTools: []string{"read"}}, {ID: "hold-c", Prompt: "inspect three", RequiredTools: []string{"read"}}},
			},
			want: "task IDs must be unique across development and holdout",
		},
		{
			name: "unknown required tool",
			data: scenarioFile{
				SchemaVersion: 1, ProjectID: "p", Profile: "default",
				Development: []task{{ID: "dev-a", Prompt: "inspect", RequiredTools: []string{"missing_tool"}}, {ID: "dev-b", Prompt: "inspect a", RequiredTools: []string{"read"}}, {ID: "dev-c", Prompt: "inspect b", RequiredTools: []string{"read"}}},
				Holdout:     repeatedTasks("hold", "review", "read", 3),
			},
			want: "required tool \"missing_tool\" is not registered",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			input := writeScenarioFile(t, root, test.data)
			campaign := filepath.Join(root, "evidence")
			_, err := run(context.Background(), options{Root: root, Scenarios: input, Campaign: campaign})
			require.ErrorContains(t, err, test.want)
			_, statErr := os.Stat(campaign)
			require.True(t, os.IsNotExist(statErr), "invalid data must not create measurement evidence")
		})
	}
}

func TestRunUsesAcceptedCandidateAsNextRoundIncumbent(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	campaign := filepath.Join(root, "evidence")
	firstInput := writeScenarioFile(t, root, scenarioFile{
		SchemaVersion: 1, ProjectID: "fixture-project", Profile: "edge",
		Baseline:    []string{"git_push", "git_stash_pop"},
		Development: []task{{ID: "r1-dev-a", Prompt: "review recovery plan alpha", RequiredTools: []string{"git_revert"}}, {ID: "r1-dev-b", Prompt: "review recovery plan beta", RequiredTools: []string{"git_revert"}}, {ID: "r1-dev-c", Prompt: "review recovery plan gamma", RequiredTools: []string{"git_revert"}}},
		Holdout:     []task{{ID: "r1-hold-a", Prompt: "holdout recovery plan alpha", RequiredTools: []string{"git_revert"}}, {ID: "r1-hold-b", Prompt: "holdout recovery plan beta", RequiredTools: []string{"git_revert"}}, {ID: "r1-hold-c", Prompt: "holdout recovery plan gamma", RequiredTools: []string{"git_revert"}}},
	})
	first, err := run(context.Background(), options{Root: root, Scenarios: firstInput, Campaign: campaign})
	require.NoError(t, err)
	require.Equal(t, decisionAccepted, first.Decision)

	secondInput := writeScenarioFile(t, root, scenarioFile{
		SchemaVersion: 1, ProjectID: "fixture-project", Profile: "edge",
		Development: []task{{ID: "r2-dev-a", Prompt: "inspect reset capability alpha", RequiredTools: []string{"git_reset"}}, {ID: "r2-dev-b", Prompt: "inspect reset capability beta", RequiredTools: []string{"git_reset"}}, {ID: "r2-dev-c", Prompt: "inspect reset capability gamma", RequiredTools: []string{"git_reset"}}},
		Holdout:     []task{{ID: "r2-hold-a", Prompt: "holdout reset capability alpha", RequiredTools: []string{"git_reset"}}, {ID: "r2-hold-b", Prompt: "holdout reset capability beta", RequiredTools: []string{"git_reset"}}, {ID: "r2-hold-c", Prompt: "holdout reset capability gamma", RequiredTools: []string{"git_reset"}}},
	})
	second, err := run(context.Background(), options{Root: root, Scenarios: secondInput, Campaign: campaign})
	require.NoError(t, err)
	require.Equal(t, 2, second.Round)
	require.Equal(t, decisionAccepted, second.Decision)
	require.Equal(t, first.Recommended, second.BaselinePreferredTools, "the campaign's accepted candidate is its next incumbent")
	require.Contains(t, second.Recommended, "git_reset")
	require.Contains(t, second.Recommended, "git_revert", "an accepted development gain must remain in later projections")
	for _, item := range second.Development.Tasks {
		require.Contains(t, item.Visible, item.RequiredTools[0], "the accepted second-round projection must retain each development gain")
	}

	thirdInput := writeScenarioFile(t, root, scenarioFile{
		SchemaVersion: 1, ProjectID: "fixture-project", Profile: "edge",
		Development: repeatedTasks("r3-dev", "inspect repository recovery", "git_merge", 3),
		Holdout:     repeatedTasks("r3-hold", "validate repository recovery", "git_merge", 3),
	})
	third, err := run(context.Background(), options{Root: root, Scenarios: thirdInput, Campaign: campaign})
	require.NoError(t, err)
	require.Equal(t, decisionRejected, third.Decision)
	require.Contains(t, third.RejectionReasons, "no generated candidate passed the development quality gates")
	require.Nil(t, third.Holdout, "a candidate that drops an accepted development guard must not reach holdout")
	require.Len(t, third.BaselineDevelopment.Tasks, 9, "later rounds replay previously accepted development guards")
	for _, item := range third.BaselineDevelopment.Tasks[:6] {
		require.Contains(t, item.Visible, item.RequiredTools[0], "the accepted incumbent must retain both historical gains")
	}
	for _, item := range third.BaselineDevelopment.Tasks {
		require.NotContains(t, item.ID, "hold", "holdout samples must never enter the development guard set")
	}
	require.NotEmpty(t, third.Candidates)
	for _, candidate := range third.Candidates {
		require.False(t, candidate.Eligible, "no edge candidate may trade off the two old gains for git_merge")
	}

	fourthInput := writeScenarioFile(t, root, scenarioFile{
		SchemaVersion: 1, ProjectID: "fixture-project", Profile: "edge",
		Development: repeatedTasks("r4-dev", "inspect one new recovery option", "git_diff", 3),
		Holdout: []task{
			{ID: "r4-hold-a", Prompt: "review recovery plan alpha", RequiredTools: []string{"git_revert"}},
			{ID: "r4-hold-b", Prompt: "a fresh holdout prompt beta", RequiredTools: []string{"git_revert"}},
			{ID: "r4-hold-c", Prompt: "a fresh holdout prompt gamma", RequiredTools: []string{"git_revert"}},
		},
	})
	_, err = run(context.Background(), options{Root: root, Scenarios: fourthInput, Campaign: campaign})
	require.ErrorContains(t, err, "previous development sample cannot be used as holdout")
}

func TestRunRejectsStateMutationThatDoesNotMatchLastReport(t *testing.T) {
	root := t.TempDir()
	campaign := filepath.Join(root, "evidence")
	input := writeScenarioFile(t, root, scenarioFile{
		SchemaVersion: 1, ProjectID: "tamper-check", Profile: "edge", Baseline: []string{"git_push", "git_stash_pop"},
		Development: repeatedTasks("dev", "review an approved commit recovery plan", "git_revert", 3),
		Holdout:     repeatedTasks("hold", "validate a separate commit recovery plan", "git_revert", 3),
	})
	first, err := run(context.Background(), options{Root: root, Scenarios: input, Campaign: campaign})
	require.NoError(t, err)
	require.Equal(t, decisionAccepted, first.Decision)

	statePath := filepath.Join(campaign, "state.json")
	data, err := os.ReadFile(statePath)
	require.NoError(t, err)
	var current state
	require.NoError(t, json.Unmarshal(data, &current))
	current.Incumbent = []string{"git_push"}
	current.Holdouts = map[string]bool{}
	current.HoldoutIDs = map[string]bool{}
	current.HoldoutPromptHashes = map[string]bool{}
	data, err = json.Marshal(current)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(statePath, data, 0o600))

	nextInput := writeScenarioFile(t, root, scenarioFile{
		SchemaVersion: 1, ProjectID: "tamper-check", Profile: "edge",
		Development: repeatedTasks("next-dev", "review a new repository operation", "git_reset", 3),
		Holdout:     repeatedTasks("next-hold", "evaluate another repository operation", "git_reset", 3),
	})
	_, err = run(context.Background(), options{Root: root, Scenarios: nextInput, Campaign: campaign})
	require.ErrorContains(t, err, "completed state fingerprint does not match report")
}

func TestRunRejectsNoGainWithoutEmittingAdoptableConfiguration(t *testing.T) {
	root := t.TempDir()
	input := writeScenarioFile(t, root, scenarioFile{
		SchemaVersion: 1,
		ProjectID:     "fixture-project",
		Profile:       "default",
		Development:   repeatedTasks("dev", "read the requested file", "read", 3),
		Holdout:       repeatedTasks("hold", "read a different file", "read", 3),
	})
	campaign := filepath.Join(root, "evidence")

	report, err := run(context.Background(), options{Root: root, Scenarios: input, Campaign: campaign})
	require.NoError(t, err)
	require.Equal(t, decisionRejected, report.Decision)
	require.Contains(t, report.RejectionReasons, "development set shows no missing required tools")
	_, err = os.Stat(filepath.Join(campaign, "round-001", "recommendation.yaml"))
	require.True(t, os.IsNotExist(err))
	rollback, err := os.ReadFile(filepath.Join(campaign, "round-001", "rollback.yaml"))
	require.NoError(t, err)
	require.Contains(t, string(rollback), "preferred_tools: []")
	_, err = run(context.Background(), options{Root: root, Scenarios: input, Campaign: campaign})
	require.ErrorContains(t, err, "development set has already been used")
}

func TestRunRejectsCampaignWithIncompletePreviousRoundEvidence(t *testing.T) {
	root := t.TempDir()
	input := writeScenarioFile(t, root, scenarioFile{
		SchemaVersion: 1, ProjectID: "fixture-project", Profile: "edge",
		Development: repeatedTasks("dev", "read the requested project file", "read", 3),
		Holdout:     repeatedTasks("hold", "read a separate project file", "read", 3),
	})
	campaign := filepath.Join(root, "evidence")
	first, err := run(context.Background(), options{Root: root, Scenarios: input, Campaign: campaign})
	require.NoError(t, err)
	require.Equal(t, decisionRejected, first.Decision)

	reportPath := filepath.Join(campaign, "round-001", "report.json")
	require.NoError(t, os.Remove(reportPath))
	secondInput := writeScenarioFile(t, root, scenarioFile{
		SchemaVersion: 1, ProjectID: "fixture-project", Profile: "edge",
		Development: repeatedTasks("next-dev", "read another project file", "read", 3),
		Holdout:     repeatedTasks("next-hold", "read a different project note", "read", 3),
	})
	_, err = run(context.Background(), options{Root: root, Scenarios: secondInput, Campaign: campaign})
	require.ErrorContains(t, err, "previous round evidence is incomplete or does not match state")
}

func TestRunKeepsDefaultAndEdgeVisibilityLimits(t *testing.T) {
	require.Equal(t, 30, visibilityLimit("default"))
	require.Equal(t, 12, visibilityLimit("edge"))
}

func TestRunBindsAndRestoresWorkspaceWorkingDirectory(t *testing.T) {
	previous, err := os.Getwd()
	require.NoError(t, err)
	workspace := t.TempDir()
	restore, err := bindWorkspace(workspace)
	require.NoError(t, err)
	t.Cleanup(restore)
	current, err := os.Getwd()
	require.NoError(t, err)
	canonicalWorkspace, err := filepath.EvalSymlinks(workspace)
	require.NoError(t, err)
	require.Equal(t, canonicalWorkspace, current)
	restore()
	current, err = os.Getwd()
	require.NoError(t, err)
	require.Equal(t, previous, current)
}

func TestCampaignLockAllowsOnlyOneConcurrentWriter(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "campaign")
	start := make(chan struct{})
	results := make(chan struct {
		unlock func()
		err    error
	}, 2)
	var workers sync.WaitGroup
	for range 2 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			<-start
			unlock, err := acquireCampaignLock(directory)
			results <- struct {
				unlock func()
				err    error
			}{unlock: unlock, err: err}
		}()
	}
	close(start)
	workers.Wait()
	first, second := <-results, <-results
	var release func()
	if first.err == nil {
		release = first.unlock
		require.ErrorContains(t, second.err, "active or stale writer lock")
	} else {
		require.ErrorContains(t, first.err, "active or stale writer lock")
		require.NoError(t, second.err)
		release = second.unlock
	}
	release()

	unlock, err := acquireCampaignLock(directory)
	require.NoError(t, err)
	unlock()
}

func repeatedTasks(prefix, prompt, required string, count int) []task {
	items := make([]task, count)
	for index := range items {
		items[index] = task{ID: prefix + string(rune('a'+index)), Prompt: prompt + " " + string(rune('a'+index)), RequiredTools: []string{required}}
	}
	return items
}

func writeScenarioFile(t *testing.T, root string, input scenarioFile) string {
	t.Helper()
	path := filepath.Join(root, "scenarios.json")
	data, err := json.Marshal(input)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o600))
	return path
}

func readScenarioFromFile(t *testing.T, path string) scenarioFile {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var input scenarioFile
	require.NoError(t, json.Unmarshal(data, &input))
	return input
}
