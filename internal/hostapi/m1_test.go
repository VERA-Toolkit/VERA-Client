// SPDX-License-Identifier: Apache-2.0

package hostapi

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// m1RecordedRequest is one request the M1 fake Agent received.
type m1RecordedRequest struct {
	method string
	path   string
	query  map[string][]string
	header http.Header
	body   []byte
}

// m1FakeAgent is a scripted M1 Agent development host. The two hosts share the
// same L1 rows that the real Agent exposes.
type m1FakeAgent struct {
	mu           sync.Mutex
	requests     []m1RecordedRequest
	healthStatus int
	healthBody   string

	startTurn func(sessionID, operationID, inputOperationID string) (int, string)
	stop      func(runID, operationID string) (int, string)
	getRun    func(runID string) (int, string)
	history   func(sessionID, limit, cursor string) (int, string)
	events    func(w http.ResponseWriter, r *http.Request, runID string)
	srv       *httptest.Server
}

func newM1FakeAgent(t *testing.T) *m1FakeAgent {
	t.Helper()
	f := &m1FakeAgent{}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *m1FakeAgent) serve(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	query := map[string][]string{}
	for key := range r.URL.Query() {
		query[key] = r.URL.Query()[key]
	}
	f.requests = append(f.requests, m1RecordedRequest{
		method: r.Method, path: r.URL.Path, query: query,
		header: r.Header.Clone(), body: raw,
	})
	f.mu.Unlock()

	if r.Method == http.MethodGet && r.URL.Path == "/health" {
		status, body := f.healthStatus, f.healthBody
		if status == 0 {
			status, body = http.StatusOK, testAgentHealth
		}
		writeM1FakeJSON(w, status, body)
		return
	}
	if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/events") {
		runID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/runs/"), "/events")
		if f.events != nil {
			f.events(w, r, runID)
			return
		}
		writeM1FakeJSON(w, http.StatusInternalServerError, `{"outcome":"unknown","stage":"storage"}`)
		return
	}
	if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/sessions/") && strings.HasSuffix(r.URL.Path, "/turns") {
		sessionID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/sessions/"), "/turns")
		var req struct {
			OperationID      string `json:"operation_id"`
			InputOperationID string `json:"input_operation_id"`
		}
		_ = json.Unmarshal(raw, &req)
		if f.startTurn == nil {
			writeM1FakeJSON(w, http.StatusInternalServerError, `{"outcome":"unknown","stage":"storage"}`)
			return
		}
		status, body := f.startTurn(sessionID, req.OperationID, req.InputOperationID)
		writeM1FakeJSON(w, status, body)
		return
	}
	if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/sessions/") && strings.HasSuffix(r.URL.Path, "/turns") {
		sessionID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/sessions/"), "/turns")
		if f.history == nil {
			writeM1FakeJSON(w, http.StatusInternalServerError, `{"outcome":"unknown","stage":"storage"}`)
			return
		}
		status, body := f.history(sessionID, r.URL.Query().Get("limit"), r.URL.Query().Get("cursor"))
		writeM1FakeJSON(w, status, body)
		return
	}
	if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/runs/") {
		runID := strings.TrimPrefix(r.URL.Path, "/runs/")
		if f.getRun == nil {
			writeM1FakeJSON(w, http.StatusInternalServerError, `{"outcome":"unknown","stage":"storage"}`)
			return
		}
		status, body := f.getRun(runID)
		writeM1FakeJSON(w, status, body)
		return
	}
	if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/runs/") && strings.HasSuffix(r.URL.Path, "/stop") {
		runID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/runs/"), "/stop")
		var req struct {
			OperationID string `json:"operation_id"`
		}
		_ = json.Unmarshal(raw, &req)
		if f.stop == nil {
			writeM1FakeJSON(w, http.StatusInternalServerError, `{"outcome":"unknown","stage":"storage"}`)
			return
		}
		status, body := f.stop(runID, req.OperationID)
		writeM1FakeJSON(w, status, body)
		return
	}
	if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/sessions/") && strings.HasSuffix(r.URL.Path, "/inputs") {
		sessionID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/sessions/"), "/inputs")
		var req struct {
			OperationID string `json:"operation_id"`
		}
		_ = json.Unmarshal(raw, &req)
		writeM1FakeJSON(w, http.StatusOK, m1ReceiptJSON(req.OperationID, sessionID))
		return
	}
	writeM1FakeJSON(w, http.StatusNotFound, `{"outcome":"refused","refusal":{"code":"denied"}}`)
}

