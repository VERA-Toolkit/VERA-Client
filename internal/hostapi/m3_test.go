// SPDX-License-Identifier: Apache-2.0

package hostapi

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// m3RouteRequest is one request the M3 fake Agent received.
type m3RouteRequest struct {
	method string
	path   string
	query  map[string][]string
	body   []byte
	header http.Header
}

// m3RouteFake is a scripted Agent development host for the /m3 wire, plus the
// /health handshake. One answer function scripts every non-stream route so a
// test can change a branch without rebuilding the server.
type m3RouteFake struct {
	mu       sync.Mutex
	requests []m3RouteRequest
	answer   func(method, path string, body []byte) (int, string)
	events   func(w http.ResponseWriter, r *http.Request, path string)
	srv      *httptest.Server
}

func newM3RouteFake(t *testing.T) *m3RouteFake {
	t.Helper()
	f := &m3RouteFake{}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *m3RouteFake) serve(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	query := map[string][]string{}
	for key := range r.URL.Query() {
		query[key] = r.URL.Query()[key]
	}
	f.requests = append(f.requests, m3RouteRequest{
		method: r.Method, path: r.URL.Path, query: query,
		body: raw, header: r.Header.Clone(),
	})
	answer, events := f.answer, f.events
	f.mu.Unlock()

	if r.Method == http.MethodGet && r.URL.Path == "/health" {
		writeM1FakeJSON(w, http.StatusOK, testAgentHealth)
		return
	}
	if events != nil && r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/events") {
		events(w, r, r.URL.Path)
		return
	}
	if answer == nil {
		writeM1FakeJSON(w, http.StatusInternalServerError, `{"outcome":"unknown","stage":"storage"}`)
		return
	}
	status, body := answer(r.Method, r.URL.Path, raw)
	writeM1FakeJSON(w, status, body)
}

func (f *m3RouteFake) business() []m3RouteRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]m3RouteRequest, 0, len(f.requests))
	for _, req := range f.requests {
		if req.path != "/health" {
			out = append(out, req)
		}
	}
	return out
}

func (f *m3RouteFake) last(t *testing.T) m3RouteRequest {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.requests) == 0 {
		t.Fatal("no request reached the M3 fake Agent")
	}
	return f.requests[len(f.requests)-1]
}

// m3TaskDoc is one task view as the Agent renders it.
func m3TaskDoc(taskID string) string {
	return `{"task_id":"` + taskID + `","baseline_commit":"abc123","repo_ref":"vera-demo","write_set_digest":"sha256:1111","worktree_head":"abc123"}`
}

// m3RunDoc is one task-bound run document. gateStatus and verification are the
// Agent's own values; the host must not rewrite them.
func m3RunDoc(taskID, runID, gateStatus, verification string) string {
	gate := ""
	if gateStatus != "" {
		gate = `"gate":{"status":"` + gateStatus + `","verification":"` + verification + `"},`
	}
	return `{"run_id":"` + runID + `","task_id":"` + taskID + `","state":"completed",` + gate +
		`"created_at":"2026-01-01T00:00:00Z","started_at":"2026-01-01T00:00:01Z","ended_at":"2026-01-01T00:00:09Z"}`
}

const m3RouteDiffDigest = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

