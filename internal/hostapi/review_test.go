// SPDX-License-Identifier: Apache-2.0

package hostapi

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	client "github.com/VERA-Toolkit/VERA-Client"
)

const (
	reviewTestManifestSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	reviewTestOtherSHA    = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// reviewAgentRequest is one request the review fake Agent received.
type reviewAgentRequest struct {
	method string
	path   string
	query  url.Values
	header http.Header
	body   []byte
}

// reviewFakeAgent is a scripted Agent development host for the M3 review routes.
type reviewFakeAgent struct {
	mu           sync.Mutex
	requests     []reviewAgentRequest
	healthStatus int
	healthBody   string
	create       func(body []byte) (int, string)
	read         func(taskID, manifestSHA, limit string) (int, string)
	srv          *httptest.Server
}

func newReviewFakeAgent(t *testing.T) *reviewFakeAgent {
	t.Helper()
	f := &reviewFakeAgent{}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *reviewFakeAgent) serve(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.requests = append(f.requests, reviewAgentRequest{
		method: r.Method, path: r.URL.Path, query: r.URL.Query(),
		header: r.Header.Clone(), body: raw,
	})
	f.mu.Unlock()

	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/health":
		status, body := f.healthStatus, f.healthBody
		if status == 0 {
			status, body = http.StatusOK, testAgentHealth
		}
		writeM1FakeJSON(w, status, body)
	case r.Method == http.MethodPost && r.URL.Path == "/review-decisions":
		if f.create == nil {
			writeM1FakeJSON(w, http.StatusInternalServerError, "{\"outcome\":\"unknown\",\"stage\":\"storage\"}")
			return
		}
		status, body := f.create(raw)
		writeM1FakeJSON(w, status, body)
	case r.Method == http.MethodGet && r.URL.Path == "/review-decisions":
		if f.read == nil {
			writeM1FakeJSON(w, http.StatusInternalServerError, "{\"outcome\":\"unknown\",\"stage\":\"storage\"}")
			return
		}
		status, body := f.read(r.URL.Query().Get("task_id"), r.URL.Query().Get("manifest_sha256"), r.URL.Query().Get("limit"))
		writeM1FakeJSON(w, status, body)
	default:
		writeM1FakeJSON(w, http.StatusNotFound, "{\"outcome\":\"refused\",\"refusal\":{\"code\":\"denied\",\"reason\":\"not_found\"}}")
	}
}

// businessRequests returns every request except the health handshake.
func (f *reviewFakeAgent) businessRequests() []reviewAgentRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]reviewAgentRequest, 0, len(f.requests))
	for _, req := range f.requests {
		if req.path != "/health" {
			out = append(out, req)
		}
	}
	return out
}

// requestPaths returns the path of every received request.
func (f *reviewFakeAgent) requestPaths() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.requests))
	for _, req := range f.requests {
		out = append(out, req.path)
	}
	return out
}

// reviewTestManifest is one candidate manifest document.
func reviewTestManifest(taskID string) map[string]any {
	return map[string]any{
		"schema_version":        1,
		"task_id":               taskID,
		"repo_ref":              "vera-agent",
		"baseline_commit":       "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1",
		"single_repo":           true,
		"gitlink_bump_included": false,
		"write_set_digest":      "sha256:ababababababababababababababababababababababababababababababababab",
		"write_set_allow":       []string{"internal/**"},
		"default_excluded":      []string{"build/**"},
		"files":                 []any{},
		"diff_sha256":           reviewTestOtherSHA,
		"diff_bytes":            10,
	}
}

// reviewEvidenceForClasses returns the first count mandatory classes as
// reference plus content packets.
func reviewEvidenceForClasses(count int) []map[string]any {
	kinds := []string{"candidate_baseline_diff", "precheck", "verification", "unknown_cleanup_cost", "limits_uncovered"}
	out := make([]map[string]any, 0, count)
	for i := 0; i < count && i < len(kinds); i++ {
		out = append(out, map[string]any{
			"kind":    kinds[i],
			"ref":     "ref:" + kinds[i],
			"content": "evidence content for " + kinds[i],
		})
	}
	return out
}