func (f *m1FakeAgent) requestCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

func (f *m1FakeAgent) requestPaths() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.requests))
	for _, req := range f.requests {
		out = append(out, req.path)
	}
	return out
}

func (f *m1FakeAgent) last(t *testing.T) m1RecordedRequest {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.requests) == 0 {
		t.Fatal("no request reached the fake Agent")
	}
	return f.requests[len(f.requests)-1]
}

func writeM1FakeJSON(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

// m1ReceiptJSON is an accepted input receipt for one operation and session.
func m1ReceiptJSON(operationID, sessionID string) string {
	return fmt.Sprintf(`{"operation":{"version":"agent-session-input-v1","scope":"dev:local","kind":"session-input","id":%q},"acceptance":{"fact":"accepted","stored_in":"agent-postgres","schema_version":4,"accepted_at":"2026-01-01T00:00:01Z"},"target":{"mode":"existing","session_id":%q},"content":{"kind":"text","digest":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","length":5},"session":{"session_id":%q,"title":"Session 11111111","created_at":"2026-01-01T00:00:00Z"},"processing":{"state":"accepted-not-executed"}}`, operationID, sessionID, sessionID)
}

// m1TurnDoc renders one M1 turn document.
func m1TurnDoc(turnID, runID, sessionID, inputOperationID, state, endedAt, summary string) string {
	ended := "null"
	if endedAt != "" {
		ended = strconv.Quote(endedAt)
	}
	return fmt.Sprintf(`{"turn_id":%q,"run_id":%q,"session_id":%q,"input_operation_id":%q,"state":%q,"created_at":"2026-01-01T00:00:00Z","started_at":"2026-01-01T00:00:01Z","ended_at":%s,"summary":%q}`, turnID, runID, sessionID, inputOperationID, state, ended, summary)
}

// m1MessageDoc renders one M1 assistant message document.
func m1MessageDoc(runID, messageID, state, text string) string {
	completed := "null"
	if state == "completed" {
		completed = strconv.Quote("2026-01-01T00:00:03Z")
	}
	return fmt.Sprintf(`{"run_id":%q,"message_id":%q,"role":"assistant","state":%q,"text":%q,"digest":"sha256:aa","length":%d,"created_at":"2026-01-01T00:00:02Z","completed_at":%s}`, runID, messageID, state, text, len(text), completed)
}

// m1EventDoc renders one SSE event envelope.
func m1EventDoc(runID, turnID string, seq int64, typ, payload string) string {
	return fmt.Sprintf(`{"event_id":"%s:%d","run_id":%q,"turn_id":%q,"seq":%d,"type":%q,"at":"2026-01-01T00:00:02Z","payload":%s}`, runID, seq, runID, turnID, seq, typ, payload)
}

// m1Frame renders one SSE frame whose id is the bare seq.
func m1Frame(name string, seq int64, data string) string {
	return "id: " + strconv.FormatInt(seq, 10) + "\nevent: " + name + "\ndata: " + data + "\n\n"
}

// writeM1Stream writes frames as a text/event-stream answer.
func writeM1Stream(w http.ResponseWriter, frames ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	for _, frame := range frames {
		_, _ = io.WriteString(w, frame)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
	}
}

// m1StreamAnswer is the raw answer of an SSE GET.
type m1StreamAnswer struct {
	status      int
	contentType string
	body        string
	err         error
}

// m1StreamGet performs one raw GET (the browser EventSource is not needed to
// check the wire).
func m1StreamGet(srv *httptest.Server, path string, headers map[string]string) m1StreamAnswer {
	req, err := http.NewRequest(http.MethodGet, srv.URL+path, nil)
	if err != nil {
		return m1StreamAnswer{err: err}
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return m1StreamAnswer{err: err}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return m1StreamAnswer{err: err}
	}
	return m1StreamAnswer{status: resp.StatusCode, contentType: resp.Header.Get("Content-Type"), body: string(raw)}
}

func TestM1TurnStartRoute(t *testing.T) {
	agent := newM1FakeAgent(t)
	agent.startTurn = func(sessionID, operationID, inputOperationID string) (int, string) {
		return http.StatusCreated, `{"outcome":"started","turn":` + m1TurnDoc("turn-1", "run-1", sessionID, inputOperationID, "turn-started", "", "") + `}`
	}
	srv := newHost(t, newTestKV(), agent.srv.URL)

	status, body := call(t, srv, http.MethodPost, "/api/sessions/s1/turns", map[string]any{
		"operation_id": "turn-op-1", "input_operation_id": "input-op-1",
	})
	if status != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (%+v)", status, body)
	}
	if body["outcome"] != "started" {
		t.Fatalf("outcome = %v", body["outcome"])
	}
	turn, _ := body["turn"].(map[string]any)
	if turn["run_id"] != "run-1" || turn["input_operation_id"] != "input-op-1" || turn["ended_at"] != nil {
		t.Fatalf("turn = %+v", turn)
	}
	recorded := agent.last(t)
	if recorded.path != "/sessions/s1/turns" {
		t.Fatalf("forwarded path = %q", recorded.path)
	}
	if got := recorded.header.Get("X-VERA-Agent-Instance"); got != testAgentInstance {
		t.Fatalf("instance header = %q", got)
	}
	var sent map[string]any
	if err := json.Unmarshal(recorded.body, &sent); err != nil {
		t.Fatalf("decode forwarded body: %v", err)
	}
	if sent["operation_id"] != "turn-op-1" || sent["input_operation_id"] != "input-op-1" {
		t.Fatalf("forwarded body = %+v", sent)
	}
	if _, hasContent := sent["content_text"]; hasContent {
		t.Fatalf("turn start must not carry content text: %s", recorded.body)
	}

	// A replay is 200.
	agent.startTurn = func(sessionID, operationID, inputOperationID string) (int, string) {
		return http.StatusOK, `{"outcome":"replayed","turn":` + m1TurnDoc("turn-1", "run-1", sessionID, inputOperationID, "turn-started", "", "") + `}`
	}
	status, body = call(t, srv, http.MethodPost, "/api/sessions/s1/turns", map[string]any{
		"operation_id": "turn-op-1", "input_operation_id": "input-op-1",
	})
	if status != http.StatusOK || body["outcome"] != "replayed" {
		t.Fatalf("replay status = %d body = %+v", status, body)
	}
}

