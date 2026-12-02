// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"
)

// The local session journal adds three deterministic keys to the existing
// key-value store. It does not change the store schema. Two are direct lookups;
// the third is one bounded index used only to discover unresolved creations
// after the browser-side operation id is lost.
//
//	create:v1:<operation_id>          one durable creation attempt
//	state:v1:<session_id>             the creation identity and input operations
//	index:v1:create:unresolved         bounded list of unresolved creation ids
const (
	creationKeyPrefix     = "create:v1:"
	sessionStateKeyPrefix = "state:v1:"
	creationIndexKey      = "index:v1:create:unresolved"

	// maxTrackedInputs bounds the per-session input index, so a session state
	// record cannot grow without limit. Dropping an old reference never deletes
	// its association (assoc:v1:<operation_id>): the operation stays
	// reconcilable by identity, it is only no longer listed on the page.
	maxTrackedInputs = 20

	// maxUnresolvedCreations bounds the creation index. The index never evicts
	// an unresolved operation silently: a full index refuses a new creation
	// before any request is sent, and terminal records free their entry when
	// they are stored or read.
	maxUnresolvedCreations = 50
)

// ErrCreationNotSent means this call issued no creation request: the creation
// record or the unresolved index could not be made durable before sending. It is
// the only creation error that proves zero requests for the call.
var ErrCreationNotSent = errors.New("client session: creation record not durable, no request was issued")

// ErrCreationIndexFull means the bounded unresolved index is full. A new
// creation is refused before any request is sent; no unresolved entry is
// evicted to make room.
var ErrCreationIndexFull = errors.New("client session: unresolved creation index is full")

// ErrNoCreationRecord means a recovery was asked for an operation id that has
// no durable creation record.
var ErrNoCreationRecord = errors.New("client session: no creation record for operation")

// CreationRecord is the durable record of one independent session creation. It
// is written before the creation request is issued, so a crash or an unclear
// answer is reconciled by the same identity instead of creating a new one.
type CreationRecord struct {
	OperationID string `json:"operation_id"`
	State       State  `json:"state"`
	SessionID   string `json:"session_id,omitempty"`
	CreatedAt   string `json:"created_at,omitempty"`
	UpdatedAt   string `json:"updated_at,omitempty"`
	LastError   string `json:"last_error,omitempty"`
}

// InputRecord is one session-input operation this client knows about for a
// session. It points at the association record under assoc:v1:<operation_id>;
// it does not duplicate the receipt.
type InputRecord struct {
	OperationID string `json:"operation_id"`
	State       State  `json:"state"`
	UpdatedAt   string `json:"updated_at"`
	LastError   string `json:"last_error,omitempty"`
}

// SessionState is the durable local index of one known session. It is keyed by
// session id, so a page reload can recover the creation identity and the known
// input operations without scanning the store.
type SessionState struct {
	SessionID         string        `json:"session_id"`
	CreateOperationID string        `json:"create_operation_id,omitempty"`
	CreatedAt         string        `json:"created_at,omitempty"`
	Inputs            []InputRecord `json:"inputs"`
	UpdatedAt         string        `json:"updated_at"`
}

// SessionJournal reads and writes the two session keys on top of the existing
// KVStore. It has no cache: every read goes to the store.
type SessionJournal struct {
	kv KVStore
}

// NewSessionJournal returns a journal writing through kv.
func NewSessionJournal(kv KVStore) *SessionJournal { return &SessionJournal{kv: kv} }

func creationKey(operationID string) string   { return creationKeyPrefix + operationID }
func sessionStateKey(sessionID string) string { return sessionStateKeyPrefix + sessionID }

// LoadCreation reads one creation record; a missing key is not an error.
func (j *SessionJournal) LoadCreation(operationID string) (CreationRecord, bool, error) {
	if err := validateLabel("operation id", operationID); err != nil {
		return CreationRecord{}, false, err
	}
	raw, err := j.kv.Get(creationKey(operationID))
	if errors.Is(err, ErrNotFound) {
		return CreationRecord{}, false, nil
	}
	if err != nil {
		return CreationRecord{}, false, err
	}
	var rec CreationRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return CreationRecord{}, false, fmt.Errorf("%w: %s is not a valid creation record: %v", ErrCorrupt, creationKey(operationID), err)
	}
	if rec.OperationID != operationID {
		return CreationRecord{}, false, fmt.Errorf("%w: %s names operation %q", ErrCorrupt, creationKey(operationID), rec.OperationID)
	}
	if !rec.State.valid() {
		return CreationRecord{}, false, fmt.Errorf("%w: %s has state %q", ErrCorrupt, creationKey(operationID), rec.State)
	}
	return rec, true, nil
}

