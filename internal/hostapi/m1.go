// SPDX-License-Identifier: Apache-2.0

package hostapi

import (
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	client "github.com/VERA-Toolkit/VERA-Client"
)

// The M1 routes are the local seam for one explicit turn: start a turn that
// references an accepted input operation, consume the run's SSE stream, stop a
// run, read one run, and read durable turn history. They forward to the Agent's
// M1 routes (the L1 half of the same contract) and keep only the minimum local
// bookkeeping this host already has:
//
//   - a session that is still an unbound draft has no Agent history and cannot
//     start a turn; its history read is an empty listed page and no Agent call;
//   - a bound draft id resolves to its Agent session id;
//   - every request carries the Agent instance id fixed at startup.
//
// Switching sessions, closing the page or reading history never sends a Stop:
// this file has no route that stops a run implicitly. A run is only stopped by
// an explicit POST /api/runs/{run_id}/stop.

const streamContentType = "text/event-stream"

// startTurnRequest is the whole body of POST /api/sessions/{id}/turns. It
// carries no content text: the turn references an accepted input operation.
type startTurnRequest struct {
	OperationID      string `json:"operation_id,omitempty"`
	InputOperationID string `json:"input_operation_id,omitempty"`
}

// stopRequest is the whole body of POST /api/runs/{id}/stop.
type stopRequest struct {
	OperationID string `json:"operation_id,omitempty"`
}

// turnView is the M1 turn document of the local seam. It mirrors the shared
// conformance fixture: ended_at is null while the turn is active, summary is
// empty until the turn ends.
type turnView struct {
	TurnID           string  `json:"turn_id"`
	RunID            string  `json:"run_id"`
	SessionID        string  `json:"session_id"`
	InputOperationID string  `json:"input_operation_id"`
	State            string  `json:"state"`
	CreatedAt        string  `json:"created_at"`
	StartedAt        string  `json:"started_at"`
	EndedAt          *string `json:"ended_at"`
	Summary          string  `json:"summary"`
}

func turnViewOf(turn client.TurnInfo) turnView {
	view := turnView{
		TurnID: turn.TurnID, RunID: turn.RunID, SessionID: turn.SessionID,
		InputOperationID: turn.InputOperationID, State: string(turn.State),
		CreatedAt: turn.CreatedAt, StartedAt: turn.StartedAt, Summary: turn.Summary,
	}
	if turn.EndedAt != "" {
		ended := turn.EndedAt
		view.EndedAt = &ended
	}
	return view
}

// messageView is one assistant message document of the M1 seam. A streaming
// message has empty text/digest and a null completed_at; it is never shown as a
// final answer.
type messageView struct {
	RunID       string  `json:"run_id,omitempty"`
	MessageID   string  `json:"message_id"`
	Role        string  `json:"role"`
	State       string  `json:"state"`
	Text        string  `json:"text"`
	Digest      string  `json:"digest"`
	Length      int     `json:"length"`
	CreatedAt   string  `json:"created_at"`
	CompletedAt *string `json:"completed_at"`
}

func messageViewOf(msg client.TurnMessage) messageView {
	view := messageView{
		RunID: msg.RunID, MessageID: msg.MessageID, Role: msg.Role, State: msg.State,
		Text: msg.Text, Digest: msg.Digest, Length: msg.Length, CreatedAt: msg.CreatedAt,
	}
	if msg.CompletedAt != "" {
		completed := msg.CompletedAt
		view.CompletedAt = &completed
	}
	return view
}

func messageViewsOf(messages []client.TurnMessage) []messageView {
	out := make([]messageView, 0, len(messages))
	for _, msg := range messages {
		out = append(out, messageViewOf(msg))
	}
	return out
}

// startTurnResponse is the started or replayed branch of POST
// /api/sessions/{id}/turns.
type startTurnResponse struct {
	Outcome string   `json:"outcome"`
	Turn    turnView `json:"turn"`
}

// turnRecordView is one history row.
type turnRecordView struct {
	Turn     turnView      `json:"turn"`
	Messages []messageView `json:"messages"`
}

// turnsResponse is the listed branch of GET /api/sessions/{id}/turns.
type turnsResponse struct {
	Outcome    string           `json:"outcome"`
	Turns      []turnRecordView `json:"turns"`
	HasMore    bool             `json:"has_more"`
	NextCursor *string          `json:"next_cursor"`
}

// runFoundResponse is the found branch of GET /api/runs/{id}.
type runFoundResponse struct {
	Outcome  string        `json:"outcome"`
	Turn     turnView      `json:"turn"`
	Messages []messageView `json:"messages"`
}