func TestM1TurnStartRefusalsAndValidation(t *testing.T) {
	agent := newM1FakeAgent(t)
	agent.startTurn = func(sessionID, operationID, inputOperationID string) (int, string) {
		return http.StatusConflict, `{"outcome":"refused","refusal":{"code":"conflict","reason":"operation_mismatch"}}`
	}
	srv := newHost(t, newTestKV(), agent.srv.URL)

	status, body := call(t, srv, http.MethodPost, "/api/sessions/s1/turns", map[string]any{
		"operation_id": "op-1", "input_operation_id": "in-1",
	})
	if status != http.StatusConflict {
		t.Fatalf("status = %d (%+v)", status, body)
	}
	code, reason := refusedBody(t, body)
	if code != "conflict" || reason != "operation_mismatch" {
		t.Fatalf("refusal = %s/%s", code, reason)
	}

	before := agent.requestCount()
	if status, _ := call(t, srv, http.MethodPost, "/api/sessions/s1/turns", map[string]any{"operation_id": "op-1"}); status != http.StatusBadRequest {
		t.Fatalf("missing input operation status = %d", status)
	}
	if agent.requestCount() != before {
		t.Fatal("an invalid body reached the Agent")
	}
	if status, _ := call(t, srv, http.MethodPost, "/api/sessions/../turns", map[string]any{"operation_id": "op-1", "input_operation_id": "in-1"}); status < 400 {
		// The path escapes the route (the mux rejects it), so it must never be
		// forwarded as a turn start.
		t.Fatalf("unsafe session status = %d", status)
	}
	if agent.requestCount() != before {
		t.Fatal("an unsafe session id reached the Agent")
	}
	if status, _ := doRequest(t, srv, http.MethodPost, "/api/sessions/s1/turns?scope=other", map[string]any{
		"operation_id": "op-1", "input_operation_id": "in-1",
	}, requestOpts{}); status != http.StatusBadRequest {
		t.Fatalf("self-asserted query status = %d", status)
	}
	if status, _ := doRequest(t, srv, http.MethodPost, "/api/sessions/s1/turns", map[string]any{
		"operation_id": "op-1", "input_operation_id": "in-1",
	}, requestOpts{origin: stringPtr("")}); status != http.StatusForbidden {
		t.Fatalf("missing origin status = %d", status)
	}
}

