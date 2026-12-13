// SPDX-License-Identifier: Apache-2.0

package hostapi

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	client "github.com/VERA-Toolkit/VERA-Client"
)

// renameSessionJSON is the Agent's renamed answer, including the title metadata
// that only this route returns.
const renameSessionJSON = `{"outcome":"renamed","session":{"session_id":"s-1","title":"Renamed title","title_source":"user","title_version":3,"title_updated_at":"2026-12-13T10:00:00Z","created_at":"2026-12-13T09:00:00Z"}}`

// renameAgent returns a fake Agent whose rename answer the test chooses.
func renameAgent(answer func(id string, body []byte) (int, string)) *fakeAgent {
	return &fakeAgent{rename: answer}
}

// TestRenameSessionForwardsTitleAndExpectedVersion checks the one successful
// path: only title/expected_version are forwarded, with the fixed instance
// header, and the Agent's title metadata is passed through.
func TestRenameSessionForwardsTitleAndExpectedVersion(t *testing.T) {
	agent := renameAgent(func(id string, body []byte) (int, string) {
		return http.StatusOK, renameSessionJSON
	})
	agentSrv := agent.start(t)
	srv := newHost(t, newTestKV(), agentSrv.URL)

	version := 2
	status, body := call(t, srv, http.MethodPatch, "/api/sessions/s-1", map[string]any{
		"title":            "Renamed title",
		"expected_version": version,
	})
	if status != http.StatusOK || body["outcome"] != "renamed" {
		t.Fatalf("rename = %d %+v", status, body)
	}
	session, _ := body["session"].(map[string]any)
	if session == nil {
		t.Fatalf("rename answer has no session: %+v", body)
	}
	if session["session_id"] != "s-1" || session["title"] != "Renamed title" || session["title_source"] != "user" {
		t.Fatalf("session = %+v", session)
	}
	if session["title_version"] != float64(3) || session["title_updated_at"] != "2026-12-13T10:00:00Z" || session["created_at"] != "2026-12-13T09:00:00Z" {
		t.Fatalf("session metadata = %+v", session)
	}

	requests := agent.businessRequests()
	if len(requests) != 1 {
		t.Fatalf("business requests = %+v", requests)
	}
	if requests[0].method != http.MethodPatch || requests[0].path != "/sessions/s-1" {
		t.Fatalf("request = %s %s", requests[0].method, requests[0].path)
	}
	if got := requests[0].header.Get("X-VERA-Agent-Instance"); got != testAgentInstance {
		t.Fatalf("instance header = %q", got)
	}
	if got := string(requests[0].body); got != `{"title":"Renamed title","expected_version":2}` {
		t.Fatalf("forwarded body = %q", got)
	}

	// An omitted precondition is an unconditional update and is not invented.
	status, body = call(t, srv, http.MethodPatch, "/api/sessions/s-1", map[string]string{"title": "Renamed title"})
	if status != http.StatusOK || body["outcome"] != "renamed" {
		t.Fatalf("unconditional rename = %d %+v", status, body)
	}
	requests = agent.businessRequests()
	if got := string(requests[1].body); got != `{"title":"Renamed title"}` {
		t.Fatalf("unconditional forwarded body = %q", got)
	}
	if got := requests[1].header.Get("X-VERA-Agent-Instance"); got != testAgentInstance {
		t.Fatalf("unconditional instance header = %q", got)
	}
}

