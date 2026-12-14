// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// The M3 task surface is the Client's transparent proxy of the Agent's
// controlled-change /m3 routes (ticket #503, Leg 1). It forwards opening,
// reading and closing one task, the live candidate, the five-class evidence
// read, the task-bound run start/read/stop and the task-bound run SSE stream.
//
// This file is a proxy, not an interpreter: it carries the Agent's task, run and
// evidence facts unchanged (field for field), it never recomputes a digest,
// never caches a body, never rewrites a gate (awaiting_review stays
// awaiting_review, verification passed stays passed) and never synthesizes a
// terminal event. The Agent remains the only authority for M3 facts.
//
// The /m3 wire is a local development-host wire, not the frozen L2 contract, so
// its refusal vocabulary is wider than the L2 five codes: the Agent answers 503
// not_configured for a disabled M3 surface, 499 cancelled for a request the
// caller abandoned, 403 denied/scope_mismatch and 404 gap/unknown_task for a
// task it is not holding. Those branches are carried through as they are; only
// an instance mismatch is mapped to the same fail-closed 502 the M1/M2 seam
// uses, because that request provably never reached the Agent's own state.

const (
	// m3RouteTasks is the Agent's M3 task root. Every task-bound run route stays
	// inside it, exactly like the Agent's own registration.
	m3RouteTasks = "/m3/tasks"

	// m3MaxBaselineBytes bounds one baseline commit token. It mirrors the
	// Agent's open-request bound so an unusable request is refused before it is
	// sent.
	m3MaxBaselineBytes = 256

	// m3MaxInstructionBytes bounds one turn instruction. It mirrors the Agent's
	// m3MaxTurnInstructionBytes; the instruction is carried verbatim as the
	// admitted input text of the run.
	m3MaxInstructionBytes = 16 << 10
)

// M3WriteSet is the per-task write-set manifest carried by an open request. It
// is forwarded as given: the Agent owns pattern validation and the write-set
// digest.
type M3WriteSet struct {
	// Allow is the non-empty set of allowed worktree-relative path patterns.
	Allow []string `json:"allow"`
	// Exclude is the additional set of refused patterns.
	Exclude []string `json:"exclude"`
}

// M3OpenTaskRequest is the whole body of POST /m3/tasks.
type M3OpenTaskRequest struct {
	TaskID         string     `json:"task_id"`
	BaselineCommit string     `json:"baseline_commit"`
	WriteSet       M3WriteSet `json:"write_set"`
}

// M3Task is the bounded task view the Agent returns. worktree_head is the
// recorded baseline: M3 never commits inside the worktree, so the detached HEAD
// is the baseline by invariant.
type M3Task struct {
	TaskID         string `json:"task_id"`
	BaselineCommit string `json:"baseline_commit"`
	RepoRef        string `json:"repo_ref"`
	WriteSetDigest string `json:"write_set_digest"`
	WorktreeHead   string `json:"worktree_head"`
}

// M3RunGate is the automatic precheck -> verification outcome of one task-bound
// run. Verification is always present and carries the closed enum (passed,
// failed, error, not_run). Reason is a bounded machine-readable code, never model
// or provider text. The proxy never edits either value.
type M3RunGate struct {
	Status       string `json:"status"`
	Reason       string `json:"reason,omitempty"`
	Verification string `json:"verification"`
}

// M3Run is the bounded task-bound run document. Gate is present only for the
// latest run; ended_at is null while the run is active.
type M3Run struct {
	RunID     string     `json:"run_id"`
	TaskID    string     `json:"task_id"`
	State     string     `json:"state"`
	Gate      *M3RunGate `json:"gate,omitempty"`
	CreatedAt string     `json:"created_at"`
	StartedAt string     `json:"started_at"`
	EndedAt   *string    `json:"ended_at"`
}