// reviewTestPacket is one local review write body.
func reviewTestPacket(taskID, decision string, classes int) map[string]any {
	return map[string]any{
		"operation_id":       "review-op-1",
		"candidate_manifest": reviewTestManifest(taskID),
		"evidence":           reviewEvidenceForClasses(classes),
		"decision":           decision,
		"reason":             "reviewed the five mandatory evidence classes",
	}
}

// reviewTestSummary is one history-page summary row.
func reviewTestSummary(taskID, manifestSHA, decision string) map[string]any {
	return map[string]any{
		"schema_version": 1,
		"decision_id":    "decision-1",
		"operation_id":   "review-op-1",
		"candidate": map[string]any{
			"task_id":          taskID,
			"baseline_commit":  "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1",
			"repo_ref":         "vera-agent",
			"write_set_digest": "sha256:ababababababababababababababababababababababababababababababababab",
			"diff_sha256":      reviewTestOtherSHA,
			"manifest_sha256":  manifestSHA,
		},
		"evidence_count": 5,
		"decision":       decision,
		"reason":         "reviewed",
		"actor":          "dev:local",
		"decided_at":     "2026-01-01T00:00:00Z",
		"record_sha256":  "sha256:ee",
	}
}

// reviewTestDecision is one durable decision document.
func reviewTestDecision(taskID, manifestSHA, decision string) map[string]any {
	return map[string]any{
		"schema_version": 1,
		"decision_id":    "decision-1",
		"operation_id":   "review-op-1",
		"request_sha256": "sha256:ff",
		"candidate": map[string]any{
			"task_id":          taskID,
			"baseline_commit":  "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1",
			"repo_ref":         "vera-agent",
			"write_set_digest": "sha256:ababababababababababababababababababababababababababababababababab",
			"diff_sha256":      reviewTestOtherSHA,
			"manifest_sha256":  manifestSHA,
		},
		"candidate_manifest": reviewTestManifest(taskID),
		"evidence":           reviewEvidenceForClasses(5),
		"decision":           decision,
		"reason":             "reviewed",
		"actor":              "dev:local",
		"decided_at":         "2026-01-01T00:00:00Z",
		"record_sha256":      "sha256:ee",
	}
}

// reviewJSON marshals one fake Agent answer.
func reviewJSON(t *testing.T, body map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal fake Agent body: %v", err)
	}
	return string(raw)
}

func reviewListBody(t *testing.T, taskID string, decisions []map[string]any) string {
	t.Helper()
	return reviewJSON(t, map[string]any{"outcome": "listed", "task_id": taskID, "decisions": decisions})
}

func reviewFoundBody(t *testing.T, decision map[string]any) string {
	t.Helper()
	return reviewJSON(t, map[string]any{"outcome": "found", "decision": decision})
}

func reviewWriteBody(t *testing.T, outcome string, decision map[string]any) string {
	t.Helper()
	return reviewJSON(t, map[string]any{"outcome": outcome, "decision": decision})
}

const reviewGapBody = "{\"outcome\":\"gap\",\"gap\":{\"reason\":\"unknown\",\"scope\":\"candidate\"}}"

