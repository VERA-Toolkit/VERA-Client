// SPDX-License-Identifier: Apache-2.0

package hostapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	client "github.com/VERA-Toolkit/VERA-Client"
	"github.com/VERA-Toolkit/VERA-Client/internal/store"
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

const (
	testAgentInstance = "agent-test-1"

	testAgentHealth = `{"status":"ok","instance_id":"` + testAgentInstance + `","schema_version":4,"contract_version":"agent-session-input-v1","model_calls":0,"tool_calls":0}`
)

// createReceiptJSON echoes the operation id the request carried, as the real
// Agent does. A fixed-test receipt would hide an identity mix-up.
func createReceiptJSON(op string) string {
	return `{"operation":{"version":"agent-session-input-v1","scope":"dev:local","kind":"session-create","id":"` + op + `"},` +
		`"acceptance":{"fact":"accepted","stored_in":"agent-postgres","schema_version":4,"accepted_at":"2026-01-01T00:00:00Z"},` +
		`"target":{"mode":"new"},"content":{"kind":"none"},` +
		`"session":{"session_id":"s-1","title":"Session 11111111","created_at":"2026-01-01T00:00:00Z"},` +
		`"processing":{"state":"accepted-not-executed"}}`
}

// inputReceiptJSON echoes the operation id the request carried.
func inputReceiptJSON(op string) string {
	return `{"operation":{"version":"agent-session-input-v1","scope":"dev:local","kind":"session-input","id":"` + op + `"},` +
		`"acceptance":{"fact":"accepted","stored_in":"agent-postgres","schema_version":4,"accepted_at":"2026-01-01T00:00:01Z"},` +
		`"target":{"mode":"existing","session_id":"s-1"},` +
		`"content":{"kind":"text","digest":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","length":5},` +
		`"session":{"session_id":"s-1","title":"Session 11111111","created_at":"2026-01-01T00:00:00Z"},` +
		`"processing":{"state":"accepted-not-executed"}}`
}

// createLookupFoundJSON is a found creation lookup whose receipt names the
// requested operation, as the contract requires.
func createLookupFoundJSON(op, sessionID string) string {
	return `{"outcome":"found","kind":"session-create","finding":{"receipt":{"operation":{"version":"agent-session-input-v1","scope":"dev:local","kind":"session-create","id":"` + op + `"},"session":{"session_id":"` + sessionID + `","title":"Session 11111111","created_at":"2026-01-01T00:00:00Z"}},"session":{"session_id":"` + sessionID + `","title":"Session 11111111","created_at":"2026-01-01T00:00:00Z"},"observed_at":"2026-01-01T00:00:04Z","coverage":["record"],"source":"agent-postgres"}}`
}

// recordedRequest is one request the fake Agent received.
type recordedRequest struct {
	method string
	path   string
	query  url.Values
	header http.Header
	body   []byte
}

// fakeAgent is a scripted Agent development host speaking the L1 wire. Each
// route is a function so one test can change an answer without rebuilding the
// server.
type fakeAgent struct {
	mu          sync.Mutex
	healths     int
	creates     int
	lists       int
	gets        int
	inputs      int
	inputLists  int
	firstInputs int
	renames     int
	lookups     int

	requests []recordedRequest

	healthStatus int
	healthBody   string

	create     func(op string) (int, string)
	list       func(limit, cursor string) (int, string)
	get        func(id string) (int, string)
	input      func(id, op, text string) (int, string)
	listInputs func(sessionID, limit string) (int, string)
	firstInput func(op, premise, text string) (int, string)
	rename     func(id string, body []byte) (int, string)
	lookup     func(kind, id string) (int, string)
}

func (f *fakeAgent) start(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.requests = append(f.requests, recordedRequest{
			method: r.Method,
			path:   r.URL.Path,
			query:  r.URL.Query(),
			header: r.Header.Clone(),
			body:   raw,
		})
		status, body := http.StatusInternalServerError, `{"outcome":"unknown","stage":"preflight"}`
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/health":
			f.healths++
			status, body = f.healthStatus, f.healthBody
			if status == 0 {
				status, body = http.StatusOK, testAgentHealth
			}
		case r.Method == http.MethodPost && r.URL.Path == "/sessions":
			f.creates++
			var req struct {
				OperationID string `json:"operation_id"`
			}
			_ = json.Unmarshal(raw, &req)
			if f.create != nil {
				status, body = f.create(req.OperationID)
			}
		case r.Method == http.MethodPost && r.URL.Path == client.HostRouteFirstInput:
			f.firstInputs++
			var req struct {
				OperationID  string `json:"operation_id"`
				PremiseBasis string `json:"premise_basis"`
				ContentText  string `json:"content_text"`
			}
			_ = json.Unmarshal(raw, &req)
			if f.firstInput != nil {
				status, body = f.firstInput(req.OperationID, req.PremiseBasis, req.ContentText)
			}
		case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/sessions/"):
			f.renames++
			if f.rename != nil {
				status, body = f.rename(strings.TrimPrefix(r.URL.Path, "/sessions/"), raw)
			}
		case r.Method == http.MethodGet && r.URL.Path == "/sessions":
			f.lists++
			if f.list != nil {
				status, body = f.list(r.URL.Query().Get("limit"), r.URL.Query().Get("cursor"))
			}
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/sessions/") && strings.HasSuffix(r.URL.Path, "/inputs"):
			f.inputLists++
			if f.listInputs != nil {
				status, body = f.listInputs(strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/sessions/"), "/inputs"), r.URL.Query().Get("limit"))
			}
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/sessions/"):
			f.gets++
			if f.get != nil {
				status, body = f.get(strings.TrimPrefix(r.URL.Path, "/sessions/"))
			}
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/inputs"):
			f.inputs++
			var req struct {
				OperationID string `json:"operation_id"`
				ContentText string `json:"content_text"`
			}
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
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (f *fakeAgent) counts() (healths, creates, inputs, lookups int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.healths, f.creates, f.inputs, f.lookups
}

// firstInputCount returns how many first-input requests reached the fake Agent.
func (f *fakeAgent) firstInputCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.firstInputs
}

// inputListCount returns how many input-content reads reached the fake Agent.
func (f *fakeAgent) inputListCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.inputLists
}

// renameCount returns how many session-title updates reached the fake Agent.
func (f *fakeAgent) renameCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.renames
}

// businessRequests returns the recorded non-health requests.
func (f *fakeAgent) businessRequests() []recordedRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]recordedRequest, 0, len(f.requests))
	for _, req := range f.requests {
		if req.path != "/health" {
			out = append(out, req)
		}
	}
	return out
}

func (f *fakeAgent) setHealth(status int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.healthStatus, f.healthBody = status, body
}

func (f *fakeAgent) setLookup(fn func(kind, id string) (int, string)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lookup = fn
}

func newHost(t *testing.T, kv store.KVStore, agentURL string) *httptest.Server {
	t.Helper()
	handler, err := NewHandler(Config{AgentBaseURL: agentURL, Store: kv})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv
}

// requestOpts controls the host/Origin negatives a test needs.
type requestOpts struct {
	// origin: nil means the same-origin value for a mutation; a pointer to an
	// empty string means "no Origin header".
	origin       *string
	extraOrigin  string
	secFetchSite string
	host         string
}