// TestM3OpenTaskProxy checks the open request, the decoded task facts field by
// field (AC1) and the same-origin rule.
func TestM3OpenTaskProxy(t *testing.T) {
	agent := newM3RouteFake(t)
	agent.answer = func(method, path string, body []byte) (int, string) {
		return http.StatusCreated, `{"outcome":"opened","task":` + m3TaskDoc("t-1") + `}`
	}
	srv := newHost(t, newTestKV(), agent.srv.URL)

	status, body := call(t, srv, http.MethodPost, "/api/m3/tasks", map[string]any{
		"task_id":         "t-1",
		"baseline_commit": "abc123",
		"write_set":       map[string]any{"allow": []string{"greeting.go"}, "exclude": []string{}},
	})
	if status != http.StatusCreated || body["outcome"] != "opened" {
		t.Fatalf("open = %d %+v", status, body)
	}
	task, _ := body["task"].(map[string]any)
	want := map[string]string{
		"task_id": "t-1", "baseline_commit": "abc123", "repo_ref": "vera-demo",
		"write_set_digest": "sha256:1111", "worktree_head": "abc123",
	}
	for key, value := range want {
		if task[key] != value {
			t.Fatalf("task.%s = %v, want %q (task %+v)", key, task[key], value, task)
		}
	}

	recorded := agent.last(t)
	if recorded.method != http.MethodPost || recorded.path != "/m3/tasks" {
		t.Fatalf("forwarded = %s %s", recorded.method, recorded.path)
	}
	if got := recorded.header.Get("X-VERA-Agent-Instance"); got != testAgentInstance {
		t.Fatalf("instance header = %q", got)
	}
	wantBody := `{"task_id":"t-1","baseline_commit":"abc123","write_set":{"allow":["greeting.go"],"exclude":[]}}`
	if string(recorded.body) != wantBody {
		t.Fatalf("forwarded body = %s, want %s", recorded.body, wantBody)
	}

	// A mutation without a same-origin Origin is refused before it is forwarded.
	before := len(agent.business())
	status, body = doRequest(t, srv, http.MethodPost, "/api/m3/tasks", map[string]any{
		"task_id": "t-2", "baseline_commit": "abc123", "write_set": map[string]any{"allow": []string{"a"}},
	}, requestOpts{origin: stringPtr("")})
	if status != http.StatusForbidden {
		t.Fatalf("missing origin = %d %+v", status, body)
	}
	if len(agent.business()) != before {
		t.Fatal("a cross-origin open reached the Agent")
	}
}

// TestM3GetTaskAndClosePassthrough checks the task read and close routes.
func TestM3GetTaskAndClosePassthrough(t *testing.T) {
	agent := newM3RouteFake(t)
	agent.answer = func(method, path string, body []byte) (int, string) {
		if method == http.MethodDelete {
			return http.StatusOK, `{"outcome":"closed"}`
		}
		return http.StatusOK, `{"outcome":"found","task":` + m3TaskDoc("t-1") + `}`
	}
	srv := newHost(t, newTestKV(), agent.srv.URL)

	status, body := call(t, srv, http.MethodGet, "/api/m3/tasks/t-1", nil)
	if status != http.StatusOK || body["outcome"] != "found" {
		t.Fatalf("get = %d %+v", status, body)
	}
	task, _ := body["task"].(map[string]any)
	if task["repo_ref"] != "vera-demo" || task["write_set_digest"] != "sha256:1111" || task["worktree_head"] != "abc123" {
		t.Fatalf("task = %+v (AC1)", task)
	}

	status, body = call(t, srv, http.MethodDelete, "/api/m3/tasks/t-1", nil)
	if status != http.StatusOK || body["outcome"] != "closed" {
		t.Fatalf("close = %d %+v", status, body)
	}
	recorded := agent.last(t)
	if recorded.method != http.MethodDelete || recorded.path != "/m3/tasks/t-1" {
		t.Fatalf("forwarded close = %s %s", recorded.method, recorded.path)
	}
}

