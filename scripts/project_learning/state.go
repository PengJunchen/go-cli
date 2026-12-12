package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

const (
	stateFile      = "campaign.json"
	lockName       = ".campaign.lock"
	maxStateBytes  = 4 << 20
	maxSeenKeys    = 24000
	canaryLimit    = 3
	canaryDuration = 24 * time.Hour
)

type state struct {
	Version    int             `json:"schema_version"`
	Project    string          `json:"project"`
	RootSHA    string          `json:"canonical_root_sha256"`
	Round      int             `json:"round"`
	DevSHA     string          `json:"development_sha256,omitempty"`
	HoldoutSHA string          `json:"holdout_sha256,omitempty"`
	Seen       map[string]bool `json:"consumed_fingerprints"`
	Report     report          `json:"report"`
	Canary     canaryState     `json:"canary"`
}

type canaryState struct {
	CLIPath     string    `json:"cli_path,omitempty"`
	Remaining   int       `json:"remaining"`
	Expires     time.Time `json:"expires,omitempty"`
	Pending     string    `json:"pending_variant,omitempty"`
	LastVariant string    `json:"last_variant,omitempty"`
	Status      string    `json:"status,omitempty"`
	Reason      string    `json:"reason,omitempty"`
}

func (s *state) arm(policy, cliPath string) error {
	if !supported(policy) || s.Report.Decision != "eligible" || policy != s.Report.Candidate {
		return errors.New("only the current eligible holdout candidate can be armed")
	}
	if s.Canary.CLIPath != "" || s.Canary.Pending != "" {
		return errors.New("this round's canary has already been armed")
	}
	s.Canary = canaryState{
		CLIPath: cliPath, Remaining: canaryLimit, Expires: time.Now().UTC().Add(canaryDuration), Status: "armed",
	}
	return nil
}

func (s *state) reserveCanary(keys ...string) (string, error) {
	if s.Canary.CLIPath == "" || s.Canary.Pending != "" {
		return "", errors.New("canary requires a prior arm and no unfinished invocation")
	}
	// Completion records the capture in addition to the reserved case.
	if len(s.Seen)+len(keys)+1 > maxSeenKeys {
		return "", errors.New("campaign is at its evidence capacity")
	}
	for _, key := range keys {
		if s.Seen[key] {
			return "", errors.New("canary task, family, or workload already used")
		}
	}
	if s.Seen == nil {
		s.Seen = make(map[string]bool)
	}
	for _, key := range keys {
		s.Seen[key] = true
	}
	variant := baselinePolicy
	s.expireCanary()
	if s.Canary.Remaining > 0 {
		if s.Report.Decision != "eligible" || !supported(s.Report.Candidate) {
			return "", errors.New("active canary lost its eligible report")
		}
		variant = s.Report.Candidate
		s.Canary.Remaining--
	}
	s.Canary.Pending = variant
	return variant, nil
}

func (s *state) expireCanary() bool {
	if s.Canary.Pending != "" || s.Canary.Remaining == 0 || time.Now().Before(s.Canary.Expires) {
		return false
	}
	s.Canary.Remaining = 0
	s.Canary.Status = "expired"
	return true
}

func (s *state) finishCanary(result metrics, runErr error) {
	variant := s.Canary.Pending
	s.Canary.Pending = ""
	s.Canary.LastVariant = variant
	var captureAlreadyUsed bool
	if validSHA(result.CaptureSHA) {
		key := captureKey(result.CaptureSHA)
		captureAlreadyUsed = s.Seen[key]
		s.Seen[key] = true
	}
	if variant == baselinePolicy {
		return
	}
	toolErrorCeiling, rejectionCeiling := 0, 0
	if s.Report.Holdout != nil {
		toolErrorCeiling = s.Report.Holdout.ToolErrorCeiling
		rejectionCeiling = s.Report.Holdout.RejectionCeiling
	}
	switch {
	case captureAlreadyUsed:
		s.Canary.Reason = "invocation capture was already used"
	case runErr != nil || !result.Completed:
		s.Canary.Reason = "invocation failed or incomplete"
	case result.Verification != "passed":
		s.Canary.Reason = "verification failed or unknown"
	case result.Uncached == nil:
		s.Canary.Reason = "cache evidence missing"
	case *result.Uncached > s.Report.CostCeiling:
		s.Canary.Reason = "uncached input exceeded holdout baseline ceiling"
	case result.ToolErrors > toolErrorCeiling:
		s.Canary.Reason = "tool errors exceeded holdout baseline ceiling"
	case result.RejectedResponses > rejectionCeiling:
		s.Canary.Reason = "rejected responses exceeded holdout baseline ceiling"
	}
	switch {
	case s.Canary.Reason != "":
		s.Canary.Remaining = 0
		s.Canary.Status = "rolled_back"
	case s.Canary.Remaining == 0:
		s.Canary.Status = "completed"
	default:
		s.Canary.Status = "healthy"
	}
}