// M3Message is one assistant message document of a task-bound run. A streaming
// message has empty text/digest and a null completed_at.
type M3Message struct {
	MessageID   string  `json:"message_id"`
	RunID       string  `json:"run_id"`
	Role        string  `json:"role"`
	State       string  `json:"state"`
	Text        string  `json:"text"`
	Digest      string  `json:"digest"`
	Length      int     `json:"length"`
	CreatedAt   string  `json:"created_at"`
	CompletedAt *string `json:"completed_at"`
}

// M3Candidate is the live candidate of one task. Key, Manifest and Files are
// kept as the Agent's own JSON documents so the proxy cannot drop or rename one
// of their fields; Diff is the real git diff text and DiffSHA256/DiffBytes are
// the Agent's recorded digest and size.
type M3Candidate struct {
	Key        json.RawMessage `json:"key"`
	Manifest   json.RawMessage `json:"manifest"`
	Diff       string          `json:"diff"`
	DiffSHA256 string          `json:"diff_sha256"`
	DiffBytes  int             `json:"diff_bytes"`
	Files      json.RawMessage `json:"files"`
}

// M3EvidenceClass is one of the five mandatory evidence classes. Status is the
// Agent's own value (present, missing, stale, unknown); Digest and Content are
// present only when the Agent supplied them, so a missing class never gains a
// digest or content on the way through.
type M3EvidenceClass struct {
	Status  string          `json:"status"`
	Digest  string          `json:"digest,omitempty"`
	Content json.RawMessage `json:"content,omitempty"`
}

// M3Evidence is the bounded five-class evidence read. The candidate is the
// Agent's CandidateKey document, passed through verbatim.
type M3Evidence struct {
	Outcome   string                     `json:"outcome"`
	TaskID    string                     `json:"task_id"`
	Candidate json.RawMessage            `json:"candidate"`
	Classes   map[string]M3EvidenceClass `json:"classes"`
}

// M3Kind classifies one M3 answer by what this client can prove.
type M3Kind uint8

const (
	// M3OK means the Agent answered the route's success branch.
	M3OK M3Kind = iota + 1
	// M3Gap means the Agent is not holding a visible M3 object for the
	// reference. A gap is a normal answer, not an error, and never proves the
	// object never existed in another process.
	M3Gap
	// M3Refused means the Agent returned a closed refusal, including the
	// disabled-surface 503 not_configured and the 499 cancelled branch. Status
	// is the Agent's status and is preserved by the local host.
	M3Refused
	// M3Indeterminate means the answer proves neither outcome.
	M3Indeterminate
)

// M3TaskResult is the classified outcome of an open or read of one task.
// Exactly one branch is used: Task for M3OK, Gap for M3Gap, Refusal for
// M3Refused, and UnknownStage or Detail otherwise. Outcome is the Agent's own
// discriminator (opened or found).
type M3TaskResult struct {
	Kind         M3Kind
	Status       int
	Outcome      string
	Task         M3Task
	Gap          *GapInfo
	Refusal      *Refusal
	UnknownStage string
	Detail       string
}

// M3CloseResult is the classified outcome of closing one task.
type M3CloseResult struct {
	Kind         M3Kind
	Status       int
	Outcome      string
	Gap          *GapInfo
	Refusal      *Refusal
	UnknownStage string
	Detail       string
}

// M3CandidateResult is the classified outcome of one live-candidate read.
type M3CandidateResult struct {
	Kind         M3Kind
	Status       int
	Outcome      string
	Candidate    M3Candidate
	Gap          *GapInfo
	Refusal      *Refusal
	UnknownStage string
	Detail       string
}

// M3EvidenceResult is the classified outcome of one five-class evidence read.
type M3EvidenceResult struct {
	Kind         M3Kind
	Status       int
	Evidence     M3Evidence
	Gap          *GapInfo
	Refusal      *Refusal
	UnknownStage string
	Detail       string
}

// M3TurnStartResult is the classified outcome of starting one task-bound run.
// Outcome distinguishes a fresh start from an idempotent replay.
type M3TurnStartResult struct {
	Kind         M3Kind
	Status       int
	Outcome      string
	Run          M3Run
	Gap          *GapInfo
	Refusal      *Refusal
	UnknownStage string
	Detail       string
}