func doRequest(t *testing.T, srv *httptest.Server, method, path string, body any, opts requestOpts) (int, map[string]any) {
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
	if isMutation(method) {
		if opts.origin != nil {
			if *opts.origin != "" {
				req.Header.Set("Origin", *opts.origin)
			}
		} else {
			req.Header.Set("Origin", "http://"+srv.Listener.Addr().String())
		}
		if opts.extraOrigin != "" {
			req.Header.Add("Origin", opts.extraOrigin)
		}
	}
	if opts.secFetchSite != "" {
		req.Header.Set("Sec-Fetch-Site", opts.secFetchSite)
	}
	if opts.host != "" {
		req.Host = opts.host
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

func call(t *testing.T, srv *httptest.Server, method, path string, body any) (int, map[string]any) {
	t.Helper()
	return doRequest(t, srv, method, path, body, requestOpts{})
}

func lookupPath(kind, id string) string {
	return "/api/lookup?kind=" + url.QueryEscape(kind) + "&id=" + url.QueryEscape(id)
}

func refusedBody(t *testing.T, body map[string]any) (code, reason string) {
	t.Helper()
	refusal, _ := body["refusal"].(map[string]any)
	if refusal == nil {
		t.Fatalf("answer has no refusal branch: %+v", body)
	}
	code, _ = refusal["code"].(string)
	reason, _ = refusal["reason"].(string)
	return code, reason
}

// TestPageHealthAndHostCheck covers the page, the health route and the Host
// rule. A request whose Host is not the actual loopback address is refused
// before it can reach a handler.
func TestPageHealthAndHostCheck(t *testing.T) {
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
	if !strings.Contains(string(raw), "LOCAL DEVELOPMENT ONLY") || !strings.Contains(string(raw), `id="health-state"`) || !strings.Contains(string(raw), `id="send-form"`) {
		t.Fatalf("page does not carry the warning, health and send form")
	}
	if got := resp.Header.Get("X-VERA-Warning"); got != warning {
		t.Fatalf("warning header = %q", got)
	}
	if got := resp.Header.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("cache-control = %q", got)
	}

	status, body := call(t, srv, http.MethodGet, "/api/health", nil)
	if status != http.StatusOK || body["status"] != "ok" || body["development_only"] != true || body["contract_version"] != "agent-session-input-v1" {
		t.Fatalf("health = %d %+v", status, body)
	}
	if body["client_instance_id"] == "" || body["client_instance_id"] == nil {
		t.Fatalf("health has no client instance id: %+v", body)
	}
	agentBody, _ := body["agent"].(map[string]any)
	if agentBody == nil || agentBody["status"] != "ok" || agentBody["instance_id"] != testAgentInstance || agentBody["schema_version"] != float64(4) || agentBody["model_calls"] != float64(0) || agentBody["tool_calls"] != float64(0) {
		t.Fatalf("health agent = %+v", agentBody)
	}
	if body["agent_error"] != "" {
		t.Fatalf("healthy agent_error = %v", body["agent_error"])
	}

	if status, _ := call(t, srv, http.MethodGet, "/api/missing", nil); status != http.StatusNotFound {
		t.Fatalf("unknown API path = %d", status)
	}
	status, body = call(t, srv, http.MethodGet, "/api/sessions?limit=0", nil)
	if status != http.StatusBadRequest {
		t.Fatalf("limit 0 = %d %+v", status, body)
	}
	if code, _ := refusedBody(t, body); code != "invalid" {
		t.Fatalf("limit 0 refusal = %+v", body)
	}

	// The removed reconcile route is not a success path: it neither answers with
	// a found/created/reconciled branch nor reaches the Agent. Recovery is the
	// read-only /api/lookup?kind=session-create route instead.
	_, createsBefore, inputsBefore, lookupsBefore := agent.counts()
	status, body = call(t, srv, http.MethodPost, "/api/creations/create-1/reconcile", nil)
	if status == http.StatusOK {
		t.Fatalf("removed reconcile route answered 200: %+v", body)
	}
	switch body["outcome"] {
	case "found", "created", "accepted", "replayed":
		t.Fatalf("removed reconcile route answered a success branch: %+v", body)
	}
	_, createsAfter, inputsAfter, lookupsAfter := agent.counts()
	if createsAfter != createsBefore || inputsAfter != inputsBefore || lookupsAfter != lookupsBefore {
		t.Fatalf("removed reconcile route reached the Agent: before=%d/%d/%d after=%d/%d/%d",
			createsBefore, inputsBefore, lookupsBefore, createsAfter, inputsAfter, lookupsAfter)
	}

	// Host check: the actual listen address is the only allowed Host.
	status, body = doRequest(t, srv, http.MethodGet, "/api/health", nil, requestOpts{host: "evil.example"})
	if status != http.StatusBadRequest {
		t.Fatalf("foreign Host = %d %+v", status, body)
	}
	if code, reason := refusedBody(t, body); code != "invalid" || reason != "host_not_allowed" {
		t.Fatalf("foreign Host refusal = %+v", body)
	}

	// Every near-miss Host is refused: another port, the localhost name, IPv6
	// and a trailing dot are not the actual loopback authority.
	addr := srv.Listener.Addr().String()
	_, port, _ := net.SplitHostPort(addr)
	for name, host := range map[string]string{
		"other port":   "127.0.0.1:1",
		"localhost":    "localhost:" + port,
		"ipv6":         "[::1]:" + port,
		"trailing dot": addr + ".",
	} {
		t.Run("host "+name, func(t *testing.T) {
			status, body := doRequest(t, srv, http.MethodGet, "/api/health", nil, requestOpts{host: host})
			if status != http.StatusBadRequest {
				t.Fatalf("Host %q = %d %+v", host, status, body)
			}
			if code, reason := refusedBody(t, body); code != "invalid" || reason != "host_not_allowed" {
				t.Fatalf("Host %q refusal = %+v", host, body)
			}
		})
	}
}

// TestHealthDegradedWhenAgentUnreachable checks that an unreachable Agent does
// not stop the page or the health route, and that business requests fail closed.
func TestHealthDegradedWhenAgentUnreachable(t *testing.T) {
	agentSrv := httptest.NewServer(http.NotFoundHandler())
	agentURL := agentSrv.URL
	agentSrv.Close()

	handler, err := NewHandler(Config{AgentBaseURL: agentURL, Store: newTestKV()})
	if err != nil {
		t.Fatalf("NewHandler must not fail for an unreachable Agent: %v", err)
	}
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	status, body := call(t, srv, http.MethodGet, "/api/health", nil)
	if status != http.StatusOK || body["status"] != "degraded" || body["agent_error"] != "unreachable" {
		t.Fatalf("degraded health = %d %+v", status, body)
	}
	if _, ok := body["agent"]; ok {
		t.Fatalf("degraded health still carries an agent object: %+v", body)
	}
	if status, _ := call(t, srv, http.MethodGet, "/", nil); status != http.StatusOK {
		t.Fatalf("page with a dead Agent = %d", status)
	}

	// Creating a session is a local draft, so it works with a dead Agent and
	// sends nothing. Only the routes that read or forward need the Agent.
	status, body = call(t, srv, http.MethodPost, "/api/sessions", map[string]string{"operation_id": "draft-dead"})
	if status != http.StatusCreated || body["outcome"] != "created" {
		t.Fatalf("draft with a dead Agent = %d %+v", status, body)
	}
	if draft, _ := body["draft"].(map[string]any); draft["draft_id"] != "draft-dead" || draft["binding"] != "unbound" {
		t.Fatalf("dead-Agent draft = %+v", body)
	}
	// The list keeps the local draft visible and reports the Agent failure next
	// to it, instead of swallowing the draft in a bare 502.
	status, body = call(t, srv, http.MethodGet, "/api/sessions?limit=50", nil)
	if status != http.StatusOK || body["outcome"] != "listed" || body["agent_error"] != "agent_instance_not_pinned" {
		t.Fatalf("dead-Agent list = %d %+v", status, body)
	}
	sessions, _ := body["sessions"].([]any)
	if len(sessions) != 1 {
		t.Fatalf("dead-Agent list sessions = %+v", body)
	}
	entry, _ := sessions[0].(map[string]any)
	if entry["session_id"] != "draft-dead" || entry["draft"] != true {
		t.Fatalf("dead-Agent draft list entry = %+v", entry)
	}
}

// TestCreateListGetInputAndRefresh walks the draft flow: create a local draft
// with zero Agent requests, list it, send the first input that forms the Agent
// session, then rebuild the handler over the same store, which is what a
// browser refresh does.
func TestCreateListGetInputAndRefresh(t *testing.T) {
	kv := newTestKV()
	formed := false
	agent := &fakeAgent{
		firstInput: func(op, premise, text string) (int, string) {
			if op != "input-1" || text != "hello" {
				return http.StatusBadRequest, `{"outcome":"refused","refusal":{"code":"invalid","reason":"invalid_content"}}`
			}
			formed = true
			return http.StatusOK, `{"outcome":"accepted","receipt":` + firstInputReceiptJSON(op, "s-1") + `}`
		},
		list: func(limit, cursor string) (int, string) {
			if limit != "50" || cursor != "" {
				return http.StatusBadRequest, `{"outcome":"refused","refusal":{"code":"invalid","reason":"invalid_limit"}}`
			}
			if !formed {
				// The Agent has no session before the first input.
				return http.StatusOK, `{"outcome":"listed","sessions":[],"has_more":false}`
			}
			return http.StatusOK, `{"outcome":"listed","sessions":[{"session_id":"s-1","title":"Session 99999999","created_at":"2026-01-01T00:00:00Z"}],"has_more":false}`
		},
		get: func(id string) (int, string) {
			if id != "s-1" {
				return http.StatusOK, `{"outcome":"gap","gap":{"reason":"unknown","scope":"record"}}`
			}
			return http.StatusOK, `{"outcome":"found","session":{"session_id":"s-1","title":"Session 99999999","created_at":"2026-01-01T00:00:00Z"}}`
		},
		lookup: func(kind, id string) (int, string) {
			if kind == "session-input" && id == "input-1" {
				return http.StatusOK, `{"outcome":"found","kind":"session-input","finding":{"receipt":` + firstInputReceiptJSON(id, "s-1") + `,"observed_at":"2026-01-01T00:00:02Z","coverage":["record","content"],"source":"agent-postgres"}}`
			}
			return http.StatusOK, `{"outcome":"gap","kind":"` + kind + `","gap":{"reason":"unknown","scope":"record","observed_at":"2026-01-01T00:00:02Z","source":"agent-postgres"}}`
		},
	}
	agentSrv := agent.start(t)
	srv := newHost(t, kv, agentSrv.URL)

	// Creating a session is a local draft: the Agent sees no business request.
	status, body := call(t, srv, http.MethodPost, "/api/sessions", map[string]string{"operation_id": "draft-1", "title": "Idea"})
	if status != http.StatusCreated || body["outcome"] != "created" {
		t.Fatalf("create draft = %d %+v", status, body)
	}
	draft, _ := body["draft"].(map[string]any)
	if draft["draft_id"] != "draft-1" || draft["title"] != "Idea" || draft["binding"] != "unbound" {
		t.Fatalf("draft view = %+v", draft)
	}
	if reqs := agent.businessRequests(); len(reqs) != 0 {
		t.Fatalf("draft create reached the Agent: %+v", reqs)
	}

	status, body = call(t, srv, http.MethodPost, "/api/sessions", map[string]string{"operation_id": "draft-1"})
	if status != http.StatusOK || body["outcome"] != "replayed" {
		t.Fatalf("replay = %d %+v", status, body)
	}
	if reqs := agent.businessRequests(); len(reqs) != 0 {
		t.Fatalf("draft replay reached the Agent: %+v", reqs)
	}

	// The list shows the unbound draft as a new session.
	status, body = call(t, srv, http.MethodGet, "/api/sessions?limit=50", nil)
	sessions, _ := body["sessions"].([]any)
	if status != http.StatusOK || body["outcome"] != "listed" || len(sessions) != 1 {
		t.Fatalf("list with draft = %d %+v", status, body)
	}
	entry, _ := sessions[0].(map[string]any)
	if entry["session_id"] != "draft-1" || entry["draft"] != true || entry["title"] != "Idea" {
		t.Fatalf("draft list entry = %+v", entry)
	}

	// The first input forms the Agent session and binds the draft.
	status, body = call(t, srv, http.MethodPost, "/api/sessions/draft-1/inputs", map[string]string{"operation_id": "input-1", "content_text": "hello"})
	if status != http.StatusOK || body["outcome"] != "accepted" || body["receipt"] == nil {
		t.Fatalf("first input = %d %+v", status, body)
	}
	receipt, _ := body["receipt"].(map[string]any)
	session, _ := receipt["session"].(map[string]any)
	if session == nil || session["session_id"] != "s-1" {
		t.Fatalf("first-input receipt = %+v", receipt)
	}
	// The response and the durable local bytes never carry the content text.
	if strings.Contains(fmt.Sprint(body), "hello") {
		t.Fatalf("input response carries the content text: %+v", body)
	}
	kv.mu.Lock()
	foundText := ""
	for key, raw := range kv.m {
		if bytes.Contains(raw, []byte("hello")) {
			foundText = key
			break
		}
	}
	kv.mu.Unlock()
	if foundText != "" {
		t.Fatalf("local store key %q carries the content text", foundText)
	}

	// The list identity switched to the Agent session.
	status, body = call(t, srv, http.MethodGet, "/api/sessions?limit=50", nil)
	sessions, _ = body["sessions"].([]any)
	if status != http.StatusOK || len(sessions) != 1 {
		t.Fatalf("list after binding = %d %+v", status, body)
	}
	entry, _ = sessions[0].(map[string]any)
	if entry["session_id"] != "s-1" || entry["draft"] != nil || entry["title"] != "Session 99999999" {
		t.Fatalf("bound list entry = %+v", entry)
	}

	// Selecting the original draft id now names the Agent session.
	status, body = call(t, srv, http.MethodGet, "/api/sessions/draft-1", nil)
	if status != http.StatusOK || body["outcome"] != "found" {
		t.Fatalf("get bound draft = %d %+v", status, body)
	}
	session, _ = body["session"].(map[string]any)
	if session["session_id"] != "s-1" {
		t.Fatalf("bound draft resolves to %+v", session)
	}

	status, body = call(t, srv, http.MethodGet, "/api/sessions/s-1", nil)
	if status != http.StatusOK || body["outcome"] != "found" {
		t.Fatalf("get = %d %+v", status, body)
	}
	local, _ := body["local"].(map[string]any)
	inputs, _ := local["inputs"].([]any)
	if len(inputs) != 1 {
		t.Fatalf("get local inputs = %+v", local)
	}
	only, _ := inputs[0].(map[string]any)
	if only["operation_id"] != "input-1" || only["state"] != "accepted" {
		t.Fatalf("input view = %+v", only)
	}
	if _, ok := only["last_error"]; ok {
		t.Fatalf("local input view carries last_error: %+v", only)
	}
	if _, ok := only["updated_at"]; ok {
		t.Fatalf("local input view carries updated_at: %+v", only)
	}

	status, body = call(t, srv, http.MethodGet, "/api/sessions/unknown-id", nil)
	if status != http.StatusOK || body["outcome"] != "gap" {
		t.Fatalf("gap get = %d %+v", status, body)
	}
	gap, _ := body["gap"].(map[string]any)
	if gap["reason"] != "unknown" || gap["scope"] != "record" {
		t.Fatalf("gap = %+v", gap)
	}

	// Refresh: a new handler over the same store must recover the binding and
	// the input index.
	refreshed := newHost(t, kv, agentSrv.URL)
	status, body = call(t, refreshed, http.MethodGet, "/api/sessions/s-1", nil)
	local, _ = body["local"].(map[string]any)
	inputs, _ = local["inputs"].([]any)
	if status != http.StatusOK || len(inputs) != 1 {
		t.Fatalf("refreshed get = %d %+v", status, body)
	}
	status, body = call(t, refreshed, http.MethodGet, "/api/sessions/draft-1", nil)
	session, _ = body["session"].(map[string]any)
	if status != http.StatusOK || session["session_id"] != "s-1" {
		t.Fatalf("refreshed draft binding = %d %+v", status, body)
	}

	status, body = call(t, refreshed, http.MethodGet, lookupPath("session-input", "input-1"), nil)
	finding, _ := body["finding"].(map[string]any)
	if status != http.StatusOK || body["outcome"] != "found" || finding["receipt"] == nil || finding["source"] != "agent-postgres" {
		t.Fatalf("input lookup = %d %+v", status, body)
	}

	// Every forwarded business request carries the fixed Agent instance id.
	for _, req := range agent.businessRequests() {
		if got := req.header.Get("X-VERA-Agent-Instance"); got != testAgentInstance {
			t.Fatalf("%s %s carried instance %q, want %q", req.method, req.path, got, testAgentInstance)
		}
	}
}

// TestFirstInputReceiptIdentityMismatchIsUnknown checks that a first-input
// receipt naming another operation never binds the draft.
func TestFirstInputReceiptIdentityMismatchIsUnknown(t *testing.T) {
	kv := newTestKV()
	agent := &fakeAgent{
		firstInput: func(op, premise, text string) (int, string) {
			return http.StatusOK, `{"outcome":"accepted","receipt":` + firstInputReceiptJSON("some-other-op", "s-1") + `}`
		},
		lookup: func(kind, id string) (int, string) {
			return http.StatusOK, `{"outcome":"gap","kind":"session-input","gap":{"reason":"unknown","scope":"record"}}`
		},
	}
	agentSrv := agent.start(t)
	srv := newHost(t, kv, agentSrv.URL)

	if status, body := call(t, srv, http.MethodPost, "/api/sessions", map[string]string{"operation_id": "draft-1"}); status != http.StatusCreated {
		t.Fatalf("create draft = %d %+v", status, body)
	}
	status, body := call(t, srv, http.MethodPost, "/api/sessions/draft-1/inputs", map[string]string{"operation_id": "input-1", "content_text": "hello"})
	if status != http.StatusAccepted || body["outcome"] != "unknown" {
		t.Fatalf("mismatched first-input receipt = %d %+v, want 202 unknown", status, body)
	}
	if got := agent.firstInputCount(); got != 1 {
		t.Fatalf("first-input requests = %d, want 1", got)
	}
	status, body = call(t, srv, http.MethodGet, "/api/sessions/draft-1", nil)
	session, _ := body["session"].(map[string]any)
	if status != http.StatusOK || session["draft"] != true || session["binding"] != "unbound" {
		t.Fatalf("mismatched receipt bound the draft: %d %+v", status, body)
	}
}

// TestInputUnknownReconcilesWithoutResend checks that an unclear input answer
// is looked up and that the durable index shows the honest unknown state.
func TestInputUnknownReconcilesWithoutResend(t *testing.T) {
	kv := newTestKV()
	agent := &fakeAgent{
		input: func(id, op, text string) (int, string) {
			return http.StatusServiceUnavailable, `{"outcome":"unknown","stage":"commit"}`
		},
		lookup: func(kind, id string) (int, string) {
			return http.StatusOK, `{"outcome":"gap","kind":"session-input","gap":{"reason":"unknown","scope":"record"}}`
		},
	}
	agentSrv := agent.start(t)
	srv := newHost(t, kv, agentSrv.URL)

	status, body := call(t, srv, http.MethodPost, "/api/sessions/s-1/inputs", map[string]string{"operation_id": "input-1", "content_text": "hello"})
	if status != http.StatusAccepted || body["outcome"] != "unknown" {
		t.Fatalf("input = %d %+v", status, body)
	}
	status, body = call(t, srv, http.MethodPost, "/api/sessions/s-1/inputs", map[string]string{"operation_id": "input-1", "content_text": "hello"})
	if status != http.StatusAccepted || body["outcome"] != "unknown" {
		t.Fatalf("retry = %d %+v", status, body)
	}
	_, _, inputs, lookups := agent.counts()
	if inputs != 1 || lookups != 2 {
		t.Fatalf("requests = input %d lookup %d; a retry must not resubmit", inputs, lookups)
	}

	st, found, err := client.NewSessionJournal(kv).LoadSession("s-1")
	if err != nil || !found || len(st.Inputs) != 1 || st.Inputs[0].State != client.StateUnknown {
		t.Fatalf("local index = %+v, %v, %v", st, found, err)
	}
}

// TestInputStorageUnknownIs503 checks the contract's 503 branch: a storage
// failure before the Agent wrote anything is not a commit unknown.
func TestInputStorageUnknownIs503(t *testing.T) {
	agent := &fakeAgent{
		input: func(id, op, text string) (int, string) {
			return http.StatusServiceUnavailable, `{"outcome":"unknown","stage":"storage"}`
		},
		lookup: func(kind, id string) (int, string) {
			return http.StatusOK, `{"outcome":"gap","kind":"session-input","gap":{"reason":"unknown","scope":"record"}}`
		},
	}
	agentSrv := agent.start(t)
	srv := newHost(t, newTestKV(), agentSrv.URL)

	status, body := call(t, srv, http.MethodPost, "/api/sessions/s-1/inputs", map[string]string{"operation_id": "input-1", "content_text": "hello"})
	if status != http.StatusServiceUnavailable || body["outcome"] != "unknown" || body["stage"] != "storage" {
		t.Fatalf("storage input = %d %+v", status, body)
	}
}

// TestInputConflictIs409 checks both the local binding guard and the Agent's
// 409: neither may be folded into a replay of the old acceptance.
func TestInputConflictIs409(t *testing.T) {
	t.Run("local binding", func(t *testing.T) {
		kv := newTestKV()
		agent := &fakeAgent{
			input: func(id, op, text string) (int, string) {
				return http.StatusOK, `{"outcome":"accepted","receipt":` + inputReceiptJSON(op) + `}`
			},
		}
		agentSrv := agent.start(t)
		srv := newHost(t, kv, agentSrv.URL)

		status, body := call(t, srv, http.MethodPost, "/api/sessions/s-1/inputs", map[string]string{"operation_id": "input-1", "content_text": "first"})
		if status != http.StatusOK || body["outcome"] != "accepted" {
			t.Fatalf("first input = %d %+v", status, body)
		}

		status, body = call(t, srv, http.MethodPost, "/api/sessions/s-1/inputs", map[string]string{"operation_id": "input-1", "content_text": "changed"})
		if status != http.StatusConflict || body["outcome"] != "refused" {
			t.Fatalf("changed input = %d %+v", status, body)
		}
		code, reason := refusedBody(t, body)
		if code != "conflict" || reason != "content_mismatch" {
			t.Fatalf("changed input refusal = %+v", body)
		}
		if _, ok := body["receipt"]; ok {
			t.Fatalf("conflict carried a receipt: %+v", body)
		}
		if _, _, inputs, _ := agent.counts(); inputs != 1 {
			t.Fatalf("conflict reached the Agent: %d inputs", inputs)
		}
	})

	t.Run("another session", func(t *testing.T) {
		agent := &fakeAgent{
			input: func(id, op, text string) (int, string) {
				return http.StatusOK, `{"outcome":"accepted","receipt":` + inputReceiptJSON(op) + `}`
			},
		}
		agentSrv := agent.start(t)
		srv := newHost(t, newTestKV(), agentSrv.URL)

		if status, body := call(t, srv, http.MethodPost, "/api/sessions/s-other/inputs", map[string]string{"operation_id": "input-1", "content_text": "first"}); status != http.StatusOK {
			t.Fatalf("first input = %d %+v", status, body)
		}
		status, body := call(t, srv, http.MethodPost, "/api/sessions/s-1/inputs", map[string]string{"operation_id": "input-1", "content_text": "first"})
		if status != http.StatusConflict {
			t.Fatalf("cross-session input = %d %+v", status, body)
		}
		code, reason := refusedBody(t, body)
		if code != "conflict" || reason != "target_mismatch" {
			t.Fatalf("cross-session refusal = %+v", body)
		}
		if _, _, inputs, _ := agent.counts(); inputs != 1 {
			t.Fatalf("cross-session conflict reached the Agent: %d inputs", inputs)
		}
	})

	t.Run("agent conflict passthrough", func(t *testing.T) {
		agent := &fakeAgent{
			input: func(id, op, text string) (int, string) {
				return http.StatusConflict, `{"outcome":"refused","refusal":{"code":"conflict","reason":"premise_mismatch"}}`
			},
		}
		agentSrv := agent.start(t)
		srv := newHost(t, newTestKV(), agentSrv.URL)

		status, body := call(t, srv, http.MethodPost, "/api/sessions/s-1/inputs", map[string]string{"operation_id": "input-1", "content_text": "hello"})
		if status != http.StatusConflict || body["outcome"] != "refused" {
			t.Fatalf("agent conflict = %d %+v", status, body)
		}
		code, reason := refusedBody(t, body)
		if code != "conflict" || reason != "premise_mismatch" {
			t.Fatalf("agent conflict refusal = %+v", body)
		}
		if _, ok := body["receipt"]; ok {
			t.Fatalf("agent conflict carried a receipt: %+v", body)
		}
	})
}

// TestInputNotSentReturns500AndSendsNothing checks the only branch that proves
// zero requests.
func TestInputNotSentReturns500AndSendsNothing(t *testing.T) {
	agent := &fakeAgent{
		input: func(id, op, text string) (int, string) {
			return http.StatusOK, `{"outcome":"accepted","receipt":` + inputReceiptJSON(op) + `}`
		},
	}
	agentSrv := agent.start(t)
	srv := newHost(t, &failSecondAssocPutKV{testKV: newTestKV()}, agentSrv.URL)

	status, body := call(t, srv, http.MethodPost, "/api/sessions/s-1/inputs", map[string]string{
		"operation_id": "not-sent-1",
		"content_text": "hello",
	})
	if status != http.StatusInternalServerError || body["outcome"] != "not-sent" || body["reason"] != "association_not_durable" {
		t.Fatalf("input = %d %+v, want 500 not-sent", status, body)
	}
	if _, _, inputs, _ := agent.counts(); inputs != 0 {
		t.Fatalf("inputs = %d, want zero requests", inputs)
	}
}

// TestOriginChecks covers the missing, foreign and cross-site mutation cases,
// and keeps a read request Origin-free.
func TestOriginChecks(t *testing.T) {
	agent := &fakeAgent{
		create: func(op string) (int, string) {
			return http.StatusCreated, `{"outcome":"created","receipt":` + createReceiptJSON(op) + `}`
		},
	}
	agentSrv := agent.start(t)
	srv := newHost(t, newTestKV(), agentSrv.URL)

	empty := ""
	addr := srv.Listener.Addr().String()
	same := "http://" + addr
	_, port, _ := net.SplitHostPort(addr)
	cases := map[string]struct {
		opts   requestOpts
		status int
		reason string
	}{
		"missing origin":       {requestOpts{origin: &empty}, http.StatusForbidden, "origin_not_allowed"},
		"null origin":          {requestOpts{origin: stringPtr("null")}, http.StatusForbidden, "origin_not_allowed"},
		"foreign origin":       {requestOpts{origin: stringPtr("http://evil.example")}, http.StatusForbidden, "origin_not_allowed"},
		"https origin":         {requestOpts{origin: stringPtr("https://" + addr)}, http.StatusForbidden, "origin_not_allowed"},
		"trailing slash":       {requestOpts{origin: stringPtr(same + "/")}, http.StatusForbidden, "origin_not_allowed"},
		"same host other port": {requestOpts{origin: stringPtr("http://127.0.0.1:1")}, http.StatusForbidden, "origin_not_allowed"},
		"localhost origin":     {requestOpts{origin: stringPtr("http://localhost:" + port)}, http.StatusForbidden, "origin_not_allowed"},
		"ipv6 origin":          {requestOpts{origin: stringPtr("http://[::1]:" + port)}, http.StatusForbidden, "origin_not_allowed"},
		"duplicate origin":     {requestOpts{extraOrigin: same}, http.StatusForbidden, "origin_not_allowed"},
		"cross-site fetch":     {requestOpts{secFetchSite: "cross-site"}, http.StatusForbidden, "origin_not_allowed"},
		"same-site fetch":      {requestOpts{secFetchSite: "same-site"}, http.StatusForbidden, "origin_not_allowed"},
		"same-origin accepted": {requestOpts{secFetchSite: "same-origin"}, http.StatusCreated, ""},
		"user-initiated none":  {requestOpts{secFetchSite: "none"}, http.StatusCreated, ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			status, body := doRequest(t, srv, http.MethodPost, "/api/sessions", map[string]string{"operation_id": "create-" + strings.ReplaceAll(name, " ", "-")}, tc.opts)
			if status != tc.status {
				t.Fatalf("status = %d %+v, want %d", status, body, tc.status)
			}
			if tc.reason != "" {
				code, reason := refusedBody(t, body)
				if code != "denied" || reason != tc.reason {
					t.Fatalf("refusal = %+v", body)
				}
			}
		})
	}

	// A read is not origin-gated; it still has the Host rule.
	if status, _ := call(t, srv, http.MethodGet, "/api/health", nil); status != http.StatusOK {
		t.Fatalf("read health without Origin = %d", status)
	}
}

