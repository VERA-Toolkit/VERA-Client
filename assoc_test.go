// SPDX-License-Identifier: Apache-2.0

package client

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// TestAssociationKey checks the versioned key shape the store relies on.
func TestAssociationKey(t *testing.T) {
	if got := associationKey("op-1"); got != "assoc:v1:op-1" {
		t.Fatalf("associationKey = %q, want assoc:v1:op-1", got)
	}
	if associationKeyPrefix != "assoc:v1:" {
		t.Fatalf("association key prefix = %q, want assoc:v1:", associationKeyPrefix)
	}
}

// TestStateTransitionAllowed checks the closed set and its rule that a known
// outcome is never erased.
func TestStateTransitionAllowed(t *testing.T) {
	states := []State{StatePending, StateSent, StateAccepted, StateFailed, StateUnknown}
	for _, s := range states {
		if !s.valid() {
			t.Fatalf("state %q is not in the closed set", s)
		}
		if !stateTransitionAllowed(s, s) {
			t.Fatalf("state %q cannot be rewritten with itself", s)
		}
	}
	if State("sent-ish").valid() {
		t.Fatalf("unknown state accepted by valid()")
	}

	allowed := map[State][]State{
		StatePending:  {StateSent},
		StateSent:     {StateAccepted, StateFailed, StateUnknown},
		StateUnknown:  {StateAccepted},
		StateAccepted: nil,
		StateFailed:   nil,
	}
	for from, targets := range allowed {
		for _, to := range states {
			want := false
			for _, target := range targets {
				if to == target {
					want = true
				}
			}
			if to == from {
				want = true
			}
			if got := stateTransitionAllowed(from, to); got != want {
				t.Fatalf("stateTransitionAllowed(%q, %q) = %v, want %v", from, to, got, want)
			}
		}
	}
}

// TestDecodeAssociationRejects checks that a stored record outside the closed
// set or belonging to another key is reported as corruption, not trusted.
func TestDecodeAssociationRejects(t *testing.T) {
	good := Association{
		OperationID:   "op-1",
		SessionID:     "s-1",
		TargetAgent:   "agent:dev",
		TargetScope:   "dev:local",
		RequestDigest: "digest",
		State:         StatePending,
		CreatedAt:     "2026-01-01T00:00:00Z",
		UpdatedAt:     "2026-01-01T00:00:00Z",
	}
	raw, err := encodeAssociation(good)
	if err != nil {
		t.Fatalf("encodeAssociation: %v", err)
	}
	decoded, err := decodeAssociation(associationKey("op-1"), raw)
	if err != nil {
		t.Fatalf("decodeAssociation: %v", err)
	}
	if decoded.OperationID != good.OperationID || decoded.State != good.State || decoded.RequestDigest != good.RequestDigest {
		t.Fatalf("round trip changed the record: %+v", decoded)
	}

	cases := map[string]struct {
		key string
		raw string
	}{
		"not json":          {associationKey("op-1"), "{"},
		"unknown state":     {associationKey("op-1"), `{"operation_id":"op-1","target_agent":"a","target_scope":"s","request_digest":"d","state":"done"}`},
		"other operation":   {associationKey("op-1"), `{"operation_id":"op-2","target_agent":"a","target_scope":"s","request_digest":"d","state":"pending"}`},
		"no request digest": {associationKey("op-1"), `{"operation_id":"op-1","target_agent":"a","target_scope":"s","state":"pending"}`},
		"no state":          {associationKey("op-1"), `{"operation_id":"op-1","target_agent":"a","target_scope":"s","request_digest":"d"}`},
		"no target agent":   {associationKey("op-1"), `{"operation_id":"op-1","target_scope":"s","request_digest":"d","state":"pending"}`},
		"no target scope":   {associationKey("op-1"), `{"operation_id":"op-1","target_agent":"a","request_digest":"d","state":"pending"}`},
		"unknown mode":      {associationKey("op-1"), `{"operation_id":"op-1","target_agent":"a","target_scope":"s","request_digest":"d","state":"pending","mode":"reuse"}`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := decodeAssociation(tc.key, []byte(tc.raw)); !errors.Is(err, ErrCorrupt) {
				t.Fatalf("decodeAssociation = %v, want ErrCorrupt", err)
			}
		})
	}
}

// TestEncodeAssociationShape checks the persisted field names against the
// agreed association record, that an empty receipt is still present as JSON
// null rather than silently omitted, and that no body text is stored.
func TestEncodeAssociationShape(t *testing.T) {
	raw, err := encodeAssociation(Association{
		OperationID: "op-1",
		SessionID:   "s-1",
		TargetAgent: "agent:dev",
		TargetScope: "dev:local",
		State:       StatePending,
	})
	if err != nil {
		t.Fatalf("encodeAssociation: %v", err)
	}
	var decoded map[string]json.RawMessage
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("stored record is not JSON: %v", err)
	}
	for _, field := range []string{
		"operation_id", "session_id", "target_agent", "target_scope",
		"request_digest", "state", "created_at", "updated_at", "receipt",
		"last_error",
	} {
		if _, ok := decoded[field]; !ok {
			t.Fatalf("stored record is missing %q: %s", field, raw)
		}
	}
	if string(decoded["receipt"]) != "null" {
		t.Fatalf("empty receipt = %s, want null", decoded["receipt"])
	}
	// C7 keeps the non-secret minimum only: no body text, no credential.
	for _, forbidden := range []string{"content_text", "body", "content", "credential", "token", "secret"} {
		if _, ok := decoded[forbidden]; ok {
			t.Fatalf("stored record carries %q: %s", forbidden, raw)
		}
	}
}

