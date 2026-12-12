package core

import (
	"context"
	"crypto/sha256"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/pengjunchen/go-cli/internal/llm"
	"github.com/pengjunchen/go-cli/internal/tools"
)

const (
	maxVerificationChecks             = 24
	maxVerificationBackgroundSessions = 24
	maxVerificationCommand            = 4096
	verificationUnresolved            = "UNRESOLVED"
	packageScriptSubcommand           = "run"
)

type verificationResult uint8

const (
	verificationUnknown verificationResult = iota
	verificationPassed
	verificationFailed
)

type verificationCheck struct {
	label     string
	result    verificationResult
	exit      int
	failures  int
	sessionID string
	revision  uint64
}

// Verification observes current-run receipts without granting any new tool
// capability. Status from a prior run stays in conversation history.
type verificationEvidence struct {
	checks              map[[32]byte]*verificationCheck
	order               []*verificationCheck
	backgroundMutations map[string]struct{}
	backgroundOverflow  bool
	revision            uint64
	omittedPassed       bool
	overflow            bool
	repairUsed          bool
}

type verificationProcessBatch struct {
	mu          sync.Mutex
	byID        map[string]tools.LocalCommandObservation
	nonMutating map[string]string
}

type verificationProcessBatchKey struct{}

func recordVerificationNonMutating(ctx context.Context, id, name string) {
	if batch, _ := ctx.Value(verificationProcessBatchKey{}).(*verificationProcessBatch); batch != nil {
		batch.mu.Lock()
		defer batch.mu.Unlock()
		if batch.nonMutating == nil {
			batch.nonMutating = make(map[string]string)
		}
		batch.nonMutating[id] = name
	}
}

func (b *verificationProcessBatch) capture(observation tools.LocalCommandObservation) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.byID == nil {
		b.byID = make(map[string]tools.LocalCommandObservation)
	}
	if _, duplicate := b.byID[observation.CallID]; duplicate {
		b.byID[observation.CallID] = tools.LocalCommandObservation{}
		return
	}
	b.byID[observation.CallID] = observation
}

func (e *verificationEvidence) observe(receipts []TranscriptEntry, batch *verificationProcessBatch, parallel bool) {
	batch.mu.Lock()
	defer batch.mu.Unlock()
	mutated := false
	for _, receipt := range receipts {
		m := receipt.Message
		if m.Role != string(llm.RoleTool) || m.ReceiptOutcome == ReceiptOutcomeInterrupted || batch.nonMutating[m.ToolCallID] == m.ToolName {
			continue
		}
		observation := batch.byID[m.ToolCallID]
		if observation.ToolName == m.ToolName && e.observeProcess(m.ReceiptOutcome, observation) {
			continue
		}
		if possiblyChangesWorkspace(m.ToolName, observation) {
			mutated = true
			e.invalidatePasses()
		}
	}
	if mutated && parallel {
		// A verifier in the same parallel group cannot attest the state after
		// a mutation, irrespective of how the receipts are ordered.
		e.invalidatePasses()
	}
}

func (e *verificationEvidence) observeProcess(outcome string, observation tools.LocalCommandObservation) bool {
	if observation.ToolName == tools.ProcessSessionToolName && observation.Command == "" {
		if outcome == ReceiptOutcomeSuccess && observation.Terminal && observation.SessionID != "" {
			if _, mutator := e.backgroundMutations[observation.SessionID]; mutator {
				delete(e.backgroundMutations, observation.SessionID)
				// The process could have modified the workspace at any point
				// since its start. Recheck after its observed terminal result.
				return false
			}
			for _, check := range e.order {
				if check.sessionID == observation.SessionID {
					e.complete(check, observation.ExitCode)
					break
				}
			}
		}
		return true
	}
	label := verificationCommandLabel(observation.Command)
	if label == "" {
		if observation.ToolName == tools.ProcessSessionToolName && !observation.Terminal && observation.SessionID != "" && possiblyChangesWorkspace("bash", observation) {
			e.trackBackgroundMutation(observation.SessionID)
		}
		return false
	}
	if outcome != ReceiptOutcomeSuccess && outcome != ReceiptOutcomeError {
		return true
	}
	key := sha256.Sum256([]byte(observation.Workdir + "\x00" + strings.TrimSpace(observation.Command)))
	if e.checks == nil {
		e.checks = make(map[[32]byte]*verificationCheck)
	}
	check := e.checks[key]
	if check == nil {
		if len(e.order) >= maxVerificationChecks {
			if observation.Terminal && observation.ExitCode == 0 && outcome == ReceiptOutcomeSuccess && !e.hasPendingBackgroundMutations() {
				e.omittedPassed = true
			} else {
				e.overflow = true
			}
			return true
		}
		check = &verificationCheck{label: label}
		e.checks[key] = check
		e.order = append(e.order, check)
	}
	if check.sessionID != "" {
		// The new attempt replaces this check's evidence, but the previous
		// process is still unjoined and may modify the workspace.
		e.trackBackgroundMutation(check.sessionID)
	}
	check.revision = e.revision
	if !observation.Terminal || (observation.ExitCode == 0 && outcome != ReceiptOutcomeSuccess) ||
		(observation.ToolName == "bash" && observation.ExitCode > 0 && outcome != ReceiptOutcomeError) {
		observation.ExitCode = -1
	}
	e.complete(check, observation.ExitCode)
	if !observation.Terminal {
		check.sessionID = observation.SessionID
	}
	return true
}