func TestReviewCreateForwardsPacketAndShowsCreated(t *testing.T) {
	agent := newReviewFakeAgent(t)
	var forwarded map[string]any
	agent.create = func(body []byte) (int, string) {
		if err := json.Unmarshal(body, &forwarded); err != nil {
			t.Errorf("forwarded body is not JSON: %v (%s)", err, body)
		}
		return http.StatusCreated, reviewWriteBody(t, "created", reviewTestDecision("task-1", reviewTestManifestSHA, "accept"))
	}
	srv := newHost(t, newTestKV(), agent.srv.URL)

	status, body := call(t, srv, http.MethodPost, "/api/review-decisions", reviewTestPacket("task-1", "accept", 5))
	if status != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (%+v)", status, body)
	}
	if body["outcome"] != "created" {
		t.Fatalf("outcome = %v, want created", body["outcome"])
	}
	decision, _ := body["decision"].(map[string]any)
	if decision == nil || decision["decision_id"] != "decision-1" {
		t.Fatalf("decision = %v", body["decision"])
	}
	candidate, _ := decision["candidate"].(map[string]any)
	if candidate == nil || candidate["manifest_sha256"] != reviewTestManifestSHA {
		t.Fatalf("candidate = %v", decision["candidate"])
	}
	evidence, _ := decision["evidence"].([]any)
	if len(evidence) != 5 {
		t.Fatalf("evidence refs = %d, want 5", len(evidence))
	}
	if first, _ := evidence[0].(map[string]any); first == nil || first["content"] == "" {
		t.Fatalf("decision evidence carries no content: %v", evidence)
	}

	// The forwarded body carries exactly the Agent-accepted fields: no actor, no
	// task id and no decision time supplied by the browser.
	for key := range forwarded {
		switch key {
		case "operation_id", "candidate_manifest", "evidence", "decision", "reason":
		default:
			t.Fatalf("forwarded unknown field %q: %s", key, forwarded)
		}
	}
	if forwarded["operation_id"] != "review-op-1" || forwarded["decision"] != "accept" {
		t.Fatalf("forwarded = %v", forwarded)
	}
	manifest, _ := forwarded["candidate_manifest"].(map[string]any)
	if manifest == nil || manifest["task_id"] != "task-1" || manifest["baseline_commit"] == "" {
		t.Fatalf("forwarded candidate manifest = %v", forwarded["candidate_manifest"])
	}
	forwardedEvidence, _ := forwarded["evidence"].([]any)
	if len(forwardedEvidence) != 5 {
		t.Fatalf("forwarded evidence = %v, want 5 classes", forwarded["evidence"])
	}
	if first, _ := forwardedEvidence[0].(map[string]any); first == nil || first["content"] == "" {
		t.Fatalf("forwarded evidence carries no content: %v", forwardedEvidence)
	}

	requests := agent.businessRequests()
	if len(requests) != 1 {
		t.Fatalf("business requests = %d, want 1", len(requests))
	}
	req := requests[0]
	if req.method != http.MethodPost || req.path != "/review-decisions" {
		t.Fatalf("route = %s %s", req.method, req.path)
	}
	if got := req.header.Get("X-VERA-Agent-Instance"); got == "" {
		t.Fatal("forwarded review write carries no Agent instance header")
	}
}

func TestReviewAcceptRequiresFiveEvidenceClassesAndRejectReason(t *testing.T) {
	agent := newReviewFakeAgent(t)
	agent.create = func(body []byte) (int, string) {
		return http.StatusCreated, reviewWriteBody(t, "created", reviewTestDecision("task-1", reviewTestManifestSHA, "reject"))
	}
	srv := newHost(t, newTestKV(), agent.srv.URL)

	refused := func(body map[string]any, wantReason string) {
		t.Helper()
		status, answer := call(t, srv, http.MethodPost, "/api/review-decisions", body)
		if status != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400 (%+v)", status, answer)
		}
		code, reason := refusedBody(t, answer)
		if code != "invalid" || reason != wantReason {
			t.Fatalf("refusal = %s/%s, want invalid/%s", code, reason, wantReason)
		}
	}

	refused(reviewTestPacket("task-1", "accept", 4), "missing_evidence_class")

	noContent := reviewTestPacket("task-1", "accept", 5)
	refsOnly := make([]map[string]any, 0, 5)
	for _, item := range reviewEvidenceForClasses(5) {
		refsOnly = append(refsOnly, map[string]any{"kind": item["kind"], "ref": item["ref"]})
	}
	noContent["evidence"] = refsOnly
	refused(noContent, "missing_evidence_content")

	overContent := reviewTestPacket("task-1", "accept", 5)
	evidence := reviewEvidenceForClasses(5)
	evidence[1]["content"] = strings.Repeat("x", client.MaxReviewEvidenceContentBytes+1)
	overContent["evidence"] = evidence
	refused(overContent, "invalid_evidence_content")

	unknownKind := reviewTestPacket("task-1", "accept", 5)
	unknownKind["evidence"] = append(reviewEvidenceForClasses(4), map[string]any{"kind": "evidence_body", "ref": "body:1"})
	refused(unknownKind, "invalid_evidence_kind")

	emptyRef := reviewTestPacket("task-1", "accept", 5)
	emptyRef["evidence"] = append(reviewEvidenceForClasses(4), map[string]any{"kind": "limits_uncovered", "ref": "  "})
	refused(emptyRef, "invalid_evidence_ref")

	duplicate := reviewTestPacket("task-1", "accept", 5)
	duplicate["evidence"] = append(reviewEvidenceForClasses(5), map[string]any{"kind": "precheck", "ref": "ref:precheck"})
	refused(duplicate, "duplicate_evidence_ref")

	noReason := reviewTestPacket("task-1", "reject", 0)
	noReason["reason"] = ""
	refused(noReason, "missing_reason")

	noTask := reviewTestPacket("task-1", "accept", 5)
	noTask["candidate_manifest"] = map[string]any{"schema_version": 1}
	refused(noTask, "invalid_candidate_manifest")

	actorOverride := reviewTestPacket("task-1", "accept", 5)
	actorOverride["actor"] = "attacker"
	status, answer := call(t, srv, http.MethodPost, "/api/review-decisions", actorOverride)
	if status != http.StatusBadRequest {
		t.Fatalf("actor override status = %d, want 400 (%+v)", status, answer)
	}
	if code, _ := refusedBody(t, answer); code != "invalid" {
		t.Fatalf("actor override refusal = %s", code)
	}
	if got := len(agent.businessRequests()); got != 0 {
		t.Fatalf("business requests = %d; every refused packet must send nothing", got)
	}

	// A rejection with a reason needs no evidence and is forwarded.
	reject := reviewTestPacket("task-1", "reject", 0)
	reject["reason"] = "the diff exceeds the declared write set"
	status, answer = call(t, srv, http.MethodPost, "/api/review-decisions", reject)
	if status != http.StatusCreated {
		t.Fatalf("reject status = %d, want 201 (%+v)", status, answer)
	}
	if got := len(agent.businessRequests()); got != 1 {
		t.Fatalf("business requests after reject = %d, want 1", got)
	}
}