func TestM1StopFourStates(t *testing.T) {
	tests := []struct {
		name       string
		status     int
		body       string
		wantStatus int
		wantOut    string
		wantState  string
	}{
		{"requested", http.StatusAccepted, `{"outcome":"stop-requested","run":{"run_id":"run-1","state":"stopping"}}`, http.StatusAccepted, "stop-requested", "stopping"},
		{"stopped", http.StatusOK, `{"outcome":"stopped","run":{"run_id":"run-1","state":"stopped"}}`, http.StatusOK, "stopped", "stopped"},
		{"already", http.StatusOK, `{"outcome":"already-finished","run":{"run_id":"run-1","state":"completed"}}`, http.StatusOK, "already-finished", "completed"},
		{"unknown", http.StatusAccepted, `{"outcome":"stop-unknown","run":{"run_id":"run-1","state":"unknown"}}`, http.StatusAccepted, "stop-unknown", "unknown"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			agent := newM1FakeAgent(t)
			agent.stop = func(runID, operationID string) (int, string) {
				return tt.status, tt.body
			}
			srv := newHost(t, newTestKV(), agent.srv.URL)
			status, body := call(t, srv, http.MethodPost, "/api/runs/run-1/stop", map[string]any{"operation_id": "stop-op-1"})
			if status != tt.wantStatus || body["outcome"] != tt.wantOut {
				t.Fatalf("status = %d outcome = %v, want %d/%s", status, body["outcome"], tt.wantStatus, tt.wantOut)
			}
			run, _ := body["run"].(map[string]any)
			if run["state"] != tt.wantState {
				t.Fatalf("run = %+v, want state %s", run, tt.wantState)
			}
			recorded := agent.last(t)
			if recorded.path != "/runs/run-1/stop" {
				t.Fatalf("forwarded path = %q", recorded.path)
			}
			var sent map[string]any
			_ = json.Unmarshal(recorded.body, &sent)
			if sent["operation_id"] != "stop-op-1" {
				t.Fatalf("forwarded body = %+v", sent)
			}
		})
	}
}

func TestM1GetRunRoute(t *testing.T) {
	agent := newM1FakeAgent(t)
	agent.getRun = func(runID string) (int, string) {
		return http.StatusOK, `{"outcome":"found","turn":` + m1TurnDoc("turn-1", runID, "s1", "in-1", "completed", "2026-01-01T00:00:04Z", "done") + `,"messages":[` + m1MessageDoc(runID, "m1", "completed", "hello") + `]}`
	}
	srv := newHost(t, newTestKV(), agent.srv.URL)
	status, body := call(t, srv, http.MethodGet, "/api/runs/run-1", nil)
	if status != http.StatusOK || body["outcome"] != "found" {
		t.Fatalf("status = %d body = %+v", status, body)
	}
	turn, _ := body["turn"].(map[string]any)
	if turn["state"] != "completed" || turn["ended_at"] != "2026-01-01T00:00:04Z" {
		t.Fatalf("turn = %+v", turn)
	}
	messages, _ := body["messages"].([]any)
	if len(messages) != 1 {
		t.Fatalf("messages = %+v", messages)
	}
	msg, _ := messages[0].(map[string]any)
	if msg["message_id"] != "m1" || msg["text"] != "hello" || msg["completed_at"] != "2026-01-01T00:00:03Z" {
		t.Fatalf("message = %+v", msg)
	}
}

