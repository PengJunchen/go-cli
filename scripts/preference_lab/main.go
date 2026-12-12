// preference_lab measures tool-schema visibility with the real CLI assembly.
// Its scripted provider is hosted on localhost and never returns tool calls.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	cliapp "github.com/pengjunchen/go-cli/internal/cli"
	"github.com/pengjunchen/go-cli/internal/config"
	"github.com/pengjunchen/go-cli/internal/core"
	"github.com/pengjunchen/go-cli/internal/tools"
)

const (
	maxScenarioBytes = 4 << 20
	maxScenarios     = 256
	maxPromptBytes   = 32 << 10
	maxWireBytes     = 8 << 20
	maxPreferences   = 16
	byteSlackMin     = 1024
	byteSlackPct     = 10
	decisionAccepted = "accepted"
	decisionRejected = "rejected"
)

type options struct {
	Root      string
	Scenarios string
	Campaign  string
}

type scenarioFile struct {
	SchemaVersion int      `json:"schema_version"`
	ProjectID     string   `json:"project_id"`
	Profile       string   `json:"profile"`
	Baseline      []string `json:"baseline_preferred_tools,omitempty"`
	Development   []task   `json:"development"`
	Holdout       []task   `json:"holdout"`
}

type task struct {
	ID            string   `json:"id"`
	Prompt        string   `json:"prompt"`
	RequiredTools []string `json:"required_tools"`
}

type taskMetric struct {
	ID            string   `json:"id"`
	PromptSHA256  string   `json:"prompt_sha256"`
	RequiredTools []string `json:"required_tools"`
	Visible       []string `json:"visible_required_tools"`
	SchemaTools   []string `json:"schema_tools"`
	SchemaCount   int      `json:"schema_count"`
	SchemaBytes   int      `json:"schema_bytes"`
	SchemaSHA256  string   `json:"schema_sha256"`
}

type metrics struct {
	Tasks           []taskMetric `json:"tasks"`
	RequiredCount   int          `json:"required_tool_count"`
	VisibleCount    int          `json:"visible_required_tool_count"`
	Coverage        float64      `json:"coverage"`
	MeanSchemaBytes int          `json:"mean_schema_bytes"`
	MaxSchemaBytes  int          `json:"max_schema_bytes"`
}

type candidate struct {
	Tools    []string `json:"preferred_tools"`
	ID       string   `json:"id"`
	Metrics  metrics  `json:"development"`
	Eligible bool     `json:"eligible"`
	Reasons  []string `json:"reasons,omitempty"`
}

type report struct {
	SchemaVersion          int         `json:"schema_version"`
	Round                  int         `json:"round"`
	ProjectID              string      `json:"project_id"`
	Profile                string      `json:"profile"`
	WorkspaceSHA256        string      `json:"workspace_sha256"`
	VisibilityLimit        int         `json:"visibility_limit"`
	Decision               string      `json:"decision"`
	RejectionReasons       []string    `json:"rejection_reasons,omitempty"`
	ScenariosSHA256        string      `json:"scenarios_sha256"`
	DevelopmentSHA256      string      `json:"development_sha256"`
	HoldoutSHA256          string      `json:"holdout_sha256"`
	CatalogSHA256          string      `json:"tool_catalog_sha256"`
	BuildRevision          string      `json:"build_revision,omitempty"`
	BuildModified          bool        `json:"build_modified,omitempty"`
	BaselinePreferredTools []string    `json:"baseline_preferred_tools"`
	Recommended            []string    `json:"recommended_preferred_tools,omitempty"`
	BaselineDevelopment    metrics     `json:"baseline_development"`
	Development            metrics     `json:"development"`
	BaselineHoldout        *metrics    `json:"baseline_holdout,omitempty"`
	Holdout                *metrics    `json:"holdout,omitempty"`
	Candidates             []candidate `json:"candidates"`
	EssentialTools         []string    `json:"essential_tools"`
	SchemaByteSlack        int         `json:"schema_byte_slack_minimum"`
	PreviousReportSHA256   string      `json:"previous_report_sha256,omitempty"`
	CompletedStateSHA256   string      `json:"completed_state_sha256,omitempty"`
}

type state struct {
	SchemaVersion           int             `json:"schema_version"`
	ProjectID               string          `json:"project_id"`
	Profile                 string          `json:"profile"`
	CatalogSHA256           string          `json:"tool_catalog_sha256"`
	WorkspaceSHA256         string          `json:"workspace_sha256"`
	Round                   int             `json:"round"`
	Incumbent               []string        `json:"incumbent_preferred_tools"`
	GuardTasks              []task          `json:"accepted_development_guards"`
	DevelopmentSets         map[string]bool `json:"used_development_sets"`
	DevelopmentIDs          map[string]bool `json:"used_development_ids"`
	DevelopmentPromptHashes map[string]bool `json:"used_development_prompt_hashes"`
	Holdouts                map[string]bool `json:"used_holdout_sha256"`
	HoldoutIDs              map[string]bool `json:"used_holdout_ids"`
	HoldoutPromptHashes     map[string]bool `json:"used_holdout_prompt_hashes"`
	Previous                string          `json:"previous_report_sha256,omitempty"`
}

type wireRequest struct {
	Names []string
	Tools []byte
	Hash  string
}

type wireCapture struct {
	mu       sync.Mutex
	requests []wireRequest
	err      error
}

type providerRequest struct {
	Tools json.RawMessage `json:"tools"`
}

type providerTool struct {
	Function struct {
		Name string `json:"name"`
	} `json:"function"`
}

type catalog struct {
	known map[string]bool
	hash  string
}

var runLock sync.Mutex

