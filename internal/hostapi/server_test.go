// SPDX-License-Identifier: Apache-2.0

package hostapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	client "github.com/VERA-Toolkit/VERA-Client"
)

// testKV is a concurrency-safe in-memory KVStore.
type testKV struct {
	mu sync.Mutex
	m  map[string][]byte
}

func newTestKV() *testKV { return &testKV{m: map[string][]byte{}} }

func (k *testKV) Get(key string) ([]byte, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	raw, ok := k.m[key]
	if !ok {
		return nil, client.ErrNotFound
	}
	return append([]byte(nil), raw...), nil
}

func (k *testKV) Put(key string, value []byte) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.m[key] = append([]byte(nil), value...)
	return nil
}

// fakeAgent is a scripted Agent development host. Each route is a function so
// one test can change an answer without rebuilding the server.
type fakeAgent struct {
	mu      sync.Mutex
	creates int
	inputs  int
	lookups int

	create func(op string) (int, string)
	list   func(limit, cursor string) (int, string)
	get    func(id string) (int, string)
	input  func(id, op, text string) (int, string)
	lookup func(kind, id string) (int, string)
}

func (f *fakeAgent) start(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		status, body := http.StatusInternalServerError, `{"error":"unscripted"}`
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/sessions":
			f.creates++
			var req struct {
				OperationID string `json:"operation_id"`
			}
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &req)
			if f.create != nil {
				status, body = f.create(req.OperationID)
			}
		case r.Method == http.MethodGet && r.URL.Path == "/sessions":
			if f.list != nil {
				status, body = f.list(r.URL.Query().Get("limit"), r.URL.Query().Get("cursor"))
			}
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/sessions/"):
			if f.get != nil {
				status, body = f.get(strings.TrimPrefix(r.URL.Path, "/sessions/"))
			}
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/inputs"):
			f.inputs++
			var req struct {
				OperationID string `json:"operation_id"`
				ContentText string `json:"content_text"`
			}
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &req)
			if f.input != nil {
				status, body = f.input(strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/sessions/"), "/inputs"), req.OperationID, req.ContentText)
			}
		case r.Method == http.MethodGet && r.URL.Path == "/lookup":
			f.lookups++
			if f.lookup != nil {
				status, body = f.lookup(r.URL.Query().Get("kind"), r.URL.Query().Get("id"))
			}
		}
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (f *fakeAgent) counts() (int, int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.creates, f.inputs, f.lookups
}

func newHost(t *testing.T, kv client.KVStore, agentURL string) *httptest.Server {
	t.Helper()
	handler, err := NewHandler(Config{AgentBaseURL: agentURL, Store: kv})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv
}

func call(t *testing.T, srv *httptest.Server, method, path string, body any) (int, map[string]any) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, srv.URL+path, reader)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	out := map[string]any{}
	if len(raw) > 0 && strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("decode %s %s: %v (%s)", method, path, err, raw)
		}
	}
	return resp.StatusCode, out
}

func lookupPath(kind, id string) string {
	return "/api/lookup?kind=" + url.QueryEscape(kind) + "&id=" + url.QueryEscape(id)
}

// TestPageIsMarkedDevelopmentOnly checks that the page is served from the
// binary and that every answer carries the development warning.
func TestPageIsMarkedDevelopmentOnly(t *testing.T) {
	agent := &fakeAgent{}
	agentSrv := agent.start(t)
	srv := newHost(t, newTestKV(), agentSrv.URL)

	resp, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("GET / = %d %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	if !strings.Contains(string(raw), "DEVELOPMENT ONLY") || !strings.Contains(string(raw), `id="send-form"`) {
		t.Fatalf("page does not carry the warning and the send form")
	}
	if got := resp.Header.Get("X-VERA-Warning"); got != warning {
		t.Fatalf("warning header = %q", got)
	}
	if got := resp.Header.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("cache-control = %q", got)
	}
	if status, _ := call(t, srv, http.MethodGet, "/api/missing", nil); status != http.StatusNotFound {
		t.Fatalf("unknown API path = %d", status)
	}
	if status, _ := call(t, srv, http.MethodGet, "/api/sessions?limit=0", nil); status != http.StatusBadRequest {
		t.Fatalf("limit 0 = %d", status)
	}
}

