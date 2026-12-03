// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"time"
)

var (
	// ErrNotSent means this call issued no request: the association could not
	// be read or made durable before sending. It is the only sender error that
	// proves zero sends for the call.
	ErrNotSent = errors.New("client sender: association not durable, no request was issued")
	// ErrOutcomeNotRecorded means a request may have been issued but its outcome
	// could not be recorded durably. It never proves zero sends.
	ErrOutcomeNotRecorded = errors.New("client sender: outcome not recorded, the request may have been sent")
	// ErrAssociationConflict means the operation identity is already bound to a
	// different request; the stored binding is never rewritten.
	ErrAssociationConflict = errors.New("client sender: operation id is bound to a different request")
)

// AssociationConflictError carries the reason a replayed identity no longer
// matches its stored binding. It unwraps to ErrAssociationConflict, so callers
// can test either the sentinel or the concrete reason.
type AssociationConflictError struct {
	// Reason is one of content_mismatch, target_mismatch or premise_mismatch.
	Reason string
}

func (e *AssociationConflictError) Error() string {
	return fmt.Sprintf("client sender: operation id is bound to a different request (%s)", e.Reason)
}

// Unwrap makes errors.Is(err, ErrAssociationConflict) true.
func (e *AssociationConflictError) Unwrap() error { return ErrAssociationConflict }

// KVStore is the narrow store surface the sender needs; *Store implements it.
// Get reports ErrNotFound for an absent key, and Put returns nil only after the
// value is durable.
type KVStore interface {
	Get(key string) ([]byte, error)
	Put(key string, value []byte) error
}

// SendRequest is one session input. For an existing session it names the
// session; for the first input of a new session Mode is "new" and SessionID is
// empty, because the Agent forms the session and admits the input in one
// commit. It is the whole request: the sender digests it and never rewrites it
// afterwards.
//
// TargetAgent and TargetScope are the non-secret labels of the agent and scope
// the input is aimed at. They are persisted with the association before the
// request is issued, so a later reconciliation knows what the original
// operation was for; they are not sent, because the development host fixes its
// own subject and scope. Neither may carry a credential.
type SendRequest struct {
	OperationID  string
	SessionID    string
	Mode         string
	TargetAgent  string
	TargetScope  string
	PremiseBasis string
	ContentText  string
}

// validate rejects an incomplete or unusable request before anything is stored
// or sent. Every stored label is bounded here, so no unbounded value reaches
// the store key or the association record.
func (r SendRequest) validate() error {
	if err := validateLabel("operation id", r.OperationID); err != nil {
		return err
	}
	if err := validateLabel("target agent", r.TargetAgent); err != nil {
		return err
	}
	if err := validateLabel("target scope", r.TargetScope); err != nil {
		return err
	}
	switch r.Mode {
	case "":
		if err := validateLabel("session id", r.SessionID); err != nil {
			return err
		}
		if err := validatePathSegment("session id", r.SessionID); err != nil {
			return err
		}
	case "new":
		if r.SessionID != "" {
			return fmt.Errorf("client sender: a new-session input must not name a session")
		}
	default:
		return fmt.Errorf("client sender: unknown input mode %q", r.Mode)
	}
	if r.PremiseBasis == "" {
		return fmt.Errorf("client sender: premise basis is empty")
	}
	if r.ContentText == "" {
		return fmt.Errorf("client sender: content text is empty")
	}
	return nil
}

// digest returns the request digest stored with the association. It covers the
// whole request, so reusing an operation id for different content is detected
// instead of silently overwriting the binding. An existing-session request
// keeps the original field list, so associations stored by an earlier build
// still reconcile; a new-session request adds its mode, so the two shapes can
// never be mistaken for each other.
func (r SendRequest) digest() string {
	fields := []string{
		hostContractVersion,
		hostKindSessionInput,
		r.OperationID,
		r.SessionID,
		r.TargetAgent,
		r.TargetScope,
		r.PremiseBasis,
		r.ContentText,
	}
	if r.Mode == "new" {
		fields = append(fields, "mode:new")
	}
	return fieldDigest(fields)
}

// contentDigest is the non-secret fingerprint of the content text. It is stored
// so a replayed identity can say whether the content, the premise or the target
// changed, without keeping the text itself.
func (r SendRequest) contentDigest() string {
	return fieldDigest([]string{"content", r.ContentText})
}

// premiseDigest is the non-secret fingerprint of the premise basis.
func (r SendRequest) premiseDigest() string {
	return fieldDigest([]string{"premise", r.PremiseBasis})
}

