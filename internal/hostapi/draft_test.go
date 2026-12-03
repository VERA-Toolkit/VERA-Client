// SPDX-License-Identifier: Apache-2.0

package hostapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	client "github.com/VERA-Toolkit/VERA-Client"
)

// firstInputReceiptJSON is the new-session admission receipt: the operation kind
// stays session-input, the target names mode new, and the receipt names the
// session the input formed.
func firstInputReceiptJSON(op, sessionID string) string {
	return `{"operation":{"version":"agent-session-input-v1","scope":"dev:local","kind":"session-input","id":"` + op + `"},` +
		`"acceptance":{"fact":"accepted","stored_in":"agent-postgres","schema_version":4,"accepted_at":"2026-01-01T00:00:01Z"},` +
		`"target":{"mode":"new"},` +
		`"content":{"kind":"text","digest":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","length":5},` +
		`"session":{"session_id":"` + sessionID + `","title":"Session 99999999","created_at":"2026-01-01T00:00:00Z"},` +
		`"processing":{"state":"accepted-not-executed"}}`
}

// storedHas returns the first key whose stored bytes contain needle.
func storedHas(kv *testKV, needle string) string {
	kv.mu.Lock()
	defer kv.mu.Unlock()
	for key, raw := range kv.m {
		if bytes.Contains(raw, []byte(needle)) {
			return key
		}
	}
	return ""
}

// TestCreateDraftIssuesNoAgentRequest: creating a session only writes a
// local draft, so the Agent sees no business request at all.
func TestCreateDraftIssuesNoAgentRequest(t *testing.T) {
	kv := newTestKV()
	agent := &fakeAgent{}
	agentSrv := agent.start(t)
	srv := newHost(t, kv, agentSrv.URL)

	status, body := call(t, srv, http.MethodPost, "/api/sessions", map[string]string{
		"operation_id": "draft-1",
		"title":        "First idea",
	})
	if status != http.StatusCreated || body["outcome"] != "created" {
		t.Fatalf("create draft = %d %+v", status, body)
	}
	draft, _ := body["draft"].(map[string]any)
	if draft == nil {
		t.Fatalf("create answer has no draft view: %+v", body)
	}
	if draft["draft_id"] != "draft-1" || draft["title"] != "First idea" || draft["binding"] != "unbound" || draft["created_at"] == "" {
		t.Fatalf("draft view = %+v", draft)
	}
	if _, ok := body["receipt"]; ok {
		t.Fatalf("draft create carries an Agent receipt: %+v", body)
	}
	if _, ok := draft["content_text"]; ok {
		t.Fatalf("draft view carries body text: %+v", draft)
	}
	if reqs := agent.businessRequests(); len(reqs) != 0 {
		t.Fatalf("create reached the Agent with %d request(s): %+v", len(reqs), reqs)
	}

	status, body = call(t, srv, http.MethodPost, "/api/sessions", map[string]string{"operation_id": "draft-1"})
	if status != http.StatusOK || body["outcome"] != "replayed" {
		t.Fatalf("replayed create = %d %+v", status, body)
	}
	replayed, _ := body["draft"].(map[string]any)
	if replayed["draft_id"] != draft["draft_id"] || replayed["created_at"] != draft["created_at"] {
		t.Fatalf("replay changed the draft: %+v vs %+v", replayed, draft)
	}
	if reqs := agent.businessRequests(); len(reqs) != 0 {
		t.Fatalf("replayed create reached the Agent: %+v", reqs)
	}
}

