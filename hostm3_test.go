// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// m3Captured is one request the M3 fake Agent received.
type m3Captured struct {
	method   string
	path     string
	query    string
	body     string
	instance string
}

// m3FakeAgent is a scripted Agent development host for the /m3 wire. Each answer
// is a function so one test can change a branch without rebuilding the server.
type m3FakeAgent struct {
	mu       sync.Mutex
	captures []m3Captured
	answer   func(method, path string, body []byte) (int, string)
	srv      *httptest.Server
}

func newM3FakeAgent(t *testing.T) *m3FakeAgent {
	t.Helper()
	f := &m3FakeAgent{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.captures = append(f.captures, m3Captured{
			method: r.Method, path: r.URL.Path, query: r.URL.RawQuery,
			body: string(raw), instance: r.Header.Get(agentInstanceHeader),
		})
		answer := f.answer
		f.mu.Unlock()
		status, body := http.StatusInternalServerError, `{"outcome":"unknown","stage":"storage"}`
		if answer != nil {
			status, body = answer(r.Method, r.URL.Path, raw)
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *m3FakeAgent) setAnswer(fn func(method, path string, body []byte) (int, string)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answer = fn
}

func (f *m3FakeAgent) captured(t *testing.T) []m3Captured {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]m3Captured(nil), f.captures...)
}

func (f *m3FakeAgent) last(t *testing.T) m3Captured {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.captures) == 0 {
		t.Fatal("no request reached the M3 fake Agent")
	}
	return f.captures[len(f.captures)-1]
}

func newM3TestHost(t *testing.T, srv *httptest.Server) *HostClient {
	t.Helper()
	host, err := NewHostClient(srv.URL)
	if err != nil {
		t.Fatalf("NewHostClient: %v", err)
	}
	host.PinAgentInstance(testAgentInstance)
	return host
}

const m3TestDiffDigest = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

// m3EventDoc renders one restricted SSE event envelope for the task-bound run
// stream. It mirrors the Agent's runflow envelope: event_id is run_id + ":" + seq.
func m3EventDoc(runID, turnID string, seq int64, typ, payload string) string {
	return fmt.Sprintf(`{"event_id":"%s:%d","run_id":%q,"turn_id":%q,"seq":%d,"type":%q,"at":"2026-01-01T00:00:02Z","payload":%s}`,
		runID, seq, runID, turnID, seq, typ, payload)
}

// m3TaskJSON is one task view as the Agent renders it.
func m3TaskJSON(taskID string) string {
	return `{"task_id":"` + taskID + `","baseline_commit":"abc123","repo_ref":"vera-demo","write_set_digest":"sha256:1111","worktree_head":"abc123"}`
}

// m3RunJSON is one task-bound run with an awaiting_review / passed gate.
func m3RunJSON(taskID, runID string) string {
	return `{"run_id":"` + runID + `","task_id":"` + taskID + `","state":"completed","gate":{"status":"awaiting_review","verification":"passed"},"created_at":"2026-01-01T00:00:00Z","started_at":"2026-01-01T00:00:01Z","ended_at":"2026-01-01T00:00:09Z"}`
}

