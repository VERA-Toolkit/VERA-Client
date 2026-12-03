// SPDX-License-Identifier: Apache-2.0

package client

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// associationKeyPrefix namespaces one send association in the key-value store.
// The encoding version is part of the key, so a later change can be stored
// side by side instead of rewriting existing records.
const associationKeyPrefix = "assoc:v1:"

const (
	// maxLabelLength bounds every non-secret label this layer stores: the
	// operation id (which becomes part of the store key), the session id, and
	// the target agent and scope. A longer value is refused before anything is
	// stored or sent.
	maxLabelLength = 200

	// maxLastErrorLength bounds the stored last_error, so a recorded
	// association cannot grow with an arbitrary host answer. Every branch that
	// writes last_error passes through oneLine.
	maxLastErrorLength = 240
)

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
	// StateFailed means the host refused the input for a definite reason, so no
	// receipt can exist for this identity and a lookup is not owed.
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
// It keeps the non-secret minimum a reconciliation needs: the original
// operation identity, the session, the input mode, the target agent and scope,
// the request digest, the state, the receipt and a bounded account of the last
// problem. It holds no body text, no credential and no secret.
//
// Mode is empty for an existing-session input and "new" for a first input that
// forms the session. The mode is part of the request digest, so the two shapes
// can never replay as each other.
//
// TargetAgent and TargetScope name where the input was aimed. They are recorded
// and digested but not sent: the development host fixes its own subject and
// scope, and its admission body accepts neither.
//
// Receipt holds the Agent's receipt verbatim. The receipt has no content text:
// its content branch carries only the digest and the byte length, so the store
// keeps no body. RefusalCode and RefusalReason are the closed refusal labels of
// a definite refusal; ContentDigest and PremiseDigest are the non-secret
// fingerprints that let a replay say which part changed. Replayed is set on the
// value returned for a replay and is never persisted.
type Association struct {
	OperationID   string          `json:"operation_id"`
	SessionID     string          `json:"session_id"`
	Mode          string          `json:"mode,omitempty"`
	TargetAgent   string          `json:"target_agent"`
	TargetScope   string          `json:"target_scope"`
	RequestDigest string          `json:"request_digest"`
	ContentDigest string          `json:"content_digest,omitempty"`
	PremiseDigest string          `json:"premise_digest,omitempty"`
	State         State           `json:"state"`
	CreatedAt     string          `json:"created_at"`
	UpdatedAt     string          `json:"updated_at"`
	Receipt       json.RawMessage `json:"receipt"`
	LastError     string          `json:"last_error"`
	RefusalCode   string          `json:"refusal_code,omitempty"`
	RefusalReason string          `json:"refusal_reason,omitempty"`
	// UnknownStage is the technical stage of the last unknown answer
	// (preflight, commit, storage). It lets the local host answer 202 commit or
	// 503 preflight honestly. Replayed is set on the value returned for a replay
	// and is never persisted.
	UnknownStage string `json:"unknown_stage,omitempty"`
	Replayed     bool   `json:"-"`
}

// associationKey returns the store key of one operation identity.
func associationKey(operationID string) string {
	return associationKeyPrefix + operationID
}

// timestamp renders t the way the store records association times.
func timestamp(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

// validateLabel rejects an empty, over-long or control-laden non-secret label.
// The length bound is this layer's own: an operation id becomes part of a store
// key and every label is copied into the association record, so neither the
// store nor the host is asked to absorb an unbounded value.
func validateLabel(name, value string) error {
	if value == "" {
		return fmt.Errorf("client sender: %s is empty", name)
	}
	if len(value) > maxLabelLength {
		return fmt.Errorf("client sender: %s is %d bytes, above the %d byte limit", name, len(value), maxLabelLength)
	}
	if strings.IndexFunc(value, unicode.IsControl) >= 0 {
		return fmt.Errorf("client sender: %s %q contains a control character", name, value)
	}
	return nil
}

// oneLine flattens s into a single line bounded by maxLastErrorLength, without
// splitting a UTF-8 sequence. Every path that writes last_error passes through
// it, so a host answer cannot make a stored association large or multi-line.
func oneLine(s string) string {
	flat := string(bytes.Map(func(r rune) rune {
		switch r {
		case '\n', '\r', '\t':
			return ' '
		}
		return r
	}, []byte(s)))
	flat = strings.TrimSpace(flat)
	if len(flat) <= maxLastErrorLength {
		return flat
	}
	cut := maxLastErrorLength
	for cut > 0 && !utf8.RuneStart(flat[cut]) {
		cut--
	}
	return flat[:cut] + "..."
}

// OneLine flattens s into a single line bounded by maxLastErrorLength without
// splitting a UTF-8 sequence. It is the exported form of the rule every stored
// diagnostic line uses, so a host package can bound its own local error text
// with the same UTF-8-safe behavior.
func OneLine(s string) string { return oneLine(s) }

// decodeAssociation parses one stored record and rejects a state outside the
// closed set, a record that no longer names its own key, or a record missing
// the non-secret material a reconciliation needs.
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
	if rec.Mode != "" && rec.Mode != "new" {
		return Association{}, fmt.Errorf("%w: %s has unknown mode %q", ErrCorrupt, key, rec.Mode)
	}
	if rec.TargetAgent == "" || rec.TargetScope == "" {
		return Association{}, fmt.Errorf("%w: %s has no target agent or scope", ErrCorrupt, key)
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