func TestReviewWriteReplayAndConflict(t *testing.T) {
	agent := newReviewFakeAgent(t)
	var replyStatus int
	var replyBody string
	agent.create = func(body []byte) (int, string) {
		return replyStatus, replyBody
	}
	srv := newHost(t, newTestKV(), agent.srv.URL)

	replyStatus = http.StatusOK
	replyBody = reviewWriteBody(t, "replayed", reviewTestDecision("task-1", reviewTestManifestSHA, "accept"))
	status, body := call(t, srv, http.MethodPost, "/api/review-decisions", reviewTestPacket("task-1", "accept", 5))
	if status != http.StatusOK || body["outcome"] != "replayed" {
		t.Fatalf("replay status/outcome = %d/%v", status, body["outcome"])
	}

	replyStatus = http.StatusConflict
	replyBody = "{\"outcome\":\"refused\",\"refusal\":{\"code\":\"conflict\",\"reason\":\"operation_mismatch\"}}"
	status, body = call(t, srv, http.MethodPost, "/api/review-decisions", reviewTestPacket("task-1", "accept", 5))
	if status != http.StatusConflict || body["outcome"] != "conflict" {
		t.Fatalf("conflict status/outcome = %d/%v", status, body["outcome"])
	}
	code, reason := refusedBody(t, body)
	if code != "conflict" || reason != "operation_mismatch" {
		t.Fatalf("conflict refusal = %s/%s", code, reason)
	}

	replyStatus = http.StatusBadRequest
	replyBody = "{\"outcome\":\"refused\",\"refusal\":{\"code\":\"invalid\",\"reason\":\"invalid_review_decision\"}}"
	status, body = call(t, srv, http.MethodPost, "/api/review-decisions", reviewTestPacket("task-1", "accept", 5))
	if status != http.StatusBadRequest || body["outcome"] != "refused" {
		t.Fatalf("agent refusal status/outcome = %d/%v", status, body["outcome"])
	}
	code, reason = refusedBody(t, body)
	if code != "invalid" || reason != "invalid_review_decision" {
		t.Fatalf("agent refusal = %s/%s", code, reason)
	}

	replyStatus = http.StatusServiceUnavailable
	replyBody = "{\"outcome\":\"unknown\",\"stage\":\"storage\"}"
	status, body = call(t, srv, http.MethodPost, "/api/review-decisions", reviewTestPacket("task-1", "accept", 5))
	if status != http.StatusBadGateway || body["outcome"] != "unknown" {
		t.Fatalf("storage failure status/outcome = %d/%v", status, body["outcome"])
	}
}