// TestM3NotConfiguredIs503 checks AC6: a disabled M3 surface answers 503
// not_configured on every route and is never washed into an empty task.
func TestM3NotConfiguredIs503(t *testing.T) {
	agent := newM3RouteFake(t)
	agent.answer = func(method, path string, body []byte) (int, string) {
		return http.StatusServiceUnavailable, `{"outcome":"refused","refusal":{"code":"not_configured","reason":"m3_not_configured"}}`
	}
	agent.events = func(w http.ResponseWriter, r *http.Request, path string) {
		writeM1FakeJSON(w, http.StatusServiceUnavailable, `{"outcome":"refused","refusal":{"code":"not_configured","reason":"m3_not_configured"}}`)
	}
	srv := newHost(t, newTestKV(), agent.srv.URL)

	cases := []struct {
		name   string
		method string
		path   string
		body   any
	}{
		{"open", http.MethodPost, "/api/m3/tasks", map[string]any{"task_id": "t-1", "baseline_commit": "abc123", "write_set": map[string]any{"allow": []string{"a"}}}},
		{"get", http.MethodGet, "/api/m3/tasks/t-1", nil},
		{"close", http.MethodDelete, "/api/m3/tasks/t-1", nil},
		{"candidate", http.MethodGet, "/api/m3/tasks/t-1/candidate", nil},
		{"evidence", http.MethodGet, "/api/m3/tasks/t-1/evidence", nil},
		{"turns", http.MethodPost, "/api/m3/tasks/t-1/turns", map[string]any{"operation_id": "op-1", "instruction": "edit"}},
		{"run", http.MethodGet, "/api/m3/tasks/t-1/runs/run-1", nil},
		{"events", http.MethodGet, "/api/m3/tasks/t-1/runs/run-1/events", nil},
		{"stop", http.MethodPost, "/api/m3/tasks/t-1/runs/run-1/stop", map[string]any{"operation_id": "stop-1"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "events" {
				answer := m1StreamGet(srv, tc.path, nil)
				if answer.status != http.StatusServiceUnavailable {
					t.Fatalf("status = %d (%s)", answer.status, answer.body)
				}
				code, reason := refusalJSONString(t, answer.body)
				if code != "not_configured" || reason != "m3_not_configured" {
					t.Fatalf("refusal = %s/%s", code, reason)
				}
				return
			}
			status, body := call(t, srv, tc.method, tc.path, tc.body)
			if status != http.StatusServiceUnavailable {
				t.Fatalf("status = %d %+v", status, body)
			}
			if body["outcome"] != "refused" {
				t.Fatalf("outcome = %v, want refused", body["outcome"])
			}
			code, reason := refusedBody(t, body)
			if code != "not_configured" || reason != "m3_not_configured" {
				t.Fatalf("refusal = %s/%s", code, reason)
			}
		})
	}
}

// refusalJSONString decodes one refusal from a raw JSON answer.
func refusalJSONString(t *testing.T, raw string) (code, reason string) {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal([]byte(raw), &body); err != nil {
		t.Fatalf("decode refusal: %v (%s)", err, raw)
	}
	return refusedBody(t, body)
}

// TestM3InstanceMismatchIs502 checks AC6: instance_mismatch is not swallowed.
func TestM3InstanceMismatchIs502(t *testing.T) {
	agent := newM3RouteFake(t)
	agent.answer = func(method, path string, body []byte) (int, string) {
		return http.StatusForbidden, `{"outcome":"refused","refusal":{"code":"denied","reason":"instance_mismatch"}}`
	}
	srv := newHost(t, newTestKV(), agent.srv.URL)

	status, body := call(t, srv, http.MethodGet, "/api/m3/tasks/t-1", nil)
	if status != http.StatusBadGateway {
		t.Fatalf("status = %d %+v, want 502", status, body)
	}
	code, reason := refusedBody(t, body)
	if code != "unavailable" || reason != "agent_instance_changed" {
		t.Fatalf("refusal = %s/%s", code, reason)
	}
}