func stringPtr(s string) *string { return &s }

// TestConfiguredListenAddrFixesHost exercises the production branch: the
// allowed Host comes from Config.ListenAddr, not from the request context.
func TestConfiguredListenAddrFixesHost(t *testing.T) {
	agent := &fakeAgent{}
	agentSrv := agent.start(t)

	srv := httptest.NewUnstartedServer(nil)
	handler, err := NewHandler(Config{
		AgentBaseURL: agentSrv.URL,
		Store:        newTestKV(),
		ListenAddr:   srv.Listener.Addr().String(),
	})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	srv.Config.Handler = handler
	srv.Start()
	t.Cleanup(srv.Close)

	if status, body := call(t, srv, http.MethodGet, "/api/health", nil); status != http.StatusOK {
		t.Fatalf("health with the configured Host = %d %+v", status, body)
	}
	status, body := doRequest(t, srv, http.MethodGet, "/api/health", nil, requestOpts{host: "127.0.0.1:1"})
	if status != http.StatusBadRequest {
		t.Fatalf("other Host with a configured listen address = %d %+v", status, body)
	}
	if code, reason := refusedBody(t, body); code != "invalid" || reason != "host_not_allowed" {
		t.Fatalf("configured-Host refusal = %+v", body)
	}
}

// TestNewHandlerRejectsNonLoopbackListenAddr keeps a directly constructed
// handler from accepting a wildcard or named host.
func TestNewHandlerRejectsNonLoopbackListenAddr(t *testing.T) {
	for _, addr := range []string{"0.0.0.0:8787", "localhost:8787", "[::1]:8787", ":8787", "127.0.0.1"} {
		if _, err := NewHandler(Config{AgentBaseURL: "http://127.0.0.1:1", Store: newTestKV(), ListenAddr: addr}); err == nil {
			t.Fatalf("NewHandler accepted ListenAddr %q", addr)
		}
	}
}