func main() {
	if err := command(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func command(args []string) error {
	flags := flag.NewFlagSet("preference-lab", flag.ContinueOnError)
	root := flags.String("root", ".", "workspace root used as Git workdir and process working directory")
	scenarios := flags.String("scenarios", "", "project-local task scenario JSON")
	campaign := flags.String("campaign", ".go-cli/preference-lab", "persistent evidence directory; reuse for later rounds")
	if err := flags.Parse(args); err != nil {
		return err
	}
	previousLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer slog.SetDefault(previousLogger)
	result, err := run(context.Background(), options{Root: *root, Scenarios: *scenarios, Campaign: *campaign})
	if err != nil {
		return err
	}
	fmt.Printf("round %03d: %s; development coverage %.3f", result.Round, result.Decision, result.Development.Coverage)
	if result.Holdout != nil {
		fmt.Printf("; holdout coverage %.3f", result.Holdout.Coverage)
	}
	fmt.Println()
	return nil
}

func run(ctx context.Context, opts options) (report, error) {
	runLock.Lock()
	defer runLock.Unlock()
	previousLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer slog.SetDefault(previousLogger)
	if ctx == nil {
		return report{}, errors.New("preference lab: context is required")
	}
	root, err := filepath.Abs(opts.Root)
	if err != nil {
		return report{}, fmt.Errorf("preference lab: resolve root: %w", err)
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return report{}, fmt.Errorf("preference lab: resolve workspace symlinks: %w", err)
	}
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		return report{}, errors.New("preference lab: root must be an existing directory")
	}
	input, source, err := readScenarios(opts.Scenarios)
	if err != nil {
		return report{}, err
	}
	if err := validateScenarios(input); err != nil {
		return report{}, err
	}
	if strings.TrimSpace(opts.Campaign) == "" {
		return report{}, errors.New("preference lab: campaign directory is required")
	}
	campaignDir, err := filepath.Abs(opts.Campaign)
	if err != nil {
		return report{}, fmt.Errorf("preference lab: resolve campaign directory: %w", err)
	}
	restoreWorkspace, err := bindWorkspace(root)
	if err != nil {
		return report{}, err
	}
	defer restoreWorkspace()
	workspaceHash := hashBytes([]byte(root))

	cleanupHome, err := isolateHome()
	if err != nil {
		return report{}, err
	}
	defer cleanupHome()

	measureCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	baseCapture := &wireCapture{}
	baseServer := newProvider(baseCapture)
	defer baseServer.Close()
	probe, err := assemble(measureCtx, root, baseServer.URL, input.Profile, input.Baseline)
	if err != nil {
		return report{}, err
	}
	definitions, err := probe.ToolRegistry.List(measureCtx)
	if probe.Cleanup != nil {
		probe.Cleanup()
	}
	if err != nil {
		return report{}, fmt.Errorf("preference lab: list assembled tools: %w", err)
	}
	catalogInfo, err := makeCatalog(definitions)
	if err != nil {
		return report{}, err
	}
	if err := validateReferences(input, catalogInfo); err != nil {
		return report{}, err
	}
	unlockCampaign, err := acquireCampaignLock(campaignDir)
	if err != nil {
		return report{}, err
	}
	defer unlockCampaign()

	statePath := filepath.Join(campaignDir, "state.json")
	current, exists, err := loadState(campaignDir)
	if err != nil {
		return report{}, err
	}
	if !exists {
		current = state{
			SchemaVersion: 2, ProjectID: input.ProjectID, Profile: input.Profile,
			CatalogSHA256: catalogInfo.hash, WorkspaceSHA256: workspaceHash, Incumbent: slices.Clone(input.Baseline),
			DevelopmentSets: make(map[string]bool), DevelopmentIDs: make(map[string]bool), DevelopmentPromptHashes: make(map[string]bool),
			Holdouts: make(map[string]bool), HoldoutIDs: make(map[string]bool), HoldoutPromptHashes: make(map[string]bool),
		}
	} else if err := validateState(current, input, catalogInfo, workspaceHash); err != nil {
		return report{}, err
	} else if err := validatePreviousReport(campaignDir, current); err != nil {
		return report{}, err
	}
	if exists && len(input.Baseline) > 0 && !slices.Equal(input.Baseline, current.Incumbent) {
		return report{}, errors.New("preference lab: baseline_preferred_tools differs from the campaign incumbent; start a new campaign to reset it")
	}
	if err := validateRegisteredTools(current.Incumbent, catalogInfo, "campaign incumbent"); err != nil {
		return report{}, err
	}
	holdoutHash := hashTasks(input.Holdout)
	developmentHash := hashDevelopmentSet(input.Development)
	if err := checkScenarioReuse(current, input, holdoutHash, developmentHash); err != nil {
		return report{}, err
	}
	developmentTasks := mergeTasks(current.GuardTasks, input.Development)
	round := current.Round + 1
	roundDir := filepath.Join(campaignDir, fmt.Sprintf("round-%03d", round))
	if err := os.Mkdir(roundDir, 0o700); err != nil {
		if os.IsExist(err) {
			return report{}, fmt.Errorf("preference lab: evidence directory already exists: %s", roundDir)
		}
		return report{}, fmt.Errorf("preference lab: create evidence directory: %w", err)
	}
	current.Round = round
	current.DevelopmentSets[developmentHash] = true
	for _, item := range input.Development {
		current.DevelopmentIDs[item.ID] = true
		current.DevelopmentPromptHashes[hashPrompt(item.Prompt)] = true
	}
	if err := writeJSON(statePath, current); err != nil {
		return report{}, err
	}
	result := report{
		SchemaVersion: 2, Round: round, ProjectID: input.ProjectID, Profile: input.Profile, WorkspaceSHA256: workspaceHash,
		VisibilityLimit: visibilityLimit(input.Profile), Decision: decisionRejected,
		ScenariosSHA256: hashBytes(source), DevelopmentSHA256: developmentHash, HoldoutSHA256: holdoutHash,
		CatalogSHA256: catalogInfo.hash, BuildRevision: buildRevision(), BuildModified: buildModified(),
		BaselinePreferredTools: slices.Clone(current.Incumbent), EssentialTools: essentialTools(input.Profile),
		SchemaByteSlack: byteSlackMin, PreviousReportSHA256: current.Previous,
	}
	if err := writeJSON(filepath.Join(roundDir, "reservation.json"), map[string]any{
		"round": round, "project_id": input.ProjectID, "scenarios_sha256": result.ScenariosSHA256,
		"development_sha256": result.DevelopmentSHA256, "holdout_sha256": result.HoldoutSHA256,
		"holdout_task_ids": taskIDs(input.Holdout),
	}); err != nil {
		return report{}, err
	}

	baseDev, err := measure(measureCtx, root, input.Profile, current.Incumbent, developmentTasks, catalogInfo)
	if err != nil {
		return report{}, err
	}
	result.BaselineDevelopment = baseDev
	missing := missingCounts(baseDev)
	if len(missing) == 0 {
		result.Development = baseDev
		result.RejectionReasons = []string{"development set shows no missing required tools"}
		return finish(campaignDir, roundDir, current, result)
	}

	missNames := rankMissing(missing)
	if len(missNames) > maxPreferences {
		missNames = missNames[:maxPreferences]
	}
	var eligible []candidate
	for count := 1; count <= len(missNames); count++ {
		preferences := prepend(missNames[:count], current.Incumbent)
		if slices.Equal(preferences, current.Incumbent) {
			continue
		}
		measured, err := measure(measureCtx, root, input.Profile, preferences, developmentTasks, catalogInfo)
		if err != nil {
			return report{}, err
		}
		item := candidate{Tools: preferences, ID: preferenceID(preferences), Metrics: measured}
		if measured.Coverage <= baseDev.Coverage {
			item.Reasons = append(item.Reasons, "development coverage did not improve")
		}
		if regresses(baseDev, measured) {
			item.Reasons = append(item.Reasons, "a development task lost required-tool visibility")
		}
		if overBudget(baseDev, measured) {
			item.Reasons = append(item.Reasons, "development schema bytes exceeded the 10% or 1 KiB budget")
		}
		if !hasEssentials(measured, input.Profile) {
			item.Reasons = append(item.Reasons, "required pinned tool visibility changed")
		}
		item.Eligible = len(item.Reasons) == 0
		if item.Eligible {
			eligible = append(eligible, item)
		}
		result.Candidates = append(result.Candidates, item)
	}
	if len(eligible) == 0 {
		result.Development = baseDev
		result.RejectionReasons = []string{"no generated candidate passed the development quality gates"}
		return finish(campaignDir, roundDir, current, result)
	}
	sort.SliceStable(eligible, func(i, j int) bool { return better(eligible[i], eligible[j]) })
	selected := eligible[0]

	// Reserve the holdout before measuring it. Even a crash cannot accidentally
	// make a previously inspected holdout available for another candidate.
	current.Holdouts[holdoutHash] = true
	for _, task := range input.Holdout {
		current.HoldoutIDs[task.ID] = true
		current.HoldoutPromptHashes[hashPrompt(task.Prompt)] = true
	}
	if err := writeJSON(statePath, current); err != nil {
		return report{}, err
	}
	baseHoldout, err := measure(measureCtx, root, input.Profile, current.Incumbent, input.Holdout, catalogInfo)
	if err != nil {
		return report{}, err
	}
	candidateHoldout, err := measure(measureCtx, root, input.Profile, selected.Tools, input.Holdout, catalogInfo)
	if err != nil {
		return report{}, err
	}
	result.Development = selected.Metrics
	result.BaselineHoldout = &baseHoldout
	result.Holdout = &candidateHoldout
	if candidateHoldout.Coverage <= baseHoldout.Coverage {
		result.RejectionReasons = append(result.RejectionReasons, "holdout coverage did not improve")
	}
	if regresses(baseHoldout, candidateHoldout) {
		result.RejectionReasons = append(result.RejectionReasons, "a holdout task lost required-tool visibility")
	}
	if overBudget(baseHoldout, candidateHoldout) {
		result.RejectionReasons = append(result.RejectionReasons, "holdout schema bytes exceeded the 10% or 1 KiB budget")
	}
	if !hasEssentials(candidateHoldout, input.Profile) {
		result.RejectionReasons = append(result.RejectionReasons, "holdout request lost required pinned tool visibility")
	}
	if len(result.RejectionReasons) == 0 {
		result.Decision = decisionAccepted
		result.Recommended = slices.Clone(selected.Tools)
		current.Incumbent = slices.Clone(selected.Tools)
		current.GuardTasks = appendAcceptedDevGuards(current.GuardTasks, input.Development, selected.Metrics)
	}
	return finish(campaignDir, roundDir, current, result)
}

func readScenarios(path string) (scenarioFile, []byte, error) {
	if strings.TrimSpace(path) == "" {
		return scenarioFile{}, nil, errors.New("preference lab: scenarios file is required")
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxScenarioBytes {
		return scenarioFile{}, nil, fmt.Errorf("preference lab: scenarios must be a regular file between 1 and %d bytes", maxScenarioBytes)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return scenarioFile{}, nil, fmt.Errorf("preference lab: read scenarios: %w", err)
	}
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	var input scenarioFile
	if err := decoder.Decode(&input); err != nil {
		return scenarioFile{}, nil, fmt.Errorf("preference lab: decode scenarios: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return scenarioFile{}, nil, errors.New("preference lab: scenarios contain trailing data")
	}
	return input, data, nil
}

func validateScenarios(input scenarioFile) error {
	if input.SchemaVersion != 1 || strings.TrimSpace(input.ProjectID) == "" {
		return errors.New("preference lab: schema_version 1 and project_id are required")
	}
	if input.Profile != "default" && input.Profile != "edge" {
		return errors.New("preference lab: profile must be default or edge")
	}
	if len(input.Development) < 3 || len(input.Development) > maxScenarios {
		return fmt.Errorf("preference lab: development must contain 3 to %d tasks", maxScenarios)
	}
	if len(input.Holdout) < 3 || len(input.Holdout) > maxScenarios {
		return fmt.Errorf("preference lab: at least 3 holdout tasks are required (maximum %d)", maxScenarios)
	}
	if err := validNameList(input.Baseline, "baseline_preferred_tools"); err != nil {
		return err
	}
	ids, prompts := map[string]bool{}, map[string]string{}
	for _, split := range [][]task{input.Development, input.Holdout} {
		for _, item := range split {
			if !validID(item.ID) || ids[item.ID] {
				return errors.New("preference lab: task IDs must be unique across development and holdout")
			}
			ids[item.ID] = true
			prompt := strings.TrimSpace(item.Prompt)
			if prompt == "" || len(prompt) > maxPromptBytes {
				return fmt.Errorf("preference lab: task %q needs a prompt of at most %d bytes", item.ID, maxPromptBytes)
			}
			promptSHA := hashBytes([]byte(prompt))
			if previous := prompts[promptSHA]; previous != "" {
				return fmt.Errorf("preference lab: duplicate prompts across tasks %q and %q", previous, item.ID)
			}
			prompts[promptSHA] = item.ID
			if len(item.RequiredTools) == 0 || len(item.RequiredTools) > maxPreferences {
				return fmt.Errorf("preference lab: task %q needs 1 to %d required_tools", item.ID, maxPreferences)
			}
			if err := validNameList(item.RequiredTools, "task "+item.ID+" required_tools"); err != nil {
				return err
			}
		}
	}
	return nil
}

func validNameList(names []string, field string) error {
	if len(names) > maxPreferences {
		return fmt.Errorf("preference lab: %s exceeds %d names", field, maxPreferences)
	}
	seen := map[string]bool{}
	for _, name := range names {
		if !validID(name) || seen[name] {
			return fmt.Errorf("preference lab: %s must use unique exact names", field)
		}
		seen[name] = true
	}
	return nil
}

func validateReferences(input scenarioFile, catalog catalog) error {
	for _, name := range input.Baseline {
		if !catalog.known[name] {
			return fmt.Errorf("preference lab: baseline tool %q is not registered", name)
		}
	}
	for _, item := range append(slices.Clone(input.Development), input.Holdout...) {
		for _, name := range item.RequiredTools {
			if !catalog.known[name] {
				return fmt.Errorf("preference lab: required tool %q is not registered", name)
			}
		}
	}
	return nil
}

func validateRegisteredTools(names []string, catalog catalog, field string) error {
	if err := validNameList(names, field); err != nil {
		return err
	}
	for _, name := range names {
		if !catalog.known[name] {
			return fmt.Errorf("preference lab: %s tool %q is not registered", field, name)
		}
	}
	return nil
}

func makeCatalog(definitions []tools.ToolDefinition) (catalog, error) {
	type catalogEntry struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		Parameters  any    `json:"parameters"`
	}
	known := make(map[string]bool, len(definitions))
	rows := make([]catalogEntry, 0, len(definitions))
	for _, definition := range definitions {
		if definition == nil || !validID(definition.Name()) || known[definition.Name()] {
			return catalog{}, errors.New("preference lab: assembled tool catalog has an invalid or duplicate name")
		}
		known[definition.Name()] = true
		var params any
		if value, ok := definition.(tools.Parameterized); ok {
			params = value.Parameters()
		}
		rows = append(rows, catalogEntry{Name: definition.Name(), Description: definition.Description(), Parameters: params})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Name < rows[j].Name })
	data, err := json.Marshal(rows)
	if err != nil {
		return catalog{}, fmt.Errorf("preference lab: hash tool catalog: %w", err)
	}
	return catalog{known: known, hash: hashBytes(data)}, nil
}

func assemble(ctx context.Context, root, endpoint, profile string, preferences []string) (*cliapp.AgentAssembly, error) {
	storage, err := os.MkdirTemp("", "go-cli-preference-lab-")
	if err != nil {
		return nil, fmt.Errorf("preference lab: create isolated storage: %w", err)
	}
	memoryEnabled, auditEnabled := false, false
	cfg := &config.Config{
		Provider:   config.ProviderConfig{Name: "openai", APIKey: "offline-local-only", BaseURL: endpoint, Model: "preference-lab"},
		Runtime:    config.RuntimeConfig{Profile: profile, PreferredTools: slices.Clone(preferences)},
		Git:        config.GitConfig{WorkDir: root},
		Memory:     config.MemoryConfig{Enabled: &memoryEnabled, StorePath: filepath.Join(storage, "memory.jsonl")},
		History:    config.HistoryConfig{Path: filepath.Join(storage, "history.jsonl")},
		Session:    config.SessionConfig{StorePath: filepath.Join(storage, "session")},
		Production: config.ProductionConfig{Audit: config.AuditConfig{Enabled: &auditEnabled, Path: filepath.Join(storage, "audit.jsonl")}},
	}
	assembly, err := cliapp.AssembleAgent(ctx, cfg, "openai", "preference-lab", io.Discard, cliapp.WithApproveMode(cliapp.ApproveDeny))
	if err != nil {
		_ = os.RemoveAll(storage)
		return nil, fmt.Errorf("preference lab: assemble CLI: %w", err)
	}
	cleanupAssembly := assembly.Cleanup
	assembly.Cleanup = func() {
		if cleanupAssembly != nil {
			cleanupAssembly()
		}
		_ = os.RemoveAll(storage)
	}
	return assembly, nil
}

func measure(ctx context.Context, root, profile string, preferences []string, tasks []task, expectedCatalog catalog) (metrics, error) {
	capture := &wireCapture{}
	server := newProvider(capture)
	defer server.Close()
	assembly, err := assemble(ctx, root, server.URL, profile, preferences)
	if err != nil {
		return metrics{}, err
	}
	defer assembly.Cleanup()
	definitions, err := assembly.ToolRegistry.List(ctx)
	if err != nil {
		return metrics{}, fmt.Errorf("preference lab: list tools: %w", err)
	}
	actualCatalog, err := makeCatalog(definitions)
	if err != nil || actualCatalog.hash != expectedCatalog.hash {
		return metrics{}, errors.New("preference lab: tool catalog changed during one measurement")
	}
	result := metrics{Tasks: make([]taskMetric, 0, len(tasks))}
	bytesTotal := 0
	for _, item := range tasks {
		before := capture.count()
		if _, err := assembly.LoopAgent.Run(ctx, core.Submission{Content: item.Prompt}); err != nil {
			return metrics{}, fmt.Errorf("preference lab: run task %q: %w", item.ID, err)
		}
		if capture.count() != before+1 {
			return metrics{}, fmt.Errorf("preference lab: task %q did not produce exactly one provider request", item.ID)
		}
		request, err := capture.get(before)
		if err != nil {
			return metrics{}, fmt.Errorf("preference lab: capture task %q: %w", item.ID, err)
		}
		if len(request.Names) > visibilityLimit(profile) {
			return metrics{}, fmt.Errorf("preference lab: task %q exceeded the %d schema limit", item.ID, visibilityLimit(profile))
		}
		visible := map[string]bool{}
		for _, name := range request.Names {
			visible[name] = true
		}
		var visibleRequired []string
		for _, name := range item.RequiredTools {
			if visible[name] {
				visibleRequired = append(visibleRequired, name)
			}
		}
		sort.Strings(visibleRequired)
		result.RequiredCount += len(item.RequiredTools)
		result.VisibleCount += len(visibleRequired)
		result.Tasks = append(result.Tasks, taskMetric{
			ID: item.ID, PromptSHA256: hashBytes([]byte(strings.TrimSpace(item.Prompt))),
			RequiredTools: slices.Clone(item.RequiredTools), Visible: visibleRequired,
			SchemaTools: slices.Clone(request.Names), SchemaCount: len(request.Names),
			SchemaBytes: len(request.Tools), SchemaSHA256: request.Hash,
		})
		bytesTotal += len(request.Tools)
		if len(request.Tools) > result.MaxSchemaBytes {
			result.MaxSchemaBytes = len(request.Tools)
		}
	}
	result.Coverage = float64(result.VisibleCount) / float64(result.RequiredCount)
	result.MeanSchemaBytes = bytesTotal / len(tasks)
	return result, nil
}

func newProvider(capture *wireCapture) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, maxWireBytes+1))
		if err != nil || len(body) > maxWireBytes {
			capture.fail(errors.New("invalid or oversized local provider request"))
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		var payload providerRequest
		if err := json.Unmarshal(body, &payload); err != nil || len(payload.Tools) == 0 || len(payload.Tools) > maxWireBytes {
			capture.fail(errors.New("local provider request has no valid tools array"))
			http.Error(w, "missing tools", http.StatusBadRequest)
			return
		}
		var definitions []providerTool
		if err := json.Unmarshal(payload.Tools, &definitions); err != nil || len(definitions) == 0 {
			capture.fail(errors.New("local provider request tools array is invalid"))
			http.Error(w, "invalid tools", http.StatusBadRequest)
			return
		}
		names := make([]string, 0, len(definitions))
		for _, definition := range definitions {
			if definition.Function.Name == "" {
				capture.fail(errors.New("local provider request contains an empty tool name"))
				http.Error(w, "invalid tool", http.StatusBadRequest)
				return
			}
			names = append(names, definition.Function.Name)
		}
		capture.add(wireRequest{Names: names, Tools: slices.Clone(payload.Tools), Hash: hashBytes(payload.Tools)})
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, fmt.Sprintf("data: {\"choices\":[{\"delta\":{\"content\":\"offline schema measurement %d\"},\"finish_reason\":\"stop\"}]}\n\n", capture.count()))
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
}