// TestM3TaskRoutesWireAndDecode checks the open, read and close requests and the
// decoded task facts field by field (AC1).
func TestM3TaskRoutesWireAndDecode(t *testing.T) {
	agent := newM3FakeAgent(t)
	agent.setAnswer(func(method, path string, body []byte) (int, string) {
		switch {
		case method == http.MethodPost && path == "/m3/tasks":
			return http.StatusCreated, `{"outcome":"opened","task":` + m3TaskJSON("t-1") + `}`
		case method == http.MethodGet && path == "/m3/tasks/t-1":
			return http.StatusOK, `{"outcome":"found","task":` + m3TaskJSON("t-1") + `}`
		case method == http.MethodDelete && path == "/m3/tasks/t-1":
			return http.StatusOK, `{"outcome":"closed"}`
		}
		return http.StatusNotFound, `{"outcome":"gap","gap":{"reason":"unknown_task"}}`
	})
	host := newM3TestHost(t, agent.srv)
	ctx := context.Background()

	opened, err := host.OpenM3Task(ctx, M3OpenTaskRequest{
		TaskID: "t-1", BaselineCommit: "abc123",
		WriteSet: M3WriteSet{Allow: []string{"greeting.go"}, Exclude: []string{"x/"}},
	})
	if err != nil || opened.Kind != M3OK || opened.Status != http.StatusCreated || opened.Outcome != "opened" {
		t.Fatalf("OpenM3Task = %+v, %v", opened, err)
	}
	want := M3Task{TaskID: "t-1", BaselineCommit: "abc123", RepoRef: "vera-demo", WriteSetDigest: "sha256:1111", WorktreeHead: "abc123"}
	if opened.Task != want {
		t.Fatalf("opened task = %+v, want %+v", opened.Task, want)
	}

	found, err := host.GetM3Task(ctx, "t-1")
	if err != nil || found.Kind != M3OK || found.Status != http.StatusOK || found.Outcome != "found" {
		t.Fatalf("GetM3Task = %+v, %v", found, err)
	}
	if found.Task != want {
		t.Fatalf("found task = %+v, want %+v", found.Task, want)
	}

	closed, err := host.CloseM3Task(ctx, "t-1")
	if err != nil || closed.Kind != M3OK || closed.Outcome != "closed" {
		t.Fatalf("CloseM3Task = %+v, %v", closed, err)
	}

	captures := agent.captured(t)
	if len(captures) != 3 {
		t.Fatalf("captures = %+v", captures)
	}
	wantBody := `{"task_id":"t-1","baseline_commit":"abc123","write_set":{"allow":["greeting.go"],"exclude":["x/"]}}`
	if captures[0].body != wantBody {
		t.Fatalf("open body = %q, want %q", captures[0].body, wantBody)
	}
	if captures[1].path != "/m3/tasks/t-1" || captures[2].path != "/m3/tasks/t-1" {
		t.Fatalf("task paths = %q / %q", captures[1].path, captures[2].path)
	}
	if captures[2].method != http.MethodDelete {
		t.Fatalf("close method = %q, want DELETE", captures[2].method)
	}
	for _, c := range captures {
		if c.instance != testAgentInstance {
			t.Fatalf("%s %s carried instance %q", c.method, c.path, c.instance)
		}
	}
}