// SaveCreation stores one creation record, refusing a transition that would
// erase a known outcome.
func (j *SessionJournal) SaveCreation(rec CreationRecord) error {
	if err := validateLabel("operation id", rec.OperationID); err != nil {
		return err
	}
	if !rec.State.valid() {
		return fmt.Errorf("client session: refusing to store creation state %q", rec.State)
	}
	if rec.SessionID != "" {
		if err := validateLabel("session id", rec.SessionID); err != nil {
			return err
		}
	}
	key := creationKey(rec.OperationID)
	if current, found, err := j.LoadCreation(rec.OperationID); err != nil {
		return err
	} else if found && !creationStateTransitionAllowed(current.State, rec.State) {
		return fmt.Errorf("client session: refusing creation transition %q -> %q for %q", current.State, rec.State, key)
	}
	rec.LastError = oneLine(rec.LastError)
	rec.UpdatedAt = timestamp(time.Now())
	raw, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("client session: encode creation %q: %w", rec.OperationID, err)
	}
	return j.kv.Put(key, raw)
}

// creationStateTransitionAllowed is the creation record's transition rule. It
// matches the shared state machine except that a pending record may become
// accepted when an original-identity lookup finds a session created by another
// actor. Pending still proves this client sent nothing, and the transition does
// not imply a send; it only records the lookup result.
func creationStateTransitionAllowed(from, to State) bool {
	if from == StatePending && to == StateAccepted {
		return true
	}
	return stateTransitionAllowed(from, to)
}

// LoadSession reads one session state; a missing key is not an error.
func (j *SessionJournal) LoadSession(sessionID string) (SessionState, bool, error) {
	if err := validateLabel("session id", sessionID); err != nil {
		return SessionState{}, false, err
	}
	raw, err := j.kv.Get(sessionStateKey(sessionID))
	if errors.Is(err, ErrNotFound) {
		return SessionState{}, false, nil
	}
	if err != nil {
		return SessionState{}, false, err
	}
	var st SessionState
	if err := json.Unmarshal(raw, &st); err != nil {
		return SessionState{}, false, fmt.Errorf("%w: %s is not a valid session state: %v", ErrCorrupt, sessionStateKey(sessionID), err)
	}
	if st.SessionID != sessionID {
		return SessionState{}, false, fmt.Errorf("%w: %s names session %q", ErrCorrupt, sessionStateKey(sessionID), st.SessionID)
	}
	for _, in := range st.Inputs {
		if !in.State.valid() || in.OperationID == "" {
			return SessionState{}, false, fmt.Errorf("%w: %s has an invalid input reference", ErrCorrupt, sessionStateKey(sessionID))
		}
	}
	return st, true, nil
}

// SaveSession stores one session state after validating its bounded content.
func (j *SessionJournal) SaveSession(st SessionState) error {
	if err := validateLabel("session id", st.SessionID); err != nil {
		return err
	}
	if st.CreateOperationID != "" {
		if err := validateLabel("create operation id", st.CreateOperationID); err != nil {
			return err
		}
	}
	if len(st.Inputs) > maxTrackedInputs {
		return fmt.Errorf("client session: %d input references, above the %d limit", len(st.Inputs), maxTrackedInputs)
	}
	for _, in := range st.Inputs {
		if err := validateLabel("input operation id", in.OperationID); err != nil {
			return err
		}
		if !in.State.valid() {
			return fmt.Errorf("client session: refusing to store input state %q", in.State)
		}
	}
	st.UpdatedAt = timestamp(time.Now())
	raw, err := json.Marshal(st)
	if err != nil {
		return fmt.Errorf("client session: encode session %q: %w", st.SessionID, err)
	}
	return j.kv.Put(sessionStateKey(st.SessionID), raw)
}