func (capture *wireCapture) add(request wireRequest) int {
	capture.mu.Lock()
	capture.requests = append(capture.requests, request)
	count := len(capture.requests)
	capture.mu.Unlock()
	return count
}

func (capture *wireCapture) fail(err error) {
	capture.mu.Lock()
	if capture.err == nil {
		capture.err = err
	}
	capture.mu.Unlock()
}

func (capture *wireCapture) count() int {
	capture.mu.Lock()
	defer capture.mu.Unlock()
	return len(capture.requests)
}

func (capture *wireCapture) get(index int) (wireRequest, error) {
	capture.mu.Lock()
	defer capture.mu.Unlock()
	if capture.err != nil {
		return wireRequest{}, capture.err
	}
	if index < 0 || index >= len(capture.requests) {
		return wireRequest{}, errors.New("local provider request is missing")
	}
	request := capture.requests[index]
	request.Names, request.Tools = slices.Clone(request.Names), slices.Clone(request.Tools)
	return request, nil
}

func missingCounts(value metrics) map[string]int {
	counts := map[string]int{}
	for _, item := range value.Tasks {
		seen := map[string]bool{}
		for _, name := range item.Visible {
			seen[name] = true
		}
		for _, name := range item.RequiredTools {
			if !seen[name] {
				counts[name]++
			}
		}
	}
	return counts
}

