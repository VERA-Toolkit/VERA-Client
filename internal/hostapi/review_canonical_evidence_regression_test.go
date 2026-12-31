// SPDX-License-Identifier: Apache-2.0

package hostapi

import (
	"encoding/json"
	"net/http"
	"testing"
)

// Direct regression: for a controlled-change task the Agent derives the
// canonical five-class packet. An accept with no caller evidence must reach the
// Agent unchanged instead of being refused by the old local five-class gate.
func TestReviewControlledZeroEvidenceAcceptIsForwardedForCanonicalPacket(t *testing.T) {
	agent := newReviewFakeAgent(t)
	agent.create = func(_ []byte) (int, string) {
		return http.StatusCreated, reviewWriteBody(t, "created", reviewTestDecision("task-1", reviewTestManifestSHA, "accept"))
	}
	srv := newHost(t, newTestKV(), agent.srv.URL)

	status, answer := call(t, srv, http.MethodPost, "/api/review-decisions", map[string]any{
		"operation_id":       "review-op-canonical",
		"candidate_manifest": reviewTestManifest("task-1"),
		"decision":           "accept",
		"reason":             "Agent derives the canonical controlled-change evidence packet",
	})
	if status != http.StatusCreated || answer["outcome"] != "created" {
		t.Fatalf("controlled zero-evidence accept = HTTP %d %+v, want 201 created", status, answer)
	}
	requests := agent.businessRequests()
	if len(requests) != 1 {
		t.Fatalf("business requests = %d, want the single forwarded review decision", len(requests))
	}
	if requests[0].method != http.MethodPost || requests[0].path != "/review-decisions" {
		t.Fatalf("forwarded route = %s %s", requests[0].method, requests[0].path)
	}
	var sent struct {
		OperationID string            `json:"operation_id"`
		Decision    string            `json:"decision"`
		Evidence    []json.RawMessage `json:"evidence"`
	}
	if err := json.Unmarshal(requests[0].body, &sent); err != nil {
		t.Fatalf("decode forwarded decision: %v (%s)", err, requests[0].body)
	}
	if sent.OperationID != "review-op-canonical" || sent.Decision != "accept" {
		t.Fatalf("forwarded decision = %+v", sent)
	}
	if len(sent.Evidence) != 0 {
		t.Fatalf("forwarded caller evidence = %d entries, want absent/empty for canonical derivation", len(sent.Evidence))
	}
}

// Direct regression: forwarding zero evidence does not make the Client an
// authority that accepts legacy tasks. A legacy Agent refusal is surfaced as-is.
func TestReviewZeroEvidenceAcceptSurfacesAgentLegacyRefusal(t *testing.T) {
	agent := newReviewFakeAgent(t)
	agent.create = func(_ []byte) (int, string) {
		return http.StatusBadRequest, `{"outcome":"refused","refusal":{"code":"invalid","reason":"missing_evidence_class"}}`
	}
	srv := newHost(t, newTestKV(), agent.srv.URL)

	status, answer := call(t, srv, http.MethodPost, "/api/review-decisions", map[string]any{
		"operation_id":       "review-op-legacy",
		"candidate_manifest": reviewTestManifest("task-1"),
		"decision":           "accept",
		"reason":             "legacy task still requires its own evidence",
	})
	if status != http.StatusBadRequest {
		t.Fatalf("legacy refusal status = %d, want 400 (%+v)", status, answer)
	}
	code, reason := refusedBody(t, answer)
	if code != "invalid" || reason != "missing_evidence_class" {
		t.Fatalf("legacy refusal = %s/%s, want invalid/missing_evidence_class", code, reason)
	}
	if requests := agent.businessRequests(); len(requests) != 1 {
		t.Fatalf("business requests = %d, want the Agent refusal to come from one forwarded request", len(requests))
	}
}

// Direct regression: only an absent caller evidence list is forwarded.
// Supplied partial or wrong evidence is still refused locally with zero sends.
func TestReviewSuppliedPartialOrWrongEvidenceIsStillRefusedLocally(t *testing.T) {
	agent := newReviewFakeAgent(t)
	agent.create = func(_ []byte) (int, string) {
		t.Error("partial or wrong caller evidence reached the Agent")
		return http.StatusInternalServerError, `{"outcome":"unknown","stage":"unexpected"}`
	}
	srv := newHost(t, newTestKV(), agent.srv.URL)

	wrongKind := reviewTestPacket("task-1", "accept", 5)
	wrongKind["evidence"] = append(reviewEvidenceForClasses(4), map[string]any{
		"kind": "evidence_body", "ref": "wrong:kind", "content": "must not pass",
	})
	blankRef := reviewTestPacket("task-1", "accept", 5)
	blankEvidence := reviewEvidenceForClasses(5)
	blankEvidence[0]["ref"] = "   "
	blankRef["evidence"] = blankEvidence
	cases := []struct {
		name       string
		body       map[string]any
		wantReason string
	}{
		{"partial caller evidence", reviewTestPacket("task-1", "accept", 4), "missing_evidence_class"},
		{"wrong evidence kind", wrongKind, "invalid_evidence_kind"},
		{"blank evidence reference", blankRef, "invalid_evidence_ref"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, answer := call(t, srv, http.MethodPost, "/api/review-decisions", tc.body)
			if status != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (%+v)", status, answer)
			}
			code, reason := refusedBody(t, answer)
			if code != "invalid" || reason != tc.wantReason {
				t.Fatalf("refusal = %s/%s, want invalid/%s", code, reason, tc.wantReason)
			}
		})
	}
	if got := len(agent.businessRequests()); got != 0 {
		t.Fatalf("business requests = %d; supplied malformed evidence must not be sent", got)
	}
}