// M3RunReadResult is the classified outcome of one task-bound run read. It
// carries the durable run facts plus its messages; it never triggers execution,
// precheck or verification.
type M3RunReadResult struct {
	Kind         M3Kind
	Status       int
	Outcome      string
	Run          M3Run
	Messages     []M3Message
	Gap          *GapInfo
	Refusal      *Refusal
	UnknownStage string
	Detail       string
}

// M3StopResult is the classified outcome of one idempotent stop. Outcome is the
// Agent's own value (stop-requested, stopped, already-finished, stop-unknown);
// a requested stop never claims the run stopped.
type M3StopResult struct {
	Kind         M3Kind
	Status       int
	Outcome      string
	RunID        string
	State        string
	Gap          *GapInfo
	Refusal      *Refusal
	UnknownStage string
	Detail       string
}

// M3StreamOpenKind classifies one attempt to open a task-bound run stream.
type M3StreamOpenKind uint8

const (
	// M3StreamOpened means the Agent accepted the stream request and the caller
	// may read validated events from Stream.
	M3StreamOpened M3StreamOpenKind = iota + 1
	// M3StreamResumeUnavailable means the requested replay point is outside the
	// Agent's bounded window; the caller must read the run snapshot.
	M3StreamResumeUnavailable
	// M3StreamGap means the task or run is not visible; the answer is the
	// Agent's gap branch, not a stream.
	M3StreamGap
	// M3StreamRefused means the Agent refused the stream request.
	M3StreamRefused
	// M3StreamIndeterminate means the answer could not be classified.
	M3StreamIndeterminate
)

// M3StreamOpenResult is the classified outcome of one task-bound stream open.
// Stream is set only for M3StreamOpened.
type M3StreamOpenResult struct {
	Kind             M3StreamOpenKind
	Status           int
	Stream           *RunStream
	Gap              *GapInfo
	Refusal          *Refusal
	SnapshotRequired bool
	AfterSeq         int64
	UnknownStage     string
	Detail           string
}

// OpenM3Task opens one detached worktree at the requested baseline commit and
// records it under its task id. The write set is forwarded unchanged.
func (c *HostClient) OpenM3Task(ctx context.Context, req M3OpenTaskRequest) (M3TaskResult, error) {
	if err := validatePathSegment("task id", req.TaskID); err != nil {
		return M3TaskResult{}, err
	}
	if strings.TrimSpace(req.BaselineCommit) == "" || len(req.BaselineCommit) > m3MaxBaselineBytes {
		return M3TaskResult{}, fmt.Errorf("client sender: M3 baseline commit is empty or over %d bytes", m3MaxBaselineBytes)
	}
	body, err := json.Marshal(req)
	if err != nil {
		return M3TaskResult{}, fmt.Errorf("client sender: encode M3 open: %w", err)
	}
	status, raw, err := c.do(ctx, http.MethodPost, c.endpoint(m3RouteTasks, nil), body, true)
	if err != nil {
		return M3TaskResult{}, err
	}
	return classifyM3Task(status, raw, "opened"), nil
}

// GetM3Task reads one open task view. The read never touches the worktree.
func (c *HostClient) GetM3Task(ctx context.Context, taskID string) (M3TaskResult, error) {
	if err := validatePathSegment("task id", taskID); err != nil {
		return M3TaskResult{}, err
	}
	status, raw, err := c.do(ctx, http.MethodGet, c.endpoint(m3TaskRoute(taskID), nil), nil, true)
	if err != nil {
		return M3TaskResult{}, err
	}
	return classifyM3Task(status, raw, "found"), nil
}

// CloseM3Task removes the task's detached worktree and drops the in-memory task.
func (c *HostClient) CloseM3Task(ctx context.Context, taskID string) (M3CloseResult, error) {
	if err := validatePathSegment("task id", taskID); err != nil {
		return M3CloseResult{}, err
	}
	status, raw, err := c.do(ctx, http.MethodDelete, c.endpoint(m3TaskRoute(taskID), nil), nil, true)
	if err != nil {
		return M3CloseResult{}, err
	}
	return classifyM3Close(status, raw), nil
}