// TestRenameSessionLocalValidation checks that an unusable title or
// precondition is refused locally, before any Agent request (health included).
func TestRenameSessionLocalValidation(t *testing.T) {
	agent := renameAgent(func(id string, body []byte) (int, string) {
		return http.StatusOK, renameSessionJSON
	})
	agentSrv := agent.start(t)
	srv := newHost(t, newTestKV(), agentSrv.URL)
	healthsBefore, _, _, _ := agent.counts()

	invalidTitles := []string{
		"",
		" leading space",
		"trailing space ",
		"line\nbreak",
		"tab\there",
		"nul\x00byte",
		"paragraph\u2028separator",
		strings.Repeat("x", client.MaxSessionTitleCodePoints+1),
	}
	for _, title := range invalidTitles {
		status, body := call(t, srv, http.MethodPatch, "/api/sessions/s-1", map[string]string{"title": title})
		if status != http.StatusBadRequest {
			t.Fatalf("title %q = %d %+v", title, status, body)
		}
		if code, reason := refusedBody(t, body); code != "invalid" || reason != "invalid_title" {
			t.Fatalf("title %q refusal = %s/%s", title, code, reason)
		}
	}
	// The exact 80-code-point bound is accepted: one CJK rune is one code point.
	status, body := call(t, srv, http.MethodPatch, "/api/sessions/s-1", map[string]string{"title": strings.Repeat("字", client.MaxSessionTitleCodePoints)})
	if status != http.StatusOK {
		t.Fatalf("80-code-point title = %d %+v", status, body)
	}

	invalidVersions := []json.RawMessage{
		json.RawMessage(`{"title":"ok","expected_version":-1}`),
		json.RawMessage(`{"title":"ok","expected_version":2147483648}`),
		json.RawMessage(`{"title":"ok","expected_version":9223372036854775808}`),
		json.RawMessage(`{"title":"ok","expected_version":1.5}`),
		json.RawMessage(`{"title":"ok","expected_version":1e3}`),
		json.RawMessage(`{"title":"ok","expected_version":"2"}`),
	}
	for _, raw := range invalidVersions {
		status, body := call(t, srv, http.MethodPatch, "/api/sessions/s-1", raw)
		if status != http.StatusBadRequest {
			t.Fatalf("%s = %d %+v", raw, status, body)
		}
		if code, reason := refusedBody(t, body); code != "invalid" || reason != "invalid_expected_version" {
			t.Fatalf("%s refusal = %s/%s", raw, code, reason)
		}
	}

	// A field the caller may not assert is an invalid body, not a silently
	// ignored extra that reaches the Agent.
	status, body = call(t, srv, http.MethodPatch, "/api/sessions/s-1", map[string]string{"title": "ok", "title_source": "user"})
	if status != http.StatusBadRequest {
		t.Fatalf("unknown field = %d %+v", status, body)
	}
	if code, reason := refusedBody(t, body); code != "invalid" || reason != "invalid_json" {
		t.Fatalf("unknown field refusal = %s/%s", code, reason)
	}
	status, body = call(t, srv, http.MethodPatch, "/api/sessions/s-1?scope=dev:local", map[string]string{"title": "ok"})
	if status != http.StatusBadRequest {
		t.Fatalf("self-asserted scope = %d %+v", status, body)
	}
	if code, reason := refusedBody(t, body); code != "invalid" || reason != "unknown_field" {
		t.Fatalf("self-asserted scope refusal = %s/%s", code, reason)
	}

	// The one accepted 80-code-point title is the only request that may have
	// reached the Agent; every refused attempt kept the rename count at one.
	if got := agent.renameCount(); got != 1 {
		t.Fatalf("refused renames reached the Agent: %d", got)
	}
	healthsAfter, _, _, _ := agent.counts()
	if healthsAfter != healthsBefore {
		t.Fatalf("local validation issued a health probe: before=%d after=%d", healthsBefore, healthsAfter)
	}
}

