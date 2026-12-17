//go:build linux

package main

import (
	"errors"
	"net"
	"os"
	"syscall"
)

type peerCredListener struct {
	net.Listener
	uid uint32
}

func wrapPeerCredListener(inner net.Listener) net.Listener {
	return &peerCredListener{
		Listener: inner,
		uid:      uint32(os.Geteuid()),
	}
}

func (l *peerCredListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if err := verifyUnixPeerUID(conn, l.uid); err != nil {
			_ = conn.Close()
			continue
		}
		return conn, nil
	}
}

func verifyUnixPeerUID(conn net.Conn, expectedUID uint32) error {
	unixConn, ok := conn.(*net.UnixConn)
	if !ok {
		return errors.New("non-unix connection")
	}
	raw, err := unixConn.SyscallConn()
	if err != nil {
		return err
	}
	var cred *syscall.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil {
		return err
	}
	if credErr != nil {
		return credErr
	}
	if cred == nil || cred.Uid != expectedUID {
		return errors.New("peer uid mismatch")
	}
	return nil
}