// TestDraftSurvivesRestartAndLists: the draft is durable, listable as a
// new session, selectable, and holds no body text.
func TestDraftSurvivesRestartAndLists(t *testing.T) {
	kv := newTestKV()
	agent := &fakeAgent{
		list: func(limit, cursor string) (int, string) {
			return http.StatusOK, `{"outcome":"listed","sessions":[],"has_more":false}`
		},
	}
	agentSrv := agent.start(t)
	srv := newHost(t, kv, agentSrv.URL)

	status, body := call(t, srv, http.MethodPost, "/api/sessions", map[string]string{"operation_id": "draft-2"})
	if status != http.StatusCreated || body["outcome"] != "created" {
		t.Fatalf("create draft = %d %+v", status, body)
	}
	if draft, _ := body["draft"].(map[string]any); draft == nil || draft["title"] != "" {
		t.Fatalf("an omitted title must stay empty, not invented: %+v", body)
	}

	before := len(agent.businessRequests())
	status, body = call(t, srv, http.MethodGet, "/api/sessions/draft-2", nil)
	if status != http.StatusOK || body["outcome"] != "found" {
		t.Fatalf("get draft = %d %+v", status, body)
	}
	session, _ := body["session"].(map[string]any)
	if session["session_id"] != "draft-2" || session["draft"] != true || session["binding"] != "unbound" || session["created_at"] == "" {
		t.Fatalf("draft session view = %+v", session)
	}
	if len(agent.businessRequests()) != before {
		t.Fatalf("getting a draft reached the Agent")
	}

	status, body = call(t, srv, http.MethodGet, "/api/sessions?limit=50", nil)
	sessions, _ := body["sessions"].([]any)
	if status != http.StatusOK || body["outcome"] != "listed" || len(sessions) != 1 {
		t.Fatalf("list with draft = %d %+v", status, body)
	}
	entry, _ := sessions[0].(map[string]any)
	if entry["session_id"] != "draft-2" || entry["draft"] != true || entry["binding"] != "unbound" || entry["title"] == "" {
		t.Fatalf("draft list entry = %+v", entry)
	}

	// A new handler over the same store is a restart: the draft stays listable
	// and selectable.
	restarted := newHost(t, kv, agentSrv.URL)
	status, body = call(t, restarted, http.MethodGet, "/api/sessions?limit=50", nil)
	sessions, _ = body["sessions"].([]any)
	if status != http.StatusOK || len(sessions) != 1 {
		t.Fatalf("list after restart = %d %+v", status, body)
	}
	entry, _ = sessions[0].(map[string]any)
	if entry["session_id"] != "draft-2" || entry["draft"] != true {
		t.Fatalf("draft after restart = %+v", entry)
	}
	status, body = call(t, restarted, http.MethodGet, "/api/sessions/draft-2", nil)
	if status != http.StatusOK || body["outcome"] != "found" {
		t.Fatalf("get draft after restart = %d %+v", status, body)
	}
	if key := storedHas(kv, "content_text"); key != "" {
		t.Fatalf("draft store key %q carries a body field", key)
	}
}

// TestFirstInputBindsDraft: one Agent request with target.mode=new binds
// the draft to the returned session id, and the list identity switches.
func TestFirstInputBindsDraft(t *testing.T) {
	kv := newTestKV()
	agent := &fakeAgent{
		firstInput: func(op, premise, text string) (int, string) {
			if premise != "dev-basis" || text != "hello" {
				return http.StatusBadRequest, `{"outcome":"refused","refusal":{"code":"invalid","reason":"invalid_content"}}`
			}
			return http.StatusOK, `{"outcome":"accepted","receipt":` + firstInputReceiptJSON(op, "s-9") + `}`
		},
		list: func(limit, cursor string) (int, string) {
			return http.StatusOK, `{"outcome":"listed","sessions":[{"session_id":"s-9","title":"Session 99999999","created_at":"2026-01-01T00:00:00Z"}],"has_more":false}`
		},
		get: func(id string) (int, string) {
			if id != "s-9" {
				return http.StatusOK, `{"outcome":"gap","gap":{"reason":"unknown","scope":"record"}}`
			}
			return http.StatusOK, `{"outcome":"found","session":{"session_id":"s-9","title":"Session 99999999","created_at":"2026-01-01T00:00:00Z"}}`
		},
	}
	agentSrv := agent.start(t)
	srv := newHost(t, kv, agentSrv.URL)

	if status, body := call(t, srv, http.MethodPost, "/api/sessions", map[string]string{"operation_id": "draft-4"}); status != http.StatusCreated {
		t.Fatalf("create draft = %d %+v", status, body)
	}
	status, body := call(t, srv, http.MethodPost, "/api/sessions/draft-4/inputs", map[string]string{
		"operation_id": "op-4",
		"content_text": "hello",
	})
	if status != http.StatusOK || body["outcome"] != "accepted" {
		t.Fatalf("first input = %d %+v", status, body)
	}
	receipt, _ := body["receipt"].(map[string]any)
	receiptSession, _ := receipt["session"].(map[string]any)
	receiptTarget, _ := receipt["target"].(map[string]any)
	if receiptSession["session_id"] != "s-9" || receiptTarget["mode"] != "new" {
		t.Fatalf("first-input receipt = %+v", receipt)
	}

	if got := agent.firstInputCount(); got != 1 {
		t.Fatalf("first-input requests = %d, want 1", got)
	}
	var sent []byte
	for _, req := range agent.businessRequests() {
		if req.method == http.MethodPost && req.path == client.HostRouteFirstInput {
			sent = req.body
		}
	}
	var wire map[string]any
	if err := json.Unmarshal(sent, &wire); err != nil {
		t.Fatalf("first-input body is not JSON: %v (%s)", err, sent)
	}
	target, _ := wire["target"].(map[string]any)
	if target["mode"] != "new" || wire["operation_id"] != "op-4" || wire["contract_version"] != "agent-session-input-v1" {
		t.Fatalf("first-input wire = %+v", wire)
	}
	if _, ok := target["session_id"]; ok {
		t.Fatalf("first-input target carries a session id: %+v", target)
	}

	// The list identity switched from the draft to the Agent session.
	status, body = call(t, srv, http.MethodGet, "/api/sessions?limit=50", nil)
	sessions, _ := body["sessions"].([]any)
	if status != http.StatusOK || len(sessions) != 1 {
		t.Fatalf("list after binding = %d %+v", status, body)
	}
	entry, _ := sessions[0].(map[string]any)
	if entry["session_id"] != "s-9" || entry["draft"] != nil {
		t.Fatalf("bound list entry = %+v", entry)
	}

	// Selecting the original draft id now names the Agent session.
	status, body = call(t, srv, http.MethodGet, "/api/sessions/draft-4", nil)
	if status != http.StatusOK || body["outcome"] != "found" {
		t.Fatalf("get bound draft = %d %+v", status, body)
	}
	session, _ := body["session"].(map[string]any)
	if session["session_id"] != "s-9" {
		t.Fatalf("bound draft resolves to %+v", session)
	}

	// The first input is tracked under the Agent session id.
	status, body = call(t, srv, http.MethodGet, "/api/sessions/s-9", nil)
	local, _ := body["local"].(map[string]any)
	inputs, _ := local["inputs"].([]any)
	if status != http.StatusOK || len(inputs) != 1 {
		t.Fatalf("session local index = %d %+v", status, body)
	}
	only, _ := inputs[0].(map[string]any)
	if only["operation_id"] != "op-4" || only["state"] != "accepted" {
		t.Fatalf("input reference = %+v", only)
	}

	// The binding survives a restart, and the content text is never stored.
	restarted := newHost(t, kv, agentSrv.URL)
	status, body = call(t, restarted, http.MethodGet, "/api/sessions/draft-4", nil)
	session, _ = body["session"].(map[string]any)
	if status != http.StatusOK || session["session_id"] != "s-9" {
		t.Fatalf("binding after restart = %d %+v", status, body)
	}
	if key := storedHas(kv, "hello"); key != "" {
		t.Fatalf("store key %q carries the input text", key)
	}
}

