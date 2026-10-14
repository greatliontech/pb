package genrequest

import (
	"os"
	"syscall"
)

// Windows named-pipe clients fail when no instance is available; opening a client
// does not call WaitNamedPipe. Overlapped handles avoid synchronous pipe I/O, and
// the caller rejects nonregular handles before any read. These flags are supported
// by both os.OpenFile and os.Root.OpenFile on the module's Go toolchain.
const localReadFlags = os.O_RDONLY | syscall.FILE_FLAG_OVERLAPPED