// RecordCreation stores the accepted creation identity once a session id is
// known. Repeating it with the same creation identity is harmless and keeps the
// already tracked inputs.
func (j *SessionJournal) RecordCreation(sessionID, operationID, createdAt string) error {
	st, found, err := j.LoadSession(sessionID)
	if err != nil {
		return err
	}
	if !found {
		st = SessionState{SessionID: sessionID, Inputs: []InputRecord{}}
	}
	if st.CreateOperationID != "" && st.CreateOperationID != operationID {
		return fmt.Errorf("client session: session %q is already bound to creation identity %q", sessionID, st.CreateOperationID)
	}
	st.CreateOperationID = operationID
	if createdAt != "" {
		st.CreatedAt = createdAt
	}
	return j.SaveSession(st)
}

// creationIndex is the on-disk shape of the bounded unresolved index. It holds
// only operation ids: each id still resolves to its own create:v1 record, which
// stays authoritative for state, session id and last error.
type creationIndex struct {
	OperationIDs []string `json:"operation_ids"`
}

// cleanOperationIDs validates and de-duplicates index entries.
func cleanOperationIDs(ids []string) ([]string, error) {
	seen := make(map[string]bool, len(ids))
	out := make([]string, 0, len(ids))
	for _, operationID := range ids {
		if err := validateLabel("operation id", operationID); err != nil {
			return nil, err
		}
		if seen[operationID] {
			continue
		}
		seen[operationID] = true
		out = append(out, operationID)
	}
	return out, nil
}

// loadCreationIndex reads and validates the bounded index. A missing key is an
// empty index; a corrupt or over-bound index is an error, so a caller never
// sends a creation request it could not recover.
func (j *SessionJournal) loadCreationIndex() (creationIndex, error) {
	raw, err := j.kv.Get(creationIndexKey)
	if errors.Is(err, ErrNotFound) {
		return creationIndex{OperationIDs: []string{}}, nil
	}
	if err != nil {
		return creationIndex{}, err
	}
	var idx creationIndex
	if err := json.Unmarshal(raw, &idx); err != nil {
		return creationIndex{}, fmt.Errorf("%w: %s is not a valid creation index: %v", ErrCorrupt, creationIndexKey, err)
	}
	ids, err := cleanOperationIDs(idx.OperationIDs)
	if err != nil {
		return creationIndex{}, fmt.Errorf("%w: %s: %v", ErrCorrupt, creationIndexKey, err)
	}
	if len(ids) > maxUnresolvedCreations {
		return creationIndex{}, fmt.Errorf("%w: %s holds %d operations, above the %d limit", ErrCorrupt, creationIndexKey, len(ids), maxUnresolvedCreations)
	}
	return creationIndex{OperationIDs: ids}, nil
}

// saveCreationIndex writes the bounded index after checking its shape. It is
// one Put, not a transaction with the creation record.
func (j *SessionJournal) saveCreationIndex(idx creationIndex) error {
	ids, err := cleanOperationIDs(idx.OperationIDs)
	if err != nil {
		return err
	}
	if len(ids) > maxUnresolvedCreations {
		return fmt.Errorf("client session: %d unresolved creations, above the %d limit", len(ids), maxUnresolvedCreations)
	}
	raw, err := json.Marshal(creationIndex{OperationIDs: ids})
	if err != nil {
		return fmt.Errorf("client session: encode creation index: %w", err)
	}
	return j.kv.Put(creationIndexKey, raw)
}

// ensureCreationIndexCapacity refuses a new operation before its creation
// record is written when the index is already full. An operation already in the
// index is always allowed.
func (j *SessionJournal) ensureCreationIndexCapacity(operationID string) error {
	if err := validateLabel("operation id", operationID); err != nil {
		return err
	}
	idx, err := j.loadCreationIndex()
	if err != nil {
		return err
	}
	for _, existing := range idx.OperationIDs {
		if existing == operationID {
			return nil
		}
	}
	if len(idx.OperationIDs) >= maxUnresolvedCreations {
		return ErrCreationIndexFull
	}
	return nil
}

// addUnresolvedCreation adds one operation id to the index. A full index is a
// refusal, never a silent eviction.
func (j *SessionJournal) addUnresolvedCreation(operationID string) error {
	if err := validateLabel("operation id", operationID); err != nil {
		return err
	}
	idx, err := j.loadCreationIndex()
	if err != nil {
		return err
	}
	for _, existing := range idx.OperationIDs {
		if existing == operationID {
			return nil
		}
	}
	if len(idx.OperationIDs) >= maxUnresolvedCreations {
		return ErrCreationIndexFull
	}
	idx.OperationIDs = append(idx.OperationIDs, operationID)
	return j.saveCreationIndex(idx)
}

