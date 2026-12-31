// SPDX-License-Identifier: Apache-2.0

package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode"

	"github.com/VERA-Toolkit/VERA-Core/contracts"
)

// The M3 human review seam (#287) is the Client's half of the review-decision
// route the Agent development host owns:
//
//	POST /review-decisions   record one human decision bound to a candidate
//	                         manifest and its five mandatory evidence classes
//	GET  /review-decisions   read one decision by candidate (task_id plus
//	                         manifest_sha256), which is found or gap, or the
//	                         bounded decision-history summary page of a task
//
// The Client only forwards and displays such a decision. It never resolves an
// evidence reference, never commits, pushes, deploys or publishes, and never
// contacts a model, a Router or a tool. The wire spellings below are this
// batch's Go-side placeholders, not a frozen encoding: the Agent module owns
// the same spellings until the contract freezes them.
//
// Each evidence class carries an opaque reference (identifier or digest) plus
// the bounded content the human reviewed. The content is packet text the
// reviewer supplied: the Client displays it but never fetches it, labels its
// source or invents it. The Agent returns found/gap only; stale is derived by
// this module from one bounded history read after a gap, and is never inferred
// from a locally computed manifest hash.
//
// Size bounds are shared with the Agent: a 1 MiB candidate manifest, 64 KiB of
// content per evidence class, 256 KiB in total, one 4 MiB request body and one
// 4 MiB response read (4 MiB covers the six-bytes-per-byte JSON-escaping worst
// case of the content bound). The history page is a summary page (no candidate
// manifest, no evidence content), so it can never exceed that read bound; the
// single by-candidate read returns the full record.

// reviewEvidenceKinds returns the closed vocabulary of the five mandatory
// evidence classes in display order (grill decision D8), derived from the
// shared contracts package. An accept requires at least one reference in every
// class; the Agent refuses the record otherwise and the local host mirrors the
// same order for its own gating and display.
func reviewEvidenceKinds() []string {
	kinds := contracts.EvidenceKinds()
	names := make([]string, len(kinds))
	for i, kind := range kinds {
		names[i] = string(kind)
	}
	return names
}

// MaxReviewDecisionListLimit bounds one task decision page. It mirrors the
// Agent's storage bound so the local host can refuse an unusable page size
// before forwarding it.
const MaxReviewDecisionListLimit = 100

// Review packet bounds, mirrored from the Agent's m3review bounds. The Client
// refuses an unusable packet before it is forwarded; the Agent enforces the
// same values again.
const (
	// MaxReviewManifestBytes bounds the candidate manifest document (the Agent's
	// m3review.MaxCandidateManifestBytes).
	MaxReviewManifestBytes = 1 << 20
	// MaxReviewEvidenceContentBytes bounds one evidence class content.
	MaxReviewEvidenceContentBytes = 64 << 10
	// MaxReviewEvidenceContentTotalBytes bounds the content of the whole packet.
	MaxReviewEvidenceContentTotalBytes = 256 << 10
	// MaxReviewReferenceBytes bounds one opaque evidence reference.
	MaxReviewReferenceBytes = 512
	// MaxReviewIdentifierBytes bounds a task or operation id.
	MaxReviewIdentifierBytes = 256
	// MaxReviewRequestBytes bounds one review POST body: the 1 MiB manifest
	// bound plus the 256 KiB content bound. Content is bounded before JSON
	// escaping (a control character escapes to six bytes), so 4 MiB is the
	// escaped worst case; the Agent development host uses the same route bound.
	MaxReviewRequestBytes = 4 << 20
	// MaxReviewResponseBytes bounds one Agent answer read on the review seam. The
	// by-candidate answer returns the full record (manifest plus content), so it
	// needs the same bound as the request; the history page is summaries only.
	MaxReviewResponseBytes = 4 << 20
)

// ReviewEvidenceKinds returns a copy of the five mandatory evidence classes in
// display order.
func ReviewEvidenceKinds() []string {
	return reviewEvidenceKinds()
}

// IsReviewEvidenceKind reports whether kind is one of the five mandatory
// evidence classes.
func IsReviewEvidenceKind(kind string) bool {
	return contracts.EvidenceKind(kind).Valid()
}

