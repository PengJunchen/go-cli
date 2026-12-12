//go:build unix

package cli

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestManagedContextSourceOpensReplacementFIFOWithoutBlocking(t *testing.T) {
	directory := t.TempDir()
	root, err := os.OpenRoot(directory)
	require.NoError(t, err)
	defer closeManagedContextSource(root)
	instruction := filepath.Join(directory, "AGENTS.md")
	require.NoError(t, os.WriteFile(instruction, []byte("original instruction"), 0o600))
	checked, err := root.Lstat("AGENTS.md")
	require.NoError(t, err)
	require.True(t, checked.Mode().IsRegular())
	require.NoError(t, os.Remove(instruction))
	require.NoError(t, unix.Mkfifo(instruction, 0o600))

	// Hold both ends open so the old blocking open fails an assertion
	// instead of hanging the test. An idle writer provides no data or EOF.
	reader, err := unix.Open(instruction, unix.O_RDONLY|unix.O_NONBLOCK, 0)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, unix.Close(reader)) })
	writer, err := unix.Open(instruction, unix.O_WRONLY|unix.O_NONBLOCK, 0)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, unix.Close(writer)) })

	file, err := openManagedContextSource(root, "AGENTS.md")
	require.NoError(t, err)
	defer closeManagedContextSource(file)
	opened, err := file.Stat()
	require.NoError(t, err)
	require.NotZero(t, opened.Mode()&os.ModeNamedPipe)
	raw, err := file.SyscallConn()
	require.NoError(t, err)
	var flags int
	var flagErr, readErr error
	require.NoError(t, raw.Control(func(fd uintptr) {
		flags, flagErr = unix.FcntlInt(fd, unix.F_GETFL, 0)
		if flagErr == nil && flags&unix.O_NONBLOCK != 0 {
			var buffer [1]byte
			_, readErr = unix.Read(int(fd), buffer[:])
		}
	}))
	require.NoError(t, flagErr)
	require.NotZero(t, flags&unix.O_NONBLOCK)
	require.ErrorIs(t, readErr, unix.EAGAIN)
}
