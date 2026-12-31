// SPDX-License-Identifier: Apache-2.0

package hostapi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	client "github.com/VERA-Toolkit/VERA-Client"
	"github.com/VERA-Toolkit/VERA-Core/contracts"
)

// The M3 human review surface is the local seam of ticket #287: it forwards one
// human accept/reject decision to the Agent's POST /review-decisions, and reads
// decisions back by candidate (task_id plus manifest_sha256) or by task
// history. This file owns only what a review surface may own:
//
//   - it displays the candidate manifest and, for each of the five mandatory
//     evidence classes, the opaque reference plus the bounded content the
//     reviewer supplied;
//   - it validates any caller-supplied evidence locally: partial, unknown-kind,
//     duplicate, empty-reference or over-bound evidence is refused before any
//     request is sent, so a candidate is never shown as acceptable while a
//     caller-supplied class is not readable (per the reviewer decision rule);
//     a decision or reason that fails the local rules is refused too;
//   - it forwards an accept with an empty evidence list unchanged, letting the
//     Agent derive the canonical five-class packet for a controlled task; a
//     legacy task is still refused by the Agent, never locally, and the Agent
//     remains the final authority over every decision;
//   - it never resolves a reference to content, never fetches a body, never
//     labels a source, never commits, pushes, deploys or publishes, and calls
//     no model, Router or tool. The content is packet text the reviewer typed,
//     not a claim about where it came from.
//
// The Agent remains the authority: it re-validates the five classes, binds the
// canonical candidate manifest, fixes the actor and the decision time, and
// answers created/replayed/conflict/gap from durable facts. This file re-labels
// those facts for the page; it never invents a decision.

const (
	// maxReviewRequestBytes bounds one local review write body. It is larger than
	// the ordinary API bound because the body carries the 1 MiB candidate
	// manifest plus the bounded evidence content; it is the same 4 MiB bound the
	// Client library uses and the Agent review route enforces.
	maxReviewRequestBytes = client.MaxReviewRequestBytes

	// The Agent's bounds, mirrored so an unusable request is refused here before
	// it is forwarded.
	maxReviewManifestBytes             = client.MaxReviewManifestBytes
	maxReviewEvidenceContentBytes      = client.MaxReviewEvidenceContentBytes
	maxReviewEvidenceContentTotalBytes = client.MaxReviewEvidenceContentTotalBytes
	maxReviewReferenceBytes            = client.MaxReviewReferenceBytes
	maxReviewReasonBytes               = 2000
	maxReviewIdentifierBytes           = client.MaxReviewIdentifierBytes
)

// reviewDecisionRequest is the whole body of POST /api/review-decisions. It
// carries no actor, task id or decision time: the actor and time are the Agent's
// trust decisions, and the task id is read from the candidate manifest itself.
// Unknown fields are refused, so a caller cannot smuggle a scope or an actor.
type reviewDecisionRequest struct {
	OperationID       string               `json:"operation_id"`
	CandidateManifest json.RawMessage      `json:"candidate_manifest"`
	Evidence          []reviewEvidenceWire `json:"evidence"`
	Decision          string               `json:"decision"`
	Reason            string               `json:"reason"`
}

// reviewEvidenceWire is one supplied evidence class: an opaque reference plus
// the bounded content the reviewer typed for that class.
type reviewEvidenceWire struct {
	Kind    string `json:"kind"`
	Ref     string `json:"ref"`
	Content string `json:"content,omitempty"`
}

// reviewCandidateFacts is the read-only view of a candidate manifest this host
// needs to name the review target on screen. It does not canonicalise, hash or
// rewrite the document: the raw bytes are forwarded to the Agent unchanged, so
// the manifest the reviewer sees is exactly the document the Agent binds.
type reviewCandidateFacts struct {
	SchemaVersion  int    `json:"schema_version"`
	TaskID         string `json:"task_id"`
	RepoRef        string `json:"repo_ref"`
	BaselineCommit string `json:"baseline_commit"`
	WriteSetDigest string `json:"write_set_digest"`
	DiffSHA256     string `json:"diff_sha256"`
	DiffBytes      int    `json:"diff_bytes"`
	SingleRepo     bool   `json:"single_repo"`
}

