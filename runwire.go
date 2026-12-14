// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
)

// The M1 turn/run seam is the Client's half of the M1 Client-Agent contract
// (docs/specs/first-batch-m1-client-agent-seam.md in the VERA repository). It
// adds five routes to the same loopback HostClient:
//
//	POST /sessions/{session_id}/turns   start one explicit turn that references
//	                                    an already-admitted input operation
//	GET  /runs/{run_id}/events          the per-run SSE event stream (see
//	                                    runstream.go)
//	POST /runs/{run_id}/stop            one idempotent Stop operation
//	GET  /runs/{run_id}                 one durable run state and its messages
//	GET  /sessions/{session_id}/turns   durable turn/message history
//
// The wire spellings below are this batch's Go-side placeholders, not a frozen
// encoding: the Agent module owns the same spellings until the contract freezes
// them. Nothing here contacts a model, a Router or a tool; every method is one
// bounded HTTP exchange and the caller decides what an unreadable answer means.
//
// The shared conformance fixtures (docs/contracts/m1-seam in the VERA
// repository) use the same shapes: a turn document with ended_at/summary, SSE
// payloads that carry no inline final text, and Stop answers of the form
// {"outcome":...,"run":{"run_id","state"}}.

// RunState is one M1 run state. The set is closed. A terminal state is the
// consumer's end state; it never moves again.
type RunState string

const (
	// RunStateTurnStarted means the run exists and the turn has started.
	RunStateTurnStarted RunState = "turn-started"
	// RunStateStreaming means assistant text is being produced.
	RunStateStreaming RunState = "streaming"
	// RunStateStopping means a Stop request was accepted but actual stopping is
	// not proven yet.
	RunStateStopping RunState = "stopping"
	// RunStateCompleted means the turn finished normally.
	RunStateCompleted RunState = "completed"
	// RunStateStopped means Stop took effect and the turn ended.
	RunStateStopped RunState = "stopped"
	// RunStateFailed means the turn failed.
	RunStateFailed RunState = "failed"
	// RunStateUnknown means the run could not be confirmed either way. It is
	// terminal for the consumer and is never auto-retried.
	RunStateUnknown RunState = "unknown"
)

// Valid reports whether s is one of the seven defined M1 run states.
func (s RunState) Valid() bool {
	switch s {
	case RunStateTurnStarted, RunStateStreaming, RunStateStopping,
		RunStateCompleted, RunStateStopped, RunStateFailed, RunStateUnknown:
		return true
	default:
		return false
	}
}

// Terminal reports whether s ends the consumer's run. completed, stopped,
// failed and unknown are terminal; the rest are active.
func (s RunState) Terminal() bool {
	switch s {
	case RunStateCompleted, RunStateStopped, RunStateFailed, RunStateUnknown:
		return true
	default:
		return false
	}
}

// RunEventType is the minimal VERA event type of one run stream. External
// protocols (for example AG-UI) are deliberately not mapped in this batch.
type RunEventType string

const (
	// RunEventTurnStarted means the run and turn were established.
	RunEventTurnStarted RunEventType = "turn.started"
	// RunEventMessageStarted means an assistant message began.
	RunEventMessageStarted RunEventType = "message.started"
	// RunEventMessageDelta carries an append-only text increment.
	RunEventMessageDelta RunEventType = "message.delta"
	// RunEventMessageCompleted carries the final digest and length. The final
	// text is a durable message fact, not an inline SSE field.
	RunEventMessageCompleted RunEventType = "message.completed"
	// RunEventTurnStopping means a Stop request was accepted.
	RunEventTurnStopping RunEventType = "turn.stopping"
	// RunEventTurnCompleted is the normal terminal event.
	RunEventTurnCompleted RunEventType = "turn.completed"
	// RunEventTurnStopped is the terminal event of a stopped turn.
	RunEventTurnStopped RunEventType = "turn.stopped"
	// RunEventTurnFailed is the terminal event of a failed turn.
	RunEventTurnFailed RunEventType = "turn.failed"
	// RunEventTurnUnknown is the terminal event of a run that cannot be
	// confirmed; the consumer keeps it unknown and never re-runs it.
	RunEventTurnUnknown RunEventType = "turn.unknown"
	// RunEventToolCallSettled records one settled tool proposal: the call id,
	// the tool, its disposition, the reason and the output reference. It is a
	// fact about the run and never a terminal event.
	RunEventToolCallSettled RunEventType = "tool_call.settled"
	// RunEventToolBatchSettled records the per-round batch summary: round,
	// call count, disposition spread and the partial flag.
	RunEventToolBatchSettled RunEventType = "tool_batch.settled"
)

