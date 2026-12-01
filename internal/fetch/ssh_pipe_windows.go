//go:build windows

package fetch

import (
	"errors"
	"io"
	"os"
	"syscall"
)

const errWindowsPipeBusy = syscall.Errno(231) // ERROR_PIPE_BUSY

// openPlatformWindowsNamedPipe opens a validated `\\.\pipe\...` Windows named
// pipe with `FILE_FLAG_OVERLAPPED` so Go's runtime binds the handle to IOCP,
// enabling `SetDeadline` and asynchronous `Close()` interruption on stalled
// SSH agent RPCs (see docs/issues/git-go-v0.3.0-ssh-swap.md).
func openPlatformWindowsNamedPipe(pipePath string) (io.ReadWriteCloser, error) {
	return os.OpenFile(pipePath, os.O_RDWR|syscall.FILE_FLAG_OVERLAPPED, 0)
}

func isWindowsPipeBusy(err error) bool {
	return errors.Is(err, errWindowsPipeBusy)
}