// reviewDecisionView is the page-facing projection of one durable decision. The
// evidence list carries each reference with its recorded content; the candidate
// manifest is the exact stored document.
type reviewDecisionView struct {
	SchemaVersion     int                        `json:"schema_version"`
	DecisionID        string                     `json:"decision_id"`
	OperationID       string                     `json:"operation_id"`
	Candidate         client.ReviewCandidateKey  `json:"candidate"`
	CandidateManifest json.RawMessage            `json:"candidate_manifest"`
	Evidence          []client.ReviewEvidenceRef `json:"evidence"`
	Decision          string                     `json:"decision"`
	Reason            string                     `json:"reason,omitempty"`
	Actor             string                     `json:"actor"`
	DecidedAt         string                     `json:"decided_at"`
	RecordSHA256      string                     `json:"record_sha256"`
}

// reviewWriteResponse is the created/replayed branch of the write route.
type reviewWriteResponse struct {
	Outcome  string             `json:"outcome"`
	Decision reviewDecisionView `json:"decision"`
}

// reviewConflictResponse keeps the operation-identity conflict visible as its
// own outcome while carrying the Agent's closed refusal labels.
type reviewConflictResponse struct {
	Outcome string          `json:"outcome"`
	Refusal *client.Refusal `json:"refusal"`
}

// reviewFoundResponse is the found branch of the by-candidate read.
type reviewFoundResponse struct {
	Outcome  string             `json:"outcome"`
	Decision reviewDecisionView `json:"decision"`
}

// reviewDecisionSummaryView is the page-facing projection of one history row.
// A history row never carries the candidate manifest or the evidence content: a
// page of full records could exceed the Agent read bound and be truncated.
type reviewDecisionSummaryView struct {
	SchemaVersion int                       `json:"schema_version"`
	DecisionID    string                    `json:"decision_id"`
	OperationID   string                    `json:"operation_id"`
	Candidate     client.ReviewCandidateKey `json:"candidate"`
	EvidenceCount int                       `json:"evidence_count"`
	Decision      string                    `json:"decision"`
	Reason        string                    `json:"reason,omitempty"`
	Actor         string                    `json:"actor"`
	DecidedAt     string                    `json:"decided_at"`
	RecordSHA256  string                    `json:"record_sha256"`
}

// reviewListResponse is the listed branch of the history read.
type reviewListResponse struct {
	Outcome   string                      `json:"outcome"`
	TaskID    string                      `json:"task_id"`
	Decisions []reviewDecisionSummaryView `json:"decisions"`
}

// reviewStaleInfo explains why an existing decision no longer binds the
// candidate being viewed: the task has a decision, but it is bound to another
// candidate manifest.
type reviewStaleInfo struct {
	Reason                  string `json:"reason"`
	Scope                   string `json:"scope"`
	RequestedManifestSHA256 string `json:"requested_manifest_sha256"`
	RecordedManifestSHA256  string `json:"recorded_manifest_sha256"`
	RecordedDecisionID      string `json:"recorded_decision_id"`
}

// reviewStaleResponse is the stale branch: the candidate was decided earlier,
// the candidate changed since, and the old decision must not be shown as valid
// for the new candidate. Latest is the newest decision of the task as a summary,
// explicitly marked as stale in its binding, never as the current acceptance.
type reviewStaleResponse struct {
	Outcome string                    `json:"outcome"`
	Stale   reviewStaleInfo           `json:"stale"`
	Latest  reviewDecisionSummaryView `json:"latest"`
}