// TestSendRequestDigest checks that the digest covers the whole request, so a
// changed field cannot reuse an operation identity unnoticed.
func TestSendRequestDigest(t *testing.T) {
	base := testSendRequest()
	if base.digest() != base.digest() {
		t.Fatalf("digest is not stable")
	}
	if len(base.digest()) != 64 {
		t.Fatalf("digest %q is not a hex sha256", base.digest())
	}

	mutations := map[string]func(*SendRequest){
		"operation id":  func(r *SendRequest) { r.OperationID = "op-2" },
		"session id":    func(r *SendRequest) { r.SessionID = "s-2" },
		"target agent":  func(r *SendRequest) { r.TargetAgent = "agent:other" },
		"target scope":  func(r *SendRequest) { r.TargetScope = "other:scope" },
		"premise basis": func(r *SendRequest) { r.PremiseBasis = "basis-8" },
		"content":       func(r *SendRequest) { r.ContentText = "hello!" },
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			changed := testSendRequest()
			mutate(&changed)
			if changed.digest() == base.digest() {
				t.Fatalf("digest did not change when %s changed", name)
			}
		})
	}

	// A field boundary must not be forgeable by moving characters between
	// fields.
	joined := SendRequest{OperationID: "op-1", SessionID: "ab", TargetAgent: "a", TargetScope: "s", PremiseBasis: "c", ContentText: "d"}
	split := SendRequest{OperationID: "op-1", SessionID: "a", TargetAgent: "a", TargetScope: "s", PremiseBasis: "bc", ContentText: "d"}
	if joined.digest() == split.digest() {
		t.Fatalf("digest does not separate field boundaries")
	}
}

// TestSendRequestModeValidationAndDigest checks the closed input-mode set and
// that the mode participates in the digest.
func TestSendRequestModeValidationAndDigest(t *testing.T) {
	if err := testSendRequest().validate(); err != nil {
		t.Fatalf("existing-session request = %v", err)
	}

	fresh := testSendRequest()
	fresh.Mode = "new"
	fresh.SessionID = ""
	if err := fresh.validate(); err != nil {
		t.Fatalf("new-session request = %v, want valid", err)
	}

	withSession := testSendRequest()
	withSession.Mode = "new"
	if err := withSession.validate(); err == nil {
		t.Fatalf("a new-session request naming a session was accepted")
	}

	unknown := testSendRequest()
	unknown.Mode = "reuse"
	if err := unknown.validate(); err == nil {
		t.Fatalf("an unknown input mode was accepted")
	}

	// With the session id held empty, the mode alone still changes the digest.
	emptyExisting := SendRequest{OperationID: "op-1", TargetAgent: "a", TargetScope: "s", PremiseBasis: "c", ContentText: "d"}
	emptyNew := emptyExisting
	emptyNew.Mode = "new"
	if emptyExisting.digest() == emptyNew.digest() {
		t.Fatalf("the digest does not cover the input mode")
	}
	if fresh.digest() == testSendRequest().digest() {
		t.Fatalf("the new-session digest equals the existing-session digest")
	}

	// A stored mode survives a round trip and an unknown one is corruption.
	raw, err := encodeAssociation(Association{
		OperationID:   "op-1",
		Mode:          "new",
		TargetAgent:   "a",
		TargetScope:   "s",
		RequestDigest: "d",
		State:         StatePending,
	})
	if err != nil {
		t.Fatalf("encodeAssociation: %v", err)
	}
	decoded, err := decodeAssociation(associationKey("op-1"), raw)
	if err != nil || decoded.Mode != "new" {
		t.Fatalf("mode round trip = %+v, %v", decoded, err)
	}
}

// TestValidateLabel is a guard on the bounded-label rule: an empty, over-long
// or control-laden label is refused before it becomes part of a store key or a
// recorded association.
func TestValidateLabel(t *testing.T) {
	if err := validateLabel("operation id", "op-1"); err != nil {
		t.Fatalf("validateLabel(op-1) = %v", err)
	}
	if err := validateLabel("operation id", strings.Repeat("a", maxLabelLength)); err != nil {
		t.Fatalf("a label exactly at the limit was rejected: %v", err)
	}
	cases := map[string]string{
		"empty":             "",
		"control character": "op\x001",
		"newline":           "op\n1",
		"over the limit":    strings.Repeat("a", maxLabelLength+1),
	}
	for name, value := range cases {
		t.Run(name, func(t *testing.T) {
			if err := validateLabel("operation id", value); err == nil {
				t.Fatalf("validateLabel(%q) accepted an unusable label", value)
			}
		})
	}
}