// TestFirstInputUnreachableKeepsDraftUnbound: an unreachable Agent leaves
// the draft unbound, and a retry reuses the stored operation id instead of
// sending a second new-session request.
func TestFirstInputUnreachableKeepsDraftUnbound(t *testing.T) {
	kv := newTestKV()
	agent := &fakeAgent{
		firstInput: func(op, premise, text string) (int, string) {
			return http.StatusBadGateway, `{"outcome":"unknown","stage":"agent-unreachable"}`
		},
		list: func(limit, cursor string) (int, string) {
			return http.StatusOK, `{"outcome":"listed","sessions":[],"has_more":false}`
		},
		lookup: func(kind, id string) (int, string) {
			return http.StatusBadGateway, `{"outcome":"unknown","stage":"agent-unreachable"}`
		},
	}
	agentSrv := agent.start(t)
	srv := newHost(t, kv, agentSrv.URL)

	if status, body := call(t, srv, http.MethodPost, "/api/sessions", map[string]string{"operation_id": "draft-5"}); status != http.StatusCreated {
		t.Fatalf("create draft = %d %+v", status, body)
	}
	status, body := call(t, srv, http.MethodPost, "/api/sessions/draft-5/inputs", map[string]string{
		"operation_id": "op-5",
		"content_text": "hello",
	})
	if status != http.StatusBadGateway || body["outcome"] != "unknown" || body["stage"] != "agent-unreachable" {
		t.Fatalf("unreachable first input = %d %+v", status, body)
	}

	// The page lost the operation id and offers another one; the draft's stored
	// identity must win.
	status, body = call(t, srv, http.MethodPost, "/api/sessions/draft-5/inputs", map[string]string{
		"operation_id": "op-5-retry",
		"content_text": "hello",
	})
	if status != http.StatusBadGateway || body["outcome"] != "unknown" {
		t.Fatalf("retry first input = %d %+v", status, body)
	}
	if got := agent.firstInputCount(); got != 1 {
		t.Fatalf("first-input requests = %d, want 1; a retry must not send a second new-session request", got)
	}
	var sentOp string
	for _, req := range agent.businessRequests() {
		if req.method == http.MethodPost && req.path == client.HostRouteFirstInput {
			var wire struct {
				OperationID string `json:"operation_id"`
			}
			_ = json.Unmarshal(req.body, &wire)
			sentOp = wire.OperationID
		}
	}
	if sentOp != "op-5" {
		t.Fatalf("sent operation id = %q, want the stored op-5", sentOp)
	}

	status, body = call(t, srv, http.MethodGet, "/api/sessions/draft-5", nil)
	session, _ := body["session"].(map[string]any)
	if status != http.StatusOK || session["draft"] != true || session["binding"] != "unbound" {
		t.Fatalf("draft after an unreachable Agent = %d %+v", status, body)
	}
	status, body = call(t, srv, http.MethodGet, "/api/sessions?limit=50", nil)
	sessions, _ := body["sessions"].([]any)
	if status != http.StatusOK || len(sessions) != 1 {
		t.Fatalf("list after an unreachable Agent = %d %+v", status, body)
	}
	if entry, _ := sessions[0].(map[string]any); entry["session_id"] != "draft-5" || entry["draft"] != true {
		t.Fatalf("draft list entry after failure = %+v", entry)
	}

	// Only the original operation identity owns a local association.
	kv.mu.Lock()
	for key := range kv.m {
		if strings.HasPrefix(key, "assoc:v1:") && key != "assoc:v1:op-5" {
			t.Fatalf("unexpected association %q; the retry must reuse op-5", key)
		}
	}
	kv.mu.Unlock()
}