// reviewDecisionValid reports whether decision is one of the two shared
// review-decision values.
func reviewDecisionValid(decision string) bool {
	return contracts.Decision(decision).Valid()
}

// ReviewEvidenceRef is one opaque reference to an evidence document the human
// saw plus the bounded content of that class. Ref is an identifier or digest;
// Content is the packet text the reviewer supplied and this page displays. The
// Client never fetches or invents either.
type ReviewEvidenceRef struct {
	Kind    string `json:"kind"`
	Ref     string `json:"ref"`
	Content string `json:"content,omitempty"`
}

// ReviewCandidateKey is the content-addressed identity of the candidate a
// decision is bound to. Its field names, JSON tags and shape are owned by the
// shared contracts package; the manifest digest grammar and validation remain
// owned here and by the Agent.
type ReviewCandidateKey = contracts.ReviewCandidateKey

// ReviewRecord is the durable human review decision the Agent returns. The
// candidate manifest is the canonical document the decision binds, byte for
// byte; the evidence list carries references only.
type ReviewRecord struct {
	SchemaVersion     int                 `json:"schema_version"`
	DecisionID        string              `json:"decision_id"`
	OperationID       string              `json:"operation_id"`
	RequestSHA256     string              `json:"request_sha256"`
	Candidate         ReviewCandidateKey  `json:"candidate"`
	CandidateManifest json.RawMessage     `json:"candidate_manifest"`
	Evidence          []ReviewEvidenceRef `json:"evidence"`
	Decision          string              `json:"decision"`
	Reason            string              `json:"reason,omitempty"`
	Actor             string              `json:"actor"`
	DecidedAt         string              `json:"decided_at"`
	RecordSHA256      string              `json:"record_sha256"`
}

// ReviewCreateRequest is one human decision supplied by the local host. The
// actor and the decision time are fixed by the Agent host, so the request never
// names either.
type ReviewCreateRequest struct {
	OperationID       string
	CandidateManifest json.RawMessage
	Evidence          []ReviewEvidenceRef
	Decision          string
	Reason            string
}

// ReviewWriteKind classifies one decision write.
type ReviewWriteKind uint8

const (
	// ReviewWriteCreated means the Agent recorded a new decision.
	ReviewWriteCreated ReviewWriteKind = iota + 1
	// ReviewWriteReplayed means the same operation identity and the same facts
	// already produced a decision; the original decision is returned.
	ReviewWriteReplayed
	// ReviewWriteRefused means the Agent refused the decision for a domain
	// reason. A conflict is a refusal with code conflict.
	ReviewWriteRefused
	// ReviewWriteIndeterminate means the answer does not prove whether a
	// decision was written. It is never reported as zero writes.
	ReviewWriteIndeterminate
)

// ReviewWriteResult is the classified outcome of one decision write. Exactly one
// branch is used: Record for Created/Replayed, Refusal for Refused, and
// UnknownStage or Detail otherwise.
type ReviewWriteResult struct {
	Kind         ReviewWriteKind
	Record       *ReviewRecord
	Refusal      *Refusal
	UnknownStage string
	Detail       string
}

// ReviewReadKind classifies one by-candidate decision read.
type ReviewReadKind uint8

const (
	// ReviewReadFound means the Agent returned the newest decision bound to
	// exactly the requested candidate.
	ReviewReadFound ReviewReadKind = iota + 1
	// ReviewReadGap means the Agent has no decision bound to the requested
	// candidate. It never carries an older decision.
	ReviewReadGap
	// ReviewReadRefused means the Agent refused the query for a domain reason.
	ReviewReadRefused
	// ReviewReadIndeterminate means the answer could not be classified.
	ReviewReadIndeterminate
)

// ReviewReadResult is the classified outcome of one by-candidate read.
type ReviewReadResult struct {
	Kind         ReviewReadKind
	Record       *ReviewRecord
	Gap          *GapInfo
	Refusal      *Refusal
	UnknownStage string
	Detail       string
}

// ReviewListKind classifies one task decision-history page.
type ReviewListKind uint8

const (
	// ReviewListOK means the Agent returned one readable decision page.
	ReviewListOK ReviewListKind = iota + 1
	// ReviewListRefused means the Agent refused the query for a domain reason.
	ReviewListRefused
	// ReviewListIndeterminate means the answer could not be classified.
	ReviewListIndeterminate
)

