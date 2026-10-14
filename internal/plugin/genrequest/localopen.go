package genrequest

import "os"

// openLocalRead cannot wait for a FIFO writer on the supported Unix platforms.
// Both rooted source reads and explicit descriptor reads use this boundary.
// The caller validates the opened type and identity before consuming bytes.
func openLocalRead(root *os.Root, name string) (*os.File, error) {
	if root != nil {
		return root.OpenFile(name, localReadFlags, 0)
	}
	return os.OpenFile(name, localReadFlags, 0)
}
