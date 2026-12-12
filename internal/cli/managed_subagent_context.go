package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/pengjunchen/go-cli/internal/core"
	"github.com/pengjunchen/go-cli/internal/tools"
)

const (
	maxManagedProjectBytes = 128 << 10
	maxManagedPromptScopes = 16
)

type managedProjectSnapshot struct {
	cwd      string
	root     string
	head     string
	registry uint64
	files    []core.ContextFile
	digest   [32]byte
	dropped  int
}

type managedProjectPrefixCache struct {
	mu       sync.Mutex
	parent   string
	prefixes map[[32]byte]string
}

type managedProjectPrefix struct {
	text       string
	savedBytes int
}

func (s *assembleState) managedChildProjectPrompt(ctx context.Context, task core.SubAgentConfig, model string, binding tools.ProjectTrustBinding) (string, string, func(context.Context) error, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", "", nil, fmt.Errorf("sub-agent: resolve project directory: %w", err)
	}
	var workspaceRoot string
	if s.durableSession != nil {
		workspaceRoot = s.durableSession.manager.root
	}
	if binding != nil {
		if err := checkCurrentProjectBindings(ctx, []tools.ProjectTrustBinding{binding}); err != nil {
			return "", "", nil, err
		}
	}
	snapshot, err := captureManagedProject(ctx, cwd, workspaceRoot)
	if err != nil {
		return "", "", nil, err
	}
	fence, _ := tools.DispatchFenceFromRegistry(s.tr)
	if fence != nil {
		snapshot.registry = fence.Snapshot().Registry
	}
	var cache *managedProjectPrefixCache
	if s.managedChildren != nil {
		cache = &s.managedChildren.projectPrefixes
	}
	prefix, err := cache.resolve(task, s.providerName, model, snapshot)
	if err != nil {
		return "", "", nil, err
	}
	slog.DebugContext(ctx, "cli.subagent.project_prefix", "reused", prefix.savedBytes > 0, "render_bytes_saved", prefix.savedBytes, "duplicate_context_bytes_skipped", snapshot.dropped)
	check := func(ctx context.Context) error {
		// Registry replacements stale prepared tool approvals, while their
		// rejection receipts remain available to the child's next model turn.
		if binding != nil {
			if err := checkCurrentProjectBindings(ctx, []tools.ProjectTrustBinding{binding}); err != nil {
				return err
			}
		}
		current, err := captureManagedProject(ctx, cwd, workspaceRoot)
		if err != nil {
			return err
		}
		if current.cwd != snapshot.cwd || current.root != snapshot.root || current.head != snapshot.head || current.digest != snapshot.digest {
			return errors.New("sub-agent: project instructions or Git branch changed during delegation")
		}
		return nil
	}
	return snapshot.cwd, prefix.text, check, nil
}

func (c *managedProjectPrefixCache) resolve(task core.SubAgentConfig, provider, model string, snapshot managedProjectSnapshot) (managedProjectPrefix, error) {
	prompt := task.SystemPrompt
	stockPrompt := prompt == "" || prompt == core.DefaultSubAgentPrompt || prompt == core.RolePrompt(task.Role)
	if task.CustomSystemPrompt || !stockPrompt || snapshot.head == "unknown" {
		return managedProjectPrefix{text: renderManagedProjectPrefix("", prompt, snapshot.files)}, nil
	}
	names := slices.Clone(task.Tools)
	slices.Sort(names)
	names = slices.Compact(names)
	input := struct {
		Cwd, Root, Head, Role, Prompt, Provider, Model string
		Tools                                          []string
		Instructions                                   [32]byte
		Registry                                       uint64
	}{snapshot.cwd, snapshot.root, snapshot.head, task.Role, prompt, provider, model, names, snapshot.digest, snapshot.registry}
	encoded, err := json.Marshal(input)
	if err != nil {
		return managedProjectPrefix{}, fmt.Errorf("sub-agent: encode project prompt scope: %w", err)
	}
	key := sha256.Sum256(encoded)
	scope := hex.EncodeToString(key[:16])
	// The wire prefix is independent of parent run coordinates. The local
	// cache is owned by a single parent Assembly and scoped to its current run.
	if c == nil || task.ParentRunID == "" {
		return managedProjectPrefix{text: renderManagedProjectPrefix(scope, prompt, snapshot.files)}, nil
	}
	parent := task.ParentSessionID + "\x00" + task.ParentRunID
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.parent != parent {
		c.parent = parent
		c.prefixes = make(map[[32]byte]string)
	}
	if prefix, ok := c.prefixes[key]; ok {
		return managedProjectPrefix{text: prefix, savedBytes: len(prefix)}, nil
	}
	prefix := renderManagedProjectPrefix(scope, prompt, snapshot.files)
	if len(c.prefixes) < maxManagedPromptScopes {
		c.prefixes[key] = prefix
	}
	return managedProjectPrefix{text: prefix}, nil
}