func rankMissing(counts map[string]int) []string {
	result := make([]string, 0, len(counts))
	for name := range counts {
		result = append(result, name)
	}
	sort.Slice(result, func(i, j int) bool {
		if counts[result[i]] != counts[result[j]] {
			return counts[result[i]] > counts[result[j]]
		}
		return result[i] < result[j]
	})
	return result
}

func prepend(top, baseline []string) []string {
	result, seen := make([]string, 0, maxPreferences), map[string]bool{}
	for _, group := range [][]string{top, baseline} {
		for _, name := range group {
			if !seen[name] && len(result) < maxPreferences {
				result = append(result, name)
				seen[name] = true
			}
		}
	}
	return result
}

func regresses(base, next metrics) bool {
	previous := map[string]taskMetric{}
	for _, item := range base.Tasks {
		previous[item.ID] = item
	}
	for _, item := range next.Tasks {
		old, ok := previous[item.ID]
		if !ok {
			return true
		}
		visible := map[string]bool{}
		for _, name := range item.Visible {
			visible[name] = true
		}
		for _, name := range old.Visible {
			if !visible[name] {
				return true
			}
		}
	}
	return len(previous) != len(next.Tasks)
}

func overBudget(base, next metrics) bool {
	previous := map[string]int{}
	for _, item := range base.Tasks {
		previous[item.ID] = item.SchemaBytes
	}
	for _, item := range next.Tasks {
		old, ok := previous[item.ID]
		if !ok || item.SchemaBytes > old+schemaSlack(old) {
			return true
		}
	}
	return len(previous) != len(next.Tasks)
}