func TestM1HistoryAndDraft(t *testing.T) {
	agent := newM1FakeAgent(t)
	agent.history = func(sessionID, limit, cursor string) (int, string) {
		rows := `{"turn":` + m1TurnDoc("turn-1", "run-1", sessionID, "in-1", "completed", "2026-01-01T00:00:04Z", "done") + `,"messages":[` + m1MessageDoc("run-1", "m1", "completed", "hello") + `]}`
		return http.StatusOK, `{"outcome":"listed","turns":[` + rows + `],"has_more":false,"next_cursor":null}`
	}
	srv := newHost(t, newTestKV(), agent.srv.URL)

	status, body := call(t, srv, http.MethodGet, "/api/sessions/s1/turns?limit=10", nil)
	if status != http.StatusOK || body["outcome"] != "listed" {
		t.Fatalf("status = %d body = %+v", status, body)
	}
	turns, _ := body["turns"].([]any)
	if len(turns) != 1 {
		t.Fatalf("turns = %+v", turns)
	}
	recorded := agent.last(t)
	if recorded.query["limit"] == nil || recorded.query["limit"][0] != "10" {
		t.Fatalf("forwarded limit = %+v", recorded.query)
	}

	// A local unbound draft has no Agent history and causes no Agent call.
	status, draftBody := call(t, srv, http.MethodPost, "/api/sessions", map[string]any{"operation_id": "draft-op-1"})
	if status != http.StatusCreated {
		t.Fatalf("create draft status = %d", status)
	}
	draft, _ := draftBody["draft"].(map[string]any)
	draftID, _ := draft["draft_id"].(string)
	before := agent.requestCount()
	status, body = call(t, srv, http.MethodGet, "/api/sessions/"+draftID+"/turns", nil)
	if status != http.StatusOK || body["outcome"] != "listed" {
		t.Fatalf("draft history status = %d body = %+v", status, body)
	}
	if turns, _ := body["turns"].([]any); len(turns) != 0 {
		t.Fatalf("draft history turns = %+v", turns)
	}
	if agent.requestCount() != before {
		t.Fatal("draft history reached the Agent")
	}

	if status, _ := call(t, srv, http.MethodGet, "/api/sessions/s1/turns?limit=999", nil); status != http.StatusBadRequest {
		t.Fatalf("bad limit status = %d", status)
	}
}

func TestM1StreamProxyForwardsOrderedFrames(t *testing.T) {
	agent := newM1FakeAgent(t)
	agent.events = func(w http.ResponseWriter, r *http.Request, runID string) {
		writeM1Stream(w,
			": heartbeat\n\n",
			m1Frame("turn.started", 1, m1EventDoc(runID, "t1", 1, "turn.started", `{}`)),
			m1Frame("message.delta", 2, m1EventDoc(runID, "t1", 2, "message.delta", `{"message_id":"m1","text":"hi"}`)),
			m1Frame("turn.completed", 3, m1EventDoc(runID, "t1", 3, "turn.completed", `{"outcome":"completed","reason":"completed"}`)),
		)
	}
	srv := newHost(t, newTestKV(), agent.srv.URL)

	answer := m1StreamGet(srv, "/api/runs/run-1/events", nil)
	if answer.err != nil {
		t.Fatalf("stream GET: %v", answer.err)
	}
	if answer.status != http.StatusOK || !strings.HasPrefix(answer.contentType, streamContentType) {
		t.Fatalf("status = %d content type = %q", answer.status, answer.contentType)
	}
	for _, needle := range []string{
		"id: 1\nevent: turn.started\n",
		"id: 2\nevent: message.delta\n",
		"id: 3\nevent: turn.completed\n",
	} {
		if !strings.Contains(answer.body, needle) {
			t.Fatalf("stream body %q does not contain %q", answer.body, needle)
		}
	}
	if strings.Count(answer.body, "event: turn.completed") != 1 {
		t.Fatalf("terminal event count in %q", answer.body)
	}
	recorded := agent.last(t)
	if recorded.path != "/runs/run-1/events" {
		t.Fatalf("forwarded path = %q", recorded.path)
	}
	if got := recorded.header.Get("X-VERA-Agent-Instance"); got != testAgentInstance {
		t.Fatalf("instance header = %q", got)
	}
}