// createReviewDecision forwards one human decision. Decision/reason rules and
// any supplied evidence are checked locally first; an accept with no caller
// evidence is forwarded unchanged so the Agent can derive its canonical
// controlled-change packet. The Agent remains the authority and re-validates
// every decision.
func (h *handler) createReviewDecision(w http.ResponseWriter, r *http.Request) {
	if rejectSelfAssertedQuery(w, r) {
		return
	}
	var req reviewDecisionRequest
	if err := decodeReviewJSON(w, r, &req); err != nil {
		writeRefused(w, http.StatusBadRequest, "invalid", "invalid_json")
		return
	}
	operationID := strings.TrimSpace(req.OperationID)
	if !validReviewIdentifier(operationID) {
		writeRefused(w, http.StatusBadRequest, "invalid", "invalid_operation_id")
		return
	}
	if err := validateReviewCandidate(req.CandidateManifest); err != nil {
		writeRefused(w, http.StatusBadRequest, "invalid", "invalid_candidate_manifest")
		return
	}
	if !contracts.Decision(req.Decision).Valid() {
		writeRefused(w, http.StatusBadRequest, "invalid", "invalid_decision")
		return
	}
	evidence, reason := normalizeReviewEvidence(req.Evidence, req.Decision)
	if reason != "" {
		writeRefused(w, http.StatusBadRequest, "invalid", reason)
		return
	}
	trimmedReason := strings.TrimSpace(req.Reason)
	if len(trimmedReason) > maxReviewReasonBytes {
		writeRefused(w, http.StatusBadRequest, "invalid", "invalid_reason")
		return
	}
	if contracts.Decision(req.Decision) == contracts.DecisionReject && trimmedReason == "" {
		writeRefused(w, http.StatusBadRequest, "invalid", "missing_reason")
		return
	}
	// The task id is not forwarded separately: the page shows it from the bound
	// manifest, and the Agent derives it from the same document.
	if !h.ensureAgentInstance(r.Context()) {
		writeRefused(w, http.StatusBadGateway, "unavailable", "agent_instance_not_pinned")
		return
	}
	result, err := h.host.CreateReviewDecision(r.Context(), client.ReviewCreateRequest{
		OperationID:       operationID,
		CandidateManifest: req.CandidateManifest,
		Evidence:          evidence,
		Decision:          req.Decision,
		Reason:            trimmedReason,
	})
	if err != nil {
		writeTechnicalUnknown(w, http.StatusBadGateway, "agent-unreachable")
		return
	}
	switch result.Kind {
	case client.ReviewWriteCreated:
		writeJSON(w, http.StatusCreated, reviewWriteResponse{Outcome: "created", Decision: reviewDecisionViewOf(result.Record)})
	case client.ReviewWriteReplayed:
		writeJSON(w, http.StatusOK, reviewWriteResponse{Outcome: "replayed", Decision: reviewDecisionViewOf(result.Record)})
	case client.ReviewWriteRefused:
		if result.Refusal != nil && result.Refusal.Code == "conflict" {
			writeJSON(w, http.StatusConflict, reviewConflictResponse{
				Outcome: "conflict",
				Refusal: &client.Refusal{Code: "conflict", Reason: client.OneLine(result.Refusal.Reason)},
			})
			return
		}
		h.writeAgentRefusal(w, result.Refusal)
	default:
		writeTechnicalUnknown(w, http.StatusBadGateway, "agent-unreachable")
	}
}

// readReviewDecisions reads decisions back. With manifest_sha256 it reads the
// newest decision bound to exactly that candidate; a gap is then checked against
// the task history so a changed candidate is shown as stale instead of as a
// silent gap or as an old acceptance. Without manifest_sha256 it lists the
// bounded durable history of the task.
func (h *handler) readReviewDecisions(w http.ResponseWriter, r *http.Request) {
	if rejectSelfAssertedQuery(w, r) {
		return
	}
	query := r.URL.Query()
	taskID := strings.TrimSpace(query.Get("task_id"))
	if taskID == "" {
		writeRefused(w, http.StatusBadRequest, "invalid", "missing_field")
		return
	}
	if !validReviewIdentifier(taskID) {
		writeRefused(w, http.StatusBadRequest, "invalid", "invalid_task_id")
		return
	}
	manifestSHA256 := strings.TrimSpace(query.Get("manifest_sha256"))
	if manifestSHA256 != "" && !isReviewSHA256(manifestSHA256) {
		writeRefused(w, http.StatusBadRequest, "invalid", "invalid_manifest_sha256")
		return
	}
	limit := 0
	if raw := query.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > client.MaxReviewDecisionListLimit {
			writeRefused(w, http.StatusBadRequest, "invalid", "invalid_limit")
			return
		}
		limit = n
	}
	if !h.ensureAgentInstance(r.Context()) {
		writeRefused(w, http.StatusBadGateway, "unavailable", "agent_instance_not_pinned")
		return
	}

	if manifestSHA256 != "" {
		h.readReviewDecisionByCandidate(w, r, taskID, manifestSHA256)
		return
	}
	result, err := h.host.ListReviewDecisions(r.Context(), taskID, limit)
	if err != nil {
		writeTechnicalUnknown(w, http.StatusBadGateway, "agent-unreachable")
		return
	}
	switch result.Kind {
	case client.ReviewListOK:
		writeJSON(w, http.StatusOK, reviewListResponse{
			Outcome:   "listed",
			TaskID:    result.TaskID,
			Decisions: reviewDecisionSummariesOf(result.Rows),
		})
	case client.ReviewListRefused:
		h.writeAgentRefusal(w, result.Refusal)
	default:
		writeTechnicalUnknown(w, http.StatusBadGateway, "agent-unreachable")
	}
}