// TestM3CandidateAndEvidenceDecode checks the diff text, digest/size and the five
// evidence classes pass through unchanged.
func TestM3CandidateAndEvidenceDecode(t *testing.T) {
	agent := newM3FakeAgent(t)
	agent.setAnswer(func(method, path string, body []byte) (int, string) {
		switch path {
		case "/m3/tasks/t-1/candidate":
			return http.StatusOK, `{"outcome":"found","candidate":{` +
				`"key":{"task_id":"t-1","baseline_commit":"abc123","repo_ref":"vera-demo","write_set_digest":"sha256:1111","diff_sha256":"` + m3TestDiffDigest + `","manifest_sha256":"bbbb"},` +
				`"manifest":{"schema_version":1,"task_id":"t-1"},"diff":"diff --git a/greeting.go b/greeting.go\n+hello\n","diff_sha256":"` + m3TestDiffDigest + `","diff_bytes":41,` +
				`"files":[{"path":"greeting.go","status":"modified","version":"v1"}]}}`
		case "/m3/tasks/t-1/evidence":
			return http.StatusOK, `{"outcome":"evidence","task_id":"t-1","candidate":{"task_id":"t-1","manifest_sha256":"bbbb"},"classes":{` +
				`"candidate_baseline_diff":{"status":"present","digest":"sha256:cccc","content":{"diff_sha256":"` + m3TestDiffDigest + `","diff_bytes":41}},` +
				`"precheck":{"status":"present","digest":"sha256:dddd","content":{"outcome":"passed"}},` +
				`"verification":{"status":"present","digest":"sha256:eeee","content":{"outcome":"passed"}},` +
				`"limits_uncovered":{"status":"missing"},` +
				`"unknown_cleanup_cost":{"status":"missing"}}}`
		}
		return http.StatusNotFound, `{"outcome":"gap","gap":{"reason":"unknown_task"}}`
	})
	host := newM3TestHost(t, agent.srv)
	ctx := context.Background()

	candidate, err := host.GetM3Candidate(ctx, "t-1")
	if err != nil || candidate.Kind != M3OK {
		t.Fatalf("GetM3Candidate = %+v, %v", candidate, err)
	}
	if candidate.Candidate.Diff != "diff --git a/greeting.go b/greeting.go\n+hello\n" {
		t.Fatalf("diff = %q", candidate.Candidate.Diff)
	}
	if candidate.Candidate.DiffSHA256 != m3TestDiffDigest || candidate.Candidate.DiffBytes != 41 {
		t.Fatalf("candidate digest/bytes = %q / %d", candidate.Candidate.DiffSHA256, candidate.Candidate.DiffBytes)
	}
	if len(candidate.Candidate.Key) == 0 || len(candidate.Candidate.Manifest) == 0 || len(candidate.Candidate.Files) == 0 {
		t.Fatalf("candidate raw documents were dropped: %+v", candidate.Candidate)
	}

	evidence, err := host.GetM3Evidence(ctx, "t-1")
	if err != nil || evidence.Kind != M3OK {
		t.Fatalf("GetM3Evidence = %+v, %v", evidence, err)
	}
	if evidence.Evidence.TaskID != "t-1" || len(evidence.Evidence.Candidate) == 0 {
		t.Fatalf("evidence header = %+v", evidence.Evidence)
	}
	wantStatus := map[string]string{
		"candidate_baseline_diff": "present", "precheck": "present",
		"verification": "present", "limits_uncovered": "missing", "unknown_cleanup_cost": "missing",
	}
	for name, status := range wantStatus {
		class, ok := evidence.Evidence.Classes[name]
		if !ok || class.Status != status {
			t.Fatalf("class %s = %+v", name, class)
		}
	}
	if evidence.Evidence.Classes["candidate_baseline_diff"].Digest != "sha256:cccc" {
		t.Fatalf("present class digest = %q", evidence.Evidence.Classes["candidate_baseline_diff"].Digest)
	}
	if evidence.Evidence.Classes["limits_uncovered"].Digest != "" || len(evidence.Evidence.Classes["limits_uncovered"].Content) != 0 {
		t.Fatalf("missing class gained evidence: %+v", evidence.Evidence.Classes["limits_uncovered"])
	}
	var content struct {
		Outcome string `json:"outcome"`
	}
	if err := json.Unmarshal(evidence.Evidence.Classes["precheck"].Content, &content); err != nil || content.Outcome != "passed" {
		t.Fatalf("precheck content = %s, %v", evidence.Evidence.Classes["precheck"].Content, err)
	}
}