func TestM1StreamProxyResumeAndTruncation(t *testing.T) {
	agent := newM1FakeAgent(t)
	agent.events = func(w http.ResponseWriter, r *http.Request, runID string) {
		if r.URL.Query().Get("after_seq") == "2" {
			writeM1Stream(w,
				m1Frame("message.delta", 3, m1EventDoc(runID, "t1", 3, "message.delta", `{}`)),
				m1Frame("turn.completed", 4, m1EventDoc(runID, "t1", 4, "turn.completed", `{}`)),
			)
			return
		}
		// No terminal event: a truncated run.
		writeM1Stream(w,
			m1Frame("turn.started", 1, m1EventDoc(runID, "t1", 1, "turn.started", `{}`)),
			m1Frame("message.delta", 2, m1EventDoc(runID, "t1", 2, "message.delta", `{}`)),
		)
	}
	srv := newHost(t, newTestKV(), agent.srv.URL)

	// Resume with a Last-Event-ID header: the host forwards one consistent
	// resume point in both the query and the header.
	answer := m1StreamGet(srv, "/api/runs/run-1/events", map[string]string{"Last-Event-ID": "2"})
	if answer.err != nil {
		t.Fatalf("resume GET: %v", answer.err)
	}
	if !strings.Contains(answer.body, "id: 3") || !strings.Contains(answer.body, "event: turn.completed") {
		t.Fatalf("resume body = %q", answer.body)
	}
	recorded := agent.last(t)
	if got := recorded.query["after_seq"]; len(got) != 1 || got[0] != "2" {
		t.Fatalf("forwarded after_seq = %+v", recorded.query)
	}
	if got := recorded.header.Get("Last-Event-ID"); got != "2" {
		t.Fatalf("forwarded Last-Event-ID = %q", got)
	}

	// A truncated stream ends without a terminal event and is never completed
	// by this host.
	answer = m1StreamGet(srv, "/api/runs/run-2/events", nil)
	if answer.err != nil {
		t.Fatalf("truncated GET: %v", answer.err)
	}
	if strings.Contains(answer.body, "turn.completed") {
		t.Fatalf("host synthesized a terminal event: %q", answer.body)
	}
	if !strings.Contains(answer.body, "id: 2") {
		t.Fatalf("truncated body = %q", answer.body)
	}
}

