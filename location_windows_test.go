//go:build windows

// SPDX-License-Identifier: Apache-2.0

package client

import (
	"errors"
	"strings"
	"testing"
)

func TestDriveTypeDecision(t *testing.T) {
	// Removable, RAM and optical media cannot be attached on this machine, so
	// exercise the decision mapping directly rather than through a real device.
	cases := []struct {
		name string
		dt   uint32
		want string // empty means nil
	}{
		{"fixed", driveFixed, ""},
		{"remote", driveRemote, "network path"},
		{"removable", driveRemovable, "removable"},
		{"ramdisk", driveRAMDisk, "ram disk"},
		{"cdrom", driveCDROM, "read-only optical"},
		{"unknown", driveUnknown, "cannot determine"},
		{"no root", driveNoRootDir, "cannot determine"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := locationForDriveType("probe", tc.dt)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("locationForDriveType(...) = %v, want nil", err)
				}
				return
			}
			var le *LocationError
			if !errors.As(err, &le) {
				t.Fatalf("expected *LocationError, got %T (%v)", err, err)
			}
			if !strings.Contains(le.Reason, tc.want) {
				t.Fatalf("reason = %q, want it to contain %q", le.Reason, tc.want)
			}
		})
	}
}