// TestM3GatePassthrough checks AC2: the gate's three fields survive both the
// start and the read, so awaiting_review and a passed verification are never
// rewritten.
func TestM3GatePassthrough(t *testing.T) {
	agent := newM3RouteFake(t)
	agent.answer = func(method, path string, body []byte) (int, string) {
		if method == http.MethodPost {
			return http.StatusCreated, `{"outcome":"started","run":` + m3RunDoc("t-1", "run-1", "awaiting_review", "passed") + `}`
		}
		return http.StatusOK, `{"outcome":"found","run":` + m3RunDoc("t-1", "run-1", "awaiting_review", "passed") + `,"messages":[]}`
	}
	srv := newHost(t, newTestKV(), agent.srv.URL)

	status, body := call(t, srv, http.MethodPost, "/api/m3/tasks/t-1/turns", map[string]any{
		"operation_id": "op-1", "instruction": "edit greeting",
	})
	if status != http.StatusCreated || body["outcome"] != "started" {
		t.Fatalf("start = %d %+v", status, body)
	}
	assertAwaitingReviewGate(t, body)
	recorded := agent.last(t)
	var sent map[string]any
	_ = json.Unmarshal(recorded.body, &sent)
	if sent["operation_id"] != "op-1" || sent["instruction"] != "edit greeting" {
		t.Fatalf("forwarded turn body = %+v", sent)
	}

	status, body = call(t, srv, http.MethodGet, "/api/m3/tasks/t-1/runs/run-1", nil)
	if status != http.StatusOK || body["outcome"] != "found" {
		t.Fatalf("run = %d %+v", status, body)
	}
	assertAwaitingReviewGate(t, body)
	if _, isTurn := body["turn"]; isTurn {
		t.Fatalf("M3 run read was projected as an M1 turn: %+v", body)
	}
}

// assertAwaitingReviewGate checks the gate three fields exactly.
func assertAwaitingReviewGate(t *testing.T, body map[string]any) {
	t.Helper()
	run, _ := body["run"].(map[string]any)
	if run == nil {
		t.Fatalf("answer has no run: %+v", body)
	}
	gate, _ := run["gate"].(map[string]any)
	if gate == nil {
		t.Fatalf("run has no gate: %+v", run)
	}
	if gate["status"] != "awaiting_review" || gate["verification"] != "passed" {
		t.Fatalf("gate = %+v, want awaiting_review/passed", gate)
	}
}

// TestM3CandidateProxy checks AC3: the diff text and the Agent's digest/size are
// forwarded unchanged.
func TestM3CandidateProxy(t *testing.T) {
	agent := newM3RouteFake(t)
	agent.answer = func(method, path string, body []byte) (int, string) {
		return http.StatusOK, `{"outcome":"found","candidate":{` +
			`"key":{"task_id":"t-1","baseline_commit":"abc123","repo_ref":"vera-demo","write_set_digest":"sha256:1111","diff_sha256":"` + m3RouteDiffDigest + `","manifest_sha256":"bbbb"},` +
			`"manifest":{"schema_version":1,"task_id":"t-1"},"diff":"diff --git a/greeting.go b/greeting.go\n-greeting\n+hello\n","diff_sha256":"` + m3RouteDiffDigest + `","diff_bytes":41,` +
			`"files":[{"path":"greeting.go","status":"modified","version":"v1"}]}}`
	}
	srv := newHost(t, newTestKV(), agent.srv.URL)

	status, body := call(t, srv, http.MethodGet, "/api/m3/tasks/t-1/candidate", nil)
	if status != http.StatusOK || body["outcome"] != "found" {
		t.Fatalf("candidate = %d %+v", status, body)
	}
	candidate, _ := body["candidate"].(map[string]any)
	wantDiff := "diff --git a/greeting.go b/greeting.go\n-greeting\n+hello\n"
	if candidate["diff"] != wantDiff {
		t.Fatalf("diff = %q, want %q", candidate["diff"], wantDiff)
	}
	if candidate["diff_sha256"] != m3RouteDiffDigest || candidate["diff_bytes"] != float64(41) {
		t.Fatalf("candidate digest/size = %v / %v", candidate["diff_sha256"], candidate["diff_bytes"])
	}
	if _, ok := candidate["key"].(map[string]any); !ok {
		t.Fatalf("candidate key was not forwarded as an object: %+v", candidate)
	}
	if agent.last(t).path != "/m3/tasks/t-1/candidate" {
		t.Fatalf("forwarded path = %q", agent.last(t).path)
	}
}

