//go:build !windows

package links

import "syscall"

// Off Windows the bound source address is enough (and SO_BINDTODEVICE would
// need root), so there is nothing extra to set.
func pinControl(int) func(network, address string, c syscall.RawConn) error { return nil }
