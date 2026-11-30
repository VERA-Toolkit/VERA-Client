//go:build windows

// SPDX-License-Identifier: Apache-2.0

package client

import (
	"os"
	"path/filepath"
	"syscall"
)

// acquireHostLock opens host.lock with a share mode of zero (CreateFileW), so
// any other open of the same path fails with a sharing violation.
func acquireHostLock(dir string) (*os.File, error) {
	path := filepath.Join(dir, lockFileName)
	name, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	handle, err := syscall.CreateFile(
		name,
		syscall.GENERIC_READ|syscall.GENERIC_WRITE,
		0, // dwShareMode: deny read, write and delete to every other open
		nil,
		syscall.OPEN_ALWAYS,
		syscall.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		var code uint32
		if errno, ok := err.(syscall.Errno); ok {
			code = uint32(errno)
		}
		return nil, &LockError{
			Path: path,
			Call: "CreateFileW(share=0)",
			Code: code,
			Err:  err,
		}
	}
	return os.NewFile(uintptr(handle), path), nil
}
