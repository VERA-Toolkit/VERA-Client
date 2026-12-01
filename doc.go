// SPDX-License-Identifier: Apache-2.0

// Package client provides the local client: a SQLite-backed key-value store
// whose lifecycle is serialized by a host-exclusive lock file, and a thin
// store-before-send layer that records one typed association per operation
// identity before it talks to the local development host.
//
// The store keeps its database and WAL companions under the platform runtime
// data directory, validates the database before use, and writes through SQLite
// transactions. The send layer stores pending and then sent before any request
// leaves the process and treats an unclear answer as unknown, never as zero
// sends.
package client