// TestFirstInputLostReceiptBindsThroughLookup: when the receipt is lost, the
// identity lookup supplies the session id and the same draft binds without a
// second new-session request.
func TestFirstInputLostReceiptBindsThroughLookup(t *testing.T) {
	kv := newTestKV()
	lookupFound := `{"outcome":"found","kind":"session-input","finding":{"receipt":` + firstInputReceiptJSON("op-6", "s-10") + `,"observed_at":"2026-01-01T00:00:02Z","coverage":["record","content"],"source":"agent-postgres"}}`
	agent := &fakeAgent{
		firstInput: func(op, premise, text string) (int, string) {
			return http.StatusAccepted, `{"outcome":"unknown","stage":"commit"}`
		},
		lookup: func(kind, id string) (int, string) {
			if kind == "session-input" && id == "op-6" {
				return http.StatusOK, lookupFound
			}
			return http.StatusOK, `{"outcome":"gap","kind":"` + kind + `","gap":{"reason":"unknown","scope":"record"}}`
		},
		list: func(limit, cursor string) (int, string) {
			return http.StatusOK, `{"outcome":"listed","sessions":[{"session_id":"s-10","title":"Session 99999999","created_at":"2026-01-01T00:00:00Z"}],"has_more":false}`
		},
		get: func(id string) (int, string) {
			return http.StatusOK, `{"outcome":"found","session":{"session_id":"s-10","title":"Session 99999999","created_at":"2026-01-01T00:00:00Z"}}`
		},
	}
	agentSrv := agent.start(t)
	srv := newHost(t, kv, agentSrv.URL)

	if status, body := call(t, srv, http.MethodPost, "/api/sessions", map[string]string{"operation_id": "draft-6"}); status != http.StatusCreated {
		t.Fatalf("create draft = %d %+v", status, body)
	}
	status, body := call(t, srv, http.MethodPost, "/api/sessions/draft-6/inputs", map[string]string{
		"operation_id": "op-6",
		"content_text": "hello",
	})
	if status != http.StatusOK || body["outcome"] != "accepted" {
		t.Fatalf("lost-receipt first input = %d %+v", status, body)
	}
	if got := agent.firstInputCount(); got != 1 {
		t.Fatalf("first-input requests = %d, want 1", got)
	}
	status, body = call(t, srv, http.MethodGet, "/api/sessions/draft-6", nil)
	session, _ := body["session"].(map[string]any)
	if status != http.StatusOK || session["session_id"] != "s-10" {
		t.Fatalf("lookup did not bind the draft: %d %+v", status, body)
	}
	status, body = call(t, srv, http.MethodGet, "/api/sessions?limit=50", nil)
	sessions, _ := body["sessions"].([]any)
	if status != http.StatusOK || len(sessions) != 1 {
		t.Fatalf("list after lookup binding = %d %+v", status, body)
	}
	if entry, _ := sessions[0].(map[string]any); entry["session_id"] != "s-10" || entry["draft"] != nil {
		t.Fatalf("list entry after lookup binding = %+v", entry)
	}
}

