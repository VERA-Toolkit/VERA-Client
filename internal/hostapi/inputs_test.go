// SPDX-License-Identifier: Apache-2.0

package hostapi

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
)

// inputListJSON is a listed input-content answer. It echoes the Agent's contract
// and carries a field (truncated) the client host does not model, so the test
// pins that the page still receives it verbatim.
const inputListJSON = `{"outcome":"listed","inputs":[` +
	`{"operation_id":"input-1","state":"accepted","created_at":"2026-01-01T00:00:01Z","content":{"kind":"body","text":"Please review <b>this</b> diff"}},` +
	`{"operation_id":"input-2","state":"accepted","created_at":"2026-01-01T00:00:02Z","content":{"kind":"reference","ref":"ref:precheck-7"}},` +
	`{"operation_id":"input-3","state":"accepted","created_at":"2026-01-01T00:00:03Z","content":{"kind":"body","text":"long body","truncated":true}}` +
	`]}`

// TestListInputsProxyReadsAgentText covers the listed branch: the same-origin
// proxy forwards exactly one bound read in the fixed scope, returns the Agent's
// array verbatim, and keeps the text out of the local store.
func TestListInputsProxyReadsAgentText(t *testing.T) {
	kv := newTestKV()
	agent := &fakeAgent{
		listInputs: func(sessionID, limit string) (int, string) {
			if sessionID != "s-1" || limit != "50" {
				return http.StatusBadRequest, `{"outcome":"refused","refusal":{"code":"invalid","reason":"invalid_limit"}}`
			}
			return http.StatusOK, inputListJSON
		},
	}
	agentSrv := agent.start(t)
	srv := newHost(t, kv, agentSrv.URL)

	status, body := call(t, srv, http.MethodGet, "/api/sessions/s-1/inputs?limit=50", nil)
	if status != http.StatusOK || body["outcome"] != "listed" {
		t.Fatalf("input list = %d %+v", status, body)
	}
	inputs, _ := body["inputs"].([]any)
	if len(inputs) != 3 {
		t.Fatalf("input list entries = %+v", body)
	}
	first, _ := inputs[0].(map[string]any)
	if first["operation_id"] != "input-1" || first["state"] != "accepted" || first["created_at"] != "2026-01-01T00:00:01Z" {
		t.Fatalf("first input = %+v", first)
	}
	content, _ := first["content"].(map[string]any)
	if content["kind"] != "body" || content["text"] != "Please review <b>this</b> diff" {
		t.Fatalf("first input content = %+v", content)
	}
	second, _ := inputs[1].(map[string]any)
	reference, _ := second["content"].(map[string]any)
	if reference["kind"] != "reference" || reference["ref"] != "ref:precheck-7" {
		t.Fatalf("reference input content = %+v", reference)
	}
	third, _ := inputs[2].(map[string]any)
	truncated, _ := third["content"].(map[string]any)
	if truncated["truncated"] != true || truncated["text"] != "long body" {
		t.Fatalf("unmodelled content field was dropped: %+v", truncated)
	}

	// Exactly one bound read, in the fixed scope, with the pinned instance id.
	requests := agent.businessRequests()
	if len(requests) != 1 {
		t.Fatalf("business requests = %d, want 1: %+v", len(requests), requests)
	}
	req := requests[0]
	if req.method != http.MethodGet || req.path != "/sessions/s-1/inputs" {
		t.Fatalf("forwarded request = %s %s", req.method, req.path)
	}
	if got := req.query.Get("limit"); got != "50" {
		t.Fatalf("forwarded limit = %q, want 50", got)
	}
	if got := req.query.Get("scope"); got != "" {
		t.Fatalf("forwarded a self-asserted scope = %q", got)
	}
	if got := req.header.Get("X-VERA-Agent-Instance"); got != testAgentInstance {
		t.Fatalf("forwarded instance = %q, want %q", got, testAgentInstance)
	}

	// The user text is display-only: the local store never receives it.
	kv.mu.Lock()
	persisted := ""
	for key, raw := range kv.m {
		if bytes.Contains(raw, []byte("Please review")) {
			persisted = key
			break
		}
	}
	kv.mu.Unlock()
	if persisted != "" {
		t.Fatalf("local store key %q carries the input text", persisted)
	}
}

