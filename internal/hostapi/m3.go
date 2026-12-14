// SPDX-License-Identifier: Apache-2.0

package hostapi

import (
	"net/http"
	"strings"
	"time"

	client "github.com/VERA-Toolkit/VERA-Client"
)

// The /api/m3 routes are the local proxy of the Agent's controlled-change /m3
// surface (ticket #503, Leg 1). Every route is same-origin checked (the shared
// wrap), instance-bound (ensureAgentInstance), forwarded unchanged and answered
// with the Agent's own status, outcome and refusal. This file explains nothing
// about M3 semantics and holds no M3 state: it never caches a body, never
// recomputes a digest, never rewrites a gate (awaiting_review stays
// awaiting_review, verification passed stays passed) and never synthesizes a
// terminal event.
//
// The paths are the Agent's own /m3/tasks/... tree under /api. The task and run
// ids are bounded to one safe path segment here; the Agent owns the stricter
// token/UUID schema and its refusal is carried through.
//
// The M3 refusal vocabulary is wider than the L2 five codes: the Agent answers
// 503 not_configured for a disabled M3 surface, 499 cancelled, 403
// denied/scope_mismatch and 404 gap/unknown_task. Those statuses are preserved
// instead of being washed into a 400 or an empty task. Only
// denied/instance_mismatch is mapped to the shared fail-closed
// 502 unavailable/agent_instance_changed, because that request provably never
// reached the Agent's own state (same rule as the M1/M2 seam).

const (
	// maxM3BaselineBytes and maxM3InstructionBytes mirror the Agent's
	// open-request and turn-instruction bounds so an unusable body is a local
	// 400 instead of a wasted round trip.
	maxM3BaselineBytes    = 256
	maxM3InstructionBytes = 16 << 10
)

// m3OpenTaskRequest is the whole body of POST /api/m3/tasks. It carries only
// the request-supplied task fields; the target repository and the per-task run
// seam are host configuration the Agent owns.
type m3OpenTaskRequest struct {
	TaskID         string            `json:"task_id"`
	BaselineCommit string            `json:"baseline_commit"`
	WriteSet       client.M3WriteSet `json:"write_set"`
}

// m3TurnRequest is the whole body of POST /api/m3/tasks/{id}/turns.
type m3TurnRequest struct {
	OperationID string `json:"operation_id"`
	Instruction string `json:"instruction"`
}

// m3StopRequest is the whole body of POST /api/m3/tasks/{id}/runs/{rid}/stop.
type m3StopRequest struct {
	OperationID string `json:"operation_id"`
}

// m3TaskResponse is the opened or found branch of a task route.
type m3TaskResponse struct {
	Outcome string        `json:"outcome"`
	Task    client.M3Task `json:"task"`
}

// m3CloseResponse is the closed branch of DELETE /api/m3/tasks/{id}.
type m3CloseResponse struct {
	Outcome string `json:"outcome"`
}

// m3CandidateResponse is the found branch of the candidate route. The candidate
// carries the real diff text and the Agent's own digest/size; the route is the
// one M3 read that returns the diff.
type m3CandidateResponse struct {
	Outcome   string             `json:"outcome"`
	Candidate client.M3Candidate `json:"candidate"`
}

// m3RunStartResponse is the started or replayed branch of a turn start.
type m3RunStartResponse struct {
	Outcome string       `json:"outcome"`
	Run     client.M3Run `json:"run"`
}

// m3RunGetResponse is the found branch of a task-bound run read.
type m3RunGetResponse struct {
	Outcome  string             `json:"outcome"`
	Run      client.M3Run       `json:"run"`
	Messages []client.M3Message `json:"messages"`
}

// m3StopRunView is the run summary of one stop answer. A requested stop never
// claims the run stopped: state is what the Agent reported.
type m3StopRunView struct {
	RunID string `json:"run_id"`
	State string `json:"state"`
}

// m3StopResponse is one stop answer.
type m3StopResponse struct {
	Outcome string        `json:"outcome"`
	Run     m3StopRunView `json:"run"`
}