// removeUnresolvedCreation removes one operation id. A missing entry is not an
// error; a failed write leaves the entry for the next read to clean again.
func (j *SessionJournal) removeUnresolvedCreation(operationID string) error {
	if err := validateLabel("operation id", operationID); err != nil {
		return err
	}
	idx, err := j.loadCreationIndex()
	if err != nil {
		return err
	}
	out := make([]string, 0, len(idx.OperationIDs))
	for _, existing := range idx.OperationIDs {
		if existing != operationID {
			out = append(out, existing)
		}
	}
	if len(out) == len(idx.OperationIDs) {
		return nil
	}
	idx.OperationIDs = out
	return j.saveCreationIndex(idx)
}

// inputIndexTransitionAllowed is the index's own rule. It is looser than the
// association state machine because the index records only two points: the
// pre-send pending write and the association's final state (the association's
// sent marker is not mirrored here). It is strict in the direction that
// matters: an accepted, failed or unknown outcome is never replaced by a
// pre-send pending write.
func inputIndexTransitionAllowed(from, to State) bool {
	if from == to {
		return true
	}
	switch from {
	case StateAccepted, StateFailed:
		return false
	case StateUnknown:
		return to == StateAccepted
	default: // pending: the association may already be terminal on a retry
		return true
	}
}

// NoteInput inserts or updates one input reference in the session index. If the
// session has no local state yet, a state record is created without a creation
// identity: the session then came from the host directory, not from this
// client, and the page says so instead of inventing an operation id.
func (j *SessionJournal) NoteInput(sessionID, operationID string, state State, lastError string) (SessionState, error) {
	if err := validateLabel("session id", sessionID); err != nil {
		return SessionState{}, err
	}
	if err := validateLabel("input operation id", operationID); err != nil {
		return SessionState{}, err
	}
	if !state.valid() {
		return SessionState{}, fmt.Errorf("client session: refusing to store input state %q", state)
	}
	st, found, err := j.LoadSession(sessionID)
	if err != nil {
		return SessionState{}, err
	}
	if !found {
		st = SessionState{SessionID: sessionID, Inputs: []InputRecord{}}
	}
	now := timestamp(time.Now())
	updated := false
	for i := range st.Inputs {
		if st.Inputs[i].OperationID == operationID {
			// A retry must not erase an outcome the association already knows.
			if inputIndexTransitionAllowed(st.Inputs[i].State, state) {
				st.Inputs[i].State = state
				st.Inputs[i].UpdatedAt = now
				st.Inputs[i].LastError = oneLine(lastError)
			}
			updated = true
			break
		}
	}
	if !updated {
		st.Inputs = append(st.Inputs, InputRecord{
			OperationID: operationID,
			State:       state,
			UpdatedAt:   now,
			LastError:   oneLine(lastError),
		})
		if len(st.Inputs) > maxTrackedInputs {
			st.Inputs = st.Inputs[len(st.Inputs)-maxTrackedInputs:]
		}
	}
	if err := j.SaveSession(st); err != nil {
		return SessionState{}, err
	}
	return st, nil
}

// SessionLifecycle drives one creation operation through the same
// store-before-send order as the input sender: pending, sent, then the host's
// answer. It is not a generic operation framework and it does not replace the
// input-specific Sender.
type SessionLifecycle struct {
	journal *SessionJournal
	host    *HostClient

	// mu serializes the creation read-modify-write, including the index's two
	// Get/Put steps. The store's KV surface has no compare-and-swap and the
	// create record and index entry are separate keys, so two concurrent
	// creations could otherwise lose one index entry.
	mu sync.Mutex
}

// NewSessionLifecycle returns a lifecycle over journal and host.
func NewSessionLifecycle(kv KVStore, host *HostClient) *SessionLifecycle {
	return &SessionLifecycle{journal: NewSessionJournal(kv), host: host}
}

// Journal returns the underlying journal, so a host can read session state
// without opening a second view of the store.
func (l *SessionLifecycle) Journal() *SessionJournal { return l.journal }