// TestListInputsProxyMapsRefusal keeps the Agent's denied answer a denied
// answer with its closed code and status; it must not become an empty list.
func TestListInputsProxyMapsRefusal(t *testing.T) {
	agent := &fakeAgent{
		listInputs: func(sessionID, limit string) (int, string) {
			return http.StatusForbidden, `{"outcome":"refused","refusal":{"code":"denied","reason":"access_expired"}}`
		},
	}
	agentSrv := agent.start(t)
	srv := newHost(t, newTestKV(), agentSrv.URL)

	status, body := call(t, srv, http.MethodGet, "/api/sessions/s-1/inputs", nil)
	if status != http.StatusForbidden || body["outcome"] != "refused" {
		t.Fatalf("refused input list = %d %+v", status, body)
	}
	if code, reason := refusedBody(t, body); code != "denied" || reason != "access_expired" {
		t.Fatalf("refused input list = %+v", body)
	}
	if _, listed := body["inputs"]; listed {
		t.Fatalf("refused input list carried an inputs field: %+v", body)
	}
}

// TestListInputsProxyMapsGap keeps a gap a gap: no content is invented for a
// session the Agent cannot see.
func TestListInputsProxyMapsGap(t *testing.T) {
	agent := &fakeAgent{
		listInputs: func(sessionID, limit string) (int, string) {
			return http.StatusOK, `{"outcome":"gap","gap":{"reason":"unknown","scope":"session"}}`
		},
	}
	agentSrv := agent.start(t)
	srv := newHost(t, newTestKV(), agentSrv.URL)

	status, body := call(t, srv, http.MethodGet, "/api/sessions/s-1/inputs", nil)
	if status != http.StatusOK || body["outcome"] != "gap" {
		t.Fatalf("gap input list = %d %+v", status, body)
	}
	gap, _ := body["gap"].(map[string]any)
	if gap["reason"] != "unknown" || gap["scope"] != "session" {
		t.Fatalf("gap = %+v", body)
	}
	if _, listed := body["inputs"]; listed {
		t.Fatalf("gap input list carried an inputs field: %+v", body)
	}
}

// TestListInputsProxyNeverFakesEmptyList pins the fail-closed rule: a 2xx answer
// without a readable inputs array, an Agent technical failure and a transport
// failure all stay unknown, never an empty page.
func TestListInputsProxyNeverFakesEmptyList(t *testing.T) {
	cases := map[string]struct {
		status int
		body   string
	}{
		"missing inputs field":  {http.StatusOK, `{"outcome":"listed"}`},
		"null inputs":           {http.StatusOK, `{"outcome":"listed","inputs":null}`},
		"object inputs":         {http.StatusOK, `{"outcome":"listed","inputs":{}}`},
		"agent storage failure": {http.StatusInternalServerError, `{"outcome":"unknown","stage":"storage"}`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			agent := &fakeAgent{
				listInputs: func(sessionID, limit string) (int, string) {
					return tc.status, tc.body
				},
			}
			agentSrv := agent.start(t)
			srv := newHost(t, newTestKV(), agentSrv.URL)

			status, body := call(t, srv, http.MethodGet, "/api/sessions/s-1/inputs", nil)
			if status != http.StatusBadGateway || body["outcome"] != "unknown" || body["stage"] != "agent-unreachable" {
				t.Fatalf("unreadable input list = %d %+v", status, body)
			}
			if _, listed := body["inputs"]; listed {
				t.Fatalf("unknown input list carried an inputs field: %+v", body)
			}
		})
	}
}

// TestListInputsProxyRejectsInvalidQuery refuses a malformed page bound or a
// self-asserted scope before any Agent call.
func TestListInputsProxyRejectsInvalidQuery(t *testing.T) {
	agent := &fakeAgent{
		listInputs: func(sessionID, limit string) (int, string) {
			return http.StatusOK, inputListJSON
		},
	}
	agentSrv := agent.start(t)
	srv := newHost(t, newTestKV(), agentSrv.URL)

	for name, path := range map[string]string{
		"zero limit":   "/api/sessions/s-1/inputs?limit=0",
		"too large":    "/api/sessions/s-1/inputs?limit=201",
		"not a number": "/api/sessions/s-1/inputs?limit=x",
		"self scope":   "/api/sessions/s-1/inputs?scope=other",
		"self access":  "/api/sessions/s-1/inputs?access=approved",
		"invalid id":   "/api/sessions/a%2Fb/inputs",
	} {
		t.Run(name, func(t *testing.T) {
			status, body := call(t, srv, http.MethodGet, path, nil)
			if status != http.StatusBadRequest {
				t.Fatalf("%s = %d %+v, want 400", path, status, body)
			}
			if code, _ := refusedBody(t, body); code != "invalid" {
				t.Fatalf("%s refusal = %+v", path, body)
			}
		})
	}
	if got := agent.inputListCount(); got != 0 {
		t.Fatalf("invalid query reached the Agent: %d reads", got)
	}
}