func TestM1StreamProxyResumeUnavailable(t *testing.T) {
	agent := newM1FakeAgent(t)
	agent.events = func(w http.ResponseWriter, r *http.Request, runID string) {
		writeM1FakeJSON(w, http.StatusConflict, `{"outcome":"resume_unavailable","snapshot_required":true,"after_seq":2}`)
	}
	srv := newHost(t, newTestKV(), agent.srv.URL)
	answer := m1StreamGet(srv, "/api/runs/run-1/events?after_seq=2", nil)
	if answer.err != nil {
		t.Fatalf("stream GET: %v", answer.err)
	}
	if answer.status != http.StatusConflict {
		t.Fatalf("status = %d, want 409", answer.status)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(answer.body), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body["outcome"] != "resume_unavailable" || body["snapshot_required"] != true {
		t.Fatalf("body = %+v", body)
	}
}

func TestM1StreamProxyGapClosesWithoutTerminal(t *testing.T) {
	agent := newM1FakeAgent(t)
	agent.events = func(w http.ResponseWriter, r *http.Request, runID string) {
		writeM1Stream(w,
			m1Frame("turn.started", 1, m1EventDoc(runID, "t1", 1, "turn.started", `{}`)),
			m1Frame("turn.completed", 3, m1EventDoc(runID, "t1", 3, "turn.completed", `{}`)),
		)
	}
	srv := newHost(t, newTestKV(), agent.srv.URL)
	answer := m1StreamGet(srv, "/api/runs/run-1/events", nil)
	if answer.err != nil {
		t.Fatalf("stream GET: %v", answer.err)
	}
	if !strings.Contains(answer.body, "id: 1") {
		t.Fatalf("first event missing: %q", answer.body)
	}
	if strings.Contains(answer.body, "id: 3") || strings.Contains(answer.body, "turn.completed") {
		t.Fatalf("a gap must not be papered over: %q", answer.body)
	}
}

func TestM1StreamBadCursorAndInstance(t *testing.T) {
	agent := newM1FakeAgent(t)
	srv := newHost(t, newTestKV(), agent.srv.URL)
	if status, _ := call(t, srv, http.MethodGet, "/api/runs/run-1/events?after_seq=abc", nil); status != http.StatusBadRequest {
		t.Fatalf("bad after_seq status = %d", status)
	}
	if status, _ := call(t, srv, http.MethodGet, "/api/runs/run-1/events?scope=x", nil); status != http.StatusBadRequest {
		t.Fatalf("self-asserted query status = %d", status)
	}

	// A host whose startup handshake failed fails closed before opening a
	// stream instead of forwarding without the instance identity.
	deadAgent := newM1FakeAgent(t)
	deadAgent.healthStatus = http.StatusInternalServerError
	deadAgent.healthBody = `{"outcome":"unknown","stage":"storage"}`
	deadHost := newHost(t, newTestKV(), deadAgent.srv.URL)
	status, body := call(t, deadHost, http.MethodGet, "/api/runs/run-1/events", nil)
	if status != http.StatusBadGateway {
		t.Fatalf("fail-closed status = %d body = %+v", status, body)
	}
	code, reason := refusedBody(t, body)
	if code != "unavailable" || reason != "agent_instance_not_pinned" {
		t.Fatalf("refusal = %s/%s", code, reason)
	}
}

func TestM1ThreeTurnsInOrder(t *testing.T) {
	agent := newM1FakeAgent(t)
	type turnState struct {
		turnID, runID, sessionID, inputOperationID string
	}
	var mu sync.Mutex
	var turns []turnState
	agent.startTurn = func(sessionID, operationID, inputOperationID string) (int, string) {
		mu.Lock()
		turn := turnState{turnID: "turn-" + strconv.Itoa(len(turns)+1), runID: "run-" + strconv.Itoa(len(turns)+1), sessionID: sessionID, inputOperationID: inputOperationID}
		turns = append(turns, turn)
		mu.Unlock()
		return http.StatusCreated, `{"outcome":"started","turn":` + m1TurnDoc(turn.turnID, turn.runID, turn.sessionID, turn.inputOperationID, "turn-started", "", "") + `}`
	}
	agent.events = func(w http.ResponseWriter, r *http.Request, runID string) {
		writeM1Stream(w,
			m1Frame("turn.started", 1, m1EventDoc(runID, "turn", 1, "turn.started", `{}`)),
			m1Frame("message.started", 2, m1EventDoc(runID, "turn", 2, "message.started", `{"message_id":"m1"}`)),
			m1Frame("message.delta", 3, m1EventDoc(runID, "turn", 3, "message.delta", `{"message_id":"m1","text":"hi"}`)),
			m1Frame("turn.completed", 4, m1EventDoc(runID, "turn", 4, "turn.completed", `{"outcome":"completed"}`)),
		)
	}
	agent.history = func(sessionID, limit, cursor string) (int, string) {
		mu.Lock()
		defer mu.Unlock()
		rows := make([]string, 0, len(turns))
		for _, turn := range turns {
			rows = append(rows, `{"turn":`+m1TurnDoc(turn.turnID, turn.runID, turn.sessionID, turn.inputOperationID, "completed", "2026-01-01T00:00:04Z", "done")+`,"messages":[`+m1MessageDoc(turn.runID, "m1", "completed", "hi")+`]}`)
		}
		return http.StatusOK, `{"outcome":"listed","turns":[` + strings.Join(rows, ",") + `],"has_more":false,"next_cursor":null}`
	}
	srv := newHost(t, newTestKV(), agent.srv.URL)

	for i := 1; i <= 3; i++ {
		inputOperation := "in-" + strconv.Itoa(i)
		status, body := call(t, srv, http.MethodPost, "/api/sessions/s1/turns", map[string]any{
			"operation_id": "turn-op-" + strconv.Itoa(i), "input_operation_id": inputOperation,
		})
		if status != http.StatusCreated {
			t.Fatalf("turn %d start status = %d (%+v)", i, status, body)
		}
		turn, _ := body["turn"].(map[string]any)
		runID, _ := turn["run_id"].(string)
		if turn["input_operation_id"] != inputOperation {
			t.Fatalf("turn %d input = %v", i, turn["input_operation_id"])
		}

		stream := m1StreamGet(srv, "/api/runs/"+runID+"/events", nil)
		if stream.err != nil {
			t.Fatalf("turn %d stream: %v", i, stream.err)
		}
		if !strings.Contains(stream.body, "event: turn.completed") || strings.Count(stream.body, "event: turn.completed") != 1 {
			t.Fatalf("turn %d stream = %q", i, stream.body)
		}

		status, historyBody := call(t, srv, http.MethodGet, "/api/sessions/s1/turns", nil)
		if status != http.StatusOK {
			t.Fatalf("turn %d history status = %d", i, status)
		}
		historyTurns, _ := historyBody["turns"].([]any)
		if len(historyTurns) != i {
			t.Fatalf("turn %d history rows = %d", i, len(historyTurns))
		}
	}
}

func TestM1SwitchingSessionsDoesNotStop(t *testing.T) {
	agent := newM1FakeAgent(t)
	started := make(chan struct{})
	release := make(chan struct{})
	agent.events = func(w http.ResponseWriter, r *http.Request, runID string) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		_, _ = io.WriteString(w, m1Frame("turn.started", 1, m1EventDoc(runID, "t1", 1, "turn.started", `{}`)))
		flusher.Flush()
		close(started)
		<-release
		_, _ = io.WriteString(w, m1Frame("turn.completed", 2, m1EventDoc(runID, "t1", 2, "turn.completed", `{}`)))
		flusher.Flush()
	}
	agent.history = func(sessionID, limit, cursor string) (int, string) {
		if sessionID != "s2" {
			return http.StatusOK, `{"outcome":"listed","turns":[],"has_more":false,"next_cursor":null}`
		}
		row := `{"turn":` + m1TurnDoc("turn-b", "run-b", "s2", "in-b", "completed", "2026-01-01T00:00:04Z", "done") + `,"messages":[` + m1MessageDoc("run-b", "m-b", "completed", "B") + `]}`
		return http.StatusOK, `{"outcome":"listed","turns":[` + row + `],"has_more":false,"next_cursor":null}`
	}
	srv := newHost(t, newTestKV(), agent.srv.URL)

	type answer struct {
		stream m1StreamAnswer
	}
	done := make(chan answer, 1)
	go func() {
		done <- answer{stream: m1StreamGet(srv, "/api/runs/run-a/events", nil)}
	}()
	<-started

	// Switch to session B while run A streams: a history read of B must not
	// stop A and must not mix A's and B's rows.
	status, body := call(t, srv, http.MethodGet, "/api/sessions/s2/turns", nil)
	if status != http.StatusOK {
		t.Fatalf("B history status = %d", status)
	}
	turns, _ := body["turns"].([]any)
	if len(turns) != 1 {
		t.Fatalf("B history = %+v", turns)
	}
	if got, _ := turns[0].(map[string]any); got["turn"].(map[string]any)["session_id"] != "s2" {
		t.Fatalf("B history mixed sessions: %+v", got)
	}
	for _, path := range agent.requestPaths() {
		if strings.HasSuffix(path, "/stop") {
			t.Fatalf("a session switch sent a Stop: %v", agent.requestPaths())
		}
	}

	close(release)
	result := <-done
	if result.stream.err != nil {
		t.Fatalf("A stream: %v", result.stream.err)
	}
	if !strings.Contains(result.stream.body, "event: turn.completed") {
		t.Fatalf("A stream did not finish after the switch: %q", result.stream.body)
	}
}