// TestFirstInputWithDeadAgentKeepsDraftUnbound covers an Agent that is not
// reachable at all: the first input fails closed, nothing is bound, and a retry
// keeps the same stored operation identity.
func TestFirstInputWithDeadAgentKeepsDraftUnbound(t *testing.T) {
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()

	kv := newTestKV()
	handler, err := NewHandler(Config{AgentBaseURL: deadURL, Store: kv})
	if err != nil {
		t.Fatalf("NewHandler must not fail for an unreachable Agent: %v", err)
	}
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	if status, body := call(t, srv, http.MethodPost, "/api/sessions", map[string]string{"operation_id": "draft-dead"}); status != http.StatusCreated {
		t.Fatalf("create draft = %d %+v", status, body)
	}
	status, body := call(t, srv, http.MethodPost, "/api/sessions/draft-dead/inputs", map[string]string{
		"operation_id": "op-dead",
		"content_text": "hello",
	})
	if status != http.StatusBadGateway || body["outcome"] != "refused" {
		t.Fatalf("first input with a dead Agent = %d %+v", status, body)
	}
	if code, reason := refusedBody(t, body); code != "unavailable" || reason != "agent_instance_not_pinned" {
		t.Fatalf("dead-Agent first-input refusal = %+v", body)
	}
	status, body = call(t, srv, http.MethodPost, "/api/sessions/draft-dead/inputs", map[string]string{
		"operation_id": "op-dead-retry",
		"content_text": "hello",
	})
	if status != http.StatusBadGateway {
		t.Fatalf("retry with a dead Agent = %d %+v", status, body)
	}
	status, body = call(t, srv, http.MethodGet, "/api/sessions/draft-dead", nil)
	session, _ := body["session"].(map[string]any)
	if status != http.StatusOK || session["draft"] != true || session["binding"] != "unbound" {
		t.Fatalf("draft after a dead Agent = %d %+v", status, body)
	}

	// The stored first-input identity survives; no association was written.
	kv.mu.Lock()
	defer kv.mu.Unlock()
	for key := range kv.m {
		if strings.HasPrefix(key, "assoc:v1:") {
			t.Fatalf("a dead-Agent first input wrote association %q", key)
		}
	}
}

// TestDraftIndexIsBounded checks that the local draft index refuses a new draft
// before any work instead of evicting an existing one.
func TestDraftIndexIsBounded(t *testing.T) {
	agent := &fakeAgent{}
	agentSrv := agent.start(t)
	srv := newHost(t, newTestKV(), agentSrv.URL)

	for i := 0; i < 50; i++ {
		status, body := call(t, srv, http.MethodPost, "/api/sessions", map[string]string{
			"operation_id": "draft-full-" + string(rune('a'+i%26)) + string(rune('a'+i/26)),
		})
		if status != http.StatusCreated || body["outcome"] != "created" {
			t.Fatalf("draft %d = %d %+v", i, status, body)
		}
	}
	status, body := call(t, srv, http.MethodPost, "/api/sessions", map[string]string{"operation_id": "draft-overflow"})
	if status != http.StatusInternalServerError || body["outcome"] != "not-sent" || body["reason"] != "creation_index_full" {
		t.Fatalf("overflow draft = %d %+v", status, body)
	}
	if reqs := agent.businessRequests(); len(reqs) != 0 {
		t.Fatalf("the bounded draft index reached the Agent: %+v", reqs)
	}
}

// TestCreateRejectsUnsafeDraftID checks that the draft id, which is also the
// selectable path segment, cannot contain a path separator or control byte.
func TestCreateRejectsUnsafeDraftID(t *testing.T) {
	kv := newTestKV()
	agent := &fakeAgent{}
	agentSrv := agent.start(t)
	srv := newHost(t, kv, agentSrv.URL)

	for _, id := range []string{"draft/slash", `draft\slash`, "..", ".", "a\nb", strings.Repeat("a", 201)} {
		status, body := call(t, srv, http.MethodPost, "/api/sessions", map[string]string{"operation_id": id})
		if status != http.StatusBadRequest {
			t.Fatalf("unsafe draft id %q = %d %+v", id, status, body)
		}
		if code, reason := refusedBody(t, body); code != "invalid" || reason != "invalid_operation_id" {
			t.Fatalf("unsafe draft id %q refusal = %+v", id, body)
		}
	}
	kv.mu.Lock()
	defer kv.mu.Unlock()
	for key := range kv.m {
		if strings.HasPrefix(key, "draft:v1:") || key == "index:v1:drafts" {
			t.Fatalf("an unsafe draft id was stored under %q", key)
		}
	}
}