// GetM3Candidate publishes the live candidate of one task, including the real
// diff text. The read never edits the worktree. The candidate bound is applied
// by the transport, which reports whether the answer was cut at that bound.
func (c *HostClient) GetM3Candidate(ctx context.Context, taskID string) (M3CandidateResult, error) {
	if err := validatePathSegment("task id", taskID); err != nil {
		return M3CandidateResult{}, err
	}
	status, raw, truncated, err := c.doBounded(ctx, http.MethodGet, c.endpoint(m3TaskRoute(taskID)+"/candidate", nil), nil, true, maxCandidateResponseBytes)
	if err != nil {
		return M3CandidateResult{}, err
	}
	return classifyM3Candidate(status, raw, truncated), nil
}

// GetM3Evidence reads the five-class evidence summary of one task. It is a
// read-only summary: it never re-runs the precheck, the verification or a model.
func (c *HostClient) GetM3Evidence(ctx context.Context, taskID string) (M3EvidenceResult, error) {
	if err := validatePathSegment("task id", taskID); err != nil {
		return M3EvidenceResult{}, err
	}
	status, raw, err := c.do(ctx, http.MethodGet, c.endpoint(m3TaskRoute(taskID)+"/evidence", nil), nil, true)
	if err != nil {
		return M3EvidenceResult{}, err
	}
	return classifyM3Evidence(status, raw), nil
}

// StartM3Turn starts one turn on the task-bound run service. The instruction is
// the admitted input text of the run; the write window, worktree, permit and
// tool declarations are host-bound and cannot be supplied here. The same
// operation id is an idempotent replay.
func (c *HostClient) StartM3Turn(ctx context.Context, taskID, operationID, instruction string) (M3TurnStartResult, error) {
	if err := validatePathSegment("task id", taskID); err != nil {
		return M3TurnStartResult{}, err
	}
	if err := validateLabel("operation id", operationID); err != nil {
		return M3TurnStartResult{}, err
	}
	if strings.TrimSpace(instruction) == "" || len(instruction) > m3MaxInstructionBytes {
		return M3TurnStartResult{}, fmt.Errorf("client sender: M3 instruction is empty or over %d bytes", m3MaxInstructionBytes)
	}
	body, err := json.Marshal(m3TurnBody{OperationID: operationID, Instruction: instruction})
	if err != nil {
		return M3TurnStartResult{}, fmt.Errorf("client sender: encode M3 turn: %w", err)
	}
	status, raw, err := c.do(ctx, http.MethodPost, c.endpoint(m3TaskRoute(taskID)+"/turns", nil), body, true)
	if err != nil {
		return M3TurnStartResult{}, err
	}
	return classifyM3TurnStart(status, raw, taskID), nil
}

// GetM3Run reads one task-bound run and its messages. It never triggers
// execution and never rewrites the gate.
func (c *HostClient) GetM3Run(ctx context.Context, taskID, runID string) (M3RunReadResult, error) {
	if err := validatePathSegment("task id", taskID); err != nil {
		return M3RunReadResult{}, err
	}
	if err := validatePathSegment("run id", runID); err != nil {
		return M3RunReadResult{}, err
	}
	status, raw, err := c.do(ctx, http.MethodGet, c.endpoint(m3RunRoute(taskID, runID), nil), nil, true)
	if err != nil {
		return M3RunReadResult{}, err
	}
	return classifyM3RunRead(status, raw, taskID), nil
}