// TestM3TurnRunAndStopDecode checks the task-bound run start, read and stop
// branches, including the gate three fields (AC2).
func TestM3TurnRunAndStopDecode(t *testing.T) {
	agent := newM3FakeAgent(t)
	agent.setAnswer(func(method, path string, body []byte) (int, string) {
		switch {
		case method == http.MethodPost && path == "/m3/tasks/t-1/turns":
			var req struct {
				OperationID string `json:"operation_id"`
			}
			_ = json.Unmarshal(body, &req)
			outcome, status := "started", http.StatusCreated
			if req.OperationID == "op-replay" {
				outcome, status = "replayed", http.StatusOK
			}
			return status, `{"outcome":"` + outcome + `","run":` + m3RunJSON("t-1", "run-1") + `}`
		case method == http.MethodGet && path == "/m3/tasks/t-1/runs/run-1":
			return http.StatusOK, `{"outcome":"found","run":` + m3RunJSON("t-1", "run-1") + `,"messages":[` +
				`{"message_id":"m1","run_id":"run-1","role":"assistant","state":"completed","text":"hi","digest":"sha256:aa","length":2,"created_at":"2026-01-01T00:00:03Z","completed_at":"2026-01-01T00:00:04Z"}]}`
		case method == http.MethodPost && path == "/m3/tasks/t-1/runs/run-1/stop":
			return http.StatusAccepted, `{"outcome":"stop-requested","run":{"run_id":"run-1","state":"stopping"}}`
		}
		return http.StatusNotFound, `{"outcome":"gap","gap":{"reason":"unknown_task"}}`
	})
	host := newM3TestHost(t, agent.srv)
	ctx := context.Background()

	started, err := host.StartM3Turn(ctx, "t-1", "op-1", "edit greeting")
	if err != nil || started.Kind != M3OK || started.Status != http.StatusCreated || started.Outcome != "started" {
		t.Fatalf("StartM3Turn = %+v, %v", started, err)
	}
	if started.Run.Gate == nil {
		t.Fatalf("started run has no gate: %+v", started.Run)
	}
	if started.Run.Gate.Status != "awaiting_review" || started.Run.Gate.Verification != "passed" {
		t.Fatalf("gate = %+v, want awaiting_review/passed", started.Run.Gate)
	}
	if started.Run.EndedAt == nil || *started.Run.EndedAt != "2026-01-01T00:00:09Z" {
		t.Fatalf("ended_at = %v", started.Run.EndedAt)
	}

	replayed, err := host.StartM3Turn(ctx, "t-1", "op-replay", "edit greeting")
	if err != nil || replayed.Kind != M3OK || replayed.Status != http.StatusOK || replayed.Outcome != "replayed" {
		t.Fatalf("replayed start = %+v, %v", replayed, err)
	}

	runRead, err := host.GetM3Run(ctx, "t-1", "run-1")
	if err != nil || runRead.Kind != M3OK || runRead.Run.Gate == nil {
		t.Fatalf("GetM3Run = %+v, %v", runRead, err)
	}
	if runRead.Run.Gate.Status != "awaiting_review" || runRead.Run.Gate.Verification != "passed" {
		t.Fatalf("read gate = %+v", runRead.Run.Gate)
	}
	if len(runRead.Messages) != 1 || runRead.Messages[0].Text != "hi" || runRead.Messages[0].CompletedAt == nil {
		t.Fatalf("messages = %+v", runRead.Messages)
	}

	stopped, err := host.StopM3Run(ctx, "t-1", "run-1", "stop-1")
	if err != nil || stopped.Kind != M3OK || stopped.Status != http.StatusAccepted || stopped.Outcome != "stop-requested" {
		t.Fatalf("StopM3Run = %+v, %v", stopped, err)
	}
	if stopped.RunID != "run-1" || stopped.State != "stopping" {
		t.Fatalf("stop run = %+v", stopped)
	}

	captures := agent.captured(t)
	if captures[0].path != "/m3/tasks/t-1/turns" || captures[0].body != `{"operation_id":"op-1","instruction":"edit greeting"}` {
		t.Fatalf("turn start request = %+v", captures[0])
	}
	if captures[3].body != `{"operation_id":"stop-1"}` {
		t.Fatalf("stop body = %q", captures[3].body)
	}
}

// TestM3RefusalsPreserved checks that the wider M3 refusal vocabulary keeps its
// code, reason and status instead of being re-classified.
func TestM3RefusalsPreserved(t *testing.T) {
	cases := []struct {
		name   string
		call   func(*HostClient) (M3Kind, int, *Refusal, error)
		status int
		code   string
		reason string
	}{
		{
			name: "not configured",
			call: func(h *HostClient) (M3Kind, int, *Refusal, error) {
				r, err := h.GetM3Task(context.Background(), "t-1")
				return r.Kind, r.Status, r.Refusal, err
			},
			status: http.StatusServiceUnavailable, code: "not_configured", reason: "m3_not_configured",
		},
		{
			name: "instance mismatch",
			call: func(h *HostClient) (M3Kind, int, *Refusal, error) {
				r, err := h.GetM3Task(context.Background(), "t-1")
				return r.Kind, r.Status, r.Refusal, err
			},
			status: http.StatusForbidden, code: "denied", reason: "instance_mismatch",
		},
		{
			name: "operation conflict",
			call: func(h *HostClient) (M3Kind, int, *Refusal, error) {
				r, err := h.StartM3Turn(context.Background(), "t-1", "op-1", "edit")
				return r.Kind, r.Status, r.Refusal, err
			},
			status: http.StatusConflict, code: "conflict", reason: "operation_mismatch",
		},
		{
			name: "cancelled",
			call: func(h *HostClient) (M3Kind, int, *Refusal, error) {
				r, err := h.GetM3Candidate(context.Background(), "t-1")
				return r.Kind, r.Status, r.Refusal, err
			},
			status: 499, code: "cancelled", reason: "request_cancelled",
		},
		{
			name: "scope mismatch",
			call: func(h *HostClient) (M3Kind, int, *Refusal, error) {
				r, err := h.GetM3Evidence(context.Background(), "t-1")
				return r.Kind, r.Status, r.Refusal, err
			},
			status: http.StatusForbidden, code: "denied", reason: "scope_mismatch",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			agent := newM3FakeAgent(t)
			agent.setAnswer(func(httpMethod, path string, body []byte) (int, string) {
				return tc.status, `{"outcome":"refused","refusal":{"code":"` + tc.code + `","reason":"` + tc.reason + `"}}`
			})
			host := newM3TestHost(t, agent.srv)
			kind, status, refusal, err := tc.call(host)
			if err != nil || kind != M3Refused || status != tc.status {
				t.Fatalf("kind/status = %v/%d, want refused/%d (%v)", kind, status, tc.status, err)
			}
			if refusal == nil || refusal.Code != tc.code || refusal.Reason != tc.reason {
				t.Fatalf("refusal = %+v, want %s/%s", refusal, tc.code, tc.reason)
			}
		})
	}
}

