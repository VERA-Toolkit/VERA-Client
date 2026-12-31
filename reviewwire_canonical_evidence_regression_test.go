// SPDX-License-Identifier: Apache-2.0

package client

import (
	"encoding/json"
	"net/http"
	"testing"
)

// Direct regression: the core sender also used to reject an accept with
// no caller evidence before sending. It must forward the absent evidence list
// unchanged so the controlled-change Agent derives the canonical packet.
func TestReviewCreateForwardsZeroEvidenceForCanonicalAgentPacket(t *testing.T) {
	var received []byte
	host := newM1Host(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.Method != http.MethodPost || r.URL.Path != "/review-decisions" {
			t.Errorf("unexpected route %s %s", r.Method, r.URL.Path)
		}
		received = append([]byte(nil), body...)
		writeM1JSON(w, http.StatusCreated, "{\"outcome\":\"created\",\"decision\":"+reviewRecordJSON("d-1", "task-1", testReviewManifestSHA, "accept")+"}")
	})
	client := host.client(t)

	result, err := client.CreateReviewDecision(t.Context(), ReviewCreateRequest{
		OperationID:       "op-canonical",
		CandidateManifest: reviewCandidateJSON("task-1"),
		Decision:          "accept",
		Reason:            "Agent derives canonical controlled-change evidence",
	})
	if err != nil {
		t.Fatalf("CreateReviewDecision zero evidence: %v", err)
	}
	if result.Kind != ReviewWriteCreated || result.Record == nil || result.Record.DecisionID != "d-1" {
		t.Fatalf("zero-evidence result = %+v, want created canonical record", result)
	}
	var sent reviewCreateBody
	if err := json.Unmarshal(received, &sent); err != nil {
		t.Fatalf("decode forwarded body: %v (%s)", err, received)
	}
	if sent.Decision != "accept" || len(sent.Evidence) != 0 {
		t.Fatalf("forwarded body evidence = %d entries, decision=%q; want accept with absent/empty evidence", len(sent.Evidence), sent.Decision)
	}
	if got := host.count(); got != 1 {
		t.Fatalf("requests = %d, want the single Agent authority request", got)
	}
}

// Direct regression: zero evidence is forwarded, not accepted locally. A
// legacy Agent refusal is classified as a refusal and returned unchanged.
func TestReviewCreateSurfacesLegacyRefusalForZeroEvidence(t *testing.T) {
	host := newM1Host(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		writeM1JSON(w, http.StatusBadRequest, `{"outcome":"refused","refusal":{"code":"invalid","reason":"missing_evidence_class"}}`)
	})
	client := host.client(t)

	result, err := client.CreateReviewDecision(t.Context(), ReviewCreateRequest{
		OperationID:       "op-legacy",
		CandidateManifest: reviewCandidateJSON("task-1"),
		Decision:          "accept",
		Reason:            "legacy task still requires its own evidence",
	})
	if err != nil {
		t.Fatalf("CreateReviewDecision legacy zero evidence: %v", err)
	}
	if result.Kind != ReviewWriteRefused || result.Refusal == nil ||
		result.Refusal.Code != "invalid" || result.Refusal.Reason != "missing_evidence_class" {
		t.Fatalf("legacy zero-evidence result = %+v, want invalid/missing_evidence_class refusal", result)
	}
	if got := host.count(); got != 1 {
		t.Fatalf("requests = %d, want the single Agent authority request", got)
	}
}

// Direct regression: partial or wrong caller evidence is still refused by
// the core sender before any request leaves the process.
func TestReviewCreateSuppliedPartialOrWrongEvidenceIsRefusedLocally(t *testing.T) {
	host := newM1Host(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		t.Error("partial or wrong caller evidence was sent to the Agent")
		writeM1JSON(w, http.StatusInternalServerError, `{"outcome":"unknown","stage":"unexpected"}`)
	})
	client := host.client(t)

	wrongKind := reviewAcceptEvidence()
	wrongKind[0].Kind = "evidence_body"
	blankRef := reviewAcceptEvidence()
	blankRef[1].Ref = "   "
	cases := []struct {
		name     string
		evidence []ReviewEvidenceRef
	}{
		{"partial caller evidence", reviewAcceptEvidence()[:4]},
		{"wrong evidence kind", wrongKind},
		{"blank evidence reference", blankRef},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := client.CreateReviewDecision(t.Context(), ReviewCreateRequest{
				OperationID:       "op-supplied",
				CandidateManifest: reviewCandidateJSON("task-1"),
				Evidence:          tc.evidence,
				Decision:          "accept",
				Reason:            "bad supplied evidence",
			})
			if err == nil {
				t.Fatal("CreateReviewDecision accepted malformed supplied evidence")
			}
		})
	}
	if got := host.count(); got != 0 {
		t.Fatalf("requests = %d; malformed supplied evidence must be refused locally", got)
	}
}