// TestCreateListGetInputAndRefresh walks the page flow and then rebuilds the
// handler over the same store, which is what a browser refresh does: the known
// creation and input operations come back from the durable state keys.
func TestCreateListGetInputAndRefresh(t *testing.T) {
	kv := newTestKV()
	agent := &fakeAgent{
		create: func(op string) (int, string) {
			if op != "create-1" {
				return http.StatusBadRequest, `{"error":"invalid_request","reason":"invalid"}`
			}
			return http.StatusCreated, `{"session_id":"s-1","created_at":"2026-01-01T00:00:00Z"}`
		},
		list: func(limit, cursor string) (int, string) {
			if limit != "50" || cursor != "" {
				return http.StatusBadRequest, `{"error":"invalid_request"}`
			}
			return http.StatusOK, `{"sessions":[{"session_id":"s-1","created_at":"2026-01-01T00:00:00Z"}],"has_more":false}`
		},
		get: func(id string) (int, string) {
			if id != "s-1" {
				return http.StatusNotFound, `{"found":false,"gap":{"reason":"unknown","scope":"record"}}`
			}
			return http.StatusOK, `{"session_id":"s-1","created_at":"2026-01-01T00:00:00Z"}`
		},
		input: func(id, op, text string) (int, string) {
			if id != "s-1" || op != "input-1" || text != "hello" {
				return http.StatusBadRequest, `{"error":"invalid_request","reason":"invalid"}`
			}
			return http.StatusOK, `{"accepted":true,"receipt":{"session_id":"s-1","accepted_at":"2026-01-01T00:00:01Z"}}`
		},
		lookup: func(kind, id string) (int, string) {
			switch {
			case kind == "session-create" && id == "create-1":
				return http.StatusOK, `{"found":true,"session":{"session_id":"s-1","created_at":"2026-01-01T00:00:00Z"}}`
			case kind == "session-input" && id == "input-1":
				return http.StatusOK, `{"found":true,"receipt":{"session_id":"s-1","accepted_at":"2026-01-01T00:00:01Z"}}`
			default:
				return http.StatusNotFound, `{"found":false,"gap":{"reason":"unknown","scope":"record"}}`
			}
		},
	}
	agentSrv := agent.start(t)
	srv := newHost(t, kv, agentSrv.URL)

	status, body := call(t, srv, http.MethodPost, "/api/sessions", map[string]string{"operation_id": "create-1"})
	if status != http.StatusOK || body["state"] != "accepted" || body["session_id"] != "s-1" {
		t.Fatalf("create = %d %+v", status, body)
	}
	status, body = call(t, srv, http.MethodPost, "/api/sessions", map[string]string{"operation_id": "create-1"})
	if status != http.StatusOK || body["session_id"] != "s-1" {
		t.Fatalf("replay = %d %+v", status, body)
	}
	if creates, _, _ := agent.counts(); creates != 1 {
		t.Fatalf("creates = %d, want 1", creates)
	}

	status, body = call(t, srv, http.MethodGet, "/api/sessions?limit=50", nil)
	sessions, _ := body["sessions"].([]any)
	if status != http.StatusOK || len(sessions) != 1 {
		t.Fatalf("list = %d %+v", status, body)
	}
	local, _ := sessions[0].(map[string]any)["local"].(map[string]any)
	if local == nil || local["create_operation_id"] != "create-1" {
		t.Fatalf("list local = %+v", sessions[0])
	}

	status, body = call(t, srv, http.MethodPost, "/api/sessions/s-1/inputs", map[string]string{"operation_id": "input-1", "content_text": "hello"})
	if status != http.StatusOK || body["state"] != "accepted" || body["receipt"] == nil {
		t.Fatalf("input = %d %+v", status, body)
	}

	status, body = call(t, srv, http.MethodGet, "/api/sessions/s-1", nil)
	local, _ = body["local"].(map[string]any)
	inputs, _ := local["inputs"].([]any)
	if status != http.StatusOK || len(inputs) != 1 || inputs[0].(map[string]any)["operation_id"] != "input-1" || inputs[0].(map[string]any)["state"] != "accepted" {
		t.Fatalf("get = %d %+v", status, body)
	}

	// Refresh: a new handler over the same store must recover both identities.
	refreshed := newHost(t, kv, agentSrv.URL)
	status, body = call(t, refreshed, http.MethodGet, "/api/sessions/s-1", nil)
	local, _ = body["local"].(map[string]any)
	inputs, _ = local["inputs"].([]any)
	if status != http.StatusOK || local["create_operation_id"] != "create-1" || len(inputs) != 1 || inputs[0].(map[string]any)["state"] != "accepted" {
		t.Fatalf("refreshed get = %d %+v", status, body)
	}

	status, body = call(t, refreshed, http.MethodGet, lookupPath("session-create", "create-1"), nil)
	session, _ := body["session"].(map[string]any)
	if status != http.StatusOK || body["outcome"] != "found" || session["session_id"] != "s-1" {
		t.Fatalf("creation lookup = %d %+v", status, body)
	}
	status, body = call(t, refreshed, http.MethodGet, lookupPath("session-input", "input-1"), nil)
	if status != http.StatusOK || body["outcome"] != "found" || body["receipt"] == nil {
		t.Fatalf("input lookup = %d %+v", status, body)
	}
}