// gapResponse is the shared gap branch of the read routes.
type gapResponse struct {
	Outcome string          `json:"outcome"`
	Gap     *client.GapInfo `json:"gap"`
}

// resumeUnavailableResponse is the 409 answer when the requested replay point
// is outside the Agent's bounded window. The caller must read the history
// snapshot; no model or tool is re-run.
type resumeUnavailableResponse struct {
	Outcome          string `json:"outcome"`
	SnapshotRequired bool   `json:"snapshot_required"`
	AfterSeq         int64  `json:"after_seq,omitempty"`
}

// stopRunView is the run summary of a Stop answer.
type stopRunView struct {
	RunID string `json:"run_id"`
	State string `json:"state,omitempty"`
}

// stopResponse is one Stop answer: the outcome plus what the host knows about
// the run's state. A requested Stop never claims the run stopped.
type stopResponse struct {
	Outcome string      `json:"outcome"`
	Run     stopRunView `json:"run"`
}

// startTurn forwards one explicit turn start for an accepted input operation.
// The same operation id is an idempotent replay; a request without both
// identities is refused before anything is sent.
func (h *handler) startTurn(w http.ResponseWriter, r *http.Request) {
	if rejectSelfAssertedQuery(w, r) {
		return
	}
	sessionID := r.PathValue("id")
	if !validSessionSegment(sessionID) {
		writeRefused(w, http.StatusBadRequest, "invalid", "invalid_session_id")
		return
	}
	var req startTurnRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeRefused(w, http.StatusBadRequest, "invalid", "invalid_json")
		return
	}
	operationID := strings.TrimSpace(req.OperationID)
	inputOperationID := strings.TrimSpace(req.InputOperationID)
	if operationID == "" || inputOperationID == "" {
		writeRefused(w, http.StatusBadRequest, "invalid", "missing_field")
		return
	}
	if !validLabel(operationID) {
		writeRefused(w, http.StatusBadRequest, "invalid", "invalid_operation_id")
		return
	}
	if !validLabel(inputOperationID) {
		writeRefused(w, http.StatusBadRequest, "invalid", "invalid_input_operation_id")
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	sessionID, ok := h.resolveBoundSession(w, sessionID)
	if !ok {
		return
	}
	if !h.ensureAgentInstance(r.Context()) {
		writeRefused(w, http.StatusBadGateway, "unavailable", "agent_instance_not_pinned")
		return
	}
	result, err := h.host.StartTurn(r.Context(), sessionID, operationID, inputOperationID)
	if err != nil {
		writeTechnicalUnknown(w, http.StatusBadGateway, "agent-unreachable")
		return
	}
	switch result.Kind {
	case client.TurnStartStarted:
		status, outcome := http.StatusCreated, "started"
		if result.Replayed {
			status, outcome = http.StatusOK, "replayed"
		}
		writeJSON(w, status, startTurnResponse{Outcome: outcome, Turn: turnViewOf(result.Turn)})
	case client.TurnStartRefused:
		h.writeAgentRefusal(w, result.Refusal)
	default:
		writeTechnicalUnknown(w, http.StatusBadGateway, "agent-unreachable")
	}
}

// stopRun forwards one idempotent Stop request. The four honest outcomes stay
// distinct; a gap keeps the run unknown instead of claiming a stop.
func (h *handler) stopRun(w http.ResponseWriter, r *http.Request) {
	if rejectSelfAssertedQuery(w, r) {
		return
	}
	runID := r.PathValue("run_id")
	if !validSessionSegment(runID) {
		writeRefused(w, http.StatusBadRequest, "invalid", "invalid_run_id")
		return
	}
	var req stopRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeRefused(w, http.StatusBadRequest, "invalid", "invalid_json")
		return
	}
	operationID := strings.TrimSpace(req.OperationID)
	if operationID == "" {
		writeRefused(w, http.StatusBadRequest, "invalid", "missing_field")
		return
	}
	if !validLabel(operationID) {
		writeRefused(w, http.StatusBadRequest, "invalid", "invalid_operation_id")
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.ensureAgentInstance(r.Context()) {
		writeRefused(w, http.StatusBadGateway, "unavailable", "agent_instance_not_pinned")
		return
	}
	result, err := h.host.StopRun(r.Context(), runID, operationID)
	if err != nil {
		writeTechnicalUnknown(w, http.StatusBadGateway, "agent-unreachable")
		return
	}
	switch result.Kind {
	case client.StopRequested:
		writeJSON(w, http.StatusAccepted, stopResponse{Outcome: "stop-requested", Run: stopRunView{RunID: runID, State: stateOr(result.State, "stopping")}})
	case client.StopStopped:
		writeJSON(w, http.StatusOK, stopResponse{Outcome: "stopped", Run: stopRunView{RunID: runID, State: stateOr(result.State, "stopped")}})
	case client.StopAlreadyFinished:
		writeJSON(w, http.StatusOK, stopResponse{Outcome: "already-finished", Run: stopRunView{RunID: runID, State: string(result.State)}})
	case client.StopUnknownOutcome:
		writeJSON(w, http.StatusAccepted, stopResponse{Outcome: "stop-unknown", Run: stopRunView{RunID: runID, State: stateOr(result.State, "unknown")}})
	case client.StopGap:
		writeJSON(w, http.StatusOK, gapResponse{Outcome: "gap", Gap: &client.GapInfo{Reason: "unknown", Scope: "run"}})
	case client.StopRefused:
		h.writeAgentRefusal(w, result.Refusal)
	default:
		writeTechnicalUnknown(w, http.StatusBadGateway, "agent-unreachable")
	}
}

