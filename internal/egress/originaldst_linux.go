//go:build linux

package egress

import (
	"errors"
	"golang.org/x/sys/unix"
	"net"
	"unsafe"
)

// OriginalDestination retrieves the IPv4 destination saved by netfilter REDIRECT.
func OriginalDestination(c *net.TCPConn) (*net.TCPAddr, error) {
	raw, e := c.SyscallConn()
	if e != nil {
		return nil, e
	}
	var addr [16]byte
	size := uint32(len(addr))
	var sockErr error
	e = raw.Control(func(fd uintptr) {
		_, _, errno := unix.Syscall6(unix.SYS_GETSOCKOPT, fd, unix.SOL_IP, 80, uintptr(unsafe.Pointer(&addr[0])), uintptr(unsafe.Pointer(&size)), 0)
		if errno != 0 {
			sockErr = errno
		}
	})
	if e != nil {
		return nil, e
	}
	if sockErr != nil {
		return nil, sockErr
	}
	if size != 16 {
		return nil, errors.New("unsupported original destination")
	}
	return &net.TCPAddr{IP: net.IPv4(addr[4], addr[5], addr[6], addr[7]), Port: int(addr[2])<<8 | int(addr[3])}, nil
}