// TestUnknownCreationIsNotResent checks that an unclear creation answer is
// reconciled by the original identity and that a retry never creates again.
func TestUnknownCreationIsNotResent(t *testing.T) {
	agent := &fakeAgent{
		create: func(op string) (int, string) {
			return http.StatusServiceUnavailable, `{"error":"indeterminate","outcome":"indeterminate"}`
		},
		lookup: func(kind, id string) (int, string) {
			return http.StatusNotFound, `{"found":false,"gap":{"reason":"unknown","scope":"record"}}`
		},
	}
	agentSrv := agent.start(t)
	srv := newHost(t, newTestKV(), agentSrv.URL)

	status, body := call(t, srv, http.MethodPost, "/api/sessions", map[string]string{"operation_id": "create-1"})
	if status != http.StatusAccepted || body["state"] != "unknown" || body["operation_id"] != "create-1" {
		t.Fatalf("create = %d %+v", status, body)
	}
	status, body = call(t, srv, http.MethodPost, "/api/sessions", map[string]string{"operation_id": "create-1"})
	if status != http.StatusAccepted || body["state"] != "unknown" {
		t.Fatalf("retry = %d %+v", status, body)
	}
	creates, _, lookups := agent.counts()
	if creates != 1 || lookups != 2 {
		t.Fatalf("requests = create %d lookup %d; a retry must not create", creates, lookups)
	}
}

// TestUnknownInputReconcilesWithoutResend checks that an unclear input answer
// is looked up and that the durable index shows the honest unknown state.
func TestUnknownInputReconcilesWithoutResend(t *testing.T) {
	kv := newTestKV()
	agent := &fakeAgent{
		input: func(id, op, text string) (int, string) {
			return http.StatusServiceUnavailable, `{"error":"indeterminate"}`
		},
		lookup: func(kind, id string) (int, string) {
			return http.StatusNotFound, `{"found":false,"gap":{"reason":"unknown","scope":"record"}}`
		},
	}
	agentSrv := agent.start(t)
	srv := newHost(t, kv, agentSrv.URL)

	status, body := call(t, srv, http.MethodPost, "/api/sessions/s-1/inputs", map[string]string{"operation_id": "input-1", "content_text": "hello"})
	if status != http.StatusAccepted || body["state"] != "unknown" {
		t.Fatalf("input = %d %+v", status, body)
	}
	status, body = call(t, srv, http.MethodPost, "/api/sessions/s-1/inputs", map[string]string{"operation_id": "input-1", "content_text": "hello"})
	if status != http.StatusAccepted || body["state"] != "unknown" {
		t.Fatalf("retry = %d %+v", status, body)
	}
	if _, inputs, lookups := agent.counts(); inputs != 1 || lookups != 2 {
		t.Fatalf("requests = input %d lookup %d; a retry must not resubmit", inputs, lookups)
	}

	st, found, err := client.NewSessionJournal(kv).LoadSession("s-1")
	if err != nil || !found || len(st.Inputs) != 1 || st.Inputs[0].State != client.StateUnknown {
		t.Fatalf("local index = %+v, %v, %v", st, found, err)
	}
}