func schemaSlack(bytes int) int {
	percent := bytes * byteSlackPct / 100
	if percent < byteSlackMin {
		return byteSlackMin
	}
	return percent
}

func hasEssentials(value metrics, profile string) bool {
	for _, item := range value.Tasks {
		selected := map[string]bool{}
		for _, name := range item.SchemaTools {
			selected[name] = true
		}
		for _, name := range essentialTools(profile) {
			if !selected[name] {
				return false
			}
		}
	}
	return true
}

func essentialTools(profile string) []string {
	if profile == "edge" {
		return []string{"read", "write", "edit", "bash", "grep", "find", "ls", "tool_search", "dispatch_subagent", "process_session"}
	}
	return []string{"tool_search"}
}

func better(a, b candidate) bool {
	if a.Metrics.Coverage != b.Metrics.Coverage {
		return a.Metrics.Coverage > b.Metrics.Coverage
	}
	if a.Metrics.MeanSchemaBytes != b.Metrics.MeanSchemaBytes {
		return a.Metrics.MeanSchemaBytes < b.Metrics.MeanSchemaBytes
	}
	if len(a.Tools) != len(b.Tools) {
		return len(a.Tools) < len(b.Tools)
	}
	return strings.Join(a.Tools, "\x00") < strings.Join(b.Tools, "\x00")
}