// StopM3Run records one idempotent stop for a task-bound run.
func (c *HostClient) StopM3Run(ctx context.Context, taskID, runID, operationID string) (M3StopResult, error) {
	if err := validatePathSegment("task id", taskID); err != nil {
		return M3StopResult{}, err
	}
	if err := validatePathSegment("run id", runID); err != nil {
		return M3StopResult{}, err
	}
	if err := validateLabel("operation id", operationID); err != nil {
		return M3StopResult{}, err
	}
	body, err := json.Marshal(m3StopBody{OperationID: operationID})
	if err != nil {
		return M3StopResult{}, fmt.Errorf("client sender: encode M3 stop: %w", err)
	}
	status, raw, err := c.do(ctx, http.MethodPost, c.endpoint(m3RunRoute(taskID, runID)+"/stop", nil), body, true)
	if err != nil {
		return M3StopResult{}, err
	}
	return classifyM3Stop(status, raw), nil
}

// OpenM3RunStream opens the event stream of one task-bound run. afterSeq is the
// last seq the caller already has (0 for none); lastEventID is the EventSource
// Last-Event-ID value, used only when it names a later point. The replay window,
// resume semantics and terminal-event rule are the runflow ones; this method only
// adds the /m3 path and the M3 refusal/gap vocabulary.
func (c *HostClient) OpenM3RunStream(ctx context.Context, taskID, runID string, afterSeq int64, lastEventID string) (M3StreamOpenResult, error) {
	if err := validatePathSegment("task id", taskID); err != nil {
		return M3StreamOpenResult{}, err
	}
	if err := validatePathSegment("run id", runID); err != nil {
		return M3StreamOpenResult{}, err
	}
	if afterSeq < 0 {
		return M3StreamOpenResult{}, fmt.Errorf("client stream: after seq %d is negative", afterSeq)
	}
	if parsed, ok := parseLastEventID(lastEventID); ok && parsed > afterSeq {
		afterSeq = parsed
	}
	query := url.Values{}
	resumeHeader := ""
	if afterSeq > 0 {
		// The query and the Last-Event-ID header name the same resume point so an
		// Agent that reads either one cannot replay from a different seq.
		resumeHeader = strconv.FormatInt(afterSeq, 10)
		query.Set("after_seq", resumeHeader)
	}
	resp, err := c.openStream(ctx, c.endpoint(m3RunRoute(taskID, runID)+"/events", query), resumeHeader)
	if err != nil {
		return M3StreamOpenResult{}, err
	}
	if resp.StatusCode == http.StatusOK && isEventStream(resp.Header.Get("Content-Type")) {
		return M3StreamOpenResult{
			Kind:   M3StreamOpened,
			Status: resp.StatusCode,
			Stream: &RunStream{
				body:    resp.Body,
				reader:  newSSEReader(resp.Body),
				runID:   runID,
				lastSeq: afterSeq,
			},
		}, nil
	}
	defer func() { _ = resp.Body.Close() }()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if readErr != nil {
		return M3StreamOpenResult{}, ErrAgentResponseUnreadable
	}
	return classifyM3StreamOpen(resp.StatusCode, raw), nil
}

// m3TaskRoute is the path of one task.
func m3TaskRoute(taskID string) string { return m3RouteTasks + "/" + taskID }

// m3RunRoute is the path of one task-bound run.
func m3RunRoute(taskID, runID string) string { return m3TaskRoute(taskID) + "/runs/" + runID }

// m3TurnBody is the whole body of POST /m3/tasks/{id}/turns.
type m3TurnBody struct {
	OperationID string `json:"operation_id"`
	Instruction string `json:"instruction"`
}

// m3StopBody is the whole body of POST /m3/tasks/{id}/runs/{rid}/stop.
type m3StopBody struct {
	OperationID string `json:"operation_id"`
}

// m3Envelope covers the discriminator and every branch field of one /m3 answer.
type m3Envelope struct {
	Outcome          string                     `json:"outcome"`
	Task             *M3Task                    `json:"task"`
	Candidate        json.RawMessage            `json:"candidate"`
	TaskID           string                     `json:"task_id"`
	Classes          map[string]M3EvidenceClass `json:"classes"`
	Run              *M3Run                     `json:"run"`
	Messages         []M3Message                `json:"messages"`
	Gap              *GapInfo                   `json:"gap"`
	Refusal          *Refusal                   `json:"refusal"`
	Stage            string                     `json:"stage"`
	SnapshotRequired bool                       `json:"snapshot_required"`
	AfterSeq         int64                      `json:"after_seq"`
}