// openM3Task forwards one task open. The write set, baseline and id are the
// caller's; the Agent creates the detached worktree and owns every derived fact.
func (h *handler) openM3Task(w http.ResponseWriter, r *http.Request) {
	if rejectSelfAssertedQuery(w, r) {
		return
	}
	var req m3OpenTaskRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeRefused(w, http.StatusBadRequest, "invalid", "invalid_json")
		return
	}
	taskID := strings.TrimSpace(req.TaskID)
	if !validSessionSegment(taskID) {
		writeRefused(w, http.StatusBadRequest, "invalid", "invalid_task_id")
		return
	}
	baseline := strings.TrimSpace(req.BaselineCommit)
	if baseline == "" || len(baseline) > maxM3BaselineBytes {
		writeRefused(w, http.StatusBadRequest, "invalid", "invalid_baseline")
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.ensureAgentInstance(r.Context()) {
		writeRefused(w, http.StatusBadGateway, "unavailable", "agent_instance_not_pinned")
		return
	}
	result, err := h.host.OpenM3Task(r.Context(), client.M3OpenTaskRequest{
		TaskID: taskID, BaselineCommit: baseline, WriteSet: req.WriteSet,
	})
	if err != nil {
		writeTechnicalUnknown(w, http.StatusBadGateway, "agent-unreachable")
		return
	}
	h.writeM3TaskResult(w, result)
}

// getM3Task forwards one open-task read. The read never touches the worktree.
func (h *handler) getM3Task(w http.ResponseWriter, r *http.Request) {
	if rejectSelfAssertedQuery(w, r) {
		return
	}
	taskID := r.PathValue("id")
	if !validSessionSegment(taskID) {
		writeRefused(w, http.StatusBadRequest, "invalid", "invalid_task_id")
		return
	}
	if !h.ensureAgentInstance(r.Context()) {
		writeRefused(w, http.StatusBadGateway, "unavailable", "agent_instance_not_pinned")
		return
	}
	result, err := h.host.GetM3Task(r.Context(), taskID)
	if err != nil {
		writeTechnicalUnknown(w, http.StatusBadGateway, "agent-unreachable")
		return
	}
	h.writeM3TaskResult(w, result)
}