func TestReviewReadFoundGapStaleAndList(t *testing.T) {
	agent := newReviewFakeAgent(t)
	mode := "found"
	agent.read = func(taskID, manifestSHA, limit string) (int, string) {
		if manifestSHA == "" {
			switch mode {
			case "gap":
				return http.StatusOK, reviewListBody(t, taskID, []map[string]any{})
			case "stale":
				return http.StatusOK, reviewListBody(t, taskID, []map[string]any{
					reviewTestSummary(taskID, reviewTestOtherSHA, "accept"),
				})
			default:
				return http.StatusOK, reviewListBody(t, taskID, []map[string]any{
					reviewTestSummary(taskID, reviewTestManifestSHA, "accept"),
					reviewTestSummary(taskID, reviewTestOtherSHA, "reject"),
				})
			}
		}
		switch mode {
		case "found":
			return http.StatusOK, reviewFoundBody(t, reviewTestDecision(taskID, manifestSHA, "accept"))
		case "stale":
			return http.StatusOK, reviewGapBody
		default:
			return http.StatusOK, reviewGapBody
		}
	}
	srv := newHost(t, newTestKV(), agent.srv.URL)

	// found
	status, body := call(t, srv, http.MethodGet, "/api/review-decisions?task_id=task-1&manifest_sha256="+reviewTestManifestSHA, nil)
	if status != http.StatusOK || body["outcome"] != "found" {
		t.Fatalf("found status/outcome = %d/%v", status, body["outcome"])
	}

	// gap with no other decision for the task
	mode = "gap"
	status, body = call(t, srv, http.MethodGet, "/api/review-decisions?task_id=task-1&manifest_sha256="+reviewTestManifestSHA, nil)
	if status != http.StatusOK || body["outcome"] != "gap" {
		t.Fatalf("gap status/outcome = %d/%v", status, body["outcome"])
	}
	requests := agent.businessRequests()
	if len(requests) != 3 {
		t.Fatalf("business requests = %d, want found + by-candidate gap + one history probe", len(requests))
	}
	probe := requests[len(requests)-1]
	if probe.query.Get("manifest_sha256") != "" || probe.query.Get("limit") != "1" {
		t.Fatalf("gap probe query = %v; want the bounded task history read", probe.query)
	}

	// stale: the task has a decision bound to another candidate manifest
	mode = "stale"
	status, body = call(t, srv, http.MethodGet, "/api/review-decisions?task_id=task-1&manifest_sha256="+reviewTestManifestSHA, nil)
	if status != http.StatusOK || body["outcome"] != "stale" {
		t.Fatalf("stale status/outcome = %d/%v", status, body["outcome"])
	}
	stale, _ := body["stale"].(map[string]any)
	if stale == nil || stale["reason"] != "candidate_changed" || stale["requested_manifest_sha256"] != reviewTestManifestSHA || stale["recorded_manifest_sha256"] != reviewTestOtherSHA {
		t.Fatalf("stale = %v", body["stale"])
	}
	latest, _ := body["latest"].(map[string]any)
	if latest == nil || latest["decision_id"] != "decision-1" {
		t.Fatalf("stale latest = %v", body["latest"])
	}
	if latest["evidence_count"] != float64(5) {
		t.Fatalf("stale latest evidence_count = %v; want 5", latest["evidence_count"])
	}

	// history listing without a candidate digest
	mode = "found"
	status, body = call(t, srv, http.MethodGet, "/api/review-decisions?task_id=task-1", nil)
	if status != http.StatusOK || body["outcome"] != "listed" {
		t.Fatalf("list status/outcome = %d/%v", status, body["outcome"])
	}
	decisions, _ := body["decisions"].([]any)
	if len(decisions) != 2 {
		t.Fatalf("decisions = %d, want 2", len(decisions))
	}
	row, _ := decisions[0].(map[string]any)
	if _, ok := row["candidate_manifest"]; ok {
		t.Fatalf("history row carries the full candidate manifest: %v", row)
	}
	if _, ok := row["evidence"]; ok {
		t.Fatalf("history row carries the evidence content: %v", row)
	}
	if row["evidence_count"] != float64(5) {
		t.Fatalf("history row evidence_count = %v; want 5", row["evidence_count"])
	}
}