// m3Failure is the shared classification of one /m3 answer that is not the
// route's success branch.
type m3Failure struct {
	Kind         M3Kind
	Status       int
	Gap          *GapInfo
	Refusal      *Refusal
	UnknownStage string
	Detail       string
}

// classifyM3Failure maps one /m3 answer onto the closed M3 branches. The L2
// status-class classifier is deliberately not reused: the M3 wire returns a
// refusal body with 503 (not_configured) and 499 (cancelled), and a gap body with
// 404 (unknown_task), so the branch discriminator and the body decide, while the
// status is preserved for the local answer.
func classifyM3Failure(status int, env m3Envelope) m3Failure {
	if env.Outcome == "gap" && env.Gap != nil {
		return m3Failure{Kind: M3Gap, Status: status, Gap: env.Gap}
	}
	if env.Outcome == "refused" && env.Refusal != nil {
		return m3Failure{
			Kind:    M3Refused,
			Status:  status,
			Refusal: &Refusal{Code: oneLine(env.Refusal.Code), Reason: oneLine(env.Refusal.Reason)},
		}
	}
	if status >= 200 && status < 300 {
		return m3Failure{Kind: M3OK, Status: status}
	}
	if status >= 400 && status < 500 && status != http.StatusRequestTimeout && status != statusClientClosedRequest {
		return m3Failure{Kind: M3Refused, Status: status, Refusal: &Refusal{Code: statusCode(status)}}
	}
	return m3Failure{
		Kind:         M3Indeterminate,
		Status:       status,
		UnknownStage: m3UnknownStage(status, env),
		Detail:       statusCategory(status),
	}
}

// m3UnknownStage names the technical stage an M3 answer reports. A bare 503
// defaults to storage, exactly like the L2 seam.
func m3UnknownStage(status int, env m3Envelope) string {
	if env.Stage != "" {
		return oneLine(env.Stage)
	}
	if status == http.StatusServiceUnavailable {
		return "storage"
	}
	return "commit"
}

// m3OutcomeIn reports whether outcome is one of the allowed discriminators.
func m3OutcomeIn(outcome string, allowed ...string) bool {
	for _, value := range allowed {
		if outcome == value {
			return true
		}
	}
	return false
}

// classifyM3Task maps one open or read answer. A 2xx answer without a usable
// task is indeterminate, never a silent empty task.
func classifyM3Task(status int, raw []byte, outcomes ...string) M3TaskResult {
	var env m3Envelope
	_ = json.Unmarshal(raw, &env)
	if failure := classifyM3Failure(status, env); failure.Kind != M3OK {
		return M3TaskResult{
			Kind: failure.Kind, Status: failure.Status, Gap: failure.Gap,
			Refusal: failure.Refusal, UnknownStage: failure.UnknownStage, Detail: failure.Detail,
		}
	}
	if env.Task == nil || !m3OutcomeIn(env.Outcome, outcomes...) {
		return M3TaskResult{Kind: M3Indeterminate, Status: status, Detail: "missing_task"}
	}
	if env.Task.TaskID == "" {
		return M3TaskResult{Kind: M3Indeterminate, Status: status, Detail: "task_without_id"}
	}
	return M3TaskResult{Kind: M3OK, Status: status, Outcome: env.Outcome, Task: *env.Task}
}

// classifyM3Close maps one close answer.
func classifyM3Close(status int, raw []byte) M3CloseResult {
	var env m3Envelope
	_ = json.Unmarshal(raw, &env)
	if failure := classifyM3Failure(status, env); failure.Kind != M3OK {
		return M3CloseResult{
			Kind: failure.Kind, Status: failure.Status, Gap: failure.Gap,
			Refusal: failure.Refusal, UnknownStage: failure.UnknownStage, Detail: failure.Detail,
		}
	}
	if env.Outcome != "closed" {
		return M3CloseResult{Kind: M3Indeterminate, Status: status, Detail: "missing_close_outcome"}
	}
	return M3CloseResult{Kind: M3OK, Status: status, Outcome: env.Outcome}
}