// TestListInputsProxyUnboundDraftIsEmpty checks the one known-empty case: an
// unbound local draft has no Agent session, so its page is empty with zero
// Agent calls.
func TestListInputsProxyUnboundDraftIsEmpty(t *testing.T) {
	agent := &fakeAgent{
		listInputs: func(sessionID, limit string) (int, string) {
			return http.StatusOK, inputListJSON
		},
	}
	agentSrv := agent.start(t)
	srv := newHost(t, newTestKV(), agentSrv.URL)

	if status, body := call(t, srv, http.MethodPost, "/api/sessions", map[string]string{"operation_id": "draft-1"}); status != http.StatusCreated {
		t.Fatalf("create draft = %d %+v", status, body)
	}
	status, body := call(t, srv, http.MethodGet, "/api/sessions/draft-1/inputs", nil)
	if status != http.StatusOK || body["outcome"] != "listed" {
		t.Fatalf("draft input list = %d %+v", status, body)
	}
	inputs, _ := body["inputs"].([]any)
	if len(inputs) != 0 {
		t.Fatalf("draft input list = %+v", body)
	}
	if got := agent.inputListCount(); got != 0 {
		t.Fatalf("draft read reached the Agent: %d reads", got)
	}
}

// TestListInputsProxyInstanceMismatchIs502 keeps the fail-closed 502 for the
// Agent's instance mismatch.
func TestListInputsProxyInstanceMismatchIs502(t *testing.T) {
	agent := &fakeAgent{
		listInputs: func(sessionID, limit string) (int, string) {
			return http.StatusForbidden, `{"outcome":"refused","refusal":{"code":"denied","reason":"instance_mismatch"}}`
		},
	}
	agentSrv := agent.start(t)
	srv := newHost(t, newTestKV(), agentSrv.URL)

	status, body := call(t, srv, http.MethodGet, "/api/sessions/s-1/inputs", nil)
	if status != http.StatusBadGateway {
		t.Fatalf("instance mismatch = %d %+v, want 502", status, body)
	}
	if code, reason := refusedBody(t, body); code != "unavailable" || reason != "agent_instance_changed" {
		t.Fatalf("instance mismatch refusal = %+v", body)
	}
}

// TestListInputsProxyTransportFailureIsUnknown pins the post-handshake transport
// branch: a dead Agent is unknown/agent-unreachable, never an empty list.
func TestListInputsProxyTransportFailureIsUnknown(t *testing.T) {
	agent := &fakeAgent{
		listInputs: func(sessionID, limit string) (int, string) {
			return http.StatusOK, inputListJSON
		},
	}
	agentSrv := agent.start(t)
	srv := newHost(t, newTestKV(), agentSrv.URL)
	agentSrv.Close()

	status, body := call(t, srv, http.MethodGet, "/api/sessions/s-1/inputs", nil)
	if status != http.StatusBadGateway || body["outcome"] != "unknown" || body["stage"] != "agent-unreachable" {
		t.Fatalf("dead-Agent input list = %d %+v", status, body)
	}
	if body["observed_at"] == "" {
		t.Fatalf("transport unknown carries no observation time: %+v", body)
	}
}

// TestListInputsProxyBeforeHandshakeFailsClosed checks the fail-closed branch
// before an Agent instance id is fixed.
func TestListInputsProxyBeforeHandshakeFailsClosed(t *testing.T) {
	agentSrv := httptest.NewServer(http.NotFoundHandler())
	agentURL := agentSrv.URL
	agentSrv.Close()

	handler, err := NewHandler(Config{AgentBaseURL: agentURL, Store: newTestKV()})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	status, body := call(t, srv, http.MethodGet, "/api/sessions/s-1/inputs", nil)
	if status != http.StatusBadGateway {
		t.Fatalf("unpinned input list = %d %+v", status, body)
	}
	if code, reason := refusedBody(t, body); code != "unavailable" || reason != "agent_instance_not_pinned" {
		t.Fatalf("unpinned input list refusal = %+v", body)
	}
}