// TestM3EvidenceProxy checks AC4: every class keeps its status, and a missing
// class has no digest.
func TestM3EvidenceProxy(t *testing.T) {
	agent := newM3RouteFake(t)
	agent.answer = func(method, path string, body []byte) (int, string) {
		return http.StatusOK, `{"outcome":"evidence","task_id":"t-1","candidate":{"task_id":"t-1","manifest_sha256":"bbbb"},"classes":{` +
			`"candidate_baseline_diff":{"status":"present","digest":"sha256:cccc","content":{"diff_sha256":"` + m3RouteDiffDigest + `"}},` +
			`"precheck":{"status":"present","digest":"sha256:dddd","content":{"outcome":"passed"}},` +
			`"verification":{"status":"present","digest":"sha256:eeee","content":{"outcome":"passed"}},` +
			`"limits_uncovered":{"status":"missing"},` +
			`"unknown_cleanup_cost":{"status":"missing"}}}`
	}
	srv := newHost(t, newTestKV(), agent.srv.URL)

	status, body := call(t, srv, http.MethodGet, "/api/m3/tasks/t-1/evidence", nil)
	if status != http.StatusOK || body["outcome"] != "evidence" || body["task_id"] != "t-1" {
		t.Fatalf("evidence = %d %+v", status, body)
	}
	classes, _ := body["classes"].(map[string]any)
	if len(classes) != 5 {
		t.Fatalf("classes = %+v", classes)
	}
	for _, name := range []string{"candidate_baseline_diff", "precheck", "verification"} {
		class, _ := classes[name].(map[string]any)
		if class["status"] != "present" || class["digest"] == nil || class["content"] == nil {
			t.Fatalf("present class %s = %+v", name, class)
		}
	}
	for _, name := range []string{"limits_uncovered", "unknown_cleanup_cost"} {
		class, _ := classes[name].(map[string]any)
		if class["status"] != "missing" {
			t.Fatalf("missing class %s = %+v", name, class)
		}
		if _, hasDigest := class["digest"]; hasDigest {
			t.Fatalf("missing class %s gained a digest: %+v", name, class)
		}
	}
	if _, ok := body["candidate"].(map[string]any); !ok {
		t.Fatalf("evidence candidate is not an object: %+v", body)
	}
}