// ReviewDecisionSummary is one history-page row: the durable decision facts and
// the candidate key. The candidate manifest and the evidence content are not
// part of a list row, so one page can never exceed the read bound and a page is
// never truncated into an unreadable answer.
type ReviewDecisionSummary struct {
	SchemaVersion int                `json:"schema_version"`
	DecisionID    string             `json:"decision_id"`
	OperationID   string             `json:"operation_id"`
	Candidate     ReviewCandidateKey `json:"candidate"`
	EvidenceCount int                `json:"evidence_count"`
	Decision      string             `json:"decision"`
	Reason        string             `json:"reason,omitempty"`
	Actor         string             `json:"actor"`
	DecidedAt     string             `json:"decided_at"`
	RecordSHA256  string             `json:"record_sha256"`
}

// ReviewListResult is the classified outcome of one decision-history page.
// Rows is non-nil for a successful page, so an empty history stays
// distinguishable from a failed read.
type ReviewListResult struct {
	Kind         ReviewListKind
	TaskID       string
	Rows         []ReviewDecisionSummary
	Refusal      *Refusal
	UnknownStage string
	Detail       string
}

// reviewCreateBody is the whole body of POST /review-decisions. It carries no
// actor and no decided_at: the Agent fixes both.
type reviewCreateBody struct {
	OperationID       string              `json:"operation_id"`
	CandidateManifest json.RawMessage     `json:"candidate_manifest"`
	Evidence          []ReviewEvidenceRef `json:"evidence"`
	Decision          string              `json:"decision"`
	Reason            string              `json:"reason,omitempty"`
}

// reviewEnvelope covers the discriminator and branch fields of one review
// answer.
type reviewEnvelope struct {
	Outcome   string                  `json:"outcome"`
	Decision  *ReviewRecord           `json:"decision"`
	Decisions []ReviewDecisionSummary `json:"decisions"`
	TaskID    string                  `json:"task_id"`
	Gap       *GapInfo                `json:"gap"`
	Refusal   *Refusal                `json:"refusal"`
	Stage     string                  `json:"stage"`
}

// CreateReviewDecision records one human decision bound to a candidate. It is
// idempotent by operation identity: the same identity with the same facts is a
// replay, a different fingerprint under the same identity is a conflict. It has
// no commit, push, deploy or publication side effect and no model/tool call.
func (c *HostClient) CreateReviewDecision(ctx context.Context, req ReviewCreateRequest) (ReviewWriteResult, error) {
	operationID := strings.TrimSpace(req.OperationID)
	if !validReviewOperationID(operationID) {
		return ReviewWriteResult{}, fmt.Errorf("client sender: operation id must be 1-256 control-free characters")
	}
	if len(req.CandidateManifest) == 0 {
		return ReviewWriteResult{}, fmt.Errorf("client sender: candidate manifest is required")
	}
	if len(req.CandidateManifest) > MaxReviewManifestBytes {
		return ReviewWriteResult{}, fmt.Errorf("client sender: candidate manifest exceeds %d bytes", MaxReviewManifestBytes)
	}
	if !json.Valid(req.CandidateManifest) {
		return ReviewWriteResult{}, fmt.Errorf("client sender: candidate manifest must be exactly one JSON value")
	}
	if !reviewDecisionValid(req.Decision) {
		return ReviewWriteResult{}, fmt.Errorf("client sender: decision must be accept or reject")
	}
	evidence, err := normalizeReviewEvidence(req.Evidence, req.Decision)
	if err != nil {
		return ReviewWriteResult{}, err
	}
	// The candidate manifest is embedded from the caller's raw bytes, never
	// re-encoded through a Go value: the text the reviewer supplied is the text
	// the Agent receives and canonicalises.
	body, err := marshalReviewCreateBody(operationID, req.CandidateManifest, evidence, req.Decision, req.Reason)
	if err != nil {
		return ReviewWriteResult{}, fmt.Errorf("client sender: encode review decision: %w", err)
	}
	status, raw, err := c.do(ctx, http.MethodPost, c.endpoint("/review-decisions", nil), body, true)
	if err != nil {
		return ReviewWriteResult{}, err
	}
	return classifyReviewWrite(status, raw), nil
}

