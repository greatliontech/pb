//go:build !windows

package fetch

import (
	"fmt"
	"io"
	"io/fs"
)

func openPlatformWindowsNamedPipe(pipePath string) (io.ReadWriteCloser, error) {
	return nil, fmt.Errorf("%w: Windows named pipe %q is only supported on windows", fs.ErrInvalid, pipePath)
}

func isWindowsPipeBusy(error) bool {
	return false
}
