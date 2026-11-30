// SPDX-License-Identifier: Apache-2.0

// Package client provides the local client store: a SQLite-backed key-value
// store whose lifecycle is serialized by a host-exclusive lock file. It keeps
// its database and WAL companions under the platform runtime data directory,
// validates the database before use, and writes through SQLite transactions.
package client