// TestM3GapIsNotRefusal checks that a 404 gap body stays a gap and is never read
// as an invalid refusal.
func TestM3GapIsNotRefusal(t *testing.T) {
	agent := newM3FakeAgent(t)
	agent.setAnswer(func(method, path string, body []byte) (int, string) {
		if strings.HasSuffix(path, "/stop") {
			return http.StatusOK, `{"outcome":"gap","gap":{"reason":"unknown","scope":"run"}}`
		}
		return http.StatusNotFound, `{"outcome":"gap","gap":{"reason":"unknown_task"}}`
	})
	host := newM3TestHost(t, agent.srv)
	ctx := context.Background()

	task, err := host.GetM3Task(ctx, "t-1")
	if err != nil || task.Kind != M3Gap || task.Status != http.StatusNotFound || task.Gap == nil || task.Gap.Reason != "unknown_task" {
		t.Fatalf("task gap = %+v, %v", task, err)
	}
	run, err := host.GetM3Run(ctx, "t-1", "run-1")
	if err != nil || run.Kind != M3Gap || run.Gap == nil || run.Gap.Reason != "unknown_task" {
		t.Fatalf("run gap = %+v, %v", run, err)
	}
	start, err := host.StartM3Turn(ctx, "t-1", "op-1", "edit")
	if err != nil || start.Kind != M3Gap {
		t.Fatalf("start gap = %+v, %v", start, err)
	}
	stop, err := host.StopM3Run(ctx, "t-1", "run-1", "stop-1")
	if err != nil || stop.Kind != M3Gap || stop.Gap == nil || stop.Gap.Scope != "run" {
		t.Fatalf("stop gap = %+v, %v", stop, err)
	}
}