// TestGetRefusalKeepsAgentStatus checks that a get refusal reuses the closed
// code's status class instead of forcing every refusal to 403.
func TestGetRefusalKeepsAgentStatus(t *testing.T) {
	agent := &fakeAgent{
		get: func(id string) (int, string) {
			return http.StatusBadRequest, `{"outcome":"refused","refusal":{"code":"invalid","reason":"invalid_session_id"}}`
		},
	}
	agentSrv := agent.start(t)
	srv := newHost(t, newTestKV(), agentSrv.URL)

	status, body := call(t, srv, http.MethodGet, "/api/sessions/not-a-uuid", nil)
	if status != http.StatusBadRequest {
		t.Fatalf("invalid get = %d %+v, want 400", status, body)
	}
	if code, reason := refusedBody(t, body); code != "invalid" || reason != "invalid_session_id" {
		t.Fatalf("invalid get refusal = %+v", body)
	}

	agent.mu.Lock()
	agent.get = func(id string) (int, string) {
		return http.StatusForbidden, `{"outcome":"refused","refusal":{"code":"denied","reason":"access_expired"}}`
	}
	agent.mu.Unlock()
	status, body = call(t, srv, http.MethodGet, "/api/sessions/not-a-uuid", nil)
	if status != http.StatusForbidden {
		t.Fatalf("denied get = %d %+v, want 403", status, body)
	}
	if code, reason := refusedBody(t, body); code != "denied" || reason != "access_expired" {
		t.Fatalf("denied get refusal = %+v", body)
	}
}

