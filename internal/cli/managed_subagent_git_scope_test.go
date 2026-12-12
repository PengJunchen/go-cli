package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/pengjunchen/go-cli/internal/core"
)

func TestManagedChildPinsBranchAndAllowsCommitsOnIt(t *testing.T) {
	useManagedTestHome(t)
	workspace := t.TempDir()
	t.Chdir(workspace)
	gitDir := filepath.Join(workspace, ".git")
	branch := filepath.Join(gitDir, "refs", "heads", "main")
	require.NoError(t, os.MkdirAll(filepath.Dir(branch), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o600))
	first, second := strings.Repeat("a", 40), strings.Repeat("b", 40)
	require.NoError(t, os.WriteFile(branch, []byte(first+"\n"), 0o600))
	s := &assembleState{managedChildren: newManagedChildGroup()}
	task := core.SubAgentConfig{ParentRunID: "run"}
	_, oldPrefix, check, err := s.managedChildProjectPrompt(t.Context(), task, "model", nil)
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(branch, []byte(second+"\n"), 0o600))
	require.NoError(t, check(t.Context()), "delegated work can commit on the current branch")
	require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(branch), "other"), []byte(second+"\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/other\n"), 0o600))
	require.ErrorContains(t, check(t.Context()), "project instructions or Git branch changed")
	_, newPrefix, _, err := s.managedChildProjectPrompt(t.Context(), task, "model", nil)
	require.NoError(t, err)
	require.NotEqual(t, oldPrefix, newPrefix)
}

func TestManagedChildPinsDetachedLinkedWorktreeHead(t *testing.T) {
	useManagedTestHome(t)
	workspace := t.TempDir()
	t.Chdir(workspace)
	common := t.TempDir()
	metadata := filepath.Join(common, "worktrees", "child")
	require.NoError(t, os.MkdirAll(metadata, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(workspace, ".git"), []byte("gitdir: "+metadata+"\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(metadata, "commondir"), []byte("../..\n"), 0o600))
	head := filepath.Join(metadata, "HEAD")
	require.NoError(t, os.WriteFile(head, []byte(strings.Repeat("a", 40)+"\n"), 0o600))
	s := &assembleState{}
	_, _, check, err := s.managedChildProjectPrompt(t.Context(), core.SubAgentConfig{}, "model", nil)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(head, []byte(strings.Repeat("b", 40)+"\n"), 0o600))
	require.ErrorContains(t, check(t.Context()), "project instructions or Git branch changed")
	require.NoError(t, os.WriteFile(head, []byte("ref: refs/heads/main\nmalformed"), 0o600))
	_, prefix, _, err := s.managedChildProjectPrompt(t.Context(), core.SubAgentConfig{}, "model", nil)
	require.NoError(t, err)
	require.NotContains(t, prefix, "Delegated project scope", "malformed metadata cannot establish a shared scope")
}