func TestReviewReadValidationAndAgentRefusals(t *testing.T) {
	agent := newReviewFakeAgent(t)
	agent.read = func(taskID, manifestSHA, limit string) (int, string) {
		return http.StatusForbidden, "{\"outcome\":\"refused\",\"refusal\":{\"code\":\"denied\",\"reason\":\"scope_mismatch\"}}"
	}
	srv := newHost(t, newTestKV(), agent.srv.URL)

	for _, tc := range []struct {
		path string
		want string
	}{
		{"/api/review-decisions", "missing_field"},
		{"/api/review-decisions?task_id=task-1&manifest_sha256=abc", "invalid_manifest_sha256"},
		{"/api/review-decisions?task_id=task-1&limit=0", "invalid_limit"},
		{"/api/review-decisions?task_id=task-1&limit=101", "invalid_limit"},
	} {
		status, body := call(t, srv, http.MethodGet, tc.path, nil)
		if status != http.StatusBadRequest {
			t.Fatalf("%s: status = %d, want 400 (%+v)", tc.path, status, body)
		}
		if code, reason := refusedBody(t, body); code != "invalid" || reason != tc.want {
			t.Fatalf("%s: refusal = %s/%s, want invalid/%s", tc.path, code, reason, tc.want)
		}
	}
	if got := len(agent.businessRequests()); got != 0 {
		t.Fatalf("business requests = %d; invalid reads must send nothing", got)
	}

	// An Agent refusal keeps its closed code and status.
	status, body := call(t, srv, http.MethodGet, "/api/review-decisions?task_id=task-1&manifest_sha256="+reviewTestManifestSHA, nil)
	if status != http.StatusForbidden {
		t.Fatalf("agent refusal status = %d, want 403 (%+v)", status, body)
	}
	if code, reason := refusedBody(t, body); code != "denied" || reason != "scope_mismatch" {
		t.Fatalf("agent refusal = %s/%s", code, reason)
	}
}

// TestReviewLocalBodyAndManifestBounds pins the local review body bound: a
// packet over the shared 2 MiB body bound is refused during decode, and a
// manifest over the 1 MiB domain bound is refused after decode, before any
// Agent request.
func TestReviewLocalBodyAndManifestBounds(t *testing.T) {
	agent := newReviewFakeAgent(t)
	agent.create = func(body []byte) (int, string) {
		return http.StatusCreated, reviewWriteBody(t, "created", reviewTestDecision("task-1", reviewTestManifestSHA, "accept"))
	}
	srv := newHost(t, newTestKV(), agent.srv.URL)

	overContent := reviewTestPacket("task-1", "accept", 5)
	evidence := reviewEvidenceForClasses(5)
	evidence[0]["content"] = strings.Repeat("x", client.MaxReviewRequestBytes)
	overContent["evidence"] = evidence
	status, body := call(t, srv, http.MethodPost, "/api/review-decisions", overContent)
	if status != http.StatusBadRequest {
		t.Fatalf("over-bound body status = %d, want 400 (%+v)", status, body)
	}

	overManifest := reviewTestPacket("task-1", "accept", 5)
	overManifest["candidate_manifest"] = strings.Repeat(" ", client.MaxReviewManifestBytes+1)
	status, body = call(t, srv, http.MethodPost, "/api/review-decisions", overManifest)
	if status != http.StatusBadRequest {
		t.Fatalf("over-bound manifest status = %d, want 400 (%+v)", status, body)
	}

	if got := len(agent.businessRequests()); got != 0 {
		t.Fatalf("business requests = %d; an unsendable packet must be refused locally", got)
	}
}