// TestRenameSessionRefusalMapping checks that the closed refusal classes keep
// their status and reason, and that an instance mismatch fails closed.
func TestRenameSessionRefusalMapping(t *testing.T) {
	cases := []struct {
		name       string
		agentCode  int
		agentBody  string
		wantStatus int
		wantCode   string
		wantReason string
	}{
		{
			name:       "invalid title from the Agent",
			agentCode:  http.StatusBadRequest,
			agentBody:  `{"outcome":"refused","refusal":{"code":"invalid","reason":"invalid_title"}}`,
			wantStatus: http.StatusBadRequest,
			wantCode:   "invalid",
			wantReason: "invalid_title",
		},
		{
			name:       "stale version",
			agentCode:  http.StatusConflict,
			agentBody:  `{"outcome":"refused","refusal":{"code":"conflict","reason":"title_version_mismatch"}}`,
			wantStatus: http.StatusConflict,
			wantCode:   "conflict",
			wantReason: "title_version_mismatch",
		},
		{
			name:       "instance mismatch",
			agentCode:  http.StatusForbidden,
			agentBody:  `{"outcome":"refused","refusal":{"code":"denied","reason":"instance_mismatch"}}`,
			wantStatus: http.StatusBadGateway,
			wantCode:   "unavailable",
			wantReason: "agent_instance_changed",
		},
		{
			name:       "unsupported contract",
			agentCode:  http.StatusUnprocessableEntity,
			agentBody:  `{"outcome":"refused","refusal":{"code":"unsupported","reason":"unsupported_version"}}`,
			wantStatus: http.StatusUnprocessableEntity,
			wantCode:   "unsupported",
			wantReason: "unsupported_version",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			agent := renameAgent(func(id string, body []byte) (int, string) {
				return tc.agentCode, tc.agentBody
			})
			agentSrv := agent.start(t)
			srv := newHost(t, newTestKV(), agentSrv.URL)
			status, body := call(t, srv, http.MethodPatch, "/api/sessions/s-1", map[string]string{"title": "New title"})
			if status != tc.wantStatus || body["outcome"] != "refused" {
				t.Fatalf("rename = %d %+v", status, body)
			}
			if code, reason := refusedBody(t, body); code != tc.wantCode || reason != tc.wantReason {
				t.Fatalf("refusal = %s/%s", code, reason)
			}
			if got := agent.renameCount(); got != 1 {
				t.Fatalf("rename requests = %d", got)
			}
		})
	}
}

// TestRenameSessionGapPassthrough checks the unknown/cross-scope branch: a 200
// gap with no session object is passed through and never rewritten as success
// or as another scope's fact.
func TestRenameSessionGapPassthrough(t *testing.T) {
	agent := renameAgent(func(id string, body []byte) (int, string) {
		return http.StatusOK, `{"outcome":"gap","gap":{"reason":"unknown","scope":"record"}}`
	})
	agentSrv := agent.start(t)
	srv := newHost(t, newTestKV(), agentSrv.URL)
	status, body := call(t, srv, http.MethodPatch, "/api/sessions/s-1", map[string]string{"title": "New title"})
	if status != http.StatusOK || body["outcome"] != "gap" {
		t.Fatalf("gap = %d %+v", status, body)
	}
	if _, ok := body["session"]; ok {
		t.Fatalf("gap carries a session: %+v", body)
	}
	gap, _ := body["gap"].(map[string]any)
	if gap == nil || gap["reason"] != "unknown" || gap["scope"] != "record" {
		t.Fatalf("gap = %+v", gap)
	}
}

// TestRenameSessionTechnicalFailures checks the honest-unknown branches: a 5xx
// never becomes a refusal or a success, and storage stays distinguishable.
func TestRenameSessionTechnicalFailures(t *testing.T) {
	cases := []struct {
		name       string
		agentCode  int
		agentBody  string
		wantStatus int
		wantStage  string
	}{
		{name: "storage", agentCode: http.StatusServiceUnavailable, agentBody: `{"outcome":"unknown","stage":"storage"}`, wantStatus: http.StatusServiceUnavailable, wantStage: "storage"},
		{name: "agent 500", agentCode: http.StatusInternalServerError, agentBody: `{"outcome":"unknown","stage":"commit"}`, wantStatus: http.StatusBadGateway, wantStage: "agent-unreachable"},
		{name: "unreadable answer", agentCode: http.StatusInternalServerError, agentBody: `not json`, wantStatus: http.StatusBadGateway, wantStage: "agent-unreachable"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			agent := renameAgent(func(id string, body []byte) (int, string) {
				return tc.agentCode, tc.agentBody
			})
			agentSrv := agent.start(t)
			srv := newHost(t, newTestKV(), agentSrv.URL)
			status, body := call(t, srv, http.MethodPatch, "/api/sessions/s-1", map[string]string{"title": "New title"})
			if status != tc.wantStatus || body["outcome"] != "unknown" || body["stage"] != tc.wantStage {
				t.Fatalf("technical = %d %+v", status, body)
			}
			if _, ok := body["session"]; ok {
				t.Fatalf("technical failure carries a session: %+v", body)
			}
		})
	}
}