// marshalReviewCreateBody builds the review write body by embedding the caller's
// raw candidate-manifest bytes. Marshalling a json.RawMessage would compact the
// document and break the byte-for-byte passthrough the review contract promises.
func marshalReviewCreateBody(operationID string, manifest json.RawMessage, evidence []ReviewEvidenceRef, decision, reason string) ([]byte, error) {
	operation, err := json.Marshal(operationID)
	if err != nil {
		return nil, err
	}
	encodedEvidence, err := json.Marshal(evidence)
	if err != nil {
		return nil, err
	}
	encodedDecision, err := json.Marshal(decision)
	if err != nil {
		return nil, err
	}
	encodedReason, err := json.Marshal(reason)
	if err != nil {
		return nil, err
	}
	var body bytes.Buffer
	body.Grow(len(manifest) + len(encodedEvidence) + 128)
	body.WriteString(`{"operation_id":`)
	body.Write(operation)
	body.WriteString(`,"candidate_manifest":`)
	body.Write(manifest)
	body.WriteString(`,"evidence":`)
	body.Write(encodedEvidence)
	body.WriteString(`,"decision":`)
	body.Write(encodedDecision)
	body.WriteString(`,"reason":`)
	body.Write(encodedReason)
	body.WriteString(`}`)
	return body.Bytes(), nil
}

// normalizeReviewEvidence validates, trims and de-duplicates any caller-supplied
// evidence and enforces the shared packet bounds. Caller evidence is optional
// for an accept: an empty list is forwarded unchanged so a controlled-change
// Agent derives its canonical five-class packet, while a legacy task's Agent
// still refuses it. Any supplied partial, unknown-kind, duplicate,
// empty-reference or over-bound evidence is refused locally; reject may carry
// none. The Agent re-validates every supplied packet.
func normalizeReviewEvidence(refs []ReviewEvidenceRef, decision string) ([]ReviewEvidenceRef, error) {
	if !reviewDecisionValid(decision) {
		return nil, fmt.Errorf("client sender: decision must be accept or reject")
	}
	// Current Agent contract: the module derives the canonical five-class
	// packet itself for controlled-change accepts; caller evidence is optional
	// and an absent list is forwarded so the Agent remains the authority.
	if len(refs) == 0 {
		return nil, nil
	}
	evidence := make([]ReviewEvidenceRef, 0, len(refs))
	seen := make(map[string]bool, len(refs))
	classes := make(map[string]bool, len(refs))
	classContent := make(map[string]int, len(refs))
	totalContent := 0
	for _, ref := range refs {
		kind := strings.TrimSpace(ref.Kind)
		if !IsReviewEvidenceKind(kind) {
			return nil, fmt.Errorf("client sender: evidence kind %q is not one of the five mandatory classes", kind)
		}
		reference := strings.TrimSpace(ref.Ref)
		if reference == "" || len(reference) > MaxReviewReferenceBytes {
			return nil, fmt.Errorf("client sender: evidence reference must be 1-%d non-space characters", MaxReviewReferenceBytes)
		}
		if len(ref.Content) > MaxReviewEvidenceContentBytes {
			return nil, fmt.Errorf("client sender: evidence content for class %q exceeds %d bytes", kind, MaxReviewEvidenceContentBytes)
		}
		classContent[kind] += len(ref.Content)
		if classContent[kind] > MaxReviewEvidenceContentBytes {
			return nil, fmt.Errorf("client sender: evidence content for class %q exceeds the %d-byte class bound", kind, MaxReviewEvidenceContentBytes)
		}
		totalContent += len(ref.Content)
		if totalContent > MaxReviewEvidenceContentTotalBytes {
			return nil, fmt.Errorf("client sender: evidence content exceeds the %d-byte total bound", MaxReviewEvidenceContentTotalBytes)
		}
		key := kind + "\x00" + reference
		if seen[key] {
			return nil, fmt.Errorf("client sender: duplicate evidence reference %q", reference)
		}
		seen[key] = true
		classes[kind] = true
		evidence = append(evidence, ReviewEvidenceRef{Kind: kind, Ref: reference, Content: ref.Content})
	}
	if decision == string(contracts.DecisionAccept) {
		for _, kind := range reviewEvidenceKinds() {
			if !classes[kind] {
				return nil, fmt.Errorf("client sender: an accept requires evidence in class %q", kind)
			}
			if !classHasContent(evidence, kind) {
				return nil, fmt.Errorf("client sender: an accept requires the content of class %q", kind)
			}
		}
	}
	if len(evidence) == 0 {
		return nil, nil
	}
	return evidence, nil
}