func preferenceID(names []string) string {
	data, _ := json.Marshal(names)
	return hashBytes(data)[:12]
}

func visibilityLimit(profile string) int {
	if profile == "edge" {
		return 12
	}
	return 30
}

func finish(campaignDir, roundDir string, current state, result report) (report, error) {
	result.CompletedStateSHA256 = stateFingerprint(current)
	if err := writeJSON(filepath.Join(roundDir, "report.json"), result); err != nil {
		return report{}, err
	}
	if err := writeText(filepath.Join(roundDir, "rollback.yaml"), renderConfig(result.BaselinePreferredTools)); err != nil {
		return report{}, err
	}
	if result.Decision == decisionAccepted {
		if err := writeText(filepath.Join(roundDir, "recommendation.yaml"), renderConfig(result.Recommended)); err != nil {
			return report{}, err
		}
	}
	reportBytes, err := os.ReadFile(filepath.Join(roundDir, "report.json"))
	if err != nil {
		return report{}, fmt.Errorf("preference lab: read report hash: %w", err)
	}
	current.Previous = hashBytes(reportBytes)
	if err := writeJSON(filepath.Join(campaignDir, "state.json"), current); err != nil {
		return report{}, err
	}
	return result, nil
}

func renderConfig(names []string) string {
	if len(names) == 0 {
		return "runtime:\n  preferred_tools: []\n"
	}
	var builder strings.Builder
	builder.WriteString("runtime:\n  preferred_tools:\n")
	for _, name := range names {
		encoded, _ := json.Marshal(name)
		builder.WriteString("    - ")
		builder.Write(encoded)
		builder.WriteByte('\n')
	}
	return builder.String()
}