// TestCreateRejectsInvalidTitle checks the bounded single-line title rule.
func TestCreateRejectsInvalidTitle(t *testing.T) {
	kv := newTestKV()
	agent := &fakeAgent{}
	agentSrv := agent.start(t)
	srv := newHost(t, kv, agentSrv.URL)

	for _, title := range []string{"bad\ntitle", strings.Repeat("a", 201)} {
		status, body := call(t, srv, http.MethodPost, "/api/sessions", map[string]string{
			"operation_id": "draft-title",
			"title":        title,
		})
		if status != http.StatusBadRequest {
			t.Fatalf("invalid title = %d %+v", status, body)
		}
		if code, reason := refusedBody(t, body); code != "invalid" || reason != "invalid_title" {
			t.Fatalf("invalid title refusal = %+v", body)
		}
	}
	kv.mu.Lock()
	defer kv.mu.Unlock()
	if _, ok := kv.m["draft:v1:draft-title"]; ok {
		t.Fatalf("a draft with an invalid title was stored")
	}
}

// TestFirstInputDefiniteRefusalAllowsFreshRetry checks that a refusal which
// proves no session was formed releases the first-input identity, records the
// refusal, and lets a corrected retry use a new operation id.
func TestFirstInputDefiniteRefusalAllowsFreshRetry(t *testing.T) {
	kv := newTestKV()
	var attempts []string
	agent := &fakeAgent{
		firstInput: func(op, premise, text string) (int, string) {
			attempts = append(attempts, op)
			if op == "op-1" {
				return http.StatusBadRequest, `{"outcome":"refused","refusal":{"code":"invalid","reason":"invalid_content"}}`
			}
			if op == "op-2" && text == "corrected" {
				return http.StatusOK, `{"outcome":"accepted","receipt":` + firstInputReceiptJSON(op, "s-1") + `}`
			}
			return http.StatusBadRequest, `{"outcome":"refused","refusal":{"code":"invalid","reason":"invalid_content"}}`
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
		"content_text": "first",
	})
	if status != http.StatusBadRequest {
		t.Fatalf("refused first input = %d %+v", status, body)
	}
	if code, reason := refusedBody(t, body); code != "invalid" || reason != "invalid_content" {
		t.Fatalf("refusal = %+v", body)
	}

	// The draft records why the attempt failed and is ready for a fresh identity.
	status, body = call(t, srv, http.MethodGet, "/api/sessions/draft-1", nil)
	session, _ := body["session"].(map[string]any)
	if status != http.StatusOK || session["draft"] != true || session["binding"] != "unbound" || session["last_refusal"] != "invalid/invalid_content" {
		t.Fatalf("draft after a definite refusal = %d %+v", status, body)
	}

	// A corrected retry with a new operation id is sent as a new attempt.
	status, body = call(t, srv, http.MethodPost, "/api/sessions/draft-1/inputs", map[string]string{
		"operation_id": "op-2",
		"content_text": "corrected",
	})
	if status != http.StatusOK || body["outcome"] != "accepted" {
		t.Fatalf("fresh first-input retry = %d %+v", status, body)
	}
	if got := agent.firstInputCount(); got != 2 {
		t.Fatalf("first-input requests = %d, want 2 distinct attempts", got)
	}
	if len(attempts) != 2 || attempts[0] != "op-1" || attempts[1] != "op-2" {
		t.Fatalf("attempted operation ids = %v", attempts)
	}
	status, body = call(t, srv, http.MethodGet, "/api/sessions/draft-1", nil)
	session, _ = body["session"].(map[string]any)
	if status != http.StatusOK || session["session_id"] != "s-1" {
		t.Fatalf("draft after the fresh retry = %d %+v", status, body)
	}
}