func TestM1TurnStartDraftResolvesBoundSession(t *testing.T) {
	// A bound draft id resolves to its Agent session before forwarding. This
	// unit only covers the unbound-draft path through the same resolver: the
	// Agent refuses an id it never saw, and the host keeps the closed refusal.
	agent := newM1FakeAgent(t)
	agent.startTurn = func(sessionID, operationID, inputOperationID string) (int, string) {
		return http.StatusForbidden, `{"outcome":"refused","refusal":{"code":"denied"}}`
	}
	srv := newHost(t, newTestKV(), agent.srv.URL)
	status, draftBody := call(t, srv, http.MethodPost, "/api/sessions", map[string]any{"operation_id": "draft-op-1"})
	if status != http.StatusCreated {
		t.Fatalf("create draft status = %d", status)
	}
	draft := draftBody["draft"].(map[string]any)
	status, body := call(t, srv, http.MethodPost, "/api/sessions/"+draft["draft_id"].(string)+"/turns", map[string]any{
		"operation_id": "turn-op-1", "input_operation_id": "in-1",
	})
	if status != http.StatusForbidden {
		t.Fatalf("draft turn status = %d body = %+v", status, body)
	}
	if code, _ := refusedBody(t, body); code != "denied" {
		t.Fatalf("refusal = %s", code)
	}
}

func TestM1PageHasConversationAndStop(t *testing.T) {
	agent := newM1FakeAgent(t)
	srv := newHost(t, newTestKV(), agent.srv.URL)
	resp, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	page := string(raw)
	for _, needle := range []string{
		`id="conversation-heading"`,
		`id="transcript"`,
		`id="stop"`,
		`id="retry-turn"`,
		`new EventSource("/api/runs/`,
	} {
		if !strings.Contains(page, needle) {
			t.Fatalf("page does not contain %q", needle)
		}
	}
	// The page must state the counter boundary the implementation has (#254):
	// reads are zero-call, while an explicit turn runs the Agent's development
	// fake model and may move its counter. The old blanket "must stay 0" claim
	// contradicted that.
	if !strings.Contains(page, "fake model") || strings.Contains(page, "must stay 0") {
		t.Fatalf("page counter wording does not match the implemented behavior")
	}
}