// TestM3TechnicalFailureClassification checks that a non-refusal 5xx and an
// unreadable answer are indeterminate, and that a transport failure and an
// unpinned instance are the two error categories.
func TestM3TechnicalFailureClassification(t *testing.T) {
	agent := newM3FakeAgent(t)
	agent.setAnswer(func(method, path string, body []byte) (int, string) {
		if strings.HasSuffix(path, "/candidate") {
			return http.StatusServiceUnavailable, `{"outcome":"unknown","stage":"storage"}`
		}
		return http.StatusBadGateway, `not json`
	})
	host := newM3TestHost(t, agent.srv)

	candidate, err := host.GetM3Candidate(context.Background(), "t-1")
	if err != nil || candidate.Kind != M3Indeterminate || candidate.Status != http.StatusServiceUnavailable || candidate.UnknownStage != "storage" {
		t.Fatalf("candidate storage unknown = %+v, %v", candidate, err)
	}
	evidence, err := host.GetM3Evidence(context.Background(), "t-1")
	if err != nil || evidence.Kind != M3Indeterminate || evidence.Detail != "status_502" {
		t.Fatalf("evidence unreadable = %+v, %v", evidence, err)
	}

	// A transport failure is ErrAgentUnreachable on every method.
	dead := newM3FakeAgent(t)
	deadHost := newM3TestHost(t, dead.srv)
	dead.srv.Close()
	for name, call := range map[string]func() error{
		"open": func() error {
			_, err := deadHost.OpenM3Task(context.Background(), M3OpenTaskRequest{TaskID: "t", BaselineCommit: "abc"})
			return err
		},
		"get":       func() error { _, err := deadHost.GetM3Task(context.Background(), "t"); return err },
		"close":     func() error { _, err := deadHost.CloseM3Task(context.Background(), "t"); return err },
		"candidate": func() error { _, err := deadHost.GetM3Candidate(context.Background(), "t"); return err },
		"evidence":  func() error { _, err := deadHost.GetM3Evidence(context.Background(), "t"); return err },
		"turn":      func() error { _, err := deadHost.StartM3Turn(context.Background(), "t", "op", "edit"); return err },
		"run":       func() error { _, err := deadHost.GetM3Run(context.Background(), "t", "r"); return err },
		"stop":      func() error { _, err := deadHost.StopM3Run(context.Background(), "t", "r", "op"); return err },
	} {
		t.Run("transport "+name, func(t *testing.T) {
			if err := call(); !errors.Is(err, ErrAgentUnreachable) {
				t.Fatalf("%s error = %v, want ErrAgentUnreachable", name, err)
			}
		})
	}

	// Without a pinned instance nothing is sent at all.
	unpinned, err := NewHostClient(agent.srv.URL)
	if err != nil {
		t.Fatalf("NewHostClient: %v", err)
	}
	before := len(agent.captured(t))
	if _, err := unpinned.GetM3Task(context.Background(), "t-1"); !errors.Is(err, ErrAgentInstanceUnpinned) {
		t.Fatalf("unpinned get error = %v", err)
	}
	if len(agent.captured(t)) != before {
		t.Fatal("an unpinned request reached the Agent")
	}
}

// TestM3ValidationRejectsUnusableRequests checks the local argument bounds.
func TestM3ValidationRejectsUnusableRequests(t *testing.T) {
	agent := newM3FakeAgent(t)
	host := newM3TestHost(t, agent.srv)
	ctx := context.Background()

	unsafe := []string{"", ".", "..", "a/b", `a\b`, "a\nb"}
	for _, id := range unsafe {
		if _, err := host.GetM3Task(ctx, id); err == nil {
			t.Fatalf("GetM3Task(%q) accepted", id)
		}
		if _, err := host.GetM3Run(ctx, "t-1", id); err == nil {
			t.Fatalf("GetM3Run(%q) accepted", id)
		}
		if _, err := host.CloseM3Task(ctx, id); err == nil {
			t.Fatalf("CloseM3Task(%q) accepted", id)
		}
	}
	if _, err := host.OpenM3Task(ctx, M3OpenTaskRequest{TaskID: "t-1"}); err == nil {
		t.Fatal("OpenM3Task accepted an empty baseline")
	}
	if _, err := host.OpenM3Task(ctx, M3OpenTaskRequest{TaskID: "t-1", BaselineCommit: strings.Repeat("a", 257)}); err == nil {
		t.Fatal("OpenM3Task accepted an over-long baseline")
	}
	if _, err := host.StartM3Turn(ctx, "t-1", "", "edit"); err == nil {
		t.Fatal("StartM3Turn accepted an empty operation id")
	}
	if _, err := host.StartM3Turn(ctx, "t-1", "op-1", "  "); err == nil {
		t.Fatal("StartM3Turn accepted a blank instruction")
	}
	if _, err := host.StartM3Turn(ctx, "t-1", "op-1", strings.Repeat("x", 16<<10+1)); err == nil {
		t.Fatal("StartM3Turn accepted an over-long instruction")
	}
	if _, err := host.StopM3Run(ctx, "t-1", "run-1", ""); err == nil {
		t.Fatal("StopM3Run accepted an empty operation id")
	}
	if captures := agent.captured(t); len(captures) != 0 {
		t.Fatalf("an unusable request reached the Agent: %+v", captures)
	}
}

