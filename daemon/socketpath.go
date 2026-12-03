package daemon

import (
	"fmt"
	"runtime"
)

// SocketPathLimit is the longest Unix socket path, in bytes, this platform can
// bind: the size of sockaddr_un's path field less the terminating NUL. That
// field is 108 bytes on Linux and Windows and 104 on macOS and the BSDs, and
// Go's syscall package refuses a path that leaves no room for the NUL.
func SocketPathLimit() int {
	switch runtime.GOOS {
	case "linux", "android", "windows":
		return 107
	default:
		return 103
	}
}

// SocketPathTooLongError reports a socket path that cannot be bound on this
// platform. Binding it would fail with an opaque "invalid argument".
type SocketPathTooLongError struct {
	Path  string
	Limit int
}

func (e *SocketPathTooLongError) Error() string {
	return fmt.Sprintf("socket path %s is %d bytes, over this platform's %d-byte limit for Unix sockets", e.Path, len(e.Path), e.Limit)
}

// CheckSocketPath returns a *SocketPathTooLongError when path is too long to
// bind as a Unix socket on this platform.
func CheckSocketPath(path string) error {
	if limit := SocketPathLimit(); len(path) > limit {
		return &SocketPathTooLongError{Path: path, Limit: limit}
	}
	return nil
}