// TestRefusedInputIsFinal checks the definite refusal mapping and that it does
// not produce a receipt.
func TestRefusedInputIsFinal(t *testing.T) {
	agent := &fakeAgent{
		input: func(id, op, text string) (int, string) {
			return http.StatusBadRequest, `{"error":"invalid_request","reason":"invalid"}`
		},
	}
	agentSrv := agent.start(t)
	srv := newHost(t, newTestKV(), agentSrv.URL)

	status, body := call(t, srv, http.MethodPost, "/api/sessions/s-1/inputs", map[string]string{"operation_id": "input-1", "content_text": "hello"})
	if status != http.StatusConflict || body["state"] != "failed" || body["receipt"] != nil {
		t.Fatalf("input = %d %+v", status, body)
	}
}

// TestRequestValidation checks that the local API rejects malformed input
// before touching the Agent.
func TestRequestValidation(t *testing.T) {
	agent := &fakeAgent{}
	agentSrv := agent.start(t)
	srv := newHost(t, newTestKV(), agentSrv.URL)

	for name, tc := range map[string]struct {
		path string
		body string
		want int
	}{
		"unknown field":    {"/api/sessions", `{"operation_id":"op-1","extra":true}`, http.StatusBadRequest},
		"two objects":      {"/api/sessions", `{"operation_id":"op-1"}{}`, http.StatusBadRequest},
		"empty input text": {"/api/sessions/s-1/inputs", `{"operation_id":"op-1","content_text":""}`, http.StatusBadRequest},
		"missing input op": {"/api/sessions/s-1/inputs", `{"content_text":"hello"}`, http.StatusBadRequest},
		"lookup no kind":   {"/api/lookup?id=op-1", ``, http.StatusBadRequest},
		"lookup bad kind":  {lookupPath("other", "op-1"), ``, http.StatusBadRequest},
	} {
		t.Run(name, func(t *testing.T) {
			req, _ := http.NewRequest(http.MethodPost, srv.URL+tc.path, strings.NewReader(tc.body))
			if tc.body == "" {
				req.Method = http.MethodGet
			}
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("request: %v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tc.want {
				raw, _ := io.ReadAll(resp.Body)
				t.Fatalf("status = %d, want %d (%s)", resp.StatusCode, tc.want, raw)
			}
		})
	}
	creates, inputs, lookups := agent.counts()
	if creates != 0 || inputs != 0 || lookups != 0 {
		t.Fatalf("invalid requests reached the Agent: %d %d %d", creates, inputs, lookups)
	}
}

