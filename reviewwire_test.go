// SPDX-License-Identifier: Apache-2.0

package client

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

const (
	testReviewManifestSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testReviewOtherSHA    = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// reviewRecordJSON renders one durable review decision document.
func reviewRecordJSON(decisionID, taskID, manifestSHA, decision string) string {
	return "{\"schema_version\":1,\"decision_id\":\"" + decisionID + "\",\"operation_id\":\"op-1\"," +
		"\"request_sha256\":\"sha256:ff\",\"candidate\":{\"task_id\":\"" + taskID + "\"," +
		"\"baseline_commit\":\"a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1\"," +
		"\"repo_ref\":\"vera-agent\",\"write_set_digest\":\"sha256:ab\",\"diff_sha256\":\"" + testReviewOtherSHA + "\"," +
		"\"manifest_sha256\":\"" + manifestSHA + "\"}," +
		"\"candidate_manifest\":{\"schema_version\":1,\"task_id\":\"" + taskID + "\"}," +
		"\"evidence\":[{\"kind\":\"candidate_baseline_diff\",\"ref\":\"candidate:manifest\"}," +
		"{\"kind\":\"precheck\",\"ref\":\"precheck:result\"},{\"kind\":\"verification\",\"ref\":\"verification:run\"}," +
		"{\"kind\":\"unknown_cleanup_cost\",\"ref\":\"unresolved:registry\"}," +
		"{\"kind\":\"limits_uncovered\",\"ref\":\"limits:uncovered\"}]," +
		"\"decision\":\"" + decision + "\",\"reason\":\"reviewed\",\"actor\":\"dev:local\"," +
		"\"decided_at\":\"2026-01-01T00:00:00Z\",\"record_sha256\":\"sha256:ee\"}"
}

// reviewCandidateJSON is one minimal candidate manifest document.
func reviewCandidateJSON(taskID string) json.RawMessage {
	return json.RawMessage("{\"schema_version\":1,\"task_id\":\"" + taskID + "\"," +
		"\"repo_ref\":\"vera-agent\",\"baseline_commit\":\"a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1\"," +
		"\"single_repo\":true,\"write_set_digest\":\"sha256:ab\",\"diff_sha256\":\"" + testReviewOtherSHA + "\"," +
		"\"diff_bytes\":10,\"files\":[]}")
}

func TestReviewCreateWire(t *testing.T) {
	reply := "{\"outcome\":\"created\",\"decision\":" + reviewRecordJSON("d-1", "task-1", testReviewManifestSHA, "accept") + "}"
	host := newM1Host(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.Method != http.MethodPost || r.URL.Path != "/review-decisions" {
			t.Errorf("unexpected route %s %s", r.Method, r.URL.Path)
		}
		writeM1JSON(w, http.StatusCreated, reply)
	})
	client := host.client(t)

	result, err := client.CreateReviewDecision(t.Context(), ReviewCreateRequest{
		OperationID:       "op-1",
		CandidateManifest: reviewCandidateJSON("task-1"),
		Evidence:          []ReviewEvidenceRef{{Kind: "precheck", Ref: "precheck:result"}},
		Decision:          "accept",
		Reason:            "reviewed",
	})
	if err != nil {
		t.Fatalf("CreateReviewDecision: %v", err)
	}
	if result.Kind != ReviewWriteCreated || !reviewRecordUsable(result.Record) {
		t.Fatalf("result = %+v, want created with a usable record", result)
	}
	if result.Record.DecisionID != "d-1" || result.Record.Candidate.ManifestSHA256 != testReviewManifestSHA {
		t.Fatalf("record = %+v", result.Record)
	}

	req := host.last(t)
	if got := req.header.Get(agentInstanceHeader); got != "agent-test-1" {
		t.Fatalf("instance header = %q", got)
	}
	var sent reviewCreateBody
	if err := json.Unmarshal(req.body, &sent); err != nil {
		t.Fatalf("decode request body: %v (%s)", err, req.body)
	}
	if sent.OperationID != "op-1" || sent.Decision != "accept" || len(sent.Evidence) != 1 {
		t.Fatalf("request body = %+v", sent)
	}
	var sentManifest map[string]any
	if err := json.Unmarshal(sent.CandidateManifest, &sentManifest); err != nil {
		t.Fatalf("sent candidate manifest is not an object: %v", err)
	}
	if sentManifest["task_id"] != "task-1" {
		t.Fatalf("sent candidate manifest = %v", sentManifest)
	}
	if !strings.Contains(string(req.body), "\"candidate_manifest\"") {
		t.Fatalf("request body has no candidate manifest: %s", req.body)
	}
	if strings.Contains(string(req.body), "\"actor\"") || strings.Contains(string(req.body), "\"decided_at\"") {
		t.Fatalf("review write body must not carry an actor or decision time: %s", req.body)
	}
}

