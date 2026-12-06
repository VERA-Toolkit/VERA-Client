// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode"
)

// The M3 human review seam (#287) is the Client's half of the review-decision
// route the Agent development host owns:
//
//	POST /review-decisions   record one human decision bound to a candidate
//	                         manifest and its evidence references
//	GET  /review-decisions   read one decision by candidate (task_id plus
//	                         manifest_sha256) or the bounded decision history
//	                         of a task
//
// The Client only forwards and displays such a decision. It never resolves an
// evidence reference to its content, never commits, pushes, deploys or
// publishes, and never contacts a model, a Router or a tool. The wire
// spellings below are this batch's Go-side placeholders, not a frozen
// encoding: the Agent module owns the same spellings until the contract freezes
// them.
//
// An evidence reference is an opaque identifier or digest (m3review.EvidenceRef
// on the Agent side), never the evidence body. The Client must keep that
// distinction: it displays the reference it was given and says that resolving it
// to content is a later seam, instead of inventing or fetching a body.

// reviewEvidenceKinds is the closed vocabulary of the five mandatory evidence
// classes in display order (grill decision D8). An accept requires at least one
// reference in every class; the Agent refuses the record otherwise and the local
// host mirrors the same order for its own gating and display.
var reviewEvidenceKinds = []string{
	"candidate_baseline_diff",
	"precheck",
	"verification",
	"unknown_cleanup_cost",
	"limits_uncovered",
}

// MaxReviewDecisionListLimit bounds one task decision page. It mirrors the
// Agent's storage bound so the local host can refuse an unusable page size
// before forwarding it.
const MaxReviewDecisionListLimit = 100

// ReviewEvidenceKinds returns a copy of the five mandatory evidence classes in
// display order.
func ReviewEvidenceKinds() []string {
	return append([]string(nil), reviewEvidenceKinds...)
}

// IsReviewEvidenceKind reports whether kind is one of the five mandatory
// evidence classes.
func IsReviewEvidenceKind(kind string) bool {
	for _, known := range reviewEvidenceKinds {
		if kind == known {
			return true
		}
	}
	return false
}

// ReviewEvidenceRef is one opaque reference to an evidence document the human
// saw. Ref is an identifier or digest, never the evidence body.
type ReviewEvidenceRef struct {
	Kind string `json:"kind"`
	Ref  string `json:"ref"`
}

// ReviewCandidateKey is the content-addressed identity of the candidate a
// decision is bound to. ManifestSHA256 covers the exact canonical candidate
// manifest document.
type ReviewCandidateKey struct {
	TaskID         string `json:"task_id"`
	BaselineCommit string `json:"baseline_commit"`
	RepoRef        string `json:"repo_ref"`
	WriteSetDigest string `json:"write_set_digest"`
	DiffSHA256     string `json:"diff_sha256"`
	ManifestSHA256 string `json:"manifest_sha256"`
}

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

// ReviewListResult is the classified outcome of one decision-history page.
// Records is non-nil for a successful page, so an empty history stays
// distinguishable from a failed read.
type ReviewListResult struct {
	Kind         ReviewListKind
	TaskID       string
	Records      []ReviewRecord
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
	Outcome   string         `json:"outcome"`
	Decision  *ReviewRecord  `json:"decision"`
	Decisions []ReviewRecord `json:"decisions"`
	TaskID    string         `json:"task_id"`
	Gap       *GapInfo       `json:"gap"`
	Refusal   *Refusal       `json:"refusal"`
	Stage     string         `json:"stage"`
}

// CreateReviewDecision records one human decision bound to a candidate. It is
// idempotent by operation identity: the same identity with the same facts is a
// replay, a different fingerprint under the same identity is a conflict. It has
// no commit, push, deploy or publication side effect and no model/tool call.
func (c *HostClient) CreateReviewDecision(ctx context.Context, req ReviewCreateRequest) (ReviewWriteResult, error) {
	operationID := strings.TrimSpace(req.OperationID)
	if !validReviewOperationID(operationID) {
		return ReviewWriteResult{}, fmt.Errorf("client sender: operation id must be 1-256 non-space, control-free characters")
	}
	if len(req.CandidateManifest) == 0 {
		return ReviewWriteResult{}, fmt.Errorf("client sender: candidate manifest is required")
	}
	if req.Decision != "accept" && req.Decision != "reject" {
		return ReviewWriteResult{}, fmt.Errorf("client sender: decision must be accept or reject")
	}
	body, err := json.Marshal(reviewCreateBody{
		OperationID:       operationID,
		CandidateManifest: req.CandidateManifest,
		Evidence:          req.Evidence,
		Decision:          req.Decision,
		Reason:            req.Reason,
	})
	if err != nil {
		return ReviewWriteResult{}, fmt.Errorf("client sender: encode review decision: %w", err)
	}
	status, raw, err := c.do(ctx, http.MethodPost, c.endpoint("/review-decisions", nil), body, true)
	if err != nil {
		return ReviewWriteResult{}, err
	}
	return classifyReviewWrite(status, raw), nil
}

// ReviewDecisionByCandidate reads the newest decision bound to exactly one
// candidate. A changed candidate therefore reads as a gap, never as an older
// acceptance. It is a read: no model, tool or execution is involved.
func (c *HostClient) ReviewDecisionByCandidate(ctx context.Context, taskID, manifestSHA256 string) (ReviewReadResult, error) {
	taskID = strings.TrimSpace(taskID)
	if !validReviewOperationID(taskID) {
		return ReviewReadResult{}, fmt.Errorf("client sender: task id must be 1-256 non-space, control-free characters")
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
		return ReviewListResult{}, fmt.Errorf("client sender: decision limit %d is outside 1..%d", limit, MaxReviewDecisionListLimit)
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

// classifyReviewList maps one decision-history answer. The page is bounded by
// the Agent; the Client does not re-sort or page it.
func classifyReviewList(status int, raw []byte) ReviewListResult {
	var env reviewEnvelope
	_ = json.Unmarshal(raw, &env)
	if status >= 200 && status < 300 {
		if env.Outcome != "listed" {
			return ReviewListResult{Kind: ReviewListIndeterminate, Detail: "missing_list_branch"}
		}
		records := make([]ReviewRecord, 0, len(env.Decisions))
		for i := range env.Decisions {
			if !reviewRecordUsable(&env.Decisions[i]) {
				return ReviewListResult{Kind: ReviewListIndeterminate, Detail: "unusable_decision_row"}
			}
			records = append(records, env.Decisions[i])
		}
		return ReviewListResult{Kind: ReviewListOK, TaskID: env.TaskID, Records: records}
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
		(record.Decision == "accept" || record.Decision == "reject") &&
		record.Candidate.TaskID != "" &&
		record.Candidate.ManifestSHA256 != ""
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
// characters.
func validReviewOperationID(value string) bool {
	if value == "" || len(value) > 256 {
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
