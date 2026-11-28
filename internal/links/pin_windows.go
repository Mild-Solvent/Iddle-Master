//go:build windows

package links

import (
	"syscall"
)

// IP_UNICAST_IF (ws2ipdef.h). Microsoft docs, "IPPROTO_IP socket options":
// the option value is the interface index in network byte order.
const ipUnicastIF = 31

func pinControl(index int) func(network, address string, c syscall.RawConn) error {
	return func(network, address string, c syscall.RawConn) error {
		var serr error
		err := c.Control(func(fd uintptr) {
			idx := uint32(index)
			be := int(idx>>24 | (idx>>8)&0xff00 | (idx<<8)&0xff0000 | idx<<24)
			serr = syscall.SetsockoptInt(syscall.Handle(fd), syscall.IPPROTO_IP, ipUnicastIF, be)
		})
		if err != nil {
			return err
		}
		return serr
	}
}
