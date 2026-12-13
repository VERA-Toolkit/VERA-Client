// SPDX-License-Identifier: Apache-2.0

// Package client provides the local client: a SQLite-backed key-value store
// whose lifecycle is serialized by a host-exclusive lock file, a thin
// store-before-send layer for session inputs, the M1 turn/run seam (explicit
// turn start, SSE event-stream consumption with seq ordering and resumption,
// Stop, and bounded history reads), the M3 human-review decision seam (one
// decision bound to a candidate manifest and its five mandatory evidence
// reference classes, with by-candidate and by-task reads), and the
// session-directory and creation-journal extension used by the local web host.
// The host also reads one bounded page of admitted session input content from
// the Agent so the page can render the user side of each turn; that read is
// read-only, keeps no text locally, and fails closed instead of answering an
// empty page.
//
// The store keeps its database and WAL companions under the platform runtime
// data directory, validates the database before use, and writes through SQLite
// transactions. The send layer stores pending and then sent before any request
// leaves the process and treats an unclear answer as unknown, never as zero
// sends. Session creation uses the same store-before-send order under
// create:v1:<operation_id> and reconciles an unclear answer by the original
// identity; session state is indexed under state:v1:<session_id>, and one
// bounded index:v1:create:unresolved key lets the page discover an unresolved
// creation after the browser-side operation id is lost. The index never evicts
// an unresolved operation to make room; a full index refuses a new creation
// before any request. The review seam forwards decisions and displays evidence
// references only; it never resolves a reference to content and it never
// commits, pushes, deploys or publishes. The input-content read never admits,
// resends or rewrites anything: it only shows the Agent's own text.
package client
