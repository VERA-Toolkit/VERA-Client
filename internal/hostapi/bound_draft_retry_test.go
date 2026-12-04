// SPDX-License-Identifier: Apache-2.0

package hostapi

import (
	"net/http"
	"testing"
)

// TestBoundDraftFirstInputRetryReplays is the #250 regression: once the first
// input has bound the draft, a retry of the same operation identity must replay
// the original receipt. Before the fix the retry was re-targeted at the formed
// session, looked like a different request and lost the receipt to a 409
// target_mismatch (it sent no second request but broke the retry contract).
func TestBoundDraftFirstInputRetryReplays(t *testing.T) {
	kv := newTestKV()
	receipt := firstInputReceiptJSON("op-1", "s-1")
	agent := &fakeAgent{
		firstInput: func(op, premise, text string) (int, string) {
			return http.StatusOK, `{"outcome":"accepted","receipt":` + receipt + `}`
		},
		get: func(id string) (int, string) {
			return http.StatusOK, `{"outcome":"found","session":{"session_id":"s-1","title":"Session 99999999","created_at":"2026-01-01T00:00:00Z"}}`
		},
	}
	agentSrv := agent.start(t)
	srv := newHost(t, kv, agentSrv.URL)

	if status, body := call(t, srv, http.MethodPost, "/api/sessions", map[string]string{"operation_id": "draft-1"}); status != http.StatusCreated {
		t.Fatalf("create draft = %d %+v", status, body)
	}
	status, body := call(t, srv, http.MethodPost, "/api/sessions/draft-1/inputs", map[string]string{
		"operation_id": "op-1",
		"content_text": "hello",
	})
	if status != http.StatusOK || body["outcome"] != "accepted" {
		t.Fatalf("first input = %d %+v", status, body)
	}
	if got := agent.firstInputCount(); got != 1 {
		t.Fatalf("first-input requests = %d, want 1", got)
	}

	// The page still holds the accepted operation identity and retries it. The
	// bound draft must answer with the original receipt, not target_mismatch.
	status, body = call(t, srv, http.MethodPost, "/api/sessions/draft-1/inputs", map[string]string{
		"operation_id": "op-1",
		"content_text": "hello",
	})
	if status != http.StatusOK || body["outcome"] != "replayed" {
		t.Fatalf("bound-draft retry = %d %+v, want 200 replayed with the original receipt", status, body)
	}
	replayed, _ := body["receipt"].(map[string]any)
	replayedSession, _ := replayed["session"].(map[string]any)
	if replayedSession["session_id"] != "s-1" {
		t.Fatalf("replayed receipt = %+v", replayed)
	}
	if _, _, inputs, lookups := agent.counts(); inputs != 0 || lookups != 0 {
		t.Fatalf("replay reached the Agent as an existing input or lookup: %d inputs, %d lookups", inputs, lookups)
	}
	if got := agent.firstInputCount(); got != 1 {
		t.Fatalf("first-input requests = %d, want 1; a retry must not send again", got)
	}

	// The binding is unchanged and still resolves the draft to its session.
	status, body = call(t, srv, http.MethodGet, "/api/sessions/draft-1", nil)
	session, _ := body["session"].(map[string]any)
	if status != http.StatusOK || session["session_id"] != "s-1" {
		t.Fatalf("bound draft after retry = %d %+v", status, body)
	}

	// Changed content under the original identity is still a conflict and is
	// never sent.
	status, body = call(t, srv, http.MethodPost, "/api/sessions/draft-1/inputs", map[string]string{
		"operation_id": "op-1",
		"content_text": "changed",
	})
	if status != http.StatusConflict {
		t.Fatalf("changed content after binding = %d %+v, want 409", status, body)
	}
	if code, reason := refusedBody(t, body); code != "conflict" || reason != "content_mismatch" {
		t.Fatalf("changed-content refusal = %+v", body)
	}
	if got := agent.firstInputCount(); got != 1 {
		t.Fatalf("first-input requests after a conflict = %d, want 1", got)
	}
}

// TestBoundDraftFirstInputRetryWithoutAssociation covers the lost-local-record
// half of #250: the binding is durable but the association is gone, so the
// original receipt is recovered by read-only lookup and still no second
// first-input request is sent.
func TestBoundDraftFirstInputRetryWithoutAssociation(t *testing.T) {
	kv := newTestKV()
	receipt := firstInputReceiptJSON("op-1", "s-1")
	agent := &fakeAgent{
		firstInput: func(op, premise, text string) (int, string) {
			return http.StatusOK, `{"outcome":"accepted","receipt":` + receipt + `}`
		},
		lookup: func(kind, id string) (int, string) {
			if kind == "session-input" && id == "op-1" {
				return http.StatusOK, `{"outcome":"found","kind":"session-input","finding":{"receipt":` + receipt + `,"source":"agent-postgres"}}`
			}
			return http.StatusOK, `{"outcome":"gap","kind":"` + kind + `","gap":{"reason":"unknown","scope":"record"}}`
		},
	}
	agentSrv := agent.start(t)
	srv := newHost(t, kv, agentSrv.URL)

	if status, body := call(t, srv, http.MethodPost, "/api/sessions", map[string]string{"operation_id": "draft-1"}); status != http.StatusCreated {
		t.Fatalf("create draft = %d %+v", status, body)
	}
	if status, body := call(t, srv, http.MethodPost, "/api/sessions/draft-1/inputs", map[string]string{
		"operation_id": "op-1",
		"content_text": "hello",
	}); status != http.StatusOK {
		t.Fatalf("first input = %d %+v", status, body)
	}

	// Simulate the local association being lost while the binding survives.
	kv.mu.Lock()
	delete(kv.m, "assoc:v1:op-1")
	kv.mu.Unlock()

	status, body := call(t, srv, http.MethodPost, "/api/sessions/draft-1/inputs", map[string]string{
		"operation_id": "op-1",
		"content_text": "hello",
	})
	if status != http.StatusOK || body["outcome"] != "replayed" {
		t.Fatalf("lookup replay = %d %+v, want 200 replayed", status, body)
	}
	if _, _, inputs, lookups := agent.counts(); inputs != 0 || lookups != 1 {
		t.Fatalf("lost-association retry = %d inputs, %d lookups; want no admission and exactly one read-only lookup", inputs, lookups)
	}
	if got := agent.firstInputCount(); got != 1 {
		t.Fatalf("first-input requests = %d, want 1", got)
	}
}