// TestListDoesNotScanTheStore checks that a local record with no matching
// directory entry is not shown: the page only sees known ids from the Agent.
func TestListDoesNotScanTheStore(t *testing.T) {
	kv := newTestKV()
	agent := &fakeAgent{
		list: func(limit, cursor string) (int, string) {
			return http.StatusOK, `{"sessions":[{"session_id":"s-1","created_at":"t"}],"has_more":false}`
		},
	}
	agentSrv := agent.start(t)
	srv := newHost(t, kv, agentSrv.URL)

	// Seed a local state for a session the Agent does not list.
	if _, err := client.NewSessionJournal(kv).NoteInput("s-hidden", "input-hidden", client.StatePending, ""); err != nil {
		t.Fatalf("seed: %v", err)
	}
	status, body := call(t, srv, http.MethodGet, "/api/sessions?limit=50", nil)
	sessions, _ := body["sessions"].([]any)
	if status != http.StatusOK || len(sessions) != 1 || sessions[0].(map[string]any)["session_id"] != "s-1" {
		t.Fatalf("list = %d %+v", status, body)
	}
	local, _ := sessions[0].(map[string]any)["local"].(map[string]any)
	if inputs, _ := local["inputs"].([]any); len(inputs) != 0 {
		t.Fatalf("list merged local state for the unlisted session: %+v", inputs)
	}
}

// TestValidSessionSegment checks the local path-segment guard before a session
// id reaches a request target or a store key.
func TestValidSessionSegment(t *testing.T) {
	for _, id := range []string{"", ".", "..", "a/b", `a\b`, "a\nb"} {
		if validSessionSegment(id) {
			t.Fatalf("validSessionSegment(%q) = true", id)
		}
	}
	for _, id := range []string{"s-1", "79663a17-c721-4b22-95c2-5db560bf5c43"} {
		if !validSessionSegment(id) {
			t.Fatalf("validSessionSegment(%q) = false", id)
		}
	}
}

func (f *fakeAgent) setLookup(fn func(kind, id string) (int, string)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lookup = fn
}

// TestUnresolvedCreationRecoveredFromIndex checks the browser-storage-loss
// path: after the page forgets the operation id, the bounded local index still
// names it, and recovery only looks up the original identity.
func TestUnresolvedCreationRecoveredFromIndex(t *testing.T) {
	kv := newTestKV()
	agent := &fakeAgent{
		create: func(op string) (int, string) {
			return http.StatusServiceUnavailable, `{"error":"indeterminate"}`
		},
		list: func(limit, cursor string) (int, string) {
			return http.StatusOK, `{"sessions":[{"session_id":"s-1","created_at":"t"}],"has_more":false}`
		},
		lookup: func(kind, id string) (int, string) {
			return http.StatusNotFound, `{"found":false,"gap":{"reason":"unknown","scope":"record"}}`
		},
	}
	agentSrv := agent.start(t)
	srv := newHost(t, kv, agentSrv.URL)

	status, body := call(t, srv, http.MethodPost, "/api/sessions", map[string]string{"operation_id": "lost-create-1"})
	if status != http.StatusAccepted || body["state"] != "unknown" {
		t.Fatalf("create = %d %+v", status, body)
	}
	if creates, _, _ := agent.counts(); creates != 1 {
		t.Fatalf("creates = %d, want 1", creates)
	}

	// A fresh handler over the same store stands for a restarted host and a
	// browser with no localStorage: the page no longer knows the operation id.
	restarted := newHost(t, kv, agentSrv.URL)
	status, body = call(t, restarted, http.MethodGet, "/api/sessions?limit=50", nil)
	unresolved, _ := body["unresolved_creations"].([]any)
	if status != http.StatusOK || len(unresolved) != 1 {
		t.Fatalf("list = %d %+v", status, body)
	}
	entry, _ := unresolved[0].(map[string]any)
	if entry["operation_id"] != "lost-create-1" || entry["state"] != "unknown" {
		t.Fatalf("unresolved entry = %+v", entry)
	}

	// The Agent now knows the original creation identity.
	agent.setLookup(func(kind, id string) (int, string) {
		return http.StatusOK, `{"found":true,"session":{"session_id":"s-1","created_at":"t"}}`
	})
	status, body = call(t, restarted, http.MethodPost, "/api/creations/lost-create-1/reconcile", nil)
	if status != http.StatusOK || body["state"] != "accepted" || body["session_id"] != "s-1" {
		t.Fatalf("reconcile = %d %+v", status, body)
	}
	creates, _, lookups := agent.counts()
	if creates != 1 {
		t.Fatalf("creates = %d, reconcile must not send a second creation", creates)
	}
	if lookups != 2 {
		t.Fatalf("lookups = %d, want the original lookup plus the recovery lookup", lookups)
	}

	status, body = call(t, restarted, http.MethodGet, "/api/sessions?limit=50", nil)
	sessions, _ := body["sessions"].([]any)
	if status != http.StatusOK || len(sessions) != 1 {
		t.Fatalf("list after recovery = %d %+v", status, body)
	}
	local, _ := sessions[0].(map[string]any)["local"].(map[string]any)
	if local == nil || local["create_operation_id"] != "lost-create-1" {
		t.Fatalf("local state after recovery = %+v", sessions[0])
	}
	if unresolved, _ := body["unresolved_creations"].([]any); len(unresolved) != 0 {
		t.Fatalf("unresolved after recovery = %+v", unresolved)
	}
}