// Valid reports whether t is one of the eleven defined event types.
func (t RunEventType) Valid() bool {
	switch t {
	case RunEventTurnStarted, RunEventMessageStarted, RunEventMessageDelta,
		RunEventMessageCompleted, RunEventTurnStopping, RunEventTurnCompleted,
		RunEventTurnStopped, RunEventTurnFailed, RunEventTurnUnknown,
		RunEventToolCallSettled, RunEventToolBatchSettled:
		return true
	default:
		return false
	}
}

// Terminal reports whether t ends the run stream. A run has at most one
// terminal event and it is always the last event.
func (t RunEventType) Terminal() bool {
	switch t {
	case RunEventTurnCompleted, RunEventTurnStopped, RunEventTurnFailed, RunEventTurnUnknown:
		return true
	default:
		return false
	}
}

// RunEvent is one event of the Agent's M1 SSE stream. Payload is the
// type-specific object; it is passed through, never interpreted here, and it
// carries no credential or provider frame. A tool settlement carries the
// recorded disposition, reason and output reference, never the tool arguments.
type RunEvent struct {
	EventID string          `json:"event_id,omitempty"`
	RunID   string          `json:"run_id"`
	TurnID  string          `json:"turn_id"`
	Seq     int64           `json:"seq"`
	Type    RunEventType    `json:"type"`
	At      string          `json:"at,omitempty"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

// TurnInfo is the durable conversation fact of one explicit turn: one
// already-admitted input operation, its 1:1 run, and the assistant message when
// one exists. Times are RFC 3339 UTC strings as the Agent stated them; EndedAt
// is empty while the turn is active.
type TurnInfo struct {
	TurnID           string
	RunID            string
	SessionID        string
	InputOperationID string
	State            RunState
	MessageID        string
	CreatedAt        string
	StartedAt        string
	EndedAt          string
	Summary          string
}

// TurnMessage is one assistant message fact of a turn. A streaming message
// carries no final text or digest; only a completed message does.
type TurnMessage struct {
	RunID       string
	MessageID   string
	Role        string
	State       string
	Text        string
	Digest      string
	Length      int
	CreatedAt   string
	CompletedAt string
}

// TurnRecord is one history row: the durable turn and its assistant messages.
type TurnRecord struct {
	Turn     TurnInfo
	Messages []TurnMessage
}

// TurnStartKind classifies one turn-start attempt by what this client can prove.
type TurnStartKind uint8

const (
	// TurnStartStarted means the host returned a turn (started or replayed).
	TurnStartStarted TurnStartKind = iota + 1
	// TurnStartRefused means the host returned a definite domain refusal, so
	// this operation did not start a turn.
	TurnStartRefused
	// TurnStartIndeterminate means the answer proves neither outcome.
	TurnStartIndeterminate
)

// TurnStartResult is the classified outcome of one turn-start attempt. Exactly
// one branch is used: Turn for TurnStartStarted, Refusal for TurnStartRefused,
// and UnknownStage or Detail otherwise. Replayed is true when the same input (or
// the same turn-start operation) already owned a turn and no model was called
// again.
type TurnStartResult struct {
	Kind         TurnStartKind
	Turn         TurnInfo
	Replayed     bool
	Refusal      *Refusal
	UnknownStage string
	Detail       string
}

// StopKind classifies one Stop attempt. The four honest run outcomes are kept
// separate from the transport branches: a requested Stop is not a stopped run.
type StopKind uint8

const (
	// StopRequested means the host reliably accepted the Stop, but actual
	// stopping is not proven yet. The run is stopping; a later turn.stopped
	// proves the stop.
	StopRequested StopKind = iota + 1
	// StopStopped means the run's terminal state is stopped.
	StopStopped
	// StopAlreadyFinished means the run was already terminal; its history was
	// not rewritten.
	StopAlreadyFinished
	// StopUnknownOutcome means the host cannot confirm either way. The caller
	// keeps the unknown and does not claim the run stopped.
	StopUnknownOutcome
	// StopGap means the host had no visible run for the reference. It is not a
	// claim that the run stopped.
	StopGap
	// StopRefused means the host returned a definite domain refusal.
	StopRefused
	// StopIndeterminate means the answer proves neither outcome.
	StopIndeterminate
)

// StopResult is the classified outcome of one Stop attempt. State is the run
// state the host reported with the answer, when it reported one; it is never
// invented from the outcome.
type StopResult struct {
	Kind         StopKind
	Outcome      string
	RunID        string
	OperationID  string
	State        RunState
	Refusal      *Refusal
	UnknownStage string
	Detail       string
}

// RunReadKind classifies one single-run read.
type RunReadKind uint8

const (
	// RunReadFound means the host returned one durable run state and its
	// messages.
	RunReadFound RunReadKind = iota + 1
	// RunReadGap means the host has no visible run for the reference. A gap
	// never proves the run never existed in another scope.
	RunReadGap
	// RunReadRefused means the host refused the query for a domain reason.
	RunReadRefused
	// RunReadIndeterminate means the answer could not be classified.
	RunReadIndeterminate
)

// RunReadResult is the classified outcome of one single-run read.
type RunReadResult struct {
	Kind         RunReadKind
	Turn         TurnInfo
	Messages     []TurnMessage
	Gap          *GapInfo
	Refusal      *Refusal
	UnknownStage string
	Detail       string
}

// TurnPage is one classified page of durable turn history. Turns is always
// non-nil for a successful page, so an empty history stays distinguishable from
// a failed read.
type TurnPage struct {
	Turns      []TurnRecord
	HasMore    bool
	NextCursor string
}

// TurnListKind classifies one history page.
type TurnListKind uint8

const (
	// TurnListOK means the host returned one readable history page.
	TurnListOK TurnListKind = iota + 1
	// TurnListRefused means the host refused the query for a domain reason.
	TurnListRefused
	// TurnListIndeterminate means the answer could not be classified.
	TurnListIndeterminate
)

// TurnListResult is the classified outcome of one history page.
type TurnListResult struct {
	Kind         TurnListKind
	Page         TurnPage
	Refusal      *Refusal
	UnknownStage string
	Detail       string
}

// startTurnBody is the whole body of POST /sessions/{id}/turns. It carries no
// content text: the turn references an already-admitted input operation and
// never re-admits or resends the body.
type startTurnBody struct {
	OperationID      string `json:"operation_id"`
	InputOperationID string `json:"input_operation_id"`
}

// stopRunBody is the whole body of POST /runs/{id}/stop.
type stopRunBody struct {
	OperationID string `json:"operation_id"`
}

// turnWire is the turn document of a turn-start answer, a run read and one
// history row.
type turnWire struct {
	TurnID           string   `json:"turn_id"`
	RunID            string   `json:"run_id"`
	SessionID        string   `json:"session_id"`
	InputOperationID string   `json:"input_operation_id"`
	State            RunState `json:"state"`
	MessageID        string   `json:"message_id,omitempty"`
	CreatedAt        string   `json:"created_at,omitempty"`
	StartedAt        string   `json:"started_at,omitempty"`
	EndedAt          string   `json:"ended_at,omitempty"`
	Summary          string   `json:"summary,omitempty"`
}

func (w turnWire) info() TurnInfo {
	return TurnInfo{
		TurnID: w.TurnID, RunID: w.RunID, SessionID: w.SessionID,
		InputOperationID: w.InputOperationID, State: w.State,
		MessageID: w.MessageID, CreatedAt: w.CreatedAt, StartedAt: w.StartedAt,
		EndedAt: w.EndedAt, Summary: w.Summary,
	}
}

// stopRunWire is the run object of a Stop answer.
type stopRunWire struct {
	RunID string   `json:"run_id"`
	State RunState `json:"state"`
}

// messageWire is one assistant message document. The history and run-read
// answers carry it; a streaming message has no final text or digest.
type messageWire struct {
	RunID       string `json:"run_id,omitempty"`
	MessageID   string `json:"message_id"`
	Role        string `json:"role"`
	State       string `json:"state"`
	Text        string `json:"text"`
	Digest      string `json:"digest"`
	Length      int    `json:"length"`
	CreatedAt   string `json:"created_at"`
	CompletedAt string `json:"completed_at"`
}

func (w messageWire) info() TurnMessage {
	return TurnMessage{
		RunID: w.RunID, MessageID: w.MessageID, Role: w.Role, State: w.State,
		Text: w.Text, Digest: w.Digest, Length: w.Length,
		CreatedAt: w.CreatedAt, CompletedAt: w.CompletedAt,
	}
}

// historyTurnWire is one row of GET /sessions/{id}/turns.
type historyTurnWire struct {
	Turn     turnWire      `json:"turn"`
	Messages []messageWire `json:"messages"`
}

// runEnvelope covers the discriminator and the branch fields of one M1 answer.
type runEnvelope struct {
	Outcome          string            `json:"outcome"`
	Turn             *turnWire         `json:"turn"`
	Run              *stopRunWire      `json:"run"`
	Messages         []messageWire     `json:"messages"`
	Turns            []historyTurnWire `json:"turns"`
	HasMore          bool              `json:"has_more"`
	NextCursor       string            `json:"next_cursor"`
	Refusal          *Refusal          `json:"refusal"`
	Stage            string            `json:"stage"`
	Gap              *GapInfo          `json:"gap"`
	SnapshotRequired bool              `json:"snapshot_required"`
	AfterSeq         int64             `json:"after_seq"`
}

// refusalWire keeps the refusal branch usable by the shared classifier.
func (e runEnvelope) refusalWire() wireEnvelope {
	return wireEnvelope{Outcome: e.Outcome, Refusal: e.Refusal}
}

// stageWire keeps the technical stage usable by the shared classifier.
func (e runEnvelope) stageWire() wireEnvelope {
	return wireEnvelope{Stage: e.Stage}
}

// StartTurn starts one explicit turn for an already-admitted input operation.
// It never resends the input body: the Agent resolves the operation id. The
// same operation id (or the same input operation) is an idempotent replay, so a
// caller retries with the same identities rather than new ones.
func (c *HostClient) StartTurn(ctx context.Context, sessionID, operationID, inputOperationID string) (TurnStartResult, error) {
	if err := validatePathSegment("session id", sessionID); err != nil {
		return TurnStartResult{}, err
	}
	if err := validateLabel("operation id", operationID); err != nil {
		return TurnStartResult{}, err
	}
	if err := validateLabel("input operation id", inputOperationID); err != nil {
		return TurnStartResult{}, err
	}
	body, err := json.Marshal(startTurnBody{OperationID: operationID, InputOperationID: inputOperationID})
	if err != nil {
		return TurnStartResult{}, fmt.Errorf("client sender: encode turn start: %w", err)
	}
	status, raw, err := c.do(ctx, http.MethodPost, c.endpoint("/sessions/"+sessionID+"/turns", nil), body, true)
	if err != nil {
		return TurnStartResult{}, err
	}
	return classifyTurnStart(status, raw, inputOperationID), nil
}

// StopRun asks the Agent to stop one run. The operation id makes the request
// idempotent, so a caller retries the same one. The result separates a
// requested Stop from an actually stopped run and from an already finished one.
func (c *HostClient) StopRun(ctx context.Context, runID, operationID string) (StopResult, error) {
	if err := validatePathSegment("run id", runID); err != nil {
		return StopResult{}, err
	}
	if err := validateLabel("operation id", operationID); err != nil {
		return StopResult{}, err
	}
	body, err := json.Marshal(stopRunBody{OperationID: operationID})
	if err != nil {
		return StopResult{}, fmt.Errorf("client sender: encode stop: %w", err)
	}
	status, raw, err := c.do(ctx, http.MethodPost, c.endpoint("/runs/"+runID+"/stop", nil), body, true)
	if err != nil {
		return StopResult{}, err
	}
	result := classifyStop(status, raw)
	result.RunID = runID
	result.OperationID = operationID
	return result, nil
}

// GetRun reads one durable run state and its assistant messages. It is a read:
// it does not start, resume or stop a run and it never retries anything.
func (c *HostClient) GetRun(ctx context.Context, runID string) (RunReadResult, error) {
	if err := validatePathSegment("run id", runID); err != nil {
		return RunReadResult{}, err
	}
	status, raw, err := c.do(ctx, http.MethodGet, c.endpoint("/runs/"+runID, nil), nil, true)
	if err != nil {
		return RunReadResult{}, err
	}
	return classifyRunRead(status, raw), nil
}

// ListTurns reads one bounded page of durable turn/message history for a
// session. limit 0 means the Agent's default; cursor is the Agent's opaque value
// from a previous page. A read never generates or completes a turn.
func (c *HostClient) ListTurns(ctx context.Context, sessionID string, limit int, cursor string) (TurnListResult, error) {
	if err := validatePathSegment("session id", sessionID); err != nil {
		return TurnListResult{}, err
	}
	if limit < 0 || limit > 200 {
		return TurnListResult{}, fmt.Errorf("client sender: history limit %d is outside 1..200", limit)
	}
	query := url.Values{}
	if limit > 0 {
		query.Set("limit", strconv.Itoa(limit))
	}
	if cursor != "" {
		query.Set("cursor", cursor)
	}
	status, raw, err := c.do(ctx, http.MethodGet, c.endpoint("/sessions/"+sessionID+"/turns", query), nil, true)
	if err != nil {
		return TurnListResult{}, err
	}
	return classifyTurnList(status, raw), nil
}

// classifyTurnStart maps one turn-start answer. A 2xx answer without a usable
// turn is indeterminate, never a silent success.
func classifyTurnStart(status int, raw []byte, inputOperationID string) TurnStartResult {
	var env runEnvelope
	_ = json.Unmarshal(raw, &env)
	if status >= 200 && status < 300 {
		if env.Outcome != "started" && env.Outcome != "replayed" {
			return TurnStartResult{Kind: TurnStartIndeterminate, UnknownStage: unknownStage(status, env.stageWire()), Detail: "missing_turn_outcome"}
		}
		if env.Turn == nil {
			return TurnStartResult{Kind: TurnStartIndeterminate, UnknownStage: unknownStage(status, env.stageWire()), Detail: "missing_turn"}
		}
		turn := env.Turn.info()
		if turn.RunID == "" || turn.TurnID == "" {
			return TurnStartResult{Kind: TurnStartIndeterminate, Detail: "missing_turn_identity"}
		}
		if turn.InputOperationID != "" && turn.InputOperationID != inputOperationID {
			return TurnStartResult{Kind: TurnStartIndeterminate, Detail: "turn_input_mismatch"}
		}
		if turn.State != "" && !turn.State.Valid() {
			return TurnStartResult{Kind: TurnStartIndeterminate, Detail: "unexpected_turn_state"}
		}
		return TurnStartResult{Kind: TurnStartStarted, Turn: turn, Replayed: env.Outcome == "replayed"}
	}
	if ref, refused := classifyRefusal(status, env.refusalWire()); refused {
		return TurnStartResult{Kind: TurnStartRefused, Refusal: ref}
	}
	return TurnStartResult{Kind: TurnStartIndeterminate, UnknownStage: unknownStage(status, env.stageWire()), Detail: statusCategory(status)}
}

// classifyStop maps one Stop answer to the four honest run outcomes, a gap, a
// refusal or an indeterminate result.
func classifyStop(status int, raw []byte) StopResult {
	var env runEnvelope
	_ = json.Unmarshal(raw, &env)
	state := RunState("")
	if env.Run != nil {
		state = env.Run.State
	}
	if status >= 200 && status < 300 {
		switch env.Outcome {
		case "stop-requested":
			return StopResult{Kind: StopRequested, Outcome: env.Outcome, State: state}
		case "stopped":
			return StopResult{Kind: StopStopped, Outcome: env.Outcome, State: state}
		case "already-finished":
			return StopResult{Kind: StopAlreadyFinished, Outcome: env.Outcome, State: state}
		case "stop-unknown":
			return StopResult{Kind: StopUnknownOutcome, Outcome: env.Outcome, State: state}
		case "gap":
			return StopResult{Kind: StopGap, Outcome: env.Outcome, Detail: "run_not_visible"}
		}
		return StopResult{Kind: StopIndeterminate, UnknownStage: unknownStage(status, env.stageWire()), Detail: "missing_stop_outcome"}
	}
	if ref, refused := classifyRefusal(status, env.refusalWire()); refused {
		return StopResult{Kind: StopRefused, Refusal: ref}
	}
	return StopResult{Kind: StopIndeterminate, UnknownStage: unknownStage(status, env.stageWire()), Detail: statusCategory(status)}
}

// classifyRunRead maps one single-run answer: a found turn plus its messages, a
// gap, a refusal or an indeterminate result.
func classifyRunRead(status int, raw []byte) RunReadResult {
	var env runEnvelope
	_ = json.Unmarshal(raw, &env)
	if status >= 200 && status < 300 {
		switch env.Outcome {
		case "found":
			if env.Turn == nil || env.Turn.RunID == "" {
				return RunReadResult{Kind: RunReadIndeterminate, Detail: "found_without_turn"}
			}
			turn := env.Turn.info()
			if turn.State != "" && !turn.State.Valid() {
				return RunReadResult{Kind: RunReadIndeterminate, Detail: "unexpected_run_state"}
			}
			return RunReadResult{Kind: RunReadFound, Turn: turn, Messages: messagesOf(env.Messages)}
		case "gap":
			if env.Gap == nil {
				return RunReadResult{Kind: RunReadIndeterminate, Detail: "gap_without_reason"}
			}
			return RunReadResult{Kind: RunReadGap, Gap: env.Gap}
		}
		return RunReadResult{Kind: RunReadIndeterminate, Detail: "missing_run_branch"}
	}
	if ref, refused := classifyRefusal(status, env.refusalWire()); refused {
		return RunReadResult{Kind: RunReadRefused, Refusal: ref}
	}
	return RunReadResult{Kind: RunReadIndeterminate, UnknownStage: unknownStage(status, env.stageWire()), Detail: statusCategory(status)}
}

// classifyTurnList maps one history answer. An empty turns array is a valid
// page; a 2xx body without the field is indeterminate.
func classifyTurnList(status int, raw []byte) TurnListResult {
	var env runEnvelope
	_ = json.Unmarshal(raw, &env)
	if status >= 200 && status < 300 {
		if env.Outcome != "listed" || env.Turns == nil {
			return TurnListResult{Kind: TurnListIndeterminate, Detail: "missing_turn_list"}
		}
		page := TurnPage{Turns: make([]TurnRecord, 0, len(env.Turns)), HasMore: env.HasMore, NextCursor: env.NextCursor}
		for _, row := range env.Turns {
			turn := row.Turn.info()
			if turn.RunID == "" || turn.TurnID == "" {
				return TurnListResult{Kind: TurnListIndeterminate, Detail: "turn_without_identity"}
			}
			if turn.State != "" && !turn.State.Valid() {
				return TurnListResult{Kind: TurnListIndeterminate, Detail: "unexpected_turn_state"}
			}
			page.Turns = append(page.Turns, TurnRecord{Turn: turn, Messages: messagesOf(row.Messages)})
		}
		return TurnListResult{Kind: TurnListOK, Page: page}
	}
	if ref, refused := classifyRefusal(status, env.refusalWire()); refused {
		return TurnListResult{Kind: TurnListRefused, Refusal: ref}
	}
	return TurnListResult{Kind: TurnListIndeterminate, UnknownStage: unknownStage(status, env.stageWire()), Detail: statusCategory(status)}
}

// messagesOf maps message documents and rejects a message without an id. An
// absent list is an empty list, never a nil that hides a read failure.
func messagesOf(wires []messageWire) []TurnMessage {
	out := make([]TurnMessage, 0, len(wires))
	for _, w := range wires {
		out = append(out, w.info())
	}
	return out
}