// TestPostRejectsSelfAssertedQuery checks the trusted-source rule on the two
// mutation routes as well as on the reads.
func TestPostRejectsSelfAssertedQuery(t *testing.T) {
	agent := &fakeAgent{}
	agentSrv := agent.start(t)
	srv := newHost(t, newTestKV(), agentSrv.URL)

	for name, path := range map[string]string{
		"create scope": "/api/sessions?scope=other",
		"input role":   "/api/sessions/s-1/inputs?role=admin",
	} {
		t.Run(name, func(t *testing.T) {
			method := http.MethodPost
			body := map[string]string{"operation_id": "op-1", "content_text": "hello"}
			if strings.HasPrefix(path, "/api/sessions?") {
				body = map[string]string{"operation_id": "op-1"}
			}
			status, answer := call(t, srv, method, path, body)
			if status != http.StatusBadRequest {
				t.Fatalf("%s = %d %+v, want 400", path, status, answer)
			}
			if code, reason := refusedBody(t, answer); code != "invalid" || reason != "unknown_field" {
				t.Fatalf("%s refusal = %+v", path, answer)
			}
		})
	}
	if _, creates, inputs, _ := agent.counts(); creates != 0 || inputs != 0 {
		t.Fatalf("self-asserted query reached the Agent: creates=%d inputs=%d", creates, inputs)
	}
}

