//go:build !unix

package cli

import "os"

func openManagedContextSource(root *os.Root, path string) (*os.File, error) {
	return root.Open(path)
}