func TestReviewWriteReplayAndConflict(t *testing.T) {
	var reply string
	host := newM1Host(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		status := http.StatusOK
		if reply == "conflict" {
			status = http.StatusConflict
			reply = "{\"outcome\":\"refused\",\"refusal\":{\"code\":\"conflict\",\"reason\":\"operation_mismatch\"}}"
		}
		writeM1JSON(w, status, reply)
	})
	client := host.client(t)

	reply = "{\"outcome\":\"replayed\",\"decision\":" + reviewRecordJSON("d-1", "task-1", testReviewManifestSHA, "reject") + "}"
	result, err := client.CreateReviewDecision(t.Context(), ReviewCreateRequest{
		OperationID: "op-1", CandidateManifest: reviewCandidateJSON("task-1"), Decision: "reject", Reason: "no",
	})
	if err != nil {
		t.Fatalf("CreateReviewDecision replay: %v", err)
	}
	if result.Kind != ReviewWriteReplayed || result.Record == nil || result.Record.DecisionID != "d-1" {
		t.Fatalf("replay result = %+v", result)
	}

	reply = "conflict"
	result, err = client.CreateReviewDecision(t.Context(), ReviewCreateRequest{
		OperationID: "op-1", CandidateManifest: reviewCandidateJSON("task-1"), Decision: "accept",
	})
	if err != nil {
		t.Fatalf("CreateReviewDecision conflict: %v", err)
	}
	if result.Kind != ReviewWriteRefused || result.Refusal == nil || result.Refusal.Code != "conflict" || result.Refusal.Reason != "operation_mismatch" {
		t.Fatalf("conflict result = %+v", result)
	}
}

func TestReviewReadWire(t *testing.T) {
	var reply string
	host := newM1Host(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		if r.Method != http.MethodGet || r.URL.Path != "/review-decisions" {
			t.Errorf("unexpected route %s %s", r.Method, r.URL.Path)
		}
		writeM1JSON(w, http.StatusOK, reply)
	})
	client := host.client(t)

	reply = "{\"outcome\":\"found\",\"decision\":" + reviewRecordJSON("d-1", "task-1", testReviewManifestSHA, "accept") + "}"
	found, err := client.ReviewDecisionByCandidate(t.Context(), "task-1", testReviewManifestSHA)
	if err != nil {
		t.Fatalf("ReviewDecisionByCandidate: %v", err)
	}
	if found.Kind != ReviewReadFound || found.Record == nil || found.Record.DecisionID != "d-1" {
		t.Fatalf("found = %+v", found)
	}
	req := host.last(t)
	if got := req.query.Get("task_id"); got != "task-1" {
		t.Fatalf("task_id query = %q", got)
	}
	if got := req.query.Get("manifest_sha256"); got != testReviewManifestSHA {
		t.Fatalf("manifest_sha256 query = %q", got)
	}

	reply = "{\"outcome\":\"gap\",\"gap\":{\"reason\":\"unknown\",\"scope\":\"candidate\"}}"
	gap, err := client.ReviewDecisionByCandidate(t.Context(), "task-1", testReviewManifestSHA)
	if err != nil {
		t.Fatalf("ReviewDecisionByCandidate gap: %v", err)
	}
	if gap.Kind != ReviewReadGap || gap.Gap == nil || gap.Gap.Scope != "candidate" {
		t.Fatalf("gap = %+v", gap)
	}

	reply = "{\"outcome\":\"listed\",\"task_id\":\"task-1\",\"decisions\":[" + reviewRecordJSON("d-1", "task-1", testReviewManifestSHA, "accept") + "]}"
	list, err := client.ListReviewDecisions(t.Context(), "task-1", 5)
	if err != nil {
		t.Fatalf("ListReviewDecisions: %v", err)
	}
	if list.Kind != ReviewListOK || len(list.Records) != 1 || list.TaskID != "task-1" {
		t.Fatalf("list = %+v", list)
	}
	if got := host.last(t).query.Get("limit"); got != "5" {
		t.Fatalf("limit query = %q", got)
	}
}

