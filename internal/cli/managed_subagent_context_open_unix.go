//go:build unix

package cli

import (
	"os"

	"golang.org/x/sys/unix"
)

func openManagedContextSource(root *os.Root, path string) (*os.File, error) {
	// A FIFO can replace the inspected file before open. Return its handle
	// without waiting for a writer so the caller can reject the replacement.
	return root.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK, 0)
}