// TestM3RunEventsProxy checks the task-bound SSE passthrough and the resume
// point.
func TestM3RunEventsProxy(t *testing.T) {
	agent := newM3RouteFake(t)
	agent.events = func(w http.ResponseWriter, r *http.Request, path string) {
		writeM1Stream(w,
			": heartbeat\n\n",
			m1Frame("turn.started", 1, m1EventDoc("run-1", "turn-1", 1, "turn.started", `{}`)),
			m1Frame("tool_call.settled", 2, m1EventDoc("run-1", "turn-1", 2, "tool_call.settled", `{"call_id":"c1","disposition":"executed"}`)),
			m1Frame("turn.completed", 3, m1EventDoc("run-1", "turn-1", 3, "turn.completed", `{}`)),
		)
	}
	srv := newHost(t, newTestKV(), agent.srv.URL)

	answer := m1StreamGet(srv, "/api/m3/tasks/t-1/runs/run-1/events", nil)
	if answer.err != nil {
		t.Fatalf("stream GET: %v", answer.err)
	}
	if answer.status != http.StatusOK || !strings.HasPrefix(answer.contentType, streamContentType) {
		t.Fatalf("status = %d content type = %q", answer.status, answer.contentType)
	}
	for _, needle := range []string{
		"id: 1\nevent: turn.started\n",
		"id: 2\nevent: tool_call.settled\n",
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
	if recorded.path != "/m3/tasks/t-1/runs/run-1/events" {
		t.Fatalf("forwarded path = %q", recorded.path)
	}
	if got := recorded.query["after_seq"]; len(got) != 0 {
		t.Fatalf("forwarded after_seq = %+v", recorded.query)
	}
	if got := recorded.header.Get("X-VERA-Agent-Instance"); got != testAgentInstance {
		t.Fatalf("instance header = %q", got)
	}

	// A reconnect with Last-Event-ID forwards one consistent resume point in both
	// the query and the header, and replays only the later frames.
	resumed := m1StreamGet(srv, "/api/m3/tasks/t-1/runs/run-1/events", map[string]string{"Last-Event-ID": "2"})
	if resumed.err != nil {
		t.Fatalf("resume GET: %v", resumed.err)
	}
	if strings.Contains(resumed.body, "id: 1\n") || !strings.Contains(resumed.body, "id: 3\n") {
		t.Fatalf("resume body = %q", resumed.body)
	}
	recorded = agent.last(t)
	if got := recorded.query["after_seq"]; len(got) != 1 || got[0] != "2" {
		t.Fatalf("forwarded after_seq = %+v", recorded.query)
	}
	if got := recorded.header.Get("Last-Event-ID"); got != "2" {
		t.Fatalf("forwarded Last-Event-ID = %q", got)
	}
}

// TestM3RunEventsResumeUnavailable checks the shared resume answer.
func TestM3RunEventsResumeUnavailable(t *testing.T) {
	agent := newM3RouteFake(t)
	agent.events = func(w http.ResponseWriter, r *http.Request, path string) {
		writeM1FakeJSON(w, http.StatusConflict, `{"outcome":"resume_unavailable","snapshot_required":true,"after_seq":5}`)
	}
	srv := newHost(t, newTestKV(), agent.srv.URL)

	answer := m1StreamGet(srv, "/api/m3/tasks/t-1/runs/run-1/events?after_seq=5", nil)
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

// TestM3StopProxy checks the idempotent stop branches.
func TestM3StopProxy(t *testing.T) {
	tests := []struct {
		status     int
		body       string
		wantStatus int
		wantOut    string
		wantState  string
	}{
		{http.StatusAccepted, `{"outcome":"stop-requested","run":{"run_id":"run-1","state":"stopping"}}`, http.StatusAccepted, "stop-requested", "stopping"},
		{http.StatusOK, `{"outcome":"stopped","run":{"run_id":"run-1","state":"stopped"}}`, http.StatusOK, "stopped", "stopped"},
	}
	for _, tt := range tests {
		t.Run(tt.wantOut, func(t *testing.T) {
			agent := newM3RouteFake(t)
			agent.answer = func(method, path string, body []byte) (int, string) { return tt.status, tt.body }
			srv := newHost(t, newTestKV(), agent.srv.URL)
			status, body := call(t, srv, http.MethodPost, "/api/m3/tasks/t-1/runs/run-1/stop", map[string]any{"operation_id": "stop-1"})
			if status != tt.wantStatus || body["outcome"] != tt.wantOut {
				t.Fatalf("stop = %d %+v, want %d %s", status, body, tt.wantStatus, tt.wantOut)
			}
			run, _ := body["run"].(map[string]any)
			if run["run_id"] != "run-1" || run["state"] != tt.wantState {
				t.Fatalf("run = %+v", run)
			}
			recorded := agent.last(t)
			if recorded.path != "/m3/tasks/t-1/runs/run-1/stop" {
				t.Fatalf("forwarded path = %q", recorded.path)
			}
			var sent map[string]any
			_ = json.Unmarshal(recorded.body, &sent)
			if sent["operation_id"] != "stop-1" {
				t.Fatalf("forwarded stop body = %+v", sent)
			}
		})
	}
}

// TestM3UnknownTaskGap checks that a 404 gap answer stays a gap instead of
// becoming an invalid refusal or an empty task.
func TestM3UnknownTaskGap(t *testing.T) {
	agent := newM3RouteFake(t)
	agent.answer = func(method, path string, body []byte) (int, string) {
		return http.StatusNotFound, `{"outcome":"gap","gap":{"reason":"unknown_task"}}`
	}
	agent.events = func(w http.ResponseWriter, r *http.Request, path string) {
		writeM1FakeJSON(w, http.StatusNotFound, `{"outcome":"gap","gap":{"reason":"unknown_task"}}`)
	}
	srv := newHost(t, newTestKV(), agent.srv.URL)

	for _, path := range []string{
		"/api/m3/tasks/t-1",
		"/api/m3/tasks/t-1/candidate",
		"/api/m3/tasks/t-1/evidence",
		"/api/m3/tasks/t-1/runs/run-1",
	} {
		status, body := call(t, srv, http.MethodGet, path, nil)
		if status != http.StatusNotFound || body["outcome"] != "gap" {
			t.Fatalf("%s = %d %+v", path, status, body)
		}
		gap, _ := body["gap"].(map[string]any)
		if gap["reason"] != "unknown_task" {
			t.Fatalf("%s gap = %+v", path, gap)
		}
		if _, refused := body["refusal"]; refused {
			t.Fatalf("%s gap was reported as a refusal: %+v", path, body)
		}
	}
}

// TestM3TransportFailureIs502 checks the unknown branch when the Agent is gone
// after the startup handshake.
func TestM3TransportFailureIs502(t *testing.T) {
	agent := newM3RouteFake(t)
	agent.answer = func(method, path string, body []byte) (int, string) {
		return http.StatusOK, `{"outcome":"found","task":` + m3TaskDoc("t-1") + `}`
	}
	srv := newHost(t, newTestKV(), agent.srv.URL)
	agent.srv.Close()

	status, body := call(t, srv, http.MethodGet, "/api/m3/tasks/t-1", nil)
	if status != http.StatusBadGateway {
		t.Fatalf("status = %d %+v, want 502", status, body)
	}
	if body["outcome"] != "unknown" || body["stage"] != "agent-unreachable" || body["observed_at"] == "" {
		t.Fatalf("unknown branch = %+v", body)
	}
}

// TestM3FailsClosedWithoutInstance checks the instance binding: before the
// handshake fixed an instance id, every M3 route fails closed and forwards
// nothing.
func TestM3FailsClosedWithoutInstance(t *testing.T) {
	var (
		mu    sync.Mutex
		paths []string
	)
	agentSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		writeM1FakeJSON(w, http.StatusInternalServerError, `{"outcome":"unknown","stage":"storage"}`)
	}))
	t.Cleanup(agentSrv.Close)
	srv := newHost(t, newTestKV(), agentSrv.URL)

	status, body := call(t, srv, http.MethodGet, "/api/m3/tasks/t-1", nil)
	if status != http.StatusBadGateway {
		t.Fatalf("status = %d %+v, want 502", status, body)
	}
	code, reason := refusedBody(t, body)
	if code != "unavailable" || reason != "agent_instance_not_pinned" {
		t.Fatalf("refusal = %s/%s", code, reason)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, path := range paths {
		if strings.HasPrefix(path, "/m3/") {
			t.Fatalf("an M3 request was forwarded without an instance: %v", paths)
		}
	}
}