// closeM3Task forwards one task close. The Agent removes the worktree and drops
// the in-memory task; a failed cleanup keeps its own error branch.
func (h *handler) closeM3Task(w http.ResponseWriter, r *http.Request) {
	if rejectSelfAssertedQuery(w, r) {
		return
	}
	taskID := r.PathValue("id")
	if !validSessionSegment(taskID) {
		writeRefused(w, http.StatusBadRequest, "invalid", "invalid_task_id")
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.ensureAgentInstance(r.Context()) {
		writeRefused(w, http.StatusBadGateway, "unavailable", "agent_instance_not_pinned")
		return
	}
	result, err := h.host.CloseM3Task(r.Context(), taskID)
	if err != nil {
		writeTechnicalUnknown(w, http.StatusBadGateway, "agent-unreachable")
		return
	}
	switch result.Kind {
	case client.M3OK:
		writeJSON(w, result.Status, m3CloseResponse{Outcome: result.Outcome})
	case client.M3Gap:
		writeM3Gap(w, result.Status, result.Gap)
	case client.M3Refused:
		h.writeM3Refusal(w, result.Refusal, result.Status)
	default:
		writeM3Unknown(w, result.Status, result.UnknownStage)
	}
}

// getM3Candidate forwards one live-candidate read. The diff text and the
// Agent's digest/size are carried through unchanged.
func (h *handler) getM3Candidate(w http.ResponseWriter, r *http.Request) {
	if rejectSelfAssertedQuery(w, r) {
		return
	}
	taskID := r.PathValue("id")
	if !validSessionSegment(taskID) {
		writeRefused(w, http.StatusBadRequest, "invalid", "invalid_task_id")
		return
	}
	if !h.ensureAgentInstance(r.Context()) {
		writeRefused(w, http.StatusBadGateway, "unavailable", "agent_instance_not_pinned")
		return
	}
	result, err := h.host.GetM3Candidate(r.Context(), taskID)
	if err != nil {
		writeTechnicalUnknown(w, http.StatusBadGateway, "agent-unreachable")
		return
	}
	switch result.Kind {
	case client.M3OK:
		writeJSON(w, result.Status, m3CandidateResponse{Outcome: result.Outcome, Candidate: result.Candidate})
	case client.M3Gap:
		writeM3Gap(w, result.Status, result.Gap)
	case client.M3Refused:
		h.writeM3Refusal(w, result.Refusal, result.Status)
	default:
		writeM3Unknown(w, result.Status, result.UnknownStage)
	}
}

// getM3Evidence forwards one five-class evidence read. Every class keeps its own
// status, digest and content; a missing class never gains a digest on the way
// through.
func (h *handler) getM3Evidence(w http.ResponseWriter, r *http.Request) {
	if rejectSelfAssertedQuery(w, r) {
		return
	}
	taskID := r.PathValue("id")
	if !validSessionSegment(taskID) {
		writeRefused(w, http.StatusBadRequest, "invalid", "invalid_task_id")
		return
	}
	if !h.ensureAgentInstance(r.Context()) {
		writeRefused(w, http.StatusBadGateway, "unavailable", "agent_instance_not_pinned")
		return
	}
	result, err := h.host.GetM3Evidence(r.Context(), taskID)
	if err != nil {
		writeTechnicalUnknown(w, http.StatusBadGateway, "agent-unreachable")
		return
	}
	switch result.Kind {
	case client.M3OK:
		writeJSON(w, result.Status, result.Evidence)
	case client.M3Gap:
		writeM3Gap(w, result.Status, result.Gap)
	case client.M3Refused:
		h.writeM3Refusal(w, result.Refusal, result.Status)
	default:
		writeM3Unknown(w, result.Status, result.UnknownStage)
	}
}

// startM3Turn forwards one task-bound run start. The instruction is the admitted
// input text; the run view and its gate are returned as the Agent stated them.
func (h *handler) startM3Turn(w http.ResponseWriter, r *http.Request) {
	if rejectSelfAssertedQuery(w, r) {
		return
	}
	taskID := r.PathValue("id")
	if !validSessionSegment(taskID) {
		writeRefused(w, http.StatusBadRequest, "invalid", "invalid_task_id")
		return
	}
	var req m3TurnRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeRefused(w, http.StatusBadRequest, "invalid", "invalid_json")
		return
	}
	operationID := strings.TrimSpace(req.OperationID)
	if operationID == "" || !validLabel(operationID) {
		writeRefused(w, http.StatusBadRequest, "invalid", "invalid_operation_id")
		return
	}
	if strings.TrimSpace(req.Instruction) == "" || len(req.Instruction) > maxM3InstructionBytes {
		writeRefused(w, http.StatusBadRequest, "invalid", "invalid_instruction")
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.ensureAgentInstance(r.Context()) {
		writeRefused(w, http.StatusBadGateway, "unavailable", "agent_instance_not_pinned")
		return
	}
	result, err := h.host.StartM3Turn(r.Context(), taskID, operationID, req.Instruction)
	if err != nil {
		writeTechnicalUnknown(w, http.StatusBadGateway, "agent-unreachable")
		return
	}
	switch result.Kind {
	case client.M3OK:
		writeJSON(w, result.Status, m3RunStartResponse{Outcome: result.Outcome, Run: result.Run})
	case client.M3Gap:
		writeM3Gap(w, result.Status, result.Gap)
	case client.M3Refused:
		h.writeM3Refusal(w, result.Refusal, result.Status)
	default:
		writeM3Unknown(w, result.Status, result.UnknownStage)
	}
}

// getM3Run forwards one task-bound run read. The gate's status, reason and
// verification are carried through exactly, so awaiting_review and a passed
// verification never become a completed run.
func (h *handler) getM3Run(w http.ResponseWriter, r *http.Request) {
	if rejectSelfAssertedQuery(w, r) {
		return
	}
	taskID, runID, ok := m3RunPath(w, r)
	if !ok {
		return
	}
	if !h.ensureAgentInstance(r.Context()) {
		writeRefused(w, http.StatusBadGateway, "unavailable", "agent_instance_not_pinned")
		return
	}
	result, err := h.host.GetM3Run(r.Context(), taskID, runID)
	if err != nil {
		writeTechnicalUnknown(w, http.StatusBadGateway, "agent-unreachable")
		return
	}
	switch result.Kind {
	case client.M3OK:
		writeJSON(w, result.Status, m3RunGetResponse{Outcome: result.Outcome, Run: result.Run, Messages: result.Messages})
	case client.M3Gap:
		writeM3Gap(w, result.Status, result.Gap)
	case client.M3Refused:
		h.writeM3Refusal(w, result.Refusal, result.Status)
	default:
		writeM3Unknown(w, result.Status, result.UnknownStage)
	}
}

// streamM3RunEvents forwards the task-bound run's SSE stream. It is the same
// transparent proxy as the M1 stream: frames are validated by the client
// library, a truncated answer is simply closed and no terminal event is ever
// synthesized.
func (h *handler) streamM3RunEvents(w http.ResponseWriter, r *http.Request) {
	if rejectSelfAssertedQuery(w, r) {
		return
	}
	taskID, runID, ok := m3RunPath(w, r)
	if !ok {
		return
	}
	afterSeq, lastEventID, ok := eventCursor(w, r)
	if !ok {
		return
	}
	if !h.ensureAgentInstance(r.Context()) {
		writeRefused(w, http.StatusBadGateway, "unavailable", "agent_instance_not_pinned")
		return
	}
	open, err := h.host.OpenM3RunStream(r.Context(), taskID, runID, afterSeq, lastEventID)
	if err != nil {
		writeTechnicalUnknown(w, http.StatusBadGateway, "agent-unreachable")
		return
	}
	switch open.Kind {
	case client.M3StreamResumeUnavailable:
		writeJSON(w, http.StatusConflict, resumeUnavailableResponse{
			Outcome: "resume_unavailable", SnapshotRequired: true, AfterSeq: open.AfterSeq,
		})
		return
	case client.M3StreamGap:
		writeM3Gap(w, open.Status, open.Gap)
		return
	case client.M3StreamRefused:
		h.writeM3Refusal(w, open.Refusal, open.Status)
		return
	case client.M3StreamIndeterminate:
		writeM3Unknown(w, open.Status, open.UnknownStage)
		return
	}

	stream := open.Stream
	defer func() { _ = stream.Close() }()
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeTechnicalUnknown(w, http.StatusBadGateway, "agent-unreachable")
		return
	}
	// The stream lasts as long as the run does; the server's write timeout is
	// for bounded JSON answers. Clearing it is the explicit long-lived-stream
	// exception, not a general removal of the timeout.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
	w.Header().Set("Content-Type", streamContentType)
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	for {
		item, err := stream.Next()
		if err != nil {
			// EOF or a protocol failure both end the local answer. A truncated
			// stream stays visible as a missing terminal event, never as a
			// synthesized completion.
			return
		}
		if item.Kind != client.StreamItemEvent {
			// A gap or a resume-unavailable answer cannot continue this stream;
			// the consumer resynchronises from history or a new request.
			return
		}
		if err := writeSSEEvent(w, item.Event); err != nil {
			return
		}
		flusher.Flush()
		if item.Event.Type.Terminal() {
			return
		}
	}
}