func TestReviewRoutesCallNoModelOrTool(t *testing.T) {
	agent := newReviewFakeAgent(t)
	agent.create = func(body []byte) (int, string) {
		return http.StatusCreated, reviewWriteBody(t, "created", reviewTestDecision("task-1", reviewTestManifestSHA, "accept"))
	}
	agent.read = func(taskID, manifestSHA, limit string) (int, string) {
		if manifestSHA == "" {
			return http.StatusOK, reviewListBody(t, taskID, []map[string]any{reviewTestSummary(taskID, reviewTestManifestSHA, "accept")})
		}
		return http.StatusOK, reviewFoundBody(t, reviewTestDecision(taskID, manifestSHA, "accept"))
	}
	srv := newHost(t, newTestKV(), agent.srv.URL)

	if status, body := call(t, srv, http.MethodPost, "/api/review-decisions", reviewTestPacket("task-1", "accept", 5)); status != http.StatusCreated {
		t.Fatalf("create status = %d (%+v)", status, body)
	}
	if status, body := call(t, srv, http.MethodGet, "/api/review-decisions?task_id=task-1&manifest_sha256="+reviewTestManifestSHA, nil); status != http.StatusOK {
		t.Fatalf("read status = %d (%+v)", status, body)
	}
	if status, body := call(t, srv, http.MethodGet, "/api/review-decisions?task_id=task-1", nil); status != http.StatusOK {
		t.Fatalf("list status = %d (%+v)", status, body)
	}

	for _, path := range agent.requestPaths() {
		if path != "/health" && path != "/review-decisions" {
			t.Fatalf("review routes called %q; the review surface must call no model, tool or other route", path)
		}
	}
	status, health := call(t, srv, http.MethodGet, "/api/health", nil)
	if status != http.StatusOK {
		t.Fatalf("health status = %d", status)
	}
	agentView, _ := health["agent"].(map[string]any)
	if agentView == nil || agentView["model_calls"] != float64(0) || agentView["tool_calls"] != float64(0) {
		t.Fatalf("health counters after review reads/writes = %v; review must add zero model/tool calls", health["agent"])
	}
}

func TestReviewPageShowsFiveClassesAndGating(t *testing.T) {
	agent := newReviewFakeAgent(t)
	srv := newHost(t, newTestKV(), agent.srv.URL)
	resp, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	page := string(raw)
	for _, needle := range []string{
		"id=\"review-heading\"",
		"id=\"review-manifest\"",
		"id=\"review-manifest-sha\"",
		"id=\"review-evidence-candidate_baseline_diff\"",
		"id=\"review-evidence-precheck\"",
		"id=\"review-evidence-verification\"",
		"id=\"review-evidence-unknown_cleanup_cost\"",
		"id=\"review-evidence-limits_uncovered\"",
		"id=\"review-evidence-content-candidate_baseline_diff\"",
		"id=\"review-evidence-content-precheck\"",
		"id=\"review-evidence-content-verification\"",
		"id=\"review-evidence-content-unknown_cleanup_cost\"",
		"id=\"review-evidence-content-limits_uncovered\"",
		"id=\"review-accept\"",
		"id=\"review-reject\"",
		"id=\"review-read\"",
		"id=\"review-history\"",
		"id=\"review-missing\"",
		"/api/review-decisions",
		"Incomplete evidence class(es)",
		"Accept is unavailable until every mandatory class",
		"reference + content",
		"without re-encoding it",
		"evidence content for this class",
	} {
		if !strings.Contains(page, needle) {
			t.Fatalf("page does not contain %q", needle)
		}
	}
}