// TestAgentInstanceMismatchIs502 checks that the pinned instance id is sent and
// that the Agent's instance refusal becomes the L2 fail-closed 502.
func TestAgentInstanceMismatchIs502(t *testing.T) {
	agent := &fakeAgent{
		create: func(op string) (int, string) {
			return http.StatusCreated, `{"outcome":"created","receipt":` + createReceiptJSON(op) + `}`
		},
		input: func(id, op, text string) (int, string) {
			return http.StatusForbidden, `{"outcome":"refused","refusal":{"code":"denied","reason":"instance_mismatch"}}`
		},
		lookup: func(kind, id string) (int, string) {
			return http.StatusForbidden, `{"outcome":"refused","refusal":{"code":"denied","reason":"instance_mismatch"}}`
		},
	}
	agentSrv := agent.start(t)
	srv := newHost(t, newTestKV(), agentSrv.URL)

	if status, body := call(t, srv, http.MethodPost, "/api/sessions", map[string]string{"operation_id": "create-1"}); status != http.StatusCreated {
		t.Fatalf("create = %d %+v", status, body)
	}

	for _, path := range []string{"/api/sessions/s-1/inputs", lookupPath("session-input", "input-1")} {
		method := http.MethodPost
		var payload any = map[string]string{"operation_id": "input-1", "content_text": "hello"}
		if strings.HasPrefix(path, "/api/lookup") {
			method, payload = http.MethodGet, nil
		}
		status, body := call(t, srv, method, path, payload)
		if status != http.StatusBadGateway {
			t.Fatalf("%s = %d %+v, want 502", path, status, body)
		}
		code, reason := refusedBody(t, body)
		if code != "unavailable" || reason != "agent_instance_changed" {
			t.Fatalf("%s refusal = %+v", path, body)
		}
	}
}