// TestFirstInputChangedContentIsConflict checks the boundary: a possibly-applied
// identity stays pinned, so changed content is a conflict and the original
// content still reconciles without a second new-session request.
func TestFirstInputChangedContentIsConflict(t *testing.T) {
	kv := newTestKV()
	agent := &fakeAgent{
		firstInput: func(op, premise, text string) (int, string) {
			return http.StatusBadGateway, `{"outcome":"unknown","stage":"agent-unreachable"}`
		},
		lookup: func(kind, id string) (int, string) {
			return http.StatusBadGateway, `{"outcome":"unknown","stage":"agent-unreachable"}`
		},
	}
	agentSrv := agent.start(t)
	srv := newHost(t, kv, agentSrv.URL)

	if status, body := call(t, srv, http.MethodPost, "/api/sessions", map[string]string{"operation_id": "draft-1"}); status != http.StatusCreated {
		t.Fatalf("create draft = %d %+v", status, body)
	}
	if status, body := call(t, srv, http.MethodPost, "/api/sessions/draft-1/inputs", map[string]string{
		"operation_id": "op-1",
		"content_text": "first",
	}); status != http.StatusBadGateway {
		t.Fatalf("unknown first input = %d %+v", status, body)
	}

	status, body := call(t, srv, http.MethodPost, "/api/sessions/draft-1/inputs", map[string]string{
		"operation_id": "op-1",
		"content_text": "changed",
	})
	if status != http.StatusConflict {
		t.Fatalf("changed content = %d %+v, want 409", status, body)
	}
	if code, reason := refusedBody(t, body); code != "conflict" || reason != "content_mismatch" {
		t.Fatalf("changed-content refusal = %+v", body)
	}
	if got := agent.firstInputCount(); got != 1 {
		t.Fatalf("first-input requests = %d; changed content must not be sent", got)
	}
	status, body = call(t, srv, http.MethodGet, "/api/sessions/draft-1", nil)
	session, _ := body["session"].(map[string]any)
	if status != http.StatusOK || session["draft"] != true || session["last_refusal"] != nil {
		t.Fatalf("draft after a conflict = %d %+v", status, body)
	}

	// The original identity still owns the request; the original content only
	// reconciles it and never sends a second attempt.
	if status, body := call(t, srv, http.MethodPost, "/api/sessions/draft-1/inputs", map[string]string{
		"operation_id": "op-1",
		"content_text": "first",
	}); status != http.StatusBadGateway {
		t.Fatalf("original-content retry = %d %+v", status, body)
	}
	if got := agent.firstInputCount(); got != 1 {
		t.Fatalf("first-input requests = %d; a retry must not form a second session", got)
	}
}

// TestFirstInputConflictAcrossModes checks that a new-session request never
// replays an existing-session association and reports target_mismatch.
func TestFirstInputConflictAcrossModes(t *testing.T) {
	kv := newTestKV()
	agent := &fakeAgent{
		input: func(id, op, text string) (int, string) {
			return http.StatusOK, `{"outcome":"accepted","receipt":` + inputReceiptJSON(op) + `}`
		},
	}
	agentSrv := agent.start(t)
	srv := newHost(t, kv, agentSrv.URL)

	if status, body := call(t, srv, http.MethodPost, "/api/sessions/s-1/inputs", map[string]string{
		"operation_id": "op-1",
		"content_text": "hello",
	}); status != http.StatusOK {
		t.Fatalf("existing input = %d %+v", status, body)
	}
	if status, body := call(t, srv, http.MethodPost, "/api/sessions", map[string]string{"operation_id": "draft-mode"}); status != http.StatusCreated {
		t.Fatalf("create draft = %d %+v", status, body)
	}
	status, body := call(t, srv, http.MethodPost, "/api/sessions/draft-mode/inputs", map[string]string{
		"operation_id": "op-1",
		"content_text": "hello",
	})
	if status != http.StatusConflict {
		t.Fatalf("new-mode replay of an existing association = %d %+v", status, body)
	}
	if code, reason := refusedBody(t, body); code != "conflict" || reason != "target_mismatch" {
		t.Fatalf("cross-mode refusal = %+v", body)
	}
	if got := agent.firstInputCount(); got != 0 {
		t.Fatalf("first-input requests = %d, want 0", got)
	}
	status, body = call(t, srv, http.MethodGet, "/api/sessions/draft-mode", nil)
	session, _ := body["session"].(map[string]any)
	if status != http.StatusOK || session["draft"] != true || session["binding"] != "unbound" {
		t.Fatalf("draft after a cross-mode conflict = %d %+v", status, body)
	}
}