// TestM3NonAwaitingGatePassthrough checks that the gate is carried through, not
// hardcoded to the awaiting_review shape: a failed precheck keeps its reason and
// its not_run verification.
func TestM3NonAwaitingGatePassthrough(t *testing.T) {
	agent := newM3RouteFake(t)
	agent.answer = func(method, path string, body []byte) (int, string) {
		return http.StatusCreated, `{"outcome":"started","run":{` +
			`"run_id":"run-1","task_id":"t-1","state":"completed",` +
			`"gate":{"status":"precheck_failed","reason":"precheck_needs_human","verification":"not_run"},` +
			`"created_at":"2026-01-01T00:00:00Z","started_at":"2026-01-01T00:00:01Z","ended_at":"2026-01-01T00:00:09Z"}}`
	}
	srv := newHost(t, newTestKV(), agent.srv.URL)

	status, body := call(t, srv, http.MethodPost, "/api/m3/tasks/t-1/turns", map[string]any{
		"operation_id": "op-1", "instruction": "edit",
	})
	if status != http.StatusCreated {
		t.Fatalf("status = %d %+v", status, body)
	}
	run, _ := body["run"].(map[string]any)
	gate, _ := run["gate"].(map[string]any)
	if gate["status"] != "precheck_failed" || gate["reason"] != "precheck_needs_human" || gate["verification"] != "not_run" {
		t.Fatalf("gate = %+v, want precheck_failed/precheck_needs_human/not_run", gate)
	}
}