// getRun reads one durable run state and its messages. It never starts, resumes
// or stops a run.
func (h *handler) getRun(w http.ResponseWriter, r *http.Request) {
	if rejectSelfAssertedQuery(w, r) {
		return
	}
	runID := r.PathValue("run_id")
	if !validSessionSegment(runID) {
		writeRefused(w, http.StatusBadRequest, "invalid", "invalid_run_id")
		return
	}
	if !h.ensureAgentInstance(r.Context()) {
		writeRefused(w, http.StatusBadGateway, "unavailable", "agent_instance_not_pinned")
		return
	}
	result, err := h.host.GetRun(r.Context(), runID)
	if err != nil {
		writeTechnicalUnknown(w, http.StatusBadGateway, "agent-unreachable")
		return
	}
	switch result.Kind {
	case client.RunReadFound:
		writeJSON(w, http.StatusOK, runFoundResponse{Outcome: "found", Turn: turnViewOf(result.Turn), Messages: messageViewsOf(result.Messages)})
	case client.RunReadGap:
		writeJSON(w, http.StatusOK, gapResponse{Outcome: "gap", Gap: result.Gap})
	case client.RunReadRefused:
		h.writeAgentRefusal(w, result.Refusal)
	default:
		writeTechnicalUnknown(w, http.StatusBadGateway, "agent-unreachable")
	}
}

// listTurns reads one bounded page of durable turn history. An unbound draft
// has no Agent history: it is an empty listed page with zero Agent calls.
func (h *handler) listTurns(w http.ResponseWriter, r *http.Request) {
	if rejectSelfAssertedQuery(w, r) {
		return
	}
	sessionID := r.PathValue("id")
	if !validSessionSegment(sessionID) {
		writeRefused(w, http.StatusBadRequest, "invalid", "invalid_session_id")
		return
	}
	limit := 0
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 200 {
			writeRefused(w, http.StatusBadRequest, "invalid", "invalid_limit")
			return
		}
		limit = n
	}
	cursor := r.URL.Query().Get("cursor")

	draft, found, err := h.drafts.LoadDraft(sessionID)
	if err != nil {
		writeTechnicalUnknown(w, http.StatusServiceUnavailable, "storage")
		return
	}
	if found {
		if !draft.Bound() {
			writeJSON(w, http.StatusOK, turnsResponse{Outcome: "listed", Turns: []turnRecordView{}})
			return
		}
		sessionID = draft.BoundSessionID()
	}
	if !h.ensureAgentInstance(r.Context()) {
		writeRefused(w, http.StatusBadGateway, "unavailable", "agent_instance_not_pinned")
		return
	}
	result, err := h.host.ListTurns(r.Context(), sessionID, limit, cursor)
	if err != nil {
		writeTechnicalUnknown(w, http.StatusBadGateway, "agent-unreachable")
		return
	}
	switch result.Kind {
	case client.TurnListOK:
		rows := make([]turnRecordView, 0, len(result.Page.Turns))
		for _, record := range result.Page.Turns {
			rows = append(rows, turnRecordView{Turn: turnViewOf(record.Turn), Messages: messageViewsOf(record.Messages)})
		}
		out := turnsResponse{Outcome: "listed", Turns: rows, HasMore: result.Page.HasMore}
		if result.Page.NextCursor != "" {
			cursor := result.Page.NextCursor
			out.NextCursor = &cursor
		}
		writeJSON(w, http.StatusOK, out)
	case client.TurnListRefused:
		h.writeAgentRefusal(w, result.Refusal)
	default:
		writeTechnicalUnknown(w, http.StatusBadGateway, "agent-unreachable")
	}
}