func (e *verificationEvidence) complete(check *verificationCheck, code int) {
	// The shell uses these statuses for failure to run a command and for
	// signal termination. They do not establish a normal verifier result.
	if code >= 126 {
		code = -1
	}
	check.sessionID = ""
	check.exit = code
	switch {
	case code > 0:
		check.result = verificationFailed
		check.failures++
	case code == 0 && check.revision == e.revision && !e.hasPendingBackgroundMutations():
		check.result = verificationPassed
		check.failures = 0
	default:
		check.result = verificationUnknown
	}
}

func (e *verificationEvidence) trackBackgroundMutation(sessionID string) {
	if len(e.backgroundMutations) >= maxVerificationBackgroundSessions {
		e.backgroundOverflow = true
		return
	}
	if e.backgroundMutations == nil {
		e.backgroundMutations = make(map[string]struct{})
	}
	e.backgroundMutations[sessionID] = struct{}{}
}

func (e *verificationEvidence) hasPendingBackgroundMutations() bool {
	return len(e.backgroundMutations) != 0 || e.backgroundOverflow
}

func (e *verificationEvidence) invalidatePasses() {
	e.revision++
	e.overflow = e.overflow || e.omittedPassed
	for _, check := range e.order {
		if check.result == verificationPassed {
			check.result = verificationUnknown
		}
	}
}

func (e *verificationEvidence) statusCode() VerificationStatus {
	status := VerificationStatus("")
	if len(e.order) > 0 {
		status = VerificationPassed
	}
	if e.overflow {
		status = VerificationUnknown
	}
	for _, check := range e.order {
		switch check.result {
		case verificationFailed:
			return VerificationFailed
		case verificationUnknown:
			status = VerificationUnknown
		}
	}
	return status
}

func (e *verificationEvidence) status() string {
	var summary strings.Builder
	for index, check := range e.order {
		switch check.result {
		case verificationFailed:
			fmt.Fprintf(&summary, "- %s (check %d) failed with exit code %d.\n", check.label, index+1, check.exit)
		case verificationUnknown:
			fmt.Fprintf(&summary, "- %s (check %d) has an unknown current result.\n", check.label, index+1)
		}
	}
	if e.overflow {
		summary.WriteString("- Additional checks exceeded the runtime evidence limit.\n")
	}
	if e.hasPendingBackgroundMutations() {
		summary.WriteString("- A background process may still change the workspace.\n")
	}
	return strings.TrimSpace(summary.String())
}

func (e *verificationEvidence) feedback() llm.Message {
	content := "Runtime verification evidence for this turn:\n" + e.status() + "\nFollow the latest user direction. For checks still in scope, use the actual diagnostics to fix the cause and recheck through authorized tools. If a check remains blocked, unfinished, or out of scope, begin your final reply with UNRESOLVED on its own line, then report status and partial deliverables."
	if e.repairUsed {
		content += " The proposed final reply did not account for the open checks. Continue with a concrete next step, or report the unresolved result in the specified format."
	}
	for _, check := range e.order {
		if check.result != verificationPassed && check.failures >= 2 {
			content += " The same check failed repeatedly: change strategy and gather new evidence before retrying."
			break
		}
	}
	return llm.Message{Role: llm.RoleUser, Content: content, Runtime: llm.RuntimeMetadata{Source: llm.SourceRef{Kind: llm.SourceEphemeral}}}
}

type verificationControlKey struct{}

const simpleShellWordPart = `[\w@%+=:,./-]+|'[^'\r\n]*'|"[^"$\\\x60\r\n]*"`
const simpleShellWordPattern = `(?:` + simpleShellWordPart + `)+`

