// SPDX-License-Identifier: Apache-2.0

package client

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode"
)

// associationKeyPrefix namespaces one send association in the key-value store.
// The encoding version is part of the key, so a later change can be stored
// side by side instead of rewriting existing records.
const associationKeyPrefix = "assoc:v1:"

// State is the send state of one association. The set is closed and only moves
// forward:
//
//	pending -> sent -> (accepted | failed | unknown)
//
// pending means the request was recorded but no request has been marked as
// issued; sent means the association was marked as issued, so the outcome is
// not the client's to assume; accepted, failed and unknown are terminal for one
// Send call, and unknown can still become accepted through an identity lookup.
type State string

const (
	// StatePending is the durable record written before anything is sent.
	StatePending State = "pending"
	// StateSent is written before the request leaves the process.
	StateSent State = "sent"
	// StateAccepted means the host returned an admission receipt.
	StateAccepted State = "accepted"
	// StateFailed means the host refused the input for a domain reason.
	StateFailed State = "failed"
	// StateUnknown means the request may have been applied and no receipt has
	// been recovered yet. It never means "nothing was sent".
	StateUnknown State = "unknown"
)

// valid reports whether s is one of the five closed-set states.
func (s State) valid() bool {
	switch s {
	case StatePending, StateSent, StateAccepted, StateFailed, StateUnknown:
		return true
	default:
		return false
	}
}

// stateTransitionAllowed reports whether an association may move from one
// durable state to another. Writing the same state again is allowed; any move
// that would erase a known outcome is not.
func stateTransitionAllowed(from, to State) bool {
	switch from {
	case StatePending:
		return to == StatePending || to == StateSent
	case StateSent:
		return to == StateSent || to == StateAccepted || to == StateFailed || to == StateUnknown
	case StateUnknown:
		return to == StateUnknown || to == StateAccepted
	case StateAccepted, StateFailed:
		return to == from
	default:
		return false
	}
}

// Association is the durable send record of one operation identity. It is the
// only thing that says what this client did, and it is stored under
// assoc:v1:<operation_id> before the request it describes is issued.
//
// Receipt holds the host's admission receipt verbatim; this client does not
// restate the host's receipt shape. LastError is a short, single-line account
// of why the association is not accepted.
type Association struct {
	OperationID   string          `json:"operation_id"`
	SessionID     string          `json:"session_id"`
	RequestDigest string          `json:"request_digest"`
	State         State           `json:"state"`
	CreatedAt     string          `json:"created_at"`
	UpdatedAt     string          `json:"updated_at"`
	Receipt       json.RawMessage `json:"receipt"`
	LastError     string          `json:"last_error"`
}

// associationKey returns the store key of one operation identity.
func associationKey(operationID string) string {
	return associationKeyPrefix + operationID
}

// timestamp renders t the way the store records association times.
func timestamp(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

// validateOperationID rejects identities that cannot be stored as a key or
// replayed as a lookup query without ambiguity. The sender does not impose a
// length limit: the store and the host own their own bounds.
func validateOperationID(id string) error {
	if id == "" {
		return fmt.Errorf("client sender: operation id is empty")
	}
	if strings.IndexFunc(id, unicode.IsControl) >= 0 {
		return fmt.Errorf("client sender: operation id %q contains a control character", id)
	}
	return nil
}

// decodeAssociation parses one stored record and rejects a state outside the
// closed set or a record that no longer names its own key.
func decodeAssociation(key string, raw []byte) (Association, error) {
	var rec Association
	if err := json.Unmarshal(raw, &rec); err != nil {
		return Association{}, fmt.Errorf("%w: %s is not a valid association: %v", ErrCorrupt, key, err)
	}
	if !rec.State.valid() {
		return Association{}, fmt.Errorf("%w: %s has state %q", ErrCorrupt, key, rec.State)
	}
	if associationKey(rec.OperationID) != key {
		return Association{}, fmt.Errorf("%w: %s names operation %q", ErrCorrupt, key, rec.OperationID)
	}
	if rec.RequestDigest == "" {
		return Association{}, fmt.Errorf("%w: %s has no request digest", ErrCorrupt, key)
	}
	return rec, nil
}

// encodeAssociation renders one record for the store.
func encodeAssociation(rec Association) ([]byte, error) {
	raw, err := json.Marshal(rec)
	if err != nil {
		return nil, fmt.Errorf("client sender: encode association %q: %w", rec.OperationID, err)
	}
	return raw, nil
}