// TestReviewPageReviewSummaryAndSharedClassContent pins the read-back display
// rules: a summary row (the history page or the stale branch's latest) carries
// evidence_count but no evidence array, so the page must render the count and
// never claim the decision recorded no evidence; within a full record, a class's
// second and later references share the recorded class content instead of being
// shown as a class with no recorded content.
func TestReviewPageReviewSummaryAndSharedClassContent(t *testing.T) {
	agent := newReviewFakeAgent(t)
	srv := newHost(t, newTestKV(), agent.srv.URL)
	resp, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	page := string(raw)

	start := strings.Index(page, "function renderReviewDecision(")
	if start < 0 {
		t.Fatal("the page no longer defines renderReviewDecision")
	}
	end := strings.Index(page[start:], "\nfunction renderReviewHistory(")
	if end < 0 {
		t.Fatal("renderReviewHistory no longer follows renderReviewDecision")
	}
	fn := page[start : start+end]

	// The summary branch is a separate first arm: it renders the persisted count,
	// says it is a summary and never makes the false "no evidence" claim.
	summaryStart := strings.Index(fn, "const evidenceCount = summary ?")
	emptyStart := strings.Index(fn, "} else if (evidence.length === 0) {")
	if summaryStart < 0 || emptyStart < summaryStart {
		t.Fatalf("renderReviewDecision no longer separates the summary branch from an empty full record")
	}
	summaryBranch := fn[summaryStart:emptyStart]
	for _, needle := range []string{
		"decision.evidence_count",
		"This row is a decision summary",
		"evidence reference(s)",
	} {
		if !strings.Contains(summaryBranch, needle) {
			t.Errorf("summary branch does not contain %q", needle)
		}
	}
	if strings.Contains(summaryBranch, "No evidence was recorded") {
		t.Error("summary branch still claims the decision recorded no evidence")
	}

	// A class's repeated references share the content of the class.
	for _, needle := range []string{
		"const contentKinds = new Set();",
		"contentKinds.has(kind)",
		"attached to the first reference of the class",
	} {
		if !strings.Contains(fn, needle) {
			t.Errorf("renderReviewDecision does not contain %q", needle)
		}
	}
	if !strings.Contains(fn, "This class has no recorded content.") {
		t.Error("a class with genuinely no recorded content is no longer reported")
	}

	// The stale branch passes the summary latest to the summary form.
	staleStart := strings.Index(page, "renderReviewDecision(latest, \"stale\",")
	if staleStart < 0 {
		t.Fatal("the stale branch no longer renders the latest decision")
	}
	staleEnd := strings.Index(page[staleStart:], ");")
	if staleEnd < 0 || !strings.Contains(page[staleStart:staleStart+staleEnd], ", true") {
		t.Fatalf("the stale branch does not use the summary form")
	}
}

// TestReviewGapKeepsGapWhenHistoryProbeFails pins the stale boundary: stale is
// derived only from a successful bounded history read. A failed probe keeps the
// Agent's own gap answer and never claims stale.
func TestReviewGapKeepsGapWhenHistoryProbeFails(t *testing.T) {
	agent := newReviewFakeAgent(t)
	agent.read = func(taskID, manifestSHA, limit string) (int, string) {
		if manifestSHA != "" {
			return http.StatusOK, reviewGapBody
		}
		return http.StatusServiceUnavailable, "{\"outcome\":\"unknown\",\"stage\":\"storage\"}"
	}
	srv := newHost(t, newTestKV(), agent.srv.URL)

	status, body := call(t, srv, http.MethodGet, "/api/review-decisions?task_id=task-1&manifest_sha256="+reviewTestManifestSHA, nil)
	if status != http.StatusOK || body["outcome"] != "gap" {
		t.Fatalf("status/outcome = %d/%v; want 200/gap when the history probe fails", status, body["outcome"])
	}
	requests := agent.businessRequests()
	if len(requests) != 2 {
		t.Fatalf("business requests = %d; want the by-candidate read plus one history probe", len(requests))
	}
	if got := requests[1].query.Get("limit"); got != "1" {
		t.Fatalf("history probe limit = %q; want 1", got)
	}
}

func TestReviewRoutesFailClosedWithoutInstance(t *testing.T) {
	agent := newReviewFakeAgent(t)
	agent.healthStatus = http.StatusInternalServerError
	agent.healthBody = "{\"outcome\":\"unknown\",\"stage\":\"storage\"}"
	srv := newHost(t, newTestKV(), agent.srv.URL)

	status, body := call(t, srv, http.MethodPost, "/api/review-decisions", reviewTestPacket("task-1", "accept", 5))
	if status != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 (%+v)", status, body)
	}
	code, reason := refusedBody(t, body)
	if code != "unavailable" || reason != "agent_instance_not_pinned" {
		t.Fatalf("refusal = %s/%s", code, reason)
	}
	if got := len(agent.businessRequests()); got != 0 {
		t.Fatalf("business requests = %d; the host must fail closed before sending", got)
	}
}

func TestReviewRouteTransportFailureIsUnknown(t *testing.T) {
	agent := newReviewFakeAgent(t)
	srv := newHost(t, newTestKV(), agent.srv.URL)
	agent.srv.Close()

	status, body := call(t, srv, http.MethodPost, "/api/review-decisions", reviewTestPacket("task-1", "accept", 5))
	if status != http.StatusBadGateway || body["outcome"] != "unknown" {
		t.Fatalf("status/outcome = %d/%v, want 502/unknown", status, body["outcome"])
	}
	if body["stage"] != "agent-unreachable" {
		t.Fatalf("stage = %v", body["stage"])
	}
}