// classifyM3Candidate maps one live-candidate answer. truncated is the
// transport's report that the bounded read stopped at its limit; such an answer
// is indeterminate with detail answer_too_large before any parse, so a cut body
// is never mistaken for a genuinely absent candidate (missing_candidate) or for
// a malformed object. A complete answer without a candidate keeps
// missing_candidate; a complete candidate without a diff digest is not bindable
// and stays candidate_without_diff_digest; an unparseable candidate stays
// unreadable_candidate.
func classifyM3Candidate(status int, raw []byte, truncated bool) M3CandidateResult {
	if truncated {
		return M3CandidateResult{Kind: M3Indeterminate, Status: status, Detail: "answer_too_large"}
	}
	var env m3Envelope
	_ = json.Unmarshal(raw, &env)
	if failure := classifyM3Failure(status, env); failure.Kind != M3OK {
		return M3CandidateResult{
			Kind: failure.Kind, Status: failure.Status, Gap: failure.Gap,
			Refusal: failure.Refusal, UnknownStage: failure.UnknownStage, Detail: failure.Detail,
		}
	}
	if env.Outcome != "found" || len(env.Candidate) == 0 {
		return M3CandidateResult{Kind: M3Indeterminate, Status: status, Detail: "missing_candidate"}
	}
	var candidate M3Candidate
	if err := json.Unmarshal(env.Candidate, &candidate); err != nil {
		return M3CandidateResult{Kind: M3Indeterminate, Status: status, Detail: "unreadable_candidate"}
	}
	if candidate.DiffSHA256 == "" {
		return M3CandidateResult{Kind: M3Indeterminate, Status: status, Detail: "candidate_without_diff_digest"}
	}
	return M3CandidateResult{Kind: M3OK, Status: status, Outcome: env.Outcome, Candidate: candidate}
}

// classifyM3Evidence maps one evidence answer. A 2xx answer without a classes
// object is indeterminate; an empty object is a valid (all-unknown) read.
func classifyM3Evidence(status int, raw []byte) M3EvidenceResult {
	var env m3Envelope
	_ = json.Unmarshal(raw, &env)
	if failure := classifyM3Failure(status, env); failure.Kind != M3OK {
		return M3EvidenceResult{
			Kind: failure.Kind, Status: failure.Status, Gap: failure.Gap,
			Refusal: failure.Refusal, UnknownStage: failure.UnknownStage, Detail: failure.Detail,
		}
	}
	if env.Outcome != "evidence" || env.Classes == nil {
		return M3EvidenceResult{Kind: M3Indeterminate, Status: status, Detail: "missing_evidence_classes"}
	}
	return M3EvidenceResult{
		Kind:   M3OK,
		Status: status,
		Evidence: M3Evidence{
			Outcome: env.Outcome, TaskID: env.TaskID, Candidate: env.Candidate, Classes: env.Classes,
		},
	}
}

// classifyM3TurnStart maps one task-bound turn start. A 2xx answer without a
// usable run is indeterminate, never a silent start.
func classifyM3TurnStart(status int, raw []byte, taskID string) M3TurnStartResult {
	var env m3Envelope
	_ = json.Unmarshal(raw, &env)
	if failure := classifyM3Failure(status, env); failure.Kind != M3OK {
		return M3TurnStartResult{
			Kind: failure.Kind, Status: failure.Status, Gap: failure.Gap,
			Refusal: failure.Refusal, UnknownStage: failure.UnknownStage, Detail: failure.Detail,
		}
	}
	if !m3OutcomeIn(env.Outcome, "started", "replayed") || env.Run == nil || env.Run.RunID == "" {
		return M3TurnStartResult{Kind: M3Indeterminate, Status: status, Detail: "missing_run"}
	}
	if env.Run.TaskID != "" && env.Run.TaskID != taskID {
		return M3TurnStartResult{Kind: M3Indeterminate, Status: status, Detail: "run_task_mismatch"}
	}
	return M3TurnStartResult{Kind: M3OK, Status: status, Outcome: env.Outcome, Run: *env.Run}
}