// fieldDigest hashes a length-prefixed field list, so moving characters between
// fields cannot produce the same digest.
func fieldDigest(fields []string) string {
	h := sha256.New()
	for _, field := range fields {
		_, _ = h.Write([]byte(strconv.Itoa(len(field)) + ":" + field + "\n"))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// conflictReason names which part of a replay differs from the stored binding,
// using the closed refusal reasons of the contract. A new-session association
// has no request session id: the Agent assigns it, so it is not compared.
func (r SendRequest) conflictReason(rec Association) string {
	if r.Mode != rec.Mode {
		return "target_mismatch"
	}
	if rec.TargetAgent != r.TargetAgent || rec.TargetScope != r.TargetScope {
		return "target_mismatch"
	}
	if r.Mode != "new" && rec.SessionID != r.SessionID {
		return "target_mismatch"
	}
	if rec.PremiseDigest != "" && rec.PremiseDigest != r.premiseDigest() {
		return "premise_mismatch"
	}
	return "content_mismatch"
}

// Sender drives one association through the closed send state machine, storing
// every step before it happens. It has no retry loop: one Send issues at most
// one admission request.
//
// The order is fixed. pending is stored before anything else; sent is stored
// before the request leaves the process; the result is stored only from the
// host's own answer. If the sent write fails, nothing is sent. If the answer is
// ambiguous, the association becomes unknown and is reconciled by identity
// lookup, never by resending.
//
// A process that dies between the sent write and the request leaves the record
// sent, so the next call for that identity only looks it up; a lookup gap turns
// it into unknown, where it stays. An association can therefore remain
// unresolved although nothing reached the host. That is the deliberate cost of
// never sending the same input twice, and it is why only a persistence failure
// is ever reported as zero sends.
type Sender struct {
	kv     KVStore
	client *HostClient
}

// NewSender returns a sender writing associations to kv and talking to client.
// A Sender is not safe for concurrent use: one operation identity must be
// driven by one caller at a time, and the store's host lock is the only
// cross-process serialization.
func NewSender(kv KVStore, client *HostClient) *Sender {
	return &Sender{kv: kv, client: client}
}

// Association reads the durable association for operationID without issuing any
// request. A missing record is not an error. The local host uses it to refuse an
// input aimed at a different session before writing a pending entry into that
// session's state index.
func (s *Sender) Association(operationID string) (Association, bool, error) {
	if err := validateLabel("operation id", operationID); err != nil {
		return Association{}, false, err
	}
	return s.load(associationKey(operationID))
}

// Send records one session input and sends it at most once.
//
// The returned association is the durable record after the call. A nil error
// with StateUnknown means the request may have been sent and no receipt has
// been recovered: that is an honest unknown, not zero sends. ErrNotSent is
// the only error that proves nothing was sent; ErrOutcomeNotRecorded never does.
func (s *Sender) Send(ctx context.Context, req SendRequest) (Association, error) {
	if err := req.validate(); err != nil {
		return Association{}, err
	}
	digest := req.digest()
	key := associationKey(req.OperationID)

	rec, found, err := s.load(key)
	if err != nil {
		return Association{}, fmt.Errorf("%w: %w", ErrNotSent, err)
	}
	if found {
		if rec.RequestDigest != digest {
			return rec, &AssociationConflictError{Reason: req.conflictReason(rec)}
		}
		switch rec.State {
		case StateAccepted:
			// A terminal acceptance is never re-attempted; it is replayed as it
			// was stored, with the original receipt.
			rec.Replayed = true
			return rec, nil
		case StateFailed:
			return rec, nil
		case StateSent, StateUnknown:
			// The outcome is not this client's to guess: reconcile by the
			// original identity and never resend.
			return s.reconcile(ctx, rec)
		case StatePending:
			// A durable pending without a durable sent marker proves that no
			// request was issued under this identity.
		default:
			return rec, fmt.Errorf("%w: %q has state %q", ErrCorrupt, key, rec.State)
		}
	} else {
		created := timestamp(time.Now())
		rec = Association{
			OperationID:   req.OperationID,
			SessionID:     req.SessionID,
			Mode:          req.Mode,
			TargetAgent:   req.TargetAgent,
			TargetScope:   req.TargetScope,
			RequestDigest: digest,
			ContentDigest: req.contentDigest(),
			PremiseDigest: req.premiseDigest(),
			State:         StatePending,
			CreatedAt:     created,
			UpdatedAt:     created,
		}
		if err := s.store(key, rec); err != nil {
			return Association{}, fmt.Errorf("%w: %w", ErrNotSent, err)
		}
	}

	// Mark the association as issued before the request exists. A failure here
	// keeps the request in this process and leaves the durable record unchanged.
	issued := rec
	issued.State = StateSent
	issued.UpdatedAt = timestamp(time.Now())
	if err := s.store(key, issued); err != nil {
		return rec, fmt.Errorf("%w: %w", ErrNotSent, err)
	}
	rec = issued

	var result AdmitResult
	if req.Mode == "new" {
		result, err = s.client.AdmitNew(ctx, AdmitNewRequest{
			OperationID:  req.OperationID,
			PremiseBasis: req.PremiseBasis,
			ContentText:  req.ContentText,
		})
	} else {
		result, err = s.client.Admit(ctx, AdmitRequest{
			OperationID:  req.OperationID,
			SessionID:    req.SessionID,
			PremiseBasis: req.PremiseBasis,
			ContentText:  req.ContentText,
		})
	}
	if err != nil {
		return s.markUnknown(ctx, rec, "admit: "+err.Error(), "")
	}
	switch result.Kind {
	case AdmitAccepted:
		rec.State = StateAccepted
		rec.Receipt = result.Receipt
		if req.Mode == "new" && result.SessionID != "" {
			// The Agent named the session the first input formed. Keeping it on
			// the association is local, non-secret provenance; the draft binding
			// is still the caller's record.
			rec.SessionID = result.SessionID
		}
		rec.RefusalCode = ""
		rec.RefusalReason = ""
		rec.UnknownStage = ""
		rec.LastError = ""
		rec.Replayed = result.Replayed
		return s.record(key, rec)
	case AdmitRefused:
		rec.State = StateFailed
		rec.Receipt = nil
		rec.RefusalCode = oneLine(result.Refusal.Code)
		rec.RefusalReason = oneLine(result.Refusal.Reason)
		rec.UnknownStage = ""
		rec.LastError = "refused: " + result.Refusal.Label()
		return s.record(key, rec)
	default:
		return s.markUnknown(ctx, rec, "admit indeterminate: "+result.Detail, result.UnknownStage)
	}
}

// markUnknown records that the request may have been applied, then reconciles
// it. The unknown record is stored first so that a crash during the lookup
// leaves an honest unknown behind.
func (s *Sender) markUnknown(ctx context.Context, rec Association, reason, stage string) (Association, error) {
	rec.State = StateUnknown
	rec.Receipt = nil
	rec.RefusalCode = ""
	rec.RefusalReason = ""
	if stage != "" {
		rec.UnknownStage = stage
	}
	rec.LastError = reason
	rec.UpdatedAt = timestamp(time.Now())
	if err := s.store(associationKey(rec.OperationID), rec); err != nil {
		return rec, fmt.Errorf("%w: %w", ErrOutcomeNotRecorded, err)
	}
	return s.reconcile(ctx, rec)
}

// reconcile asks the host what happened to the original identity. It never
// sends the input again: a hit stores the receipt, and everything else leaves
// the association unknown with the uncovered gap recorded.
func (s *Sender) reconcile(ctx context.Context, rec Association) (Association, error) {
	result, err := s.client.Lookup(ctx, rec.OperationID)
	switch {
	case err != nil:
		rec.State = StateUnknown
		rec.LastError = "lookup: " + err.Error()
	case result.Kind == LookupFound:
		rec.State = StateAccepted
		rec.Receipt = result.Receipt
		if rec.SessionID == "" {
			rec.SessionID = sessionIDFromReceipt(result.Receipt)
		}
		rec.RefusalCode = ""
		rec.RefusalReason = ""
		rec.UnknownStage = ""
		rec.LastError = ""
	case result.Kind == LookupGap:
		rec.State = StateUnknown
		rec.LastError = "lookup gap: " + result.Gap.Reason + "/" + result.Gap.Scope
	case result.Kind == LookupRefused:
		rec.State = StateUnknown
		rec.LastError = "lookup refused: " + result.Refusal.Label()
	default:
		rec.State = StateUnknown
		if result.UnknownStage != "" {
			rec.UnknownStage = result.UnknownStage
		}
		rec.LastError = "lookup indeterminate: " + result.Detail
	}
	return s.record(associationKey(rec.OperationID), rec)
}

// record stores the final state of an association.
func (s *Sender) record(key string, rec Association) (Association, error) {
	rec.UpdatedAt = timestamp(time.Now())
	if err := s.store(key, rec); err != nil {
		return rec, fmt.Errorf("%w: %w", ErrOutcomeNotRecorded, err)
	}
	return rec, nil
}

// load reads one association; a missing key is not an error.
func (s *Sender) load(key string) (Association, bool, error) {
	raw, err := s.kv.Get(key)
	if errors.Is(err, ErrNotFound) {
		return Association{}, false, nil
	}
	if err != nil {
		return Association{}, false, err
	}
	rec, err := decodeAssociation(key, raw)
	if err != nil {
		return Association{}, false, err
	}
	return rec, true, nil
}

// store persists one association after checking that the write only moves the
// record forward through the closed state set. It is the single choke point for
// last_error: every branch is flattened to one bounded line here, so no path
// can store an unbounded or multi-line account.
func (s *Sender) store(key string, rec Association) error {
	if !rec.State.valid() {
		return fmt.Errorf("client sender: refusing to store state %q", rec.State)
	}
	rec.LastError = oneLine(rec.LastError)
	if current, found, err := s.load(key); err != nil {
		return err
	} else if found && !stateTransitionAllowed(current.State, rec.State) {
		return fmt.Errorf("client sender: refusing transition %q -> %q for %q", current.State, rec.State, key)
	}
	raw, err := encodeAssociation(rec)
	if err != nil {
		return err
	}
	return s.kv.Put(key, raw)
}
