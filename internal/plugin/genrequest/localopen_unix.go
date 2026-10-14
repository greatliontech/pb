//go:build linux || darwin

package genrequest

import (
	"os"
	"syscall"
)

// O_NONBLOCK lets a substituted FIFO reach type validation without a writer.
const localReadFlags = os.O_RDONLY | syscall.O_NONBLOCK