// TestM3RunStreamForwardsResumeAndGap checks the stream path, the resume point
// and the stream classification branches.
func TestM3RunStreamForwardsResumeAndGap(t *testing.T) {
	var (
		mu       sync.Mutex
		lastPath string
		lastSeq  string
		lastID   string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		lastPath = r.URL.Path
		lastSeq = r.URL.Query().Get("after_seq")
		lastID = r.Header.Get("Last-Event-ID")
		mu.Unlock()
		switch r.URL.Path {
		case "/m3/tasks/t-1/runs/run-1/events":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			frames := "id: 1\nevent: turn.started\ndata: " + m3EventDoc("run-1", "turn-1", 1, "turn.started", `{}`) + "\n\n" +
				"id: 2\nevent: turn.completed\ndata: " + m3EventDoc("run-1", "turn-1", 2, "turn.completed", `{}`) + "\n\n"
			if r.URL.Query().Get("after_seq") == "2" {
				frames = "id: 3\nevent: message.delta\ndata: " + m3EventDoc("run-1", "turn-1", 3, "message.delta", `{}`) + "\n\n" +
					"id: 4\nevent: turn.completed\ndata: " + m3EventDoc("run-1", "turn-1", 4, "turn.completed", `{}`) + "\n\n"
			}
			_, _ = io.WriteString(w, frames)
		case "/m3/tasks/t-1/runs/run-2/events":
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"outcome":"resume_unavailable","snapshot_required":true,"after_seq":5}`)
		case "/m3/tasks/t-1/runs/run-3/events":
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"outcome":"gap","gap":{"reason":"unknown_task"}}`)
		case "/m3/tasks/t-1/runs/run-4/events":
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"outcome":"refused","refusal":{"code":"not_configured","reason":"m3_runs_not_configured"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	host := newM3TestHost(t, srv)
	ctx := context.Background()

	opened, err := host.OpenM3RunStream(ctx, "t-1", "run-1", 0, "")
	if err != nil || opened.Kind != M3StreamOpened {
		t.Fatalf("OpenM3RunStream = %+v, %v", opened, err)
	}
	defer opened.Stream.Close()
	first, err := opened.Stream.Next()
	if err != nil || first.Kind != StreamItemEvent || first.Event.Seq != 1 || first.Event.Type != RunEventTurnStarted {
		t.Fatalf("first item = %+v, %v", first, err)
	}
	terminal, err := opened.Stream.Next()
	if err != nil || terminal.Event.Type != RunEventTurnCompleted || !opened.Stream.TerminalSeen() {
		t.Fatalf("terminal item = %+v, %v", terminal, err)
	}
	mu.Lock()
	if lastPath != "/m3/tasks/t-1/runs/run-1/events" || lastSeq != "" || lastID != "" {
		t.Fatalf("stream request = %q seq=%q id=%q", lastPath, lastSeq, lastID)
	}
	mu.Unlock()

	// A reconnect names the same resume point in the query and the header.
	resumed, err := host.OpenM3RunStream(ctx, "t-1", "run-1", 0, "2")
	if err != nil || resumed.Kind != M3StreamOpened {
		t.Fatalf("resumed OpenM3RunStream = %+v, %v", resumed, err)
	}
	defer resumed.Stream.Close()
	next, err := resumed.Stream.Next()
	if err != nil || next.Event.Seq != 3 {
		t.Fatalf("resumed first item = %+v, %v", next, err)
	}
	if _, err := resumed.Stream.Next(); err != nil || !resumed.Stream.TerminalSeen() {
		t.Fatalf("resumed terminal = %v", err)
	}
	mu.Lock()
	if lastSeq != "2" || lastID != "2" {
		t.Fatalf("resume request seq=%q id=%q", lastSeq, lastID)
	}
	mu.Unlock()

	resume, err := host.OpenM3RunStream(ctx, "t-1", "run-2", 5, "")
	if err != nil || resume.Kind != M3StreamResumeUnavailable || !resume.SnapshotRequired || resume.AfterSeq != 5 {
		t.Fatalf("resume answer = %+v, %v", resume, err)
	}
	gap, err := host.OpenM3RunStream(ctx, "t-1", "run-3", 0, "")
	if err != nil || gap.Kind != M3StreamGap || gap.Gap == nil || gap.Gap.Reason != "unknown_task" {
		t.Fatalf("gap answer = %+v, %v", gap, err)
	}
	refused, err := host.OpenM3RunStream(ctx, "t-1", "run-4", 0, "")
	if err != nil || refused.Kind != M3StreamRefused || refused.Status != http.StatusServiceUnavailable || refused.Refusal.Code != "not_configured" {
		t.Fatalf("refused answer = %+v, %v", refused, err)
	}
}