// readReviewDecisionByCandidate reads the decision bound to exactly one
// candidate. A gap is turned into stale only by one bounded history read that
// finds another decision of the same task; a failed history read keeps the
// Agent's own gap answer and never claims stale.
func (h *handler) readReviewDecisionByCandidate(w http.ResponseWriter, r *http.Request, taskID, manifestSHA256 string) {
	result, err := h.host.ReviewDecisionByCandidate(r.Context(), taskID, manifestSHA256)
	if err != nil {
		writeTechnicalUnknown(w, http.StatusBadGateway, "agent-unreachable")
		return
	}
	switch result.Kind {
	case client.ReviewReadFound:
		writeJSON(w, http.StatusOK, reviewFoundResponse{Outcome: "found", Decision: reviewDecisionViewOf(result.Record)})
	case client.ReviewReadGap:
		history, historyErr := h.host.ListReviewDecisions(r.Context(), taskID, 1)
		if historyErr == nil && history.Kind == client.ReviewListOK && len(history.Rows) > 0 {
			latest := &history.Rows[0]
			writeJSON(w, http.StatusOK, reviewStaleResponse{
				Outcome: "stale",
				Stale: reviewStaleInfo{
					Reason:                  "candidate_changed",
					Scope:                   "candidate",
					RequestedManifestSHA256: manifestSHA256,
					RecordedManifestSHA256:  latest.Candidate.ManifestSHA256,
					RecordedDecisionID:      latest.DecisionID,
				},
				Latest: reviewDecisionSummaryViewOf(latest),
			})
			return
		}
		writeJSON(w, http.StatusOK, gapResponse{Outcome: "gap", Gap: result.Gap})
	case client.ReviewReadRefused:
		h.writeAgentRefusal(w, result.Refusal)
	default:
		writeTechnicalUnknown(w, http.StatusBadGateway, "agent-unreachable")
	}
}

// validateReviewCandidate checks that the supplied document is one JSON object
// naming a task. It does not re-encode or canonicalise the bytes, so the
// forwarded manifest is exactly the reviewer's document; the Agent owns the
// strict manifest schema and the content-addressed hash.
func validateReviewCandidate(raw json.RawMessage) error {
	if len(raw) == 0 || len(raw) > maxReviewManifestBytes {
		return errors.New("candidate manifest is empty or too large")
	}
	var facts reviewCandidateFacts
	if err := json.Unmarshal(raw, &facts); err != nil {
		return err
	}
	if !validReviewIdentifier(strings.TrimSpace(facts.TaskID)) {
		return errors.New("candidate manifest names no usable task")
	}
	return nil
}

// normalizeReviewEvidence validates and de-duplicates any caller-supplied
// evidence and enforces the shared content bounds. It returns the evidence list
// and a closed refusal reason ("" when usable). An empty list is forwarded so a
// controlled-change Agent can derive its canonical five-class packet for an
// accept; a legacy task's Agent still refuses it. Any supplied partial,
// unknown-kind, duplicate, empty-reference or over-bound evidence is refused
// locally, and reject may carry none.
func normalizeReviewEvidence(refs []reviewEvidenceWire, decision string) ([]client.ReviewEvidenceRef, string) {
	// Current Agent contract: for a controlled-change task the module derives
	// its canonical five-class packet itself; caller evidence is optional and,
	// when supplied, must equal that packet. An accept with no caller evidence
	// is therefore forwarded unchanged so the Agent remains the authority (a
	// legacy task still receives the Agent's own refusal).
	if len(refs) == 0 {
		return nil, ""
	}
	evidence := make([]client.ReviewEvidenceRef, 0, len(refs))
	seen := make(map[string]bool, len(refs))
	classes := make(map[string]bool, len(refs))
	classContent := make(map[string]int, len(refs))
	totalContent := 0
	for _, ref := range refs {
		kind := strings.TrimSpace(ref.Kind)
		if !client.IsReviewEvidenceKind(kind) {
			return nil, "invalid_evidence_kind"
		}
		trimmed := strings.TrimSpace(ref.Ref)
		if trimmed == "" || len(trimmed) > maxReviewReferenceBytes {
			return nil, "invalid_evidence_ref"
		}
		if len(ref.Content) > maxReviewEvidenceContentBytes {
			return nil, "invalid_evidence_content"
		}
		classContent[kind] += len(ref.Content)
		if classContent[kind] > maxReviewEvidenceContentBytes {
			return nil, "invalid_evidence_content"
		}
		totalContent += len(ref.Content)
		if totalContent > maxReviewEvidenceContentTotalBytes {
			return nil, "invalid_evidence_content"
		}
		key := kind + "\x00" + trimmed
		if seen[key] {
			return nil, "duplicate_evidence_ref"
		}
		seen[key] = true
		classes[kind] = true
		evidence = append(evidence, client.ReviewEvidenceRef{Kind: kind, Ref: trimmed, Content: ref.Content})
	}
	if contracts.Decision(decision) == contracts.DecisionAccept {
		for _, kind := range client.ReviewEvidenceKinds() {
			if !classes[kind] {
				return nil, "missing_evidence_class"
			}
			if !reviewClassHasContent(evidence, kind) {
				return nil, "missing_evidence_content"
			}
		}
	}
	if len(evidence) == 0 {
		// Keep an empty set as nil so the forwarded body is the same on every
		// backend and an absent evidence list stays absent.
		return nil, ""
	}
	return evidence, ""
}

