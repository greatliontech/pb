package genrequest

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestLocalFilesWindowsPipeRejected(t *testing.T) {
	if os.Getenv("PB_SOURCE_PIPE_CHILD") != "" {
		ordinary, err := os.CreateTemp(t.TempDir(), "ordinary")
		if err != nil {
			t.Fatal(err)
		}
		info, err := ordinary.Stat()
		ordinary.Close()
		if err != nil {
			t.Fatal(err)
		}
		name := fmt.Sprintf(`\\.\pipe\pb-source-%d`, os.Getpid())
		path, err := windows.UTF16PtrFromString(name)
		if err != nil {
			t.Fatal(err)
		}
		server, err := windows.CreateNamedPipe(path, windows.PIPE_ACCESS_DUPLEX|windows.FILE_FLAG_OVERLAPPED, windows.PIPE_TYPE_BYTE|windows.PIPE_WAIT, 1, 4096, 4096, 0, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer windows.CloseHandle(server)
		client, err := openLocalRead(nil, name)
		if err != nil {
			t.Fatal(err)
		}
		if data, err := readMemberFile(client, info); err == nil || data != nil {
			t.Fatalf("pipe admitted: %q %v", data, err)
		}
		if _, err := client.Stat(); err == nil {
			t.Fatal("rejected pipe handle leaked")
		}
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLocalFilesWindowsPipeRejected$")
	cmd.Env = append(os.Environ(), "PB_SOURCE_PIPE_CHILD=1")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("pipe rejection: %v (deadline: %v)\n%s", err, ctx.Err(), output)
	}
}