func (s *state) plan(rows []observation, hash string) (bool, error) {
	if s.DevSHA == hash {
		return false, nil
	}
	if s.Report.Decision == "awaiting_holdout" || s.Canary.Pending != "" || s.Canary.Remaining > 0 {
		return false, errors.New("finish the current holdout or end its canary before starting a new round")
	}
	binding := rows[0].Binding
	if err := validateDevelopment(rows, binding); err != nil {
		return false, err
	}
	keys, err := splitFingerprints(rows, nil, s.Seen)
	if err != nil {
		return false, err
	}
	if err := s.remember(keys); err != nil {
		return false, err
	}
	s.Round++
	s.DevSHA, s.HoldoutSHA = hash, ""
	s.Report = developmentReport(rows)
	s.Report.Binding = binding
	s.Canary = canaryState{}
	return true, nil
}

func (s *state) evaluate(rows []observation, hash string) (bool, error) {
	if s.HoldoutSHA == hash {
		return false, nil
	}
	if s.Report.Decision != "awaiting_holdout" {
		return false, errors.New("there is no frozen candidate awaiting holdout")
	}
	for _, row := range rows {
		if row.Binding != s.Report.Binding {
			return false, errors.New("holdout environment or CLI build differs from development")
		}
	}
	keys, err := splitFingerprints(nil, rows, s.Seen)
	if err != nil {
		return false, err
	}
	if err := s.remember(keys); err != nil {
		return false, err
	}
	result := measureHoldout(s.Report.Candidate, rows)
	s.HoldoutSHA = hash
	s.Report.Decision = result.Decision
	s.Report.Holdout = &result
	if result.Decision == "eligible" {
		s.Report.CostCeiling = result.CostCeiling
	}
	return true, nil
}

func (s *state) remember(keys map[string]bool) error {
	if len(s.Seen)+len(keys) > maxSeenKeys {
		return errors.New("campaign is at its evidence capacity")
	}
	addKeys(s.Seen, keys)
	return nil
}

func directory(path string) (string, error) {
	if path == "" {
		return "", errors.New("directory path is required")
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolve directory path: %w", err)
	}
	canonical, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return "", fmt.Errorf("resolve directory: %w", err)
	}
	info, err := os.Stat(canonical)
	if err != nil {
		return "", fmt.Errorf("stat directory: %w", err)
	}
	if !info.IsDir() {
		return "", errors.New("expected a directory")
	}
	return canonical, nil
}

func withCampaign(dir, root, project string, action func(*state) error) (err error) {
	info, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("stat campaign directory: %w", err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return errors.New("campaign directory must be private (0700)")
	}
	lock := filepath.Join(dir, lockName)
	if err := os.Mkdir(lock, 0o700); err != nil {
		return fmt.Errorf("acquire campaign lock: %w", err)
	}
	defer func() {
		if unlockErr := os.Remove(lock); unlockErr != nil {
			err = errors.Join(err, fmt.Errorf("release campaign lock: %w", unlockErr))
		}
	}()
	s, err := loadState(dir, root, project)
	if err != nil {
		return err
	}
	return action(s)
}

func loadState(dir, root, project string) (*state, error) {
	path := filepath.Join(dir, stateFile)
	rootSHA := digest([]byte(root))
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return &state{Version: schemaVersion, Project: project, RootSHA: rootSHA, Seen: make(map[string]bool)}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("stat campaign state: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("campaign state must be a private regular file")
	}
	raw, err := readBoundedFile(path, maxStateBytes)
	if err != nil {
		return nil, err
	}
	var s state
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil || dec.Decode(new(any)) != io.EOF {
		return nil, errors.New("invalid campaign state")
	}
	if s.Version != schemaVersion || s.Project != project || s.RootSHA != rootSHA || s.Seen == nil ||
		s.Canary.Remaining < 0 || s.Canary.Remaining > canaryLimit || len(s.Seen) > maxSeenKeys {
		return nil, errors.New("campaign schema, state, or workspace binding changed")
	}
	return &s, nil
}

func saveState(dir string, s *state) error {
	file, err := os.CreateTemp(dir, ".campaign-*.tmp")
	if err != nil {
		return fmt.Errorf("create campaign state: %w", err)
	}
	defer func() { _ = os.Remove(file.Name()) }()
	writeErr := writeJSON(file, s)
	if err := errors.Join(writeErr, file.Sync(), file.Close()); err != nil {
		return fmt.Errorf("sync campaign state: %w", err)
	}
	if err := os.Rename(file.Name(), filepath.Join(dir, stateFile)); err != nil {
		return fmt.Errorf("publish campaign state: %w", err)
	}
	parent, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("open campaign directory: %w", err)
	}
	if err := errors.Join(parent.Sync(), parent.Close()); err != nil {
		return fmt.Errorf("sync campaign directory: %w", err)
	}
	return nil
}

func readBoundedFile(path string, limit int64) ([]byte, error) {
	expected, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("stat input file: %w", err)
	}
	if !expected.Mode().IsRegular() || expected.Size() > limit {
		return nil, errors.New("input must be a regular file within the size limit")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open input file: %w", err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat opened input file: %w", err)
	}
	if !os.SameFile(expected, info) {
		return nil, errors.New("input file changed while opening")
	}
	raw, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read input file: %w", err)
	}
	if int64(len(raw)) > limit {
		return nil, errors.New("input file exceeded the size limit")
	}
	return raw, nil
}
