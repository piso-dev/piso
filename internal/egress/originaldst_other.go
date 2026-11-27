//go:build !linux

package egress

import (
	"errors"
	"net"
)

func OriginalDestination(c *net.TCPConn) (*net.TCPAddr, error) {
	return nil, errors.New("transparent interception requires Linux")
}