// classHasContent reports whether the class carries non-blank packet content.
func classHasContent(evidence []ReviewEvidenceRef, kind string) bool {
	for _, ref := range evidence {
		if ref.Kind == kind && strings.TrimSpace(ref.Content) != "" {
			return true
		}
	}
	return false
}

// ReviewDecisionByCandidate reads the newest decision bound to exactly one
// candidate. A changed candidate therefore reads as a gap, never as an older
// acceptance. It is a read: no model, tool or execution is involved.
func (c *HostClient) ReviewDecisionByCandidate(ctx context.Context, taskID, manifestSHA256 string) (ReviewReadResult, error) {
	taskID = strings.TrimSpace(taskID)
	if !validReviewOperationID(taskID) {
		return ReviewReadResult{}, fmt.Errorf("client sender: task id must be 1-256 control-free characters")
	}
	if !isLowerHexSHA256(manifestSHA256) {
		return ReviewReadResult{}, fmt.Errorf("client sender: manifest sha256 must be 64 lowercase hex digits")
	}
	query := url.Values{"task_id": {taskID}, "manifest_sha256": {manifestSHA256}}
	status, raw, err := c.do(ctx, http.MethodGet, c.endpoint("/review-decisions", query), nil, true)
	if err != nil {
		return ReviewReadResult{}, err
	}
	return classifyReviewRead(status, raw), nil
}

// ListReviewDecisions reads one bounded page of durable review decisions for a
// task, newest first. limit 0 means the Agent's default. It never writes a
// decision and never resolves evidence content.
func (c *HostClient) ListReviewDecisions(ctx context.Context, taskID string, limit int) (ReviewListResult, error) {
	taskID = strings.TrimSpace(taskID)
	if !validReviewOperationID(taskID) {
		return ReviewListResult{}, fmt.Errorf("client sender: task id must be 1-256 non-space, control-free characters")
	}
	if limit < 0 || limit > MaxReviewDecisionListLimit {
		return ReviewListResult{}, fmt.Errorf("client sender: decision limit %d is outside 0..%d (0 means the Agent default)", limit, MaxReviewDecisionListLimit)
	}
	query := url.Values{"task_id": {taskID}}
	if limit > 0 {
		query.Set("limit", strconv.Itoa(limit))
	}
	status, raw, err := c.do(ctx, http.MethodGet, c.endpoint("/review-decisions", query), nil, true)
	if err != nil {
		return ReviewListResult{}, err
	}
	return classifyReviewList(status, raw), nil
}

// classifyReviewWrite maps one decision-write answer. A 2xx answer without a
// usable decision is indeterminate, never a silent success.
func classifyReviewWrite(status int, raw []byte) ReviewWriteResult {
	var env reviewEnvelope
	_ = json.Unmarshal(raw, &env)
	if status >= 200 && status < 300 {
		record := env.Decision
		if (env.Outcome != "created" && env.Outcome != "replayed") || !reviewRecordUsable(record) {
			return ReviewWriteResult{Kind: ReviewWriteIndeterminate, UnknownStage: reviewUnknownStage(status, env), Detail: "missing_decision"}
		}
		kind := ReviewWriteCreated
		if env.Outcome == "replayed" {
			kind = ReviewWriteReplayed
		}
		return ReviewWriteResult{Kind: kind, Record: record}
	}
	if ref, refused := classifyRefusal(status, wireEnvelope{Outcome: env.Outcome, Refusal: env.Refusal}); refused {
		return ReviewWriteResult{Kind: ReviewWriteRefused, Refusal: ref}
	}
	return ReviewWriteResult{Kind: ReviewWriteIndeterminate, UnknownStage: reviewUnknownStage(status, env), Detail: statusCategory(status)}
}