// TestFirstInputBindFailureIsUnknownThenRebinds checks the window where the
// Agent accepted the input but the local draft binding was not durable: the
// answer is unknown, and a retry binds the same receipt without a second send.
func TestFirstInputBindFailureIsUnknownThenRebinds(t *testing.T) {
	kv := &failNthPutKV{testKV: newTestKV(), prefix: "draft:v1:", failAt: 3}
	agent := &fakeAgent{
		firstInput: func(op, premise, text string) (int, string) {
			return http.StatusOK, `{"outcome":"accepted","receipt":` + firstInputReceiptJSON(op, "s-1") + `}`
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
	if status != http.StatusAccepted || body["outcome"] != "unknown" || body["stage"] != "commit" {
		t.Fatalf("bind failure = %d %+v, want 202 unknown/commit", status, body)
	}
	if _, ok := body["receipt"]; ok {
		t.Fatalf("an unknown bind failure carried a receipt: %+v", body)
	}
	status, body = call(t, srv, http.MethodGet, "/api/sessions/draft-1", nil)
	session, _ := body["session"].(map[string]any)
	if status != http.StatusOK || session["draft"] != true {
		t.Fatalf("draft after a bind failure = %d %+v", status, body)
	}

	// The retry replays the accepted association and now persists the binding.
	status, body = call(t, srv, http.MethodPost, "/api/sessions/draft-1/inputs", map[string]string{
		"operation_id": "op-1",
		"content_text": "hello",
	})
	if status != http.StatusOK || body["outcome"] != "replayed" {
		t.Fatalf("bind retry = %d %+v", status, body)
	}
	if got := agent.firstInputCount(); got != 1 {
		t.Fatalf("first-input requests = %d; the retry must replay, not resend", got)
	}
	status, body = call(t, srv, http.MethodGet, "/api/sessions/draft-1", nil)
	session, _ = body["session"].(map[string]any)
	if status != http.StatusOK || session["session_id"] != "s-1" {
		t.Fatalf("draft after a successful bind retry = %d %+v", status, body)
	}
}

// TestListKeepsDraftsWhenAgentPageFails checks that local drafts survive an
// Agent page failure, while a store with nothing local keeps the 502 branch.
func TestListKeepsDraftsWhenAgentPageFails(t *testing.T) {
	agent := &fakeAgent{
		list: func(limit, cursor string) (int, string) {
			return http.StatusServiceUnavailable, `{"outcome":"unknown","stage":"storage"}`
		},
	}
	agentSrv := agent.start(t)

	kv := newTestKV()
	srv := newHost(t, kv, agentSrv.URL)
	if status, body := call(t, srv, http.MethodPost, "/api/sessions", map[string]string{"operation_id": "draft-1"}); status != http.StatusCreated {
		t.Fatalf("create draft = %d %+v", status, body)
	}
	status, body := call(t, srv, http.MethodGet, "/api/sessions?limit=50", nil)
	if status != http.StatusOK || body["outcome"] != "listed" || body["agent_error"] != "agent-unreachable" {
		t.Fatalf("list with a failed Agent page = %d %+v", status, body)
	}
	sessions, _ := body["sessions"].([]any)
	if len(sessions) != 1 {
		t.Fatalf("drafts after an Agent page failure = %+v", body)
	}
	if entry, _ := sessions[0].(map[string]any); entry["session_id"] != "draft-1" || entry["draft"] != true {
		t.Fatalf("draft entry = %+v", entry)
	}

	empty := newHost(t, newTestKV(), agentSrv.URL)
	status, body = call(t, empty, http.MethodGet, "/api/sessions?limit=50", nil)
	if status != http.StatusBadGateway || body["outcome"] != "unknown" || body["stage"] != "agent-unreachable" {
		t.Fatalf("list without local state = %d %+v, want 502 unknown/agent-unreachable", status, body)
	}
}

// TestListReportsDraftIndexError checks that an unreadable draft index is
// reported without hiding the Agent sessions.
func TestListReportsDraftIndexError(t *testing.T) {
	kv := &failKeyGetKV{testKV: newTestKV(), key: "index:v1:drafts"}
	agent := &fakeAgent{
		list: func(limit, cursor string) (int, string) {
			return http.StatusOK, `{"outcome":"listed","sessions":[{"session_id":"s-1","title":"Session 11111111","created_at":"2026-01-01T00:00:00Z"}],"has_more":false}`
		},
	}
	agentSrv := agent.start(t)
	srv := newHost(t, kv, agentSrv.URL)

	status, body := call(t, srv, http.MethodGet, "/api/sessions?limit=50", nil)
	if status != http.StatusOK || body["outcome"] != "listed" {
		t.Fatalf("list = %d %+v", status, body)
	}
	if body["drafts_error"] == nil || body["drafts_error"] == "" {
		t.Fatalf("list did not report the draft index error: %+v", body)
	}
	sessions, _ := body["sessions"].([]any)
	if len(sessions) != 1 {
		t.Fatalf("list hid the Agent session on a draft index error: %+v", body)
	}
	if entry, _ := sessions[0].(map[string]any); entry["session_id"] != "s-1" {
		t.Fatalf("list entry = %+v", entry)
	}
}

// failKeyGetKV fails reads of one exact store key.
type failKeyGetKV struct {
	*testKV
	key string
}

func (k *failKeyGetKV) Get(key string) ([]byte, error) {
	if key == k.key {
		return nil, errors.New("injected read failure")
	}
	return k.testKV.Get(key)
}

// failNthPutKV fails the nth write whose key carries prefix.
type failNthPutKV struct {
	*testKV
	prefix string
	failAt int
	mu     sync.Mutex
	puts   int
}

func (k *failNthPutKV) Put(key string, value []byte) error {
	if strings.HasPrefix(key, k.prefix) {
		k.mu.Lock()
		k.puts++
		n := k.puts
		k.mu.Unlock()
		if n == k.failAt {
			return errors.New("injected write failure")
		}
	}
	return k.testKV.Put(key, value)
}