// Unresolved returns the creation operations the index still holds, loaded from
// their own create:v1 records. A terminal record named by a stale index is
// removed here; an index entry with no record is an error, never silently
// dropped.
func (l *SessionLifecycle) Unresolved() ([]CreationRecord, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.unresolvedLocked()
}

func (l *SessionLifecycle) unresolvedLocked() ([]CreationRecord, error) {
	idx, err := l.journal.loadCreationIndex()
	if err != nil {
		return nil, err
	}
	out := make([]CreationRecord, 0, len(idx.OperationIDs))
	terminal := make([]string, 0, len(idx.OperationIDs))
	for _, operationID := range idx.OperationIDs {
		rec, found, err := l.journal.LoadCreation(operationID)
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, fmt.Errorf("%w: creation index names missing operation %q", ErrCorrupt, operationID)
		}
		if rec.State == StateAccepted || rec.State == StateFailed {
			terminal = append(terminal, operationID)
			continue
		}
		out = append(out, rec)
	}
	// Explicit cleanup rule: a terminal record frees its slot when read. A
	// failed write leaves the entry and the next read tries again.
	for _, operationID := range terminal {
		_ = l.journal.removeUnresolvedCreation(operationID)
	}
	return out, nil
}

// Reconcile recovers one unresolved creation by its original identity. It only
// performs GET /lookup?kind=session-create: it never posts a creation request,
// so it cannot create a second session. A pending record stays pending when the
// lookup has no answer, because a durable pending proves nothing was sent.
func (l *SessionLifecycle) Reconcile(ctx context.Context, operationID string) (CreationRecord, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	rec, found, err := l.journal.LoadCreation(operationID)
	if err != nil {
		return CreationRecord{}, err
	}
	if !found {
		return CreationRecord{OperationID: operationID}, ErrNoCreationRecord
	}
	if rec.State == StateAccepted {
		if err := l.journal.RecordCreation(rec.SessionID, rec.OperationID, rec.CreatedAt); err != nil {
			return rec, fmt.Errorf("%w: session index: %w", ErrOutcomeNotRecorded, err)
		}
	}
	if rec.State == StateAccepted || rec.State == StateFailed {
		_ = l.journal.removeUnresolvedCreation(operationID)
		return rec, nil
	}
	if err := l.journal.addUnresolvedCreation(operationID); err != nil {
		return rec, err
	}
	return l.reconcile(ctx, rec)
}

// Create drives one creation identity. It issues at most one create request;
// an accepted or failed record is never retried, and an ambiguous record is
// reconciled by the host's creation-identity lookup. A non-nil error always
// means a local persistence problem or an unreadable record; rec.State still
// describes the last durable state.
func (l *SessionLifecycle) Create(ctx context.Context, operationID string) (CreationRecord, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	rec, found, err := l.journal.LoadCreation(operationID)
	if err != nil {
		return CreationRecord{}, fmt.Errorf("%w: %w", ErrCreationNotSent, err)
	}
	if found {
		switch rec.State {
		case StateAccepted, StateFailed:
			// Retry the session index write in case a previous call recorded the
			// creation but could not write state:v1:<session_id>.
			if rec.State == StateAccepted {
				if err := l.journal.RecordCreation(rec.SessionID, rec.OperationID, rec.CreatedAt); err != nil {
					return rec, fmt.Errorf("%w: session index: %w", ErrOutcomeNotRecorded, err)
				}
			}
			_ = l.journal.removeUnresolvedCreation(operationID)
			return rec, nil
		case StateSent, StateUnknown:
			// Repair a missing index entry before any lookup; a failed write is
			// a local persistence failure, so this call issues no request.
			if err := l.journal.addUnresolvedCreation(operationID); err != nil {
				return rec, fmt.Errorf("%w: %w", ErrOutcomeNotRecorded, err)
			}
			return l.reconcile(ctx, rec)
		case StatePending:
			// A durable pending without a sent marker proves that no creation
			// request was issued under this identity. The index must be durable
			// before this call may send.
			if err := l.journal.addUnresolvedCreation(operationID); err != nil {
				return rec, fmt.Errorf("%w: %w", ErrCreationNotSent, err)
			}
		}
	} else {
		// Check capacity before writing the pending record, so a full index
		// leaves no unreachable pending record behind.
		if err := l.journal.ensureCreationIndexCapacity(operationID); err != nil {
			return CreationRecord{}, fmt.Errorf("%w: %w", ErrCreationNotSent, err)
		}
		now := timestamp(time.Now())
		rec = CreationRecord{OperationID: operationID, State: StatePending, UpdatedAt: now}
		if err := l.journal.SaveCreation(rec); err != nil {
			return CreationRecord{}, fmt.Errorf("%w: %w", ErrCreationNotSent, err)
		}
		// Both the creation record and the index entry are durable before the
		// sent marker and the request. A failed index write sends nothing.
		if err := l.journal.addUnresolvedCreation(operationID); err != nil {
			return rec, fmt.Errorf("%w: %w", ErrCreationNotSent, err)
		}
	}

	issued := rec
	issued.State = StateSent
	if err := l.journal.SaveCreation(issued); err != nil {
		return rec, fmt.Errorf("%w: %w", ErrCreationNotSent, err)
	}
	rec = issued

	result, err := l.host.CreateSession(ctx, operationID)
	if err != nil {
		return l.markUnknown(ctx, rec, "create: "+err.Error())
	}
	switch result.Kind {
	case CreateAccepted:
		rec.State = StateAccepted
		rec.SessionID = result.Session.SessionID
		rec.CreatedAt = result.Session.CreatedAt
		rec.LastError = ""
		return l.record(rec)
	case CreateRefused:
		rec.State = StateFailed
		rec.LastError = "refused: " + result.Refusal
		return l.record(rec)
	default:
		return l.markUnknown(ctx, rec, "create indeterminate: "+result.Detail)
	}
}

