// SPDX-License-Identifier: Apache-2.0

// Package web embeds the single development-only page served by
// cmd/vera-client-host. It selects no frontend framework and loads nothing from
// the network: the page is plain HTML, CSS and browser JavaScript.
package web

import _ "embed"

// IndexHTML is the one page served at /. It is compiled into the binary, so the
// host does not read a file from the working directory at runtime.
//
//go:embed index.html
var IndexHTML []byte
