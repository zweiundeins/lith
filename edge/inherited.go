package edge

import (
	"fmt"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

// firstInherited is the first descriptor systemd passes
// (SD_LISTEN_FDS_START), another one in tests.
var firstInherited = 3

// Inherited returns the listener that systemd opened for this process in a
// .socket unit with FileDescriptorName=name, or nil if it passed none. A
// service whose metrics come in through one can run with PrivateNetwork=yes:
// Prometheus reaches it, and it reaches nothing on the host's loopback.
// The other listeners systemd passed stay for later calls.
func Inherited(name string) (net.Listener, error) {
	if pid, _ := strconv.Atoi(os.Getenv("LISTEN_PID")); pid != os.Getpid() {
		return nil, nil
	}
	n, _ := strconv.Atoi(os.Getenv("LISTEN_FDS"))
	names := strings.Split(os.Getenv("LISTEN_FDNAMES"), ":")
	i := slices.Index(names, name)
	if i < 0 || i >= n {
		return nil, nil
	}
	fd := firstInherited + i
	syscall.CloseOnExec(fd)
	f := os.NewFile(uintptr(fd), name)
	defer f.Close() // FileListener has a copy
	ln, err := net.FileListener(f)
	if err != nil {
		return nil, fmt.Errorf("edge: the inherited socket %q: %w", name, err)
	}
	names[i] = "" // its descriptor is closed
	os.Setenv("LISTEN_FDNAMES", strings.Join(names, ":"))
	return ln, nil
}