func loadState(campaignDir string) (state, bool, error) {
	path := filepath.Join(campaignDir, "state.json")
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		if entries, readErr := os.ReadDir(campaignDir); readErr == nil {
			for _, entry := range entries {
				if entry.Name() != ".preference-lab.lock" {
					return state{}, false, errors.New("preference lab: non-empty campaign has no state.json")
				}
			}
		} else if !os.IsNotExist(readErr) {
			return state{}, false, fmt.Errorf("preference lab: inspect campaign: %w", readErr)
		}
		return state{}, false, nil
	}
	if err != nil {
		return state{}, false, fmt.Errorf("preference lab: read campaign state: %w", err)
	}
	var value state
	if err := json.Unmarshal(data, &value); err != nil {
		return state{}, false, fmt.Errorf("preference lab: decode campaign state: %w", err)
	}
	if value.Holdouts == nil {
		value.Holdouts = map[string]bool{}
	}
	if value.DevelopmentSets == nil {
		value.DevelopmentSets = map[string]bool{}
	}
	if value.DevelopmentIDs == nil {
		value.DevelopmentIDs = map[string]bool{}
	}
	if value.DevelopmentPromptHashes == nil {
		value.DevelopmentPromptHashes = map[string]bool{}
	}
	if value.HoldoutIDs == nil {
		value.HoldoutIDs = map[string]bool{}
	}
	if value.HoldoutPromptHashes == nil {
		value.HoldoutPromptHashes = map[string]bool{}
	}
	return value, true, nil
}

func stateFingerprint(value state) string {
	value.Previous = ""
	data, _ := json.Marshal(value)
	return hashBytes(data)
}

func acquireCampaignLock(campaignDir string) (func(), error) {
	if err := os.MkdirAll(campaignDir, 0o700); err != nil {
		return nil, fmt.Errorf("preference lab: create campaign directory: %w", err)
	}
	path := filepath.Join(campaignDir, ".preference-lab.lock")
	lock, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if os.IsExist(err) {
			return nil, errors.New("preference lab: campaign has an active or stale writer lock; verify the previous process stopped before removing .preference-lab.lock")
		}
		return nil, fmt.Errorf("preference lab: acquire campaign lock: %w", err)
	}
	if _, err := fmt.Fprintf(lock, "pid=%d\nstarted_utc=%s\n", os.Getpid(), time.Now().UTC().Format(time.RFC3339)); err != nil {
		_ = lock.Close()
		_ = os.Remove(path)
		return nil, fmt.Errorf("preference lab: record campaign lock: %w", err)
	}
	if err := lock.Sync(); err != nil {
		_ = lock.Close()
		_ = os.Remove(path)
		return nil, fmt.Errorf("preference lab: sync campaign lock: %w", err)
	}
	if err := lock.Close(); err != nil {
		_ = os.Remove(path)
		return nil, fmt.Errorf("preference lab: close campaign lock: %w", err)
	}
	return func() { _ = os.Remove(path) }, nil
}

func validateState(value state, input scenarioFile, tools catalog, workspaceHash string) error {
	if value.SchemaVersion != 2 || value.ProjectID != input.ProjectID || value.Profile != input.Profile || value.CatalogSHA256 != tools.hash || value.WorkspaceSHA256 != workspaceHash {
		return errors.New("preference lab: campaign project, profile, workspace, or schemas changed; start a new campaign")
	}
	return nil
}

func validatePreviousReport(campaignDir string, current state) error {
	if current.Round == 0 {
		return nil
	}
	path := filepath.Join(campaignDir, fmt.Sprintf("round-%03d", current.Round), "report.json")
	data, err := os.ReadFile(path)
	if err != nil || current.Previous == "" || hashBytes(data) != current.Previous {
		return errors.New("preference lab: previous round evidence is incomplete or does not match state; start a new campaign after reviewing the evidence")
	}
	var completed report
	if err := json.Unmarshal(data, &completed); err != nil || completed.Round != current.Round || completed.CompletedStateSHA256 == "" || completed.CompletedStateSHA256 != stateFingerprint(current) {
		return errors.New("preference lab: completed state fingerprint does not match report; start a new campaign after reviewing the evidence")
	}
	return nil
}

func checkScenarioReuse(value state, input scenarioFile, holdoutHash, developmentHash string) error {
	if value.DevelopmentSets[developmentHash] {
		return errors.New("preference lab: development set has already been used in this campaign")
	}
	if value.Holdouts[holdoutHash] {
		return errors.New("preference lab: holdout has already been used in this campaign")
	}
	for _, item := range input.Development {
		promptHash := hashPrompt(item.Prompt)
		if value.HoldoutIDs[item.ID] || value.HoldoutPromptHashes[promptHash] {
			return fmt.Errorf("preference lab: previously held-out task %q cannot be reused or moved into development", item.ID)
		}
		if value.DevelopmentIDs[item.ID] {
			return fmt.Errorf("preference lab: development task ID %q has already been used", item.ID)
		}
	}
	for _, item := range input.Holdout {
		promptHash := hashPrompt(item.Prompt)
		if value.HoldoutIDs[item.ID] || value.HoldoutPromptHashes[promptHash] {
			return fmt.Errorf("preference lab: previously held-out task %q cannot be reused or moved into development", item.ID)
		}
		if value.DevelopmentIDs[item.ID] || value.DevelopmentPromptHashes[promptHash] {
			return fmt.Errorf("preference lab: previous development sample cannot be used as holdout: %q", item.ID)
		}
	}
	return nil
}

func hashDevelopmentSet(tasks []task) string {
	type sample struct {
		PromptSHA256  string   `json:"prompt_sha256"`
		RequiredTools []string `json:"required_tools"`
	}
	samples := make([]sample, 0, len(tasks))
	for _, item := range tasks {
		required := slices.Clone(item.RequiredTools)
		sort.Strings(required)
		samples = append(samples, sample{PromptSHA256: hashPrompt(item.Prompt), RequiredTools: required})
	}
	sort.Slice(samples, func(i, j int) bool { return samples[i].PromptSHA256 < samples[j].PromptSHA256 })
	data, _ := json.Marshal(samples)
	return hashBytes(data)
}

func hashPrompt(prompt string) string {
	return hashBytes([]byte(strings.TrimSpace(prompt)))
}