var (
	simpleShellWords      = regexp.MustCompile(`^` + simpleShellWordPattern + `(?:[ \t]+` + simpleShellWordPattern + `)*$`)
	simpleShellWord       = regexp.MustCompile(simpleShellWordPattern)
	simpleShellWordParts  = regexp.MustCompile(simpleShellWordPart)
	shellAssignment       = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)=`)
	gitInspectionCommands = []string{"status", "diff", "log", "show", "rev-parse"}
)

func verificationCommandLabel(command string) string {
	command = strings.TrimSpace(command)
	if len(command) > maxVerificationCommand {
		return ""
	}
	if directory, rest, found := strings.Cut(command, "&&"); found {
		if !strings.HasPrefix(directory, "cd ") || !simpleShellWords.MatchString(strings.TrimSpace(directory)) {
			return ""
		}
		command = strings.TrimSpace(rest)
	}
	if !simpleShellWords.MatchString(command) {
		return ""
	}
	words := simpleShellWord.FindAllString(command, -1)
	for len(words) > 0 {
		assignment := shellAssignment.FindStringSubmatch(words[0])
		if len(assignment) == 0 && words[0] != "exec" {
			break
		}
		if len(assignment) > 0 {
			switch strings.ToUpper(assignment[1]) {
			case "GOFLAGS", "MAKEFLAGS", "GNUMAKEFLAGS", "MFLAGS", "PATH", "NPM_CONFIG_IF_PRESENT", "NPM_CONFIG_DRY_RUN", "PYTEST_ADDOPTS":
				return ""
			}
		}
		words = words[1:]
	}
	for i, word := range words {
		words[i] = simpleShellWordParts.ReplaceAllStringFunc(word, func(part string) string {
			if part[0] == '\'' || part[0] == '"' {
				return part[1 : len(part)-1]
			}
			return part
		})
	}
	if len(words) == 1 && words[0] == "pytest" {
		return "pytest"
	}
	if len(words) < 2 {
		return ""
	}
	if hasVerificationOption(words[1:], "-h", "--help", "-V", "--version") {
		return ""
	}
	switch words[0] {
	case "go":
		if words[1] == "test" && skipsGoTestCases(words[2:]) {
			return ""
		}
		switch words[1] {
		case "test", "build", "vet":
			if hasVerificationOption(words[2:], "-n", "--n", "-list", "--list", "-test.list", "--test.list", "-exec", "--exec", "-vettool", "--vettool") {
				return ""
			}
			return "go " + words[1]
		}
	case "make":
		// Dry-run and error-ignoring modes do not verify checks.
		for _, arg := range words[1:] {
			if strings.HasPrefix(arg, "--") && arg != "--" {
				// GNU make also accepts unambiguous abbreviations of long options.
				if slices.ContainsFunc([]string{"--dry-run", "--just-print", "--recon", "--touch", "--ignore-errors", "--question", "--help", "--version"}, func(option string) bool {
					return strings.HasPrefix(option, arg)
				}) {
					return ""
				}
			} else if strings.HasPrefix(arg, "-") && strings.ContainsAny(arg, "hnitqv") {
				return ""
			}
		}
		for _, arg := range words[1:] {
			switch arg {
			case "test", "build", "check", "verify", "lint":
				return "make " + arg
			}
		}
	case "cargo":
		if hasVerificationOption(words[2:], "--no-run", "--list", "--dry-run") {
			return ""
		}
		switch words[1] {
		case "test", "build", "check", "clippy":
			return "cargo " + words[1]
		}
	case "npm", "pnpm", "yarn":
		if hasVerificationOption(words[2:], "--if-present", "--dry-run") {
			return ""
		}
		if words[1] == "test" {
			return words[0] + " test"
		}
		if len(words) >= 3 && words[1] == packageScriptSubcommand {
			switch words[2] {
			case "test", "build", "lint":
				return words[0] + " run " + words[2]
			}
		}
	case "python", "python3":
		if len(words) >= 3 && words[1] == "-m" {
			switch words[2] {
			case "unittest":
				return "unittest"
			case "pytest":
				return pytestVerificationLabel(words[3:])
			}
		}
	case "pytest":
		return pytestVerificationLabel(words[1:])
	}
	return ""
}

func hasVerificationOption(args []string, options ...string) bool {
	for _, arg := range args {
		name, _, _ := strings.Cut(arg, "=")
		if slices.Contains(options, name) {
			return true
		}
	}
	return false
}

func skipsGoTestCases(args []string) bool {
	if hasVerificationOption(args, "-c", "--c") {
		return true
	}
	for index, arg := range args {
		name, value, inline := strings.Cut(arg, "=")
		switch name {
		case "-run", "--run", "-test.run", "--test.run":
			if !inline && index+1 < len(args) {
				value = args[index+1]
			}
			if value == "^$" {
				return true
			}
		}
	}
	return false
}

func pytestVerificationLabel(args []string) string {
	if hasVerificationOption(args, "--collect-only", "--collectonly", "--co", "--setup-only", "--setuponly", "--setup-plan", "--fixtures", "--funcargs", "--fixtures-per-test", "--markers") {
		return ""
	}
	return "pytest"
}

func possiblyChangesWorkspace(toolName string, observation tools.LocalCommandObservation) bool {
	switch toolName {
	case "bash":
		command := strings.TrimSpace(observation.Command)
		if len(command) > maxVerificationCommand || !simpleShellWords.MatchString(command) {
			return true
		}
		words := strings.Fields(command)
		switch words[0] {
		case "cat", "ls", "rg", "grep", "pwd", "head", "tail", "wc":
			return false
		case "git":
			if len(words) > 1 && slices.Contains(gitInspectionCommands, words[1]) {
				return slices.ContainsFunc(words[2:], func(arg string) bool {
					return strings.Contains(arg, "output") || strings.Contains(arg, "ext-diff") || strings.Contains(arg, "textconv")
				})
			}
		}
	}
	return true
}