// classifyReviewRead maps one by-candidate read answer to a decision, a gap, a
// refusal or an indeterminate result.
func classifyReviewRead(status int, raw []byte) ReviewReadResult {
	var env reviewEnvelope
	_ = json.Unmarshal(raw, &env)
	if status >= 200 && status < 300 {
		switch env.Outcome {
		case "found":
			if !reviewRecordUsable(env.Decision) {
				return ReviewReadResult{Kind: ReviewReadIndeterminate, Detail: "found_without_decision"}
			}
			return ReviewReadResult{Kind: ReviewReadFound, Record: env.Decision}
		case "gap":
			if env.Gap == nil {
				return ReviewReadResult{Kind: ReviewReadIndeterminate, Detail: "gap_without_reason"}
			}
			return ReviewReadResult{Kind: ReviewReadGap, Gap: env.Gap}
		}
		return ReviewReadResult{Kind: ReviewReadIndeterminate, Detail: "missing_read_branch"}
	}
	if ref, refused := classifyRefusal(status, wireEnvelope{Outcome: env.Outcome, Refusal: env.Refusal}); refused {
		return ReviewReadResult{Kind: ReviewReadRefused, Refusal: ref}
	}
	return ReviewReadResult{Kind: ReviewReadIndeterminate, UnknownStage: reviewUnknownStage(status, env), Detail: statusCategory(status)}
}

// classifyReviewList maps one decision-history summary answer. The page is
// bounded by the Agent; the Client does not re-sort or page it.
func classifyReviewList(status int, raw []byte) ReviewListResult {
	var env reviewEnvelope
	_ = json.Unmarshal(raw, &env)
	if status >= 200 && status < 300 {
		if env.Outcome != "listed" {
			return ReviewListResult{Kind: ReviewListIndeterminate, Detail: "missing_list_branch"}
		}
		rows := make([]ReviewDecisionSummary, 0, len(env.Decisions))
		for i := range env.Decisions {
			if !reviewSummaryUsable(&env.Decisions[i]) {
				return ReviewListResult{Kind: ReviewListIndeterminate, Detail: "unusable_decision_row"}
			}
			rows = append(rows, env.Decisions[i])
		}
		return ReviewListResult{Kind: ReviewListOK, TaskID: env.TaskID, Rows: rows}
	}
	if ref, refused := classifyRefusal(status, wireEnvelope{Outcome: env.Outcome, Refusal: env.Refusal}); refused {
		return ReviewListResult{Kind: ReviewListRefused, Refusal: ref}
	}
	return ReviewListResult{Kind: ReviewListIndeterminate, UnknownStage: reviewUnknownStage(status, env), Detail: statusCategory(status)}
}

// reviewRecordUsable reports whether a returned decision names its identity and
// the candidate it binds. A record without them cannot be shown as a decision.
func reviewRecordUsable(record *ReviewRecord) bool {
	if record == nil {
		return false
	}
	return record.DecisionID != "" &&
		reviewDecisionValid(record.Decision) &&
		record.Candidate.TaskID != "" &&
		record.Candidate.ManifestSHA256 != ""
}

// reviewSummaryUsable reports whether a history row names its identity and the
// candidate it binds.
func reviewSummaryUsable(row *ReviewDecisionSummary) bool {
	if row == nil {
		return false
	}
	return row.DecisionID != "" &&
		reviewDecisionValid(row.Decision) &&
		row.Candidate.TaskID != "" &&
		row.Candidate.ManifestSHA256 != ""
}

// reviewUnknownStage names the technical stage of an unusable review answer.
func reviewUnknownStage(status int, env reviewEnvelope) string {
	if env.Stage != "" {
		return env.Stage
	}
	if status == http.StatusServiceUnavailable {
		return "storage"
	}
	return "commit"
}

// validReviewOperationID reports whether a task or operation id can name exactly
// one review fact. The Agent bounds it at 256 bytes; it may not carry control
// characters (inner spaces are allowed and are not trimmed here).
func validReviewOperationID(value string) bool {
	if value == "" || len(value) > MaxReviewIdentifierBytes {
		return false
	}
	return strings.IndexFunc(value, unicode.IsControl) < 0
}

// isLowerHexSHA256 reports whether s is a lowercase 64-hex-digit SHA-256.
func isLowerHexSHA256(s string) bool {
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