// TestM3RejectsUnsafeSegments checks the local request bounds and that nothing
// invalid reaches the Agent.
func TestM3RejectsUnsafeSegments(t *testing.T) {
	agent := newM3RouteFake(t)
	agent.answer = func(method, path string, body []byte) (int, string) {
		return http.StatusOK, `{"outcome":"found","task":` + m3TaskDoc("t-1") + `}`
	}
	srv := newHost(t, newTestKV(), agent.srv.URL)
	before := len(agent.business())

	cases := []struct {
		name   string
		method string
		path   string
		body   any
	}{
		{"open path task id", http.MethodPost, "/api/m3/tasks", map[string]any{"task_id": "../escape", "baseline_commit": "abc", "write_set": map[string]any{"allow": []string{"a"}}}},
		{"open missing baseline", http.MethodPost, "/api/m3/tasks", map[string]any{"task_id": "t-1", "write_set": map[string]any{"allow": []string{"a"}}}},
		{"get backslash id", http.MethodGet, "/api/m3/tasks/a%5Cb", nil},
		{"candidate backslash id", http.MethodGet, "/api/m3/tasks/a%5Cb/candidate", nil},
		{"turn missing operation", http.MethodPost, "/api/m3/tasks/t-1/turns", map[string]any{"instruction": "edit"}},
		{"turn blank instruction", http.MethodPost, "/api/m3/tasks/t-1/turns", map[string]any{"operation_id": "op-1", "instruction": "   "}},
		{"stop missing operation", http.MethodPost, "/api/m3/tasks/t-1/runs/run-1/stop", map[string]any{}},
		{"run backslash id", http.MethodGet, "/api/m3/tasks/t-1/runs/a%5Cb", nil},
		{"events backslash id", http.MethodGet, "/api/m3/tasks/t-1/runs/a%5Cb/events", nil},
		{"self-asserted query", http.MethodGet, "/api/m3/tasks/t-1?scope=other", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, body := call(t, srv, tc.method, tc.path, tc.body)
			if status != http.StatusBadRequest {
				t.Fatalf("%s = %d %+v, want 400", tc.name, status, body)
			}
			if code, _ := refusedBody(t, body); code != "invalid" {
				t.Fatalf("%s refusal = %+v", tc.name, body)
			}
		})
	}
	if len(agent.business()) != before {
		t.Fatalf("an invalid M3 request reached the Agent: %+v", agent.business())
	}
}

// TestM3EventsTruncationIsNotCompleted checks that a stream ending without a
// terminal event is never completed by this host.
func TestM3EventsTruncationIsNotCompleted(t *testing.T) {
	agent := newM3RouteFake(t)
	agent.events = func(w http.ResponseWriter, r *http.Request, path string) {
		writeM1Stream(w,
			m1Frame("turn.started", 1, m1EventDoc("run-1", "turn-1", 1, "turn.started", `{}`)),
			m1Frame("message.delta", 2, m1EventDoc("run-1", "turn-1", 2, "message.delta", `{}`)),
		)
	}
	srv := newHost(t, newTestKV(), agent.srv.URL)
	answer := m1StreamGet(srv, "/api/m3/tasks/t-1/runs/run-1/events", nil)
	if answer.err != nil {
		t.Fatalf("stream GET: %v", answer.err)
	}
	if strings.Contains(answer.body, "turn.completed") {
		t.Fatalf("host synthesized a terminal event: %q", answer.body)
	}
	if !strings.Contains(answer.body, "id: 2") {
		t.Fatalf("truncated body = %q", answer.body)
	}
}