// TestUnresolvedIndexFullRefusesCreation checks the bound at the local API:
// a full index refuses the next creation before the Agent sees it.
func TestUnresolvedIndexFullRefusesCreation(t *testing.T) {
	agent := &fakeAgent{
		create: func(op string) (int, string) {
			return http.StatusServiceUnavailable, `{"error":"indeterminate"}`
		},
		lookup: func(kind, id string) (int, string) {
			return http.StatusNotFound, `{"found":false,"gap":{"reason":"unknown","scope":"record"}}`
		},
	}
	agentSrv := agent.start(t)
	srv := newHost(t, newTestKV(), agentSrv.URL)

	for i := 0; i < 50; i++ {
		status, body := call(t, srv, http.MethodPost, "/api/sessions", map[string]string{"operation_id": fmt.Sprintf("full-%02d", i)})
		if status != http.StatusAccepted || body["state"] != "unknown" {
			t.Fatalf("create %d = %d %+v", i, status, body)
		}
	}
	status, body := call(t, srv, http.MethodPost, "/api/sessions", map[string]string{"operation_id": "overflow-1"})
	if status != http.StatusInsufficientStorage || body["state"] != "not-sent" {
		t.Fatalf("overflow = %d %+v", status, body)
	}
	if creates, _, _ := agent.counts(); creates != 50 {
		t.Fatalf("creates = %d, want 50; the refused operation must not reach the Agent", creates)
	}
}

// failSecondAssocPutKV fails the second association write, which is the sender's
// "sent" marker. The pending write succeeds, so the sender can prove that no
// request was issued.
type failSecondAssocPutKV struct {
	*testKV
	mu   sync.Mutex
	puts int
}

func (k *failSecondAssocPutKV) Put(key string, value []byte) error {
	if strings.HasPrefix(key, "assoc:v1:") {
		k.mu.Lock()
		k.puts++
		n := k.puts
		k.mu.Unlock()
		if n == 2 {
			return errors.New("sent write failed")
		}
	}
	return k.testKV.Put(key, value)
}

// TestInputNotSentPendingReturns500NotSent checks that a sender error that
// proves zero sends is a 500 with state not-sent, even when the durable record
// is pending.
func TestInputNotSentPendingReturns500NotSent(t *testing.T) {
	agent := &fakeAgent{
		input: func(id, op, text string) (int, string) {
			return http.StatusOK, `{"accepted":true,"receipt":{"session_id":"s-1"}}`
		},
	}
	agentSrv := agent.start(t)
	srv := newHost(t, &failSecondAssocPutKV{testKV: newTestKV()}, agentSrv.URL)

	status, body := call(t, srv, http.MethodPost, "/api/sessions/s-1/inputs", map[string]string{
		"operation_id": "not-sent-1",
		"content_text": "hello",
	})
	if status != http.StatusInternalServerError || body["state"] != "not-sent" {
		t.Fatalf("input = %d %+v, want 500 not-sent", status, body)
	}
	if _, inputs, _ := agent.counts(); inputs != 0 {
		t.Fatalf("inputs = %d, want zero requests", inputs)
	}
}