func TestReviewWireRejectsUnusableInputBeforeSending(t *testing.T) {
	host := newM1Host(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		writeM1JSON(w, http.StatusInternalServerError, "{\"outcome\":\"unknown\"}")
	})
	client := host.client(t)

	cases := []struct {
		name string
		call func() error
	}{
		{"empty operation id", func() error {
			_, err := client.CreateReviewDecision(t.Context(), ReviewCreateRequest{
				CandidateManifest: reviewCandidateJSON("task-1"), Decision: "accept",
			})
			return err
		}},
		{"empty candidate manifest", func() error {
			_, err := client.CreateReviewDecision(t.Context(), ReviewCreateRequest{
				OperationID: "op-1", Decision: "accept",
			})
			return err
		}},
		{"unknown decision", func() error {
			_, err := client.CreateReviewDecision(t.Context(), ReviewCreateRequest{
				OperationID: "op-1", CandidateManifest: reviewCandidateJSON("task-1"), Decision: "maybe",
			})
			return err
		}},
		{"short manifest sha", func() error {
			_, err := client.ReviewDecisionByCandidate(t.Context(), "task-1", "abc")
			return err
		}},
		{"uppercase manifest sha", func() error {
			_, err := client.ReviewDecisionByCandidate(t.Context(), "task-1", strings.ToUpper(testReviewManifestSHA))
			return err
		}},
		{"empty task id", func() error {
			_, err := client.ListReviewDecisions(t.Context(), " ", 0)
			return err
		}},
		{"limit above bound", func() error {
			_, err := client.ListReviewDecisions(t.Context(), "task-1", MaxReviewDecisionListLimit+1)
			return err
		}},
	}
	for _, tc := range cases {
		if err := tc.call(); err == nil {
			t.Fatalf("%s: expected an error", tc.name)
		}
	}
	if got := host.count(); got != 0 {
		t.Fatalf("requests = %d; an unusable input must be refused before sending", got)
	}
}

func TestReviewWireUnpinnedInstanceSendsNothing(t *testing.T) {
	host := newM1Host(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
	})
	c, err := NewHostClient(host.srv.URL)
	if err != nil {
		t.Fatalf("NewHostClient: %v", err)
	}
	_, err = c.ListReviewDecisions(t.Context(), "task-1", 0)
	if err == nil || !strings.Contains(err.Error(), "no Agent instance id") {
		t.Fatalf("error = %v, want the fail-closed unpinned error", err)
	}
	if got := host.count(); got != 0 {
		t.Fatalf("requests = %d; an unpinned instance must send nothing", got)
	}
}

func TestReviewEvidenceClasses(t *testing.T) {
	kinds := ReviewEvidenceKinds()
	if len(kinds) != 5 {
		t.Fatalf("evidence classes = %v; want the five mandatory classes", kinds)
	}
	for _, kind := range []string{"candidate_baseline_diff", "precheck", "verification", "unknown_cleanup_cost", "limits_uncovered"} {
		if !IsReviewEvidenceKind(kind) {
			t.Fatalf("IsReviewEvidenceKind(%q) = false", kind)
		}
	}
	if IsReviewEvidenceKind("evidence_body") {
		t.Fatal("an unknown evidence kind must not be accepted")
	}
}
