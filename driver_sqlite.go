//go:build windows || linux || darwin || freebsd || netbsd || openbsd || illumos

// SPDX-License-Identifier: Apache-2.0

package client

import (
	"errors"
	"fmt"

	sqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// Importing modernc.org/sqlite registers the "sqlite" driver on the GOOS
// targets it supports. classifyDBError maps result codes to sentinel errors.
func classifyDBError(err error) error {
	if err == nil {
		return nil
	}
	var se *sqlite.Error
	if errors.As(err, &se) {
		switch se.Code() & 0xff {
		case sqlite3.SQLITE_CORRUPT:
			return fmt.Errorf("%w: %v", ErrCorrupt, err)
		case sqlite3.SQLITE_NOTADB:
			return fmt.Errorf("%w: %v", ErrIncompatibleFormat, err)
		case sqlite3.SQLITE_FULL:
			return fmt.Errorf("%w: %v", ErrDiskFull, err)
		}
	}
	return err
}