// TestInputConflictWritesNoState checks that an operation already bound to
// another session returns 409 without writing a pending entry into the wrong
// session's state key.
func TestInputConflictWritesNoState(t *testing.T) {
	kv := newTestKV()
	agent := &fakeAgent{
		input: func(id, op, text string) (int, string) {
			return http.StatusOK, `{"accepted":true,"receipt":{"session_id":"` + id + `"}}`
		},
	}
	agentSrv := agent.start(t)
	srv := newHost(t, kv, agentSrv.URL)

	status, body := call(t, srv, http.MethodPost, "/api/sessions/s-other/inputs", map[string]string{
		"operation_id": "bound-1",
		"content_text": "first",
	})
	if status != http.StatusOK || body["state"] != "accepted" {
		t.Fatalf("first input = %d %+v", status, body)
	}

	status, body = call(t, srv, http.MethodPost, "/api/sessions/s-1/inputs", map[string]string{
		"operation_id": "bound-1",
		"content_text": "second",
	})
	if status != http.StatusConflict {
		t.Fatalf("conflicting input = %d %+v, want 409", status, body)
	}
	if _, inputs, _ := agent.counts(); inputs != 1 {
		t.Fatalf("inputs = %d, want the conflicted request not to reach the Agent", inputs)
	}
	if _, found, err := client.NewSessionJournal(kv).LoadSession("s-1"); err != nil || found {
		t.Fatalf("wrong session state was written: found=%v err=%v", found, err)
	}
	st, found, err := client.NewSessionJournal(kv).LoadSession("s-other")
	if err != nil || !found || len(st.Inputs) != 1 || st.Inputs[0].OperationID != "bound-1" {
		t.Fatalf("bound session state = %+v, found=%v, err=%v", st, found, err)
	}
}

// fillUnresolvedIndex creates 50 unknown creations, filling the bounded index.
func fillUnresolvedIndex(t *testing.T, srv *httptest.Server) {
	t.Helper()
	for i := 0; i < 50; i++ {
		status, body := call(t, srv, http.MethodPost, "/api/sessions", map[string]string{
			"operation_id": fmt.Sprintf("fill-%02d", i),
		})
		if status != http.StatusAccepted || body["state"] != "unknown" {
			t.Fatalf("fill %d = %d %+v", i, status, body)
		}
	}
}

// TestIndexFullKeepsSentUnknownState checks that a full index on an existing
// sent/unknown creation returns 500 with that state, not 507 not-sent.
func TestIndexFullKeepsSentUnknownState(t *testing.T) {
	kv := newTestKV()
	agent := &fakeAgent{
		create: func(op string) (int, string) {
			return http.StatusServiceUnavailable, `{"error":"indeterminate"}`
		},
		lookup: func(kind, id string) (int, string) {
			return http.StatusNotFound, `{"found":false,"gap":{"reason":"unknown","scope":"record"}}`
		},
	}
	agentSrv := agent.start(t)
	srv := newHost(t, kv, agentSrv.URL)
	fillUnresolvedIndex(t, srv)
	createsBefore, _, _ := agent.counts()

	journal := client.NewSessionJournal(kv)
	for _, state := range []client.State{client.StateSent, client.StateUnknown} {
		operationID := "legacy-" + string(state)
		if err := journal.SaveCreation(client.CreationRecord{OperationID: operationID, State: state}); err != nil {
			t.Fatalf("seed %s: %v", state, err)
		}
		status, body := call(t, srv, http.MethodPost, "/api/sessions", map[string]string{"operation_id": operationID})
		if status != http.StatusInternalServerError {
			t.Fatalf("%s create = %d %+v, want 500", state, status, body)
		}
		if body["state"] != string(state) {
			t.Fatalf("%s create state = %v, want %q", state, body["state"], state)
		}
	}
	createsAfter, _, _ := agent.counts()
	if createsAfter != createsBefore {
		t.Fatalf("Agent creates = %d -> %d; the refused operations must not reach it", createsBefore, createsAfter)
	}
}