// stopM3Run forwards one idempotent stop. A requested stop stays 202 and is
// never reported as stopped.
func (h *handler) stopM3Run(w http.ResponseWriter, r *http.Request) {
	if rejectSelfAssertedQuery(w, r) {
		return
	}
	taskID, runID, ok := m3RunPath(w, r)
	if !ok {
		return
	}
	var req m3StopRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeRefused(w, http.StatusBadRequest, "invalid", "invalid_json")
		return
	}
	operationID := strings.TrimSpace(req.OperationID)
	if operationID == "" || !validLabel(operationID) {
		writeRefused(w, http.StatusBadRequest, "invalid", "invalid_operation_id")
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.ensureAgentInstance(r.Context()) {
		writeRefused(w, http.StatusBadGateway, "unavailable", "agent_instance_not_pinned")
		return
	}
	result, err := h.host.StopM3Run(r.Context(), taskID, runID, operationID)
	if err != nil {
		writeTechnicalUnknown(w, http.StatusBadGateway, "agent-unreachable")
		return
	}
	switch result.Kind {
	case client.M3OK:
		writeJSON(w, result.Status, m3StopResponse{
			Outcome: result.Outcome,
			Run:     m3StopRunView{RunID: result.RunID, State: result.State},
		})
	case client.M3Gap:
		writeM3Gap(w, result.Status, result.Gap)
	case client.M3Refused:
		h.writeM3Refusal(w, result.Refusal, result.Status)
	default:
		writeM3Unknown(w, result.Status, result.UnknownStage)
	}
}