// TestLookupBranches covers found, gap, refused, unsupported kind and the
// Agent-unreachable unknown shape.
func TestLookupBranches(t *testing.T) {
	agent := &fakeAgent{
		lookup: func(kind, id string) (int, string) {
			switch {
			case kind == "session-input" && id == "input-1":
				return http.StatusOK, `{"outcome":"found","kind":"session-input","finding":{"receipt":` + inputReceiptJSON(id) + `,"observed_at":"2026-01-01T00:00:02Z","coverage":["record","content"],"source":"agent-postgres"}}`
			case kind == "session-input" && id == "refused-1":
				return http.StatusForbidden, `{"outcome":"refused","refusal":{"code":"denied","reason":"access_expired"}}`
			default:
				return http.StatusOK, `{"outcome":"gap","kind":"session-input","gap":{"reason":"unknown","scope":"record","observed_at":"2026-01-01T00:00:03Z","source":"agent-postgres"}}`
			}
		},
	}
	agentSrv := agent.start(t)
	srv := newHost(t, newTestKV(), agentSrv.URL)

	status, body := call(t, srv, http.MethodGet, lookupPath("session-input", "input-1"), nil)
	if status != http.StatusOK || body["outcome"] != "found" || body["kind"] != "session-input" {
		t.Fatalf("lookup found = %d %+v", status, body)
	}
	finding, _ := body["finding"].(map[string]any)
	if finding["source"] != "agent-postgres" || finding["observed_at"] == "" || finding["coverage"] == nil || finding["receipt"] == nil {
		t.Fatalf("finding = %+v", finding)
	}

	status, body = call(t, srv, http.MethodGet, lookupPath("session-input", "missing-1"), nil)
	if status != http.StatusOK || body["outcome"] != "gap" {
		t.Fatalf("lookup gap = %d %+v", status, body)
	}
	gap, _ := body["gap"].(map[string]any)
	if gap["reason"] != "unknown" || gap["scope"] != "record" || gap["observed_at"] == "" || gap["source"] != "agent-postgres" {
		t.Fatalf("gap = %+v", gap)
	}

	status, body = call(t, srv, http.MethodGet, lookupPath("session-input", "refused-1"), nil)
	if status != http.StatusForbidden {
		t.Fatalf("lookup refused = %d %+v", status, body)
	}
	if code, reason := refusedBody(t, body); code != "denied" || reason != "access_expired" {
		t.Fatalf("lookup refusal = %+v", body)
	}

	status, body = call(t, srv, http.MethodGet, lookupPath("bogus-kind", "input-1"), nil)
	if status != http.StatusUnprocessableEntity {
		t.Fatalf("unsupported kind = %d %+v", status, body)
	}
	if code, _ := refusedBody(t, body); code != "unsupported" {
		t.Fatalf("unsupported kind refusal = %+v", body)
	}

	status, body = call(t, srv, http.MethodGet, "/api/lookup?id=x", nil)
	if status != http.StatusBadRequest {
		t.Fatalf("missing kind = %d %+v", status, body)
	}
	status, body = call(t, srv, http.MethodGet, "/api/lookup?kind=session-input&id=x&scope=other", nil)
	if status != http.StatusBadRequest {
		t.Fatalf("self-asserted scope = %d %+v", status, body)
	}
}

// TestLookupUnknownWhenAgentUnreachable checks the 502 unknown branch of a
// lookup when no Agent answer is available.
func TestLookupUnknownWhenAgentUnreachable(t *testing.T) {
	agentSrv := httptest.NewServer(http.NotFoundHandler())
	agentURL := agentSrv.URL
	agentSrv.Close()

	handler, err := NewHandler(Config{AgentBaseURL: agentURL, Store: newTestKV()})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	// No instance id was fixed, so the fail-closed 502 is not the lookup
	// unknown branch; the contract's lookup unknown needs a reachable Agent
	// that cannot answer. Use a reachable Agent whose lookup returns 503.
	agent := &fakeAgent{
		lookup: func(kind, id string) (int, string) {
			return http.StatusServiceUnavailable, `{"outcome":"unknown","stage":"storage"}`
		},
	}
	agentSrv2 := agent.start(t)
	srv2 := newHost(t, newTestKV(), agentSrv2.URL)

	status, body := call(t, srv2, http.MethodGet, lookupPath("session-input", "input-1"), nil)
	if status != http.StatusServiceUnavailable || body["outcome"] != "unknown" || body["kind"] != "session-input" {
		t.Fatalf("lookup storage unknown = %d %+v", status, body)
	}
	if body["stage"] != "storage" || body["observed_at"] == "" {
		t.Fatalf("lookup unknown branch = %+v", body)
	}
	if _, nested := body["unknown"]; nested {
		t.Fatalf("lookup unknown carries a nested unknown object: %+v", body)
	}

	// A 502 answer is the 502 agent-unreachable branch, still flattened.
	agent.setLookup(func(kind, id string) (int, string) {
		return http.StatusBadGateway, `{"outcome":"unknown","stage":"agent-unreachable"}`
	})
	status, body = call(t, srv2, http.MethodGet, lookupPath("session-input", "input-1"), nil)
	if status != http.StatusBadGateway || body["outcome"] != "unknown" || body["stage"] != "agent-unreachable" {
		t.Fatalf("lookup unreachable unknown = %d %+v", status, body)
	}

	// A dead Agent before the handshake fails closed before the lookup.
	status, body = call(t, srv, http.MethodGet, lookupPath("session-input", "input-1"), nil)
	if status != http.StatusBadGateway {
		t.Fatalf("dead-Agent lookup = %d %+v", status, body)
	}
	if code, reason := refusedBody(t, body); code != "unavailable" || reason != "agent_instance_not_pinned" {
		t.Fatalf("dead-Agent lookup refusal = %+v", body)
	}
}

// TestListAgentRefusalKeepsStatus maps an Agent domain refusal on the list
// route through the closed refusal statuses instead of washing it into 502.
func TestListAgentRefusalKeepsStatus(t *testing.T) {
	cases := map[string]struct {
		code   string
		reason string
		status int
	}{
		"denied":      {"denied", "access_expired", http.StatusForbidden},
		"invalid":     {"invalid", "invalid_limit", http.StatusBadRequest},
		"unsupported": {"unsupported", "unsupported_version", http.StatusUnprocessableEntity},
		"conflict":    {"conflict", "target_mismatch", http.StatusConflict},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			agent := &fakeAgent{
				list: func(limit, cursor string) (int, string) {
					return tc.status, `{"outcome":"refused","refusal":{"code":"` + tc.code + `","reason":"` + tc.reason + `"}}`
				},
			}
			agentSrv := agent.start(t)
			srv := newHost(t, newTestKV(), agentSrv.URL)

			status, body := call(t, srv, http.MethodGet, "/api/sessions?limit=50", nil)
			if status != tc.status {
				t.Fatalf("list %s = %d %+v, want %d", name, status, body, tc.status)
			}
			if code, reason := refusedBody(t, body); code != tc.code || reason != tc.reason {
				t.Fatalf("list %s refusal = %+v", name, body)
			}
		})
	}
}