// markUnknown records that a session may exist, then reconciles by identity. It
// never sends a second creation request.
func (l *SessionLifecycle) markUnknown(ctx context.Context, rec CreationRecord, reason string) (CreationRecord, error) {
	rec.State = StateUnknown
	rec.LastError = reason
	if err := l.journal.SaveCreation(rec); err != nil {
		return rec, fmt.Errorf("%w: %w", ErrOutcomeNotRecorded, err)
	}
	return l.reconcile(ctx, rec)
}

// reconcile asks the host which session the original creation identity owns. A
// found session is recorded; everything else stays unknown.
func (l *SessionLifecycle) reconcile(ctx context.Context, rec CreationRecord) (CreationRecord, error) {
	wasPending := rec.State == StatePending
	result, err := l.host.LookupSessionCreation(ctx, rec.OperationID)
	switch {
	case err != nil:
		rec.State = StateUnknown
		rec.LastError = "lookup: " + err.Error()
	case result.Kind == SessionReadFound:
		rec.State = StateAccepted
		rec.SessionID = result.Session.SessionID
		rec.CreatedAt = result.Session.CreatedAt
		rec.LastError = ""
	case result.Kind == SessionReadGap:
		rec.State = StateUnknown
		rec.LastError = "lookup gap: " + result.Gap
	case result.Kind == SessionReadRefused:
		rec.State = StateUnknown
		rec.LastError = "lookup refused: " + result.Refusal
	default:
		rec.State = StateUnknown
		rec.LastError = "lookup indeterminate: " + result.Detail
	}
	if wasPending && rec.State == StateUnknown {
		// A durable pending proves no request was issued under this identity, so
		// a gap must not turn "never sent" into "may have been sent".
		rec.State = StatePending
	}
	return l.record(rec)
}

// record stores the final creation state and, once accepted, the session index.
func (l *SessionLifecycle) record(rec CreationRecord) (CreationRecord, error) {
	if err := l.journal.SaveCreation(rec); err != nil {
		return rec, fmt.Errorf("%w: %w", ErrOutcomeNotRecorded, err)
	}
	if rec.State == StateAccepted || rec.State == StateFailed {
		// A terminal record frees its index slot. A failed removal is harmless:
		// the next Unresolved read removes the stale entry again.
		_ = l.journal.removeUnresolvedCreation(rec.OperationID)
	}
	if rec.State != StateAccepted {
		return rec, nil
	}
	if err := l.journal.RecordCreation(rec.SessionID, rec.OperationID, rec.CreatedAt); err != nil {
		return rec, fmt.Errorf("%w: session index: %w", ErrOutcomeNotRecorded, err)
	}
	return rec, nil
}