func renderManagedProjectPrefix(scope, role string, files []core.ContextFile) string {
	var prefix strings.Builder
	if scope != "" {
		prefix.WriteString("Delegated project scope: ")
		prefix.WriteString(scope)
		prefix.WriteString("\n\n")
	}
	if role == "" {
		role = core.DefaultSubAgentPrompt
	}
	prefix.WriteString(role)
	for _, file := range files {
		_, _ = fmt.Fprintf(&prefix, "\n\n--- %s ---\n%s", file.Path, file.Content)
	}
	return prefix.String()
}

func captureManagedProject(ctx context.Context, cwd, workspaceRoot string) (managedProjectSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return managedProjectSnapshot{}, err
	}
	cwd, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return managedProjectSnapshot{}, fmt.Errorf("sub-agent: resolve project directory: %w", err)
	}
	if workspaceRoot != "" {
		canonicalRoot, err := filepath.EvalSymlinks(workspaceRoot)
		if err != nil || canonicalRoot != workspaceRoot {
			return managedProjectSnapshot{}, errors.New("sub-agent: durable workspace root is no longer canonical")
		}
		relativeCwd, err := filepath.Rel(workspaceRoot, cwd)
		if err != nil || !filepath.IsLocal(relativeCwd) {
			return managedProjectSnapshot{}, errors.New("sub-agent: current directory is outside the durable workspace")
		}
	}
	rootDir, head := managedWorktree(cwd)
	if workspaceRoot != "" {
		rootDir = workspaceRoot
	}
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return managedProjectSnapshot{}, fmt.Errorf("sub-agent: open project root: %w", err)
	}
	defer closeManagedContextSource(root)
	snapshot := managedProjectSnapshot{cwd: cwd, root: rootDir, head: head}
	remaining := maxManagedProjectBytes
	seen := make(map[[32]byte]bool)
	fingerprint := sha256.New()
	addInstruction := func(path string, data []byte) error {
		if len(data) == 0 {
			return nil
		}
		digest := sha256.Sum256(data)
		cost := len(data) + len(path) + len("\n\n---  ---\n")
		if seen[digest] {
			snapshot.dropped += cost
			return nil
		}
		seen[digest] = true
		remaining -= cost
		if remaining < 0 {
			return errors.New("sub-agent: project instructions exceed the context limit")
		}
		_, _ = fmt.Fprintf(fingerprint, "%d:%s%d:", len(path), path, len(data))
		_, _ = fingerprint.Write(data)
		snapshot.files = append(snapshot.files, core.ContextFile{Path: filepath.ToSlash(path), Content: string(data)})
		return nil
	}
	// Deduplicate from the most specific policy first, then restore the
	// usual broad-to-local order for rendering.
	for dir := cwd; ; dir = filepath.Dir(dir) {
		for _, name := range []string{"CLAUDE.md", "AGENTS.md"} {
			path, err := filepath.Rel(rootDir, filepath.Join(dir, name))
			if err != nil {
				return managedProjectSnapshot{}, fmt.Errorf("sub-agent: resolve project instruction path: %w", err)
			}
			data, err := readManagedRegular(root, path, maxManagedProjectBytes)
			if err != nil {
				return managedProjectSnapshot{}, fmt.Errorf("sub-agent: read project instructions: %w", err)
			}
			if err := addInstruction(path, data); err != nil {
				return managedProjectSnapshot{}, err
			}
		}
		if dir == rootDir {
			break
		}
	}
	global, err := readManagedGlobalInstruction()
	if err != nil {
		return managedProjectSnapshot{}, fmt.Errorf("sub-agent: read global instructions: %w", err)
	}
	if err := addInstruction("~/.go-cli/AGENTS.md", global); err != nil {
		return managedProjectSnapshot{}, err
	}
	slices.Reverse(snapshot.files)
	copy(snapshot.digest[:], fingerprint.Sum(nil))
	return snapshot, nil
}