func mergeTasks(existing, added []task) []task {
	result := make([]task, len(existing))
	copy(result, existing)
	indexes := make(map[string]int, len(existing)+len(added))
	for index, item := range result {
		indexes[hashPrompt(item.Prompt)] = index
	}
	for _, item := range added {
		key := hashPrompt(item.Prompt)
		if index, ok := indexes[key]; ok {
			result[index].RequiredTools = uniqueSorted(append(result[index].RequiredTools, item.RequiredTools...))
			continue
		}
		item.RequiredTools = uniqueSorted(item.RequiredTools)
		indexes[key] = len(result)
		result = append(result, item)
	}
	return result
}

func appendAcceptedDevGuards(existing, development []task, measured metrics) []task {
	visibleByPrompt := make(map[string][]string, len(measured.Tasks))
	for _, item := range measured.Tasks {
		visibleByPrompt[item.PromptSHA256] = item.Visible
	}
	added := make([]task, 0, len(development))
	for _, item := range development {
		visible := visibleByPrompt[hashPrompt(item.Prompt)]
		if len(visible) == 0 {
			continue
		}
		item.RequiredTools = slices.Clone(visible)
		added = append(added, item)
	}
	return mergeTasks(existing, added)
}

func uniqueSorted(names []string) []string {
	seen := make(map[string]bool, len(names))
	result := make([]string, 0, len(names))
	for _, name := range names {
		if !seen[name] {
			seen[name] = true
			result = append(result, name)
		}
	}
	sort.Strings(result)
	return result
}

func writeJSON(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fmt.Errorf("preference lab: encode evidence: %w", err)
	}
	return writeText(path, string(data)+"\n")
}

func writeText(path, value string) error {
	directory := filepath.Dir(path)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return fmt.Errorf("preference lab: create evidence directory: %w", err)
	}
	temporary, err := os.CreateTemp(directory, ".preference-lab-*")
	if err != nil {
		return fmt.Errorf("preference lab: create temporary evidence: %w", err)
	}
	temporaryPath := temporary.Name()
	defer func() { _ = os.Remove(temporaryPath) }()
	if err := temporary.Chmod(0o600); err != nil {
		_ = temporary.Close()
		return fmt.Errorf("preference lab: protect temporary evidence: %w", err)
	}
	if _, err := io.WriteString(temporary, value); err != nil {
		_ = temporary.Close()
		return fmt.Errorf("preference lab: write temporary evidence: %w", err)
	}
	if err := temporary.Sync(); err != nil {
		_ = temporary.Close()
		return fmt.Errorf("preference lab: sync temporary evidence: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return fmt.Errorf("preference lab: close temporary evidence: %w", err)
	}
	if err := os.Rename(temporaryPath, path); err != nil {
		return fmt.Errorf("preference lab: write evidence: %w", err)
	}
	return nil
}

func taskIDs(tasks []task) []string {
	result := make([]string, 0, len(tasks))
	for _, item := range tasks {
		result = append(result, item.ID)
	}
	sort.Strings(result)
	return result
}

func hashTasks(tasks []task) string {
	copyTasks := slices.Clone(tasks)
	sort.Slice(copyTasks, func(i, j int) bool { return copyTasks[i].ID < copyTasks[j].ID })
	data, _ := json.Marshal(copyTasks)
	return hashBytes(data)
}

func hashBytes(data []byte) string {
	hash := sha256.Sum256(data)
	return hex.EncodeToString(hash[:])
}

func validID(value string) bool {
	if value == "" || len(value) > 128 {
		return false
	}
	for index, char := range value {
		valid := char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' || char >= '0' && char <= '9' || char == '_' || char == '-' || char == '.' || char == ':'
		if !valid || index == 0 && !(char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' || char >= '0' && char <= '9') {
			return false
		}
	}
	return true
}

func isolateHome() (func(), error) {
	home, err := os.MkdirTemp("", "go-cli-preference-home-")
	if err != nil {
		return nil, fmt.Errorf("preference lab: create isolated home: %w", err)
	}
	keys := []string{"HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME"}
	old := make(map[string]string, len(keys))
	present := make(map[string]bool, len(keys))
	for _, key := range keys {
		old[key], present[key] = os.LookupEnv(key)
	}
	set := map[string]string{"HOME": home, "XDG_CONFIG_HOME": filepath.Join(home, ".config"), "XDG_DATA_HOME": filepath.Join(home, ".local", "share"), "XDG_CACHE_HOME": filepath.Join(home, ".cache")}
	for key, value := range set {
		if err := os.Setenv(key, value); err != nil {
			_ = os.RemoveAll(home)
			return nil, fmt.Errorf("preference lab: isolate user paths: %w", err)
		}
	}
	return func() {
		for _, key := range keys {
			if present[key] {
				_ = os.Setenv(key, old[key])
			} else {
				_ = os.Unsetenv(key)
			}
		}
		_ = os.RemoveAll(home)
	}, nil
}

func bindWorkspace(root string) (func(), error) {
	previous, err := os.Getwd()
	if err != nil {
		return nil, fmt.Errorf("preference lab: read current working directory: %w", err)
	}
	if err := os.Chdir(root); err != nil {
		return nil, fmt.Errorf("preference lab: enter workspace: %w", err)
	}
	return func() { _ = os.Chdir(previous) }, nil
}

func buildRevision() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	for _, setting := range info.Settings {
		if setting.Key == "vcs.revision" {
			return setting.Value
		}
	}
	return ""
}

func buildModified() bool {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return false
	}
	for _, setting := range info.Settings {
		if setting.Key == "vcs.modified" {
			return setting.Value == "true"
		}
	}
	return false
}