// classifyM3RunRead maps one task-bound run read.
func classifyM3RunRead(status int, raw []byte, taskID string) M3RunReadResult {
	var env m3Envelope
	_ = json.Unmarshal(raw, &env)
	if failure := classifyM3Failure(status, env); failure.Kind != M3OK {
		return M3RunReadResult{
			Kind: failure.Kind, Status: failure.Status, Gap: failure.Gap,
			Refusal: failure.Refusal, UnknownStage: failure.UnknownStage, Detail: failure.Detail,
		}
	}
	if env.Outcome != "found" || env.Run == nil || env.Run.RunID == "" {
		return M3RunReadResult{Kind: M3Indeterminate, Status: status, Detail: "missing_run"}
	}
	if env.Run.TaskID != "" && env.Run.TaskID != taskID {
		return M3RunReadResult{Kind: M3Indeterminate, Status: status, Detail: "run_task_mismatch"}
	}
	messages := env.Messages
	if messages == nil {
		// A read of a run without messages is an empty list, not a failed read;
		// the wire shape stays an array so a consumer never checks for null.
		messages = []M3Message{}
	}
	return M3RunReadResult{Kind: M3OK, Status: status, Outcome: env.Outcome, Run: *env.Run, Messages: messages}
}

// classifyM3Stop maps one stop answer to the four honest stop outcomes, the gap
// branch, a refusal or an indeterminate result.
func classifyM3Stop(status int, raw []byte) M3StopResult {
	var env m3Envelope
	_ = json.Unmarshal(raw, &env)
	failure := classifyM3Failure(status, env)
	if failure.Kind != M3OK {
		return M3StopResult{
			Kind: failure.Kind, Status: failure.Status, Gap: failure.Gap,
			Refusal: failure.Refusal, UnknownStage: failure.UnknownStage, Detail: failure.Detail,
		}
	}
	if !m3OutcomeIn(env.Outcome, "stop-requested", "stopped", "already-finished", "stop-unknown") {
		return M3StopResult{Kind: M3Indeterminate, Status: status, Detail: "missing_stop_outcome"}
	}
	runID, state := "", ""
	if env.Run != nil {
		runID, state = env.Run.RunID, env.Run.State
	}
	return M3StopResult{Kind: M3OK, Status: status, Outcome: env.Outcome, RunID: runID, State: state}
}

// classifyM3StreamOpen maps an answer that did not open an event stream. The
// resume point is a normal answer, not a refusal, and a gap stays a gap.
func classifyM3StreamOpen(status int, raw []byte) M3StreamOpenResult {
	var env m3Envelope
	_ = json.Unmarshal(raw, &env)
	if env.Outcome == "resume_unavailable" &&
		(status == http.StatusOK || status == http.StatusConflict || status == http.StatusGone || status == http.StatusRequestedRangeNotSatisfiable) {
		return M3StreamOpenResult{
			Kind: M3StreamResumeUnavailable, Status: status,
			SnapshotRequired: true, AfterSeq: env.AfterSeq, Detail: "resume_unavailable",
		}
	}
	failure := classifyM3Failure(status, env)
	switch failure.Kind {
	case M3Gap:
		return M3StreamOpenResult{Kind: M3StreamGap, Status: status, Gap: failure.Gap}
	case M3Refused:
		return M3StreamOpenResult{Kind: M3StreamRefused, Status: status, Refusal: failure.Refusal}
	case M3Indeterminate:
		return M3StreamOpenResult{
			Kind: M3StreamIndeterminate, Status: status,
			UnknownStage: failure.UnknownStage, Detail: failure.Detail,
		}
	}
	return M3StreamOpenResult{Kind: M3StreamIndeterminate, Status: status, Detail: "missing_event_stream"}
}
