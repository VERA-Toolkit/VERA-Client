//go:build linux || darwin || dragonfly || freebsd || netbsd || openbsd

// SPDX-License-Identifier: Apache-2.0

package client

import (
	"os"
	"path/filepath"
	"syscall"
)

// acquireHostLock is the non-Windows fallback using an exclusive flock on
// host.lock, available only where syscall.Flock exists.
func acquireHostLock(dir string) (*os.File, error) {
	path := filepath.Join(dir, lockFileName)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		var code uint32
		if errno, ok := err.(syscall.Errno); ok {
			code = uint32(errno)
		}
		return nil, &LockError{
			Path: path,
			Call: "flock(LOCK_EX|LOCK_NB)",
			Code: code,
			Err:  err,
		}
	}
	return f, nil
}