// managedWorktree reads Git metadata directly. It never invokes Git, hooks,
// config, or commands from the workspace. Unproved identity disables sharing.
func managedWorktree(cwd string) (root, head string) {
	for dir := cwd; ; dir = filepath.Dir(dir) {
		gitPath := filepath.Join(dir, ".git")
		info, err := os.Lstat(gitPath)
		if errors.Is(err, os.ErrNotExist) {
			if dir == filepath.Dir(dir) {
				return cwd, "no-git"
			}
			continue
		}
		if err != nil {
			return cwd, "unknown"
		}
		if info.Mode().IsRegular() {
			data, err := readManagedMetadata(dir, ".git")
			gitDir, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir: ")
			if err != nil || !ok || gitDir == "" {
				return dir, "unknown"
			}
			gitPath = gitDir
			if !filepath.IsAbs(gitPath) {
				gitPath = filepath.Join(dir, gitPath)
			}
		} else if !info.IsDir() {
			return cwd, "unknown"
		}
		data, err := readManagedMetadata(gitPath, "HEAD")
		head := strings.TrimSpace(string(data))
		if err != nil || !validManagedHead(head) {
			return dir, "unknown"
		}
		fingerprint := sha256.New()
		_, _ = fmt.Fprintf(fingerprint, "%d:%s", len(gitPath), gitPath)
		_, _ = fingerprint.Write([]byte(head))
		return dir, hex.EncodeToString(fingerprint.Sum(nil))
	}
}

func validManagedHead(head string) bool {
	if ref, ok := strings.CutPrefix(head, "ref: "); ok {
		// For an attached worktree the branch is the scope. A child can
		// commit on that branch without losing the right to finish its task.
		return strings.HasPrefix(ref, "refs/") && ref == path.Clean(ref) && !strings.ContainsAny(ref, "\x00\t\r\n \\")
	}
	// Detached worktrees have no branch name to pin. Git supports SHA-1 and
	// SHA-256 repositories.
	_, err := hex.DecodeString(head)
	return (len(head) == 40 || len(head) == 64) && err == nil
}

// readManagedGlobalInstruction reads the user's explicit policy without
// following a symlink for either the config directory or instructions file.
func readManagedGlobalInstruction() ([]byte, error) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil, nil
	}
	root, err := os.OpenRoot(home)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer closeManagedContextSource(root)
	entry, err := root.Lstat(".go-cli")
	if errors.Is(err, os.ErrNotExist) || (err == nil && !entry.IsDir()) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	config, err := root.OpenRoot(".go-cli")
	if err != nil {
		return nil, err
	}
	defer closeManagedContextSource(config)
	opened, err := config.Stat(".")
	if err != nil {
		return nil, err
	}
	if !os.SameFile(entry, opened) {
		return nil, errors.New("global instruction directory was replaced during capture")
	}
	return readManagedRegular(config, "AGENTS.md", maxManagedProjectBytes)
}

func readManagedMetadata(dir, path string) ([]byte, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer closeManagedContextSource(root)
	return readManagedRegular(root, path, 4096)
}

func readManagedRegular(root *os.Root, path string, limit int) ([]byte, error) {
	info, err := root.Lstat(path)
	if errors.Is(err, os.ErrNotExist) || (err == nil && !info.Mode().IsRegular()) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if info.Size() > int64(limit) {
		return nil, errors.New("project instruction or metadata file exceeds the context limit")
	}
	file, err := openManagedContextSource(root, path)
	if err != nil {
		return nil, err
	}
	defer closeManagedContextSource(file)
	opened, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return nil, errors.New("project instruction or metadata file was replaced during capture")
	}
	data, err := io.ReadAll(io.LimitReader(file, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > limit {
		return nil, errors.New("project instruction or metadata file exceeds the context limit")
	}
	return data, nil
}

// These sources are read-only. A close error does not change the captured bytes.
func closeManagedContextSource(source io.Closer) {
	_ = source.Close()
}
