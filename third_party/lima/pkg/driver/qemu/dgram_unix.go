//go:build !windows

// SPDX-FileCopyrightText: Copyright The Lima Authors
// SPDX-License-Identifier: Apache-2.0

package qemu

import (
	"net"
	"os"
	"runtime"
	"syscall"

	"github.com/sirupsen/logrus"
)

const (
	dgramSendBufBytes = 1 << 20
	dgramRecvBufBytes = 4 << 20
)

func dgramBufferCapped(goos string, sendBuf, recvBuf int) bool {
	if goos == "linux" {
		// Linux doubles SO_SNDBUF/SO_RCVBUF up to 2 * net.core.{w,r}mem_max.
		return sendBuf < 2*dgramSendBufBytes || recvBuf < 2*dgramRecvBufBytes
	}
	return sendBuf < dgramSendBufBytes || recvBuf < dgramRecvBufBytes
}

// dgramPair returns the two ends of a connected datagram socket, as vz does
// for its network: ours as a net.Conn for the netstack, and QEMU's as a file
// to pass to it (-netdev dgram,local.type=fd). A datagram is a frame, and
// unix datagram sockets neither lose nor reorder them: a full buffer blocks
// the sender.
func dgramPair() (ours net.Conn, qemu *os.File, err error) {
	// The descriptors must not leak into the processes started meanwhile:
	// QEMU gets its end through ExtraFiles.
	syscall.ForkLock.RLock()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_DGRAM, 0)
	if err == nil {
		syscall.CloseOnExec(fds[0])
		syscall.CloseOnExec(fds[1])
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return nil, nil, err
	}
	for _, fd := range fds {
		// Best effort: the kernel caps these (net.core.wmem_max, rmem_max).
		_ = syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_SNDBUF, dgramSendBufBytes)
		_ = syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_RCVBUF, dgramRecvBufBytes)
	}
	if runtime.GOOS == "linux" {
		sendBuf, sendErr := syscall.GetsockoptInt(fds[0], syscall.SOL_SOCKET, syscall.SO_SNDBUF)
		recvBuf, recvErr := syscall.GetsockoptInt(fds[0], syscall.SOL_SOCKET, syscall.SO_RCVBUF)
		if sendErr == nil && recvErr == nil && dgramBufferCapped(runtime.GOOS, sendBuf, recvBuf) {
			logrus.Warnf("Linux capped dgram socket buffers below target (SO_SNDBUF=%d, SO_RCVBUF=%d); raise net.core.rmem_max and net.core.wmem_max to 4194304", sendBuf, recvBuf)
		}
	}
	f := os.NewFile(uintptr(fds[0]), "usernet-dgram")
	defer f.Close()
	ours, err = net.FileConn(f)
	if err != nil {
		syscall.Close(fds[1])
		return nil, nil, err
	}
	return ours, os.NewFile(uintptr(fds[1]), "qemu-dgram"), nil
}
