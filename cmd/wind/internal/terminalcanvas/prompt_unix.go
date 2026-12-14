//go:build unix

package terminalcanvas

import (
	"io"
	"os"

	"golang.org/x/sys/unix"
)

// os.File.Write on standard error raises SIGPIPE on EPIPE, bypassing
// deferred terminal restoration. Use the file's poller and write lock but
// return EPIPE locally without changing the process-wide signal policy.
func writePromptBytes(writer io.Writer, payload []byte) (int, error) {
	file, ok := writer.(*os.File)
	if !ok {
		return writer.Write(payload)
	}
	conn, err := file.SyscallConn()
	if err != nil {
		return 0, err
	}
	var n int
	var writeErr error
	if err := conn.Write(func(fd uintptr) bool {
		for {
			n, writeErr = unix.Write(int(fd), payload)
			if writeErr != unix.EINTR {
				return writeErr != unix.EAGAIN
			}
		}
	}); err != nil {
		return 0, err
	}
	return n, writeErr
}