// m3RunPath reads and bounds the task and run ids of a task-bound run route.
func m3RunPath(w http.ResponseWriter, r *http.Request) (string, string, bool) {
	taskID := r.PathValue("id")
	if !validSessionSegment(taskID) {
		writeRefused(w, http.StatusBadRequest, "invalid", "invalid_task_id")
		return "", "", false
	}
	runID := r.PathValue("rid")
	if !validSessionSegment(runID) {
		writeRefused(w, http.StatusBadRequest, "invalid", "invalid_run_id")
		return "", "", false
	}
	return taskID, runID, true
}

// writeM3TaskResult writes the opened or found branch of an open/read answer.
func (h *handler) writeM3TaskResult(w http.ResponseWriter, result client.M3TaskResult) {
	switch result.Kind {
	case client.M3OK:
		writeJSON(w, result.Status, m3TaskResponse{Outcome: result.Outcome, Task: result.Task})
	case client.M3Gap:
		writeM3Gap(w, result.Status, result.Gap)
	case client.M3Refused:
		h.writeM3Refusal(w, result.Refusal, result.Status)
	default:
		writeM3Unknown(w, result.Status, result.UnknownStage)
	}
}

// writeM3Refusal writes one M3 refusal exactly as the Agent stated it, keeping
// the Agent's status class. The one exception is denied/instance_mismatch, which
// becomes the shared fail-closed 502 like every other seam.
func (h *handler) writeM3Refusal(w http.ResponseWriter, refusal *client.Refusal, upstreamStatus int) {
	if client.AgentInstanceMismatch(refusal) {
		writeRefused(w, http.StatusBadGateway, "unavailable", "agent_instance_changed")
		return
	}
	code, reason := "invalid", ""
	if refusal != nil {
		if refusal.Code != "" {
			code = refusal.Code
		}
		reason = refusal.Reason
	}
	status := upstreamStatus
	if status < 400 || status > 599 {
		status = refusalStatus(code)
	}
	writeRefused(w, status, code, reason)
}

// writeM3Gap writes the Agent's gap branch with its own status. A gap is a
// normal answer, never an empty object and never an error.
func writeM3Gap(w http.ResponseWriter, status int, gap *client.GapInfo) {
	if gap == nil {
		gap = &client.GapInfo{Reason: "unknown"}
	}
	if status < 200 || status > 599 {
		status = http.StatusOK
	}
	writeJSON(w, status, gapResponse{Outcome: "gap", Gap: gap})
}

// writeM3Unknown writes the technical-unknown branch of one M3 call. It keeps
// the Agent's status when it has one, and otherwise answers the 502
// agent-unreachable class.
func writeM3Unknown(w http.ResponseWriter, status int, stage string) {
	if status < 400 || status > 599 {
		status = http.StatusBadGateway
	}
	if stage == "" {
		stage = "agent-unreachable"
	}
	writeTechnicalUnknown(w, status, stage)
}