// streamRunEvents forwards the run's SSE stream. It is a transparent proxy that
// only orders, dedupes and validates frames (the client library owns that); it
// never synthesizes a terminal event. A stream that ends without a terminal
// event is simply closed, so the consumer sees a truncated answer and treats the
// run as unknown. A resume point outside the Agent's replay window keeps the
// Agent's 409 resume_unavailable answer.
func (h *handler) streamRunEvents(w http.ResponseWriter, r *http.Request) {
	if rejectSelfAssertedQuery(w, r) {
		return
	}
	runID := r.PathValue("run_id")
	if !validSessionSegment(runID) {
		writeRefused(w, http.StatusBadRequest, "invalid", "invalid_run_id")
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
	open, err := h.host.OpenRunStream(r.Context(), runID, afterSeq, lastEventID)
	if err != nil {
		writeTechnicalUnknown(w, http.StatusBadGateway, "agent-unreachable")
		return
	}
	switch open.Kind {
	case client.StreamOpenResumeUnavailable:
		writeJSON(w, http.StatusConflict, resumeUnavailableResponse{Outcome: "resume_unavailable", SnapshotRequired: true, AfterSeq: open.AfterSeq})
		return
	case client.StreamOpenRefused:
		h.writeAgentRefusal(w, open.Refusal)
		return
	case client.StreamOpenIndeterminate:
		writeTechnicalUnknown(w, http.StatusBadGateway, "agent-unreachable")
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

// eventCursor reads the optional after_seq query and the EventSource
// Last-Event-ID header. A malformed after_seq is a 400, not a silent zero.
func eventCursor(w http.ResponseWriter, r *http.Request) (int64, string, bool) {
	afterSeq := int64(0)
	if raw := strings.TrimSpace(r.URL.Query().Get("after_seq")); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n < 0 {
			writeRefused(w, http.StatusBadRequest, "invalid", "invalid_after_seq")
			return 0, "", false
		}
		afterSeq = n
	}
	return afterSeq, strings.TrimSpace(r.Header.Get("Last-Event-ID")), true
}

// writeSSEEvent renders one validated event as an SSE frame whose id is the
// bare seq and whose event name is the envelope type.
func writeSSEEvent(w http.ResponseWriter, event client.RunEvent) error {
	raw, err := json.Marshal(event)
	if err != nil {
		return err
	}
	var b strings.Builder
	b.WriteString("id: ")
	b.WriteString(strconv.FormatInt(event.Seq, 10))
	b.WriteString("\n")
	b.WriteString("event: ")
	b.WriteString(string(event.Type))
	b.WriteString("\n")
	b.WriteString("data: ")
	b.Write(raw)
	b.WriteString("\n\n")
	_, err = io.WriteString(w, b.String())
	return err
}

// resolveBoundSession maps a bound draft id to its Agent session id. An unbound
// draft stays its own id: the Agent has no session for it and refuses the
// request, so this host does not invent one.
func (h *handler) resolveBoundSession(w http.ResponseWriter, sessionID string) (string, bool) {
	draft, found, err := h.drafts.LoadDraft(sessionID)
	if err != nil {
		writeTechnicalUnknown(w, http.StatusServiceUnavailable, "storage")
		return "", false
	}
	if found && draft.Bound() {
		return draft.BoundSessionID(), true
	}
	return sessionID, true
}

// writeAgentRefusal maps one Agent refusal. An instance mismatch is the L2
// fail-closed 502; every other branch keeps its closed code and status.
func (h *handler) writeAgentRefusal(w http.ResponseWriter, refusal *client.Refusal) {
	if client.AgentInstanceMismatch(refusal) {
		writeRefused(w, http.StatusBadGateway, "unavailable", "agent_instance_changed")
		return
	}
	if refusal == nil || refusal.Code == "" {
		writeRefused(w, http.StatusBadGateway, "unavailable", "agent_unreachable")
		return
	}
	writeRefused(w, refusalStatus(refusal.Code), refusal.Code, refusal.Reason)
}

// stateOr keeps a reported run state and falls back to the state implied by the
// Stop outcome when the Agent omitted it.
func stateOr(state client.RunState, fallback string) string {
	if state != "" {
		return string(state)
	}
	return fallback
}