// TestRenameSessionFailsClosedWithoutAgentInstance checks that a rename is
// never sent before the startup handshake fixed an instance id.
func TestRenameSessionFailsClosedWithoutAgentInstance(t *testing.T) {
	agent := renameAgent(func(id string, body []byte) (int, string) {
		return http.StatusOK, renameSessionJSON
	})
	agent.setHealth(http.StatusInternalServerError, `{"status":"error"}`)
	agentSrv := agent.start(t)
	srv := newHost(t, newTestKV(), agentSrv.URL)
	status, body := call(t, srv, http.MethodPatch, "/api/sessions/s-1", map[string]string{"title": "New title"})
	if status != http.StatusBadGateway || body["outcome"] != "refused" {
		t.Fatalf("unpinned rename = %d %+v", status, body)
	}
	if code, reason := refusedBody(t, body); code != "unavailable" || reason != "agent_instance_not_pinned" {
		t.Fatalf("unpinned refusal = %s/%s", code, reason)
	}
	if got := agent.renameCount(); got != 0 {
		t.Fatalf("unpinned rename reached the Agent: %d", got)
	}
}

// TestRenameSessionDrafts checks that an unbound draft is refused without an
// Agent request and that a bound draft resolves to the session it formed.
func TestRenameSessionDrafts(t *testing.T) {
	kv := newTestKV()
	agent := renameAgent(func(id string, body []byte) (int, string) {
		if id == "s-1" {
			return http.StatusOK, renameSessionJSON
		}
		return http.StatusOK, `{"outcome":"gap","gap":{"reason":"unknown","scope":"record"}}`
	})
	agentSrv := agent.start(t)
	srv := newHost(t, kv, agentSrv.URL)

	status, body := call(t, srv, http.MethodPost, "/api/sessions", map[string]string{"operation_id": "draft-1"})
	if status != http.StatusCreated || body["outcome"] != "created" {
		t.Fatalf("create draft = %d %+v", status, body)
	}

	status, body = call(t, srv, http.MethodPatch, "/api/sessions/draft-1", map[string]string{"title": "Draft title"})
	if status != http.StatusBadRequest || body["outcome"] != "refused" {
		t.Fatalf("unbound draft rename = %d %+v", status, body)
	}
	if code, reason := refusedBody(t, body); code != "invalid" || reason != "draft_not_renamable" {
		t.Fatalf("unbound draft refusal = %s/%s", code, reason)
	}
	if got := agent.renameCount(); got != 0 {
		t.Fatalf("unbound draft reached the Agent: %d", got)
	}

	journal := client.NewDraftJournal(kv)
	if err := journal.BindDraft("draft-1", "s-1"); err != nil {
		t.Fatalf("bind draft: %v", err)
	}
	status, body = call(t, srv, http.MethodPatch, "/api/sessions/draft-1", map[string]string{"title": "Bound title"})
	if status != http.StatusOK || body["outcome"] != "renamed" {
		t.Fatalf("bound draft rename = %d %+v", status, body)
	}
	requests := agent.businessRequests()
	if last := requests[len(requests)-1]; last.path != "/sessions/s-1" {
		t.Fatalf("bound draft forwarded to %q", last.path)
	}

	// An id that is neither a draft nor a session is forwarded as one segment;
	// the Agent's gap is the answer, not an invented 404.
	status, body = call(t, srv, http.MethodPatch, "/api/sessions/ghost", map[string]string{"title": "New title"})
	if status != http.StatusOK || body["outcome"] != "gap" {
		t.Fatalf("unknown session rename = %d %+v", status, body)
	}
}

// TestRenameSessionSameOrigin checks that the patch route is a mutation: it is
// refused without the same-origin header before any Agent request.
func TestRenameSessionSameOrigin(t *testing.T) {
	agent := renameAgent(func(id string, body []byte) (int, string) {
		return http.StatusOK, renameSessionJSON
	})
	agentSrv := agent.start(t)
	srv := newHost(t, newTestKV(), agentSrv.URL)
	empty := ""
	status, body := doRequest(t, srv, http.MethodPatch, "/api/sessions/s-1", map[string]string{"title": "New title"}, requestOpts{origin: &empty})
	if status != http.StatusForbidden {
		t.Fatalf("rename without Origin = %d %+v", status, body)
	}
	if code, reason := refusedBody(t, body); code != "denied" || reason != "origin_not_allowed" {
		t.Fatalf("origin refusal = %s/%s", code, reason)
	}
	if got := agent.renameCount(); got != 0 {
		t.Fatalf("origin-refused rename reached the Agent: %d", got)
	}
}