// reviewClassHasContent reports whether one mandatory class carries non-blank
// packet content. An accept needs readable content for every class, not just a
// reference.
func reviewClassHasContent(evidence []client.ReviewEvidenceRef, kind string) bool {
	for _, ref := range evidence {
		if ref.Kind == kind && strings.TrimSpace(ref.Content) != "" {
			return true
		}
	}
	return false
}

// reviewDecisionViewOf projects one Agent decision for the page. The candidate
// manifest is passed through verbatim; the evidence entries keep their reference
// and the bounded content the reviewer supplied.
func reviewDecisionViewOf(record *client.ReviewRecord) reviewDecisionView {
	if record == nil {
		return reviewDecisionView{Evidence: []client.ReviewEvidenceRef{}}
	}
	evidence := record.Evidence
	if evidence == nil {
		evidence = []client.ReviewEvidenceRef{}
	}
	return reviewDecisionView{
		SchemaVersion:     record.SchemaVersion,
		DecisionID:        record.DecisionID,
		OperationID:       record.OperationID,
		Candidate:         record.Candidate,
		CandidateManifest: record.CandidateManifest,
		Evidence:          evidence,
		Decision:          record.Decision,
		Reason:            record.Reason,
		Actor:             record.Actor,
		DecidedAt:         record.DecidedAt,
		RecordSHA256:      record.RecordSHA256,
	}
}

// reviewDecisionSummaryViewOf projects one history row for the page.
func reviewDecisionSummaryViewOf(row *client.ReviewDecisionSummary) reviewDecisionSummaryView {
	if row == nil {
		return reviewDecisionSummaryView{}
	}
	return reviewDecisionSummaryView{
		SchemaVersion: row.SchemaVersion,
		DecisionID:    row.DecisionID,
		OperationID:   row.OperationID,
		Candidate:     row.Candidate,
		EvidenceCount: row.EvidenceCount,
		Decision:      row.Decision,
		Reason:        row.Reason,
		Actor:         row.Actor,
		DecidedAt:     row.DecidedAt,
		RecordSHA256:  row.RecordSHA256,
	}
}

// reviewDecisionSummariesOf projects one page of history rows.
func reviewDecisionSummariesOf(rows []client.ReviewDecisionSummary) []reviewDecisionSummaryView {
	views := make([]reviewDecisionSummaryView, 0, len(rows))
	for i := range rows {
		views = append(views, reviewDecisionSummaryViewOf(&rows[i]))
	}
	return views
}

// decodeReviewJSON decodes exactly one JSON object with the larger review body
// bound. Unknown fields are refused so a caller cannot assert an actor, scope or
// task id the server must derive.
func decodeReviewJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxReviewRequestBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("request body must contain exactly one JSON object")
	}
	return nil
}

// validReviewIdentifier reports whether a task or operation id can name exactly
// one durable review fact. It mirrors the Agent's 256-byte bound and refuses
// control characters.
func validReviewIdentifier(value string) bool {
	if value == "" || len(value) > maxReviewIdentifierBytes {
		return false
	}
	return strings.IndexFunc(value, isReviewControl) < 0
}

// isReviewControl reports whether r is an ASCII/C0 control rune. The review
// identifiers are opaque labels, never multi-line text.
func isReviewControl(r rune) bool { return r < 0x20 || r == 0x7f }

// isReviewSHA256 reports whether s is a lowercase 64-hex-digit SHA-256.
func isReviewSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