// TestTransportFailureIsUnknownAcrossRoutes closes the Agent after the startup
// handshake, so every forwarded call is a transport failure. The forwarded
// routes must answer unknown/agent-unreachable, never refused/unavailable, and
// creating a local draft must still work because it never forwards.
func TestTransportFailureIsUnknownAcrossRoutes(t *testing.T) {
	agent := &fakeAgent{}
	agentSrv := agent.start(t)
	srv := newHost(t, newTestKV(), agentSrv.URL)
	agentSrv.Close()

	status, body := call(t, srv, http.MethodPost, "/api/sessions", map[string]string{"operation_id": "draft-1"})
	if status != http.StatusCreated || body["outcome"] != "created" {
		t.Fatalf("create with a dead Agent = %d %+v, want 201 created", status, body)
	}
	// The local draft is still listable; the Agent failure is reported next to it.
	status, body = call(t, srv, http.MethodGet, "/api/sessions?limit=50", nil)
	if status != http.StatusOK || body["outcome"] != "listed" || body["agent_error"] != "agent-unreachable" {
		t.Fatalf("list with a dead Agent = %d %+v", status, body)
	}
	if sessions, _ := body["sessions"].([]any); len(sessions) != 1 {
		t.Fatalf("list with a dead Agent hid the local draft: %+v", body)
	}

	cases := map[string]struct {
		method string
		path   string
		body   any
		kind   string
	}{
		"get":    {http.MethodGet, "/api/sessions/s-1", nil, ""},
		"input":  {http.MethodPost, "/api/sessions/s-1/inputs", map[string]string{"operation_id": "input-1", "content_text": "hello"}, ""},
		"lookup": {http.MethodGet, lookupPath("session-input", "input-1"), nil, "session-input"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			status, body := call(t, srv, tc.method, tc.path, tc.body)
			if status != http.StatusBadGateway {
				t.Fatalf("%s = %d %+v, want 502", name, status, body)
			}
			if body["outcome"] != "unknown" || body["stage"] != "agent-unreachable" || body["observed_at"] == "" {
				t.Fatalf("%s unknown branch = %+v", name, body)
			}
			if tc.kind != "" && body["kind"] != tc.kind {
				t.Fatalf("%s kind = %v, want %q", name, body["kind"], tc.kind)
			}
		})
	}
}

// TestListDoesNotScanTheStore checks that a local record with no matching
// directory entry is not shown: the page only sees known ids from the Agent.
func TestListDoesNotScanTheStore(t *testing.T) {
	kv := newTestKV()
	agent := &fakeAgent{
		list: func(limit, cursor string) (int, string) {
			return http.StatusOK, `{"outcome":"listed","sessions":[{"session_id":"s-1","title":"Session 11111111","created_at":"2026-01-01T00:00:00Z"}],"has_more":false}`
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
	if status != http.StatusOK || len(sessions) != 1 {
		t.Fatalf("list = %d %+v", status, body)
	}
	entry, _ := sessions[0].(map[string]any)
	if entry["session_id"] != "s-1" || entry["title"] != "Session 11111111" {
		t.Fatalf("list entry = %+v", entry)
	}
	if local, _ := entry["local"].(map[string]any); local != nil {
		t.Fatalf("list merged local state for the unlisted session: %+v", local)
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

// TestUnresolvedCreationRecoveredFromIndex keeps the legacy recovery path: a
// store written by an earlier build may still hold an unresolved creation
// operation, and the page recovers it by a read-only lookup of the original
// identity. New sessions are drafts, so this route is not produced any more.
func TestUnresolvedCreationRecoveredFromIndex(t *testing.T) {
	kv := newTestKV()
	legacy, err := json.Marshal(client.CreationRecord{
		OperationID: "lost-create-1",
		State:       client.StateUnknown,
	})
	if err != nil {
		t.Fatalf("marshal legacy record: %v", err)
	}
	if err := kv.Put("create:v1:lost-create-1", legacy); err != nil {
		t.Fatalf("seed legacy record: %v", err)
	}
	if err := kv.Put("index:v1:create:unresolved", []byte(`{"operation_ids":["lost-create-1"]}`)); err != nil {
		t.Fatalf("seed legacy index: %v", err)
	}
	agent := &fakeAgent{
		list: func(limit, cursor string) (int, string) {
			return http.StatusOK, `{"outcome":"listed","sessions":[],"has_more":false}`
		},
		lookup: func(kind, id string) (int, string) {
			return http.StatusOK, createLookupFoundJSON("lost-create-1", "s-1")
		},
	}
	agentSrv := agent.start(t)
	restarted := newHost(t, kv, agentSrv.URL)

	status, body := call(t, restarted, http.MethodGet, "/api/sessions?limit=50", nil)
	unresolved, _ := body["unresolved_creations"].([]any)
	if status != http.StatusOK || len(unresolved) != 1 {
		t.Fatalf("list = %d %+v", status, body)
	}
	entry, _ := unresolved[0].(map[string]any)
	if entry["operation_id"] != "lost-create-1" || entry["state"] != "unknown" {
		t.Fatalf("unresolved entry = %+v", entry)
	}

	// The page recovers by a read-only lookup of the original identity.
	status, body = call(t, restarted, http.MethodGet, lookupPath("session-create", "lost-create-1"), nil)
	finding, _ := body["finding"].(map[string]any)
	session, _ := finding["session"].(map[string]any)
	if status != http.StatusOK || body["outcome"] != "found" || session["session_id"] != "s-1" {
		t.Fatalf("recovery lookup = %d %+v", status, body)
	}
	if _, creates, _, _ := agent.counts(); creates != 0 {
		t.Fatalf("creates = %d; a lookup must not send an Agent creation", creates)
	}
}

// TestInputAssociationReadFailureIsNotSent checks that an unreadable local
// binding is reported as not-sent/association_unreadable with zero requests.
func TestInputAssociationReadFailureIsNotSent(t *testing.T) {
	agent := &fakeAgent{
		input: func(id, op, text string) (int, string) {
			return http.StatusOK, `{"outcome":"accepted","receipt":` + inputReceiptJSON(op) + `}`
		},
	}
	agentSrv := agent.start(t)
	srv := newHost(t, &failAssocReadKV{testKV: newTestKV()}, agentSrv.URL)

	status, body := call(t, srv, http.MethodPost, "/api/sessions/s-1/inputs", map[string]string{
		"operation_id": "input-1",
		"content_text": "hello",
	})
	if status != http.StatusInternalServerError || body["outcome"] != "not-sent" || body["reason"] != "association_unreadable" {
		t.Fatalf("unreadable association = %d %+v", status, body)
	}
	if _, _, inputs, _ := agent.counts(); inputs != 0 {
		t.Fatalf("inputs = %d, want zero requests", inputs)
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

// failAssocReadKV fails reads of association keys only, so the input route can
// be exercised without a readable local binding.
type failAssocReadKV struct {
	*testKV
}

func (k *failAssocReadKV) Get(key string) ([]byte, error) {
	if strings.HasPrefix(key, "assoc:v1:") {
		return nil, errors.New("association read failed")
	}
	return k.testKV.Get(key)
}
