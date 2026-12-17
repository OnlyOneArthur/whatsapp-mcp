//go:build !linux

package main

import "net"

func wrapPeerCredListener(inner net.Listener) net.Listener {
	return inner
}
