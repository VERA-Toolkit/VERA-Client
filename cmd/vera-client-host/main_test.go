// SPDX-License-Identifier: Apache-2.0

package main

import "testing"

// TestValidateLoopbackAddr is the table for the command's listener gate: only
// an explicit IPv4 loopback host and a valid port may pass.
func TestValidateLoopbackAddr(t *testing.T) {
	cases := map[string]bool{
		"127.0.0.1:0":     true,
		"127.0.0.1:8787":  true,
		"127.0.0.1:65535": true,
		"0.0.0.0:8787":    false,
		":8787":           false,
		"localhost:8787":  false,
		"[::1]:8787":      false,
		"127.0.0.2:8787":  false,
		"127.0.0.1":       false,
		"127.0.0.1:99999": false,
		"127.0.0.1:port":  false,
	}
	for addr, want := range cases {
		t.Run(addr, func(t *testing.T) {
			if got := validateLoopbackAddr(addr) == nil; got != want {
				t.Fatalf("validateLoopbackAddr(%q) = %v, want %v", addr, got, want)
			}
		})
	}
}
