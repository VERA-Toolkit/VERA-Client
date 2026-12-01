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
		"unknown state":     {associationKey("op-1"), `{"operation_id":"op-1","request_digest":"d","state":"done"}`},
		"other operation":   {associationKey("op-1"), `{"operation_id":"op-2","request_digest":"d","state":"pending"}`},
		"no request digest": {associationKey("op-1"), `{"operation_id":"op-1","state":"pending"}`},
		"no state":          {associationKey("op-1"), `{"operation_id":"op-1","request_digest":"d"}`},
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
// agreed association record and that an empty receipt is still present as JSON
// null rather than silently omitted.
func TestEncodeAssociationShape(t *testing.T) {
	raw, err := encodeAssociation(Association{OperationID: "op-1", State: StatePending})
	if err != nil {
		t.Fatalf("encodeAssociation: %v", err)
	}
	var decoded map[string]json.RawMessage
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("stored record is not JSON: %v", err)
	}
	for _, field := range []string{
		"operation_id", "session_id", "request_digest", "state",
		"created_at", "updated_at", "receipt", "last_error",
	} {
		if _, ok := decoded[field]; !ok {
			t.Fatalf("stored record is missing %q: %s", field, raw)
		}
	}
	if string(decoded["receipt"]) != "null" {
		t.Fatalf("empty receipt = %s, want null", decoded["receipt"])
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
	joined := SendRequest{OperationID: "op-1", SessionID: "ab", PremiseBasis: "c", ContentText: "d"}
	split := SendRequest{OperationID: "op-1", SessionID: "a", PremiseBasis: "bc", ContentText: "d"}
	if joined.digest() == split.digest() {
		t.Fatalf("digest does not separate field boundaries")
	}
}

// TestValidationRejectsInternalSpacesInOperationID is a small guard on the key
// rule: only a control character is rejected, ordinary text is not a client
// concern.
func TestValidateOperationID(t *testing.T) {
	if err := validateOperationID("op-1"); err != nil {
		t.Fatalf("validateOperationID(op-1) = %v", err)
	}
	if err := validateOperationID(""); err == nil {
		t.Fatalf("empty operation id accepted")
	}
	if err := validateOperationID("op\x001"); err == nil {
		t.Fatalf("operation id with a control character accepted")
	}
	if err := validateOperationID(strings.Repeat("a", 512)); err != nil {
		t.Fatalf("long operation id rejected: %v", err)
	}
}
