// SPDX-License-Identifier: Apache-2.0

package client

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// The local draft is the client's own "new session" until the first input. It
// reuses the existing key-value store and adds two deterministic keys:
//
//	draft:v1:<draft_id>          one local draft record
//	index:v1:drafts              bounded list of unbound draft ids
//
// A draft holds no body text and no credential: only its local id, an optional
// title, the times and the binding state. The first input operation identity is
// remembered so a retry reuses it instead of forming a second session.
const (
	draftKeyPrefix = "draft:v1:"
	draftIndexKey  = "index:v1:drafts"

	// maxDrafts bounds the local draft index. A full index refuses a new draft
	// before anything is stored or sent; binding a draft frees its slot.
	maxDrafts = 50

	// DraftBindingUnbound is the binding state of a draft that the Agent has
	// not formed into a session yet.
	DraftBindingUnbound = "unbound"

	// draftBindingBoundPrefix introduces a bound draft's Agent session id.
	draftBindingBoundPrefix = "bound:"
)

// ErrDraftIndexFull means the bounded local draft index is full. A new draft is
// refused before anything is stored or sent, and no draft is evicted.
var ErrDraftIndexFull = errors.New("client session: local draft index is full")

// ErrDraftBindingConflict means a draft is already bound to a different Agent
// session. A binding is never rewritten.
var ErrDraftBindingConflict = errors.New("client session: draft is already bound to another session")

// Draft is one local "new session" the client owns. It is not an Agent fact: it
// is created and listed without contacting the Agent, and it becomes an Agent
// session only when its first input is admitted.
//
// Binding is either DraftBindingUnbound or "bound:<agent session id>". Once
// bound, it never changes. FirstInputOperationID is the one operation identity
// the first input currently uses; a definite refusal releases it so a corrected
// retry can use a fresh identity, while a possibly-applied outcome keeps it.
// LastRefusal records the closed code/reason of the last definite refusal so the
// draft view can explain why the previous attempt failed. Replayed is set on the
// value returned for a replay and is never persisted.
type Draft struct {
	DraftID               string `json:"draft_id"`
	Title                 string `json:"title,omitempty"`
	CreatedAt             string `json:"created_at"`
	UpdatedAt             string `json:"updated_at"`
	Binding               string `json:"binding"`
	FirstInputOperationID string `json:"first_input_operation_id,omitempty"`
	LastRefusal           string `json:"last_refusal,omitempty"`
	Replayed              bool   `json:"-"`
}

// Bound reports whether the draft has been formed into an Agent session.
func (d Draft) Bound() bool { return d.Binding != DraftBindingUnbound }

// BoundSessionID returns the Agent session id of a bound draft, or the empty
// string while it is unbound.
func (d Draft) BoundSessionID() string {
	if !d.Bound() {
		return ""
	}
	return strings.TrimPrefix(d.Binding, draftBindingBoundPrefix)
}

func draftKey(draftID string) string { return draftKeyPrefix + draftID }

// validDraftBinding accepts only the closed binding shapes.
func validDraftBinding(binding string) bool {
	if binding == DraftBindingUnbound {
		return true
	}
	if !strings.HasPrefix(binding, draftBindingBoundPrefix) {
		return false
	}
	return validatePathSegment("draft session id", strings.TrimPrefix(binding, draftBindingBoundPrefix)) == nil
}

// validateDraftTitle accepts an empty title or a bounded single-line label.
func validateDraftTitle(title string) error {
	if title == "" {
		return nil
	}
	if len(title) > maxLabelLength {
		return fmt.Errorf("client session: draft title is %d bytes, above the %d byte limit", len(title), maxLabelLength)
	}
	for _, r := range title {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("client session: draft title contains a control character")
		}
	}
	return nil
}

// DraftJournal reads and writes draft records over the existing KVStore. It has
// no cache: every read goes to the store. It is not safe for concurrent use:
// CreateDraft and BindDraft read and rewrite the bounded index, and the KVStore
// has no compare-and-swap. The local host serializes calls with one mutex.
type DraftJournal struct {
	kv KVStore
}

// NewDraftJournal returns a draft journal writing through kv.
func NewDraftJournal(kv KVStore) *DraftJournal { return &DraftJournal{kv: kv} }

// LoadDraft reads one draft; a missing draft is not an error.
func (j *DraftJournal) LoadDraft(draftID string) (Draft, bool, error) {
	if err := validateLabel("draft id", draftID); err != nil {
		return Draft{}, false, err
	}
	// A draft id is also the selectable session path segment, so it must not
	// contain a path separator or a control character.
	if err := validatePathSegment("draft id", draftID); err != nil {
		return Draft{}, false, err
	}
	raw, err := j.kv.Get(draftKey(draftID))
	if errors.Is(err, ErrNotFound) {
		return Draft{}, false, nil
	}
	if err != nil {
		return Draft{}, false, err
	}
	var draft Draft
	if err := json.Unmarshal(raw, &draft); err != nil {
		return Draft{}, false, fmt.Errorf("%w: %s is not a valid draft: %v", ErrCorrupt, draftKey(draftID), err)
	}
	if draft.DraftID != draftID {
		return Draft{}, false, fmt.Errorf("%w: %s names draft %q", ErrCorrupt, draftKey(draftID), draft.DraftID)
	}
	if draft.CreatedAt == "" {
		return Draft{}, false, fmt.Errorf("%w: %s has no created_at", ErrCorrupt, draftKey(draftID))
	}
	if !validDraftBinding(draft.Binding) {
		return Draft{}, false, fmt.Errorf("%w: %s has binding %q", ErrCorrupt, draftKey(draftID), draft.Binding)
	}
	if draft.FirstInputOperationID != "" {
		if err := validateLabel("first input operation id", draft.FirstInputOperationID); err != nil {
			return Draft{}, false, fmt.Errorf("%w: %s: %v", ErrCorrupt, draftKey(draftID), err)
		}
	}
	if draft.LastRefusal != "" {
		if err := validateLabel("last refusal", draft.LastRefusal); err != nil {
			return Draft{}, false, fmt.Errorf("%w: %s: %v", ErrCorrupt, draftKey(draftID), err)
		}
	}
	if err := validateDraftTitle(draft.Title); err != nil {
		return Draft{}, false, fmt.Errorf("%w: %s: %v", ErrCorrupt, draftKey(draftID), err)
	}
	return draft, true, nil
}

// CreateDraft stores one local draft and adds it to the bounded index. An
// existing draft id is replayed unchanged; a replay never renames or rebinds.
func (j *DraftJournal) CreateDraft(draftID, title string) (Draft, error) {
	if err := validateLabel("draft id", draftID); err != nil {
		return Draft{}, err
	}
	if err := validateDraftTitle(title); err != nil {
		return Draft{}, err
	}
	if existing, found, err := j.LoadDraft(draftID); err != nil {
		return Draft{}, err
	} else if found {
		existing.Replayed = true
		return existing, nil
	}
	idx, err := j.loadDraftIndex()
	if err != nil {
		return Draft{}, err
	}
	if len(idx.DraftIDs) >= maxDrafts {
		return Draft{}, ErrDraftIndexFull
	}
	// The index entry is written first so a crash between the two writes leaves
	// no reachable record; a failed record write is rolled back best-effort, and
	// UnboundDrafts drops an id whose record is missing.
	idx.DraftIDs = append(idx.DraftIDs, draftID)
	if err := j.saveDraftIndex(idx); err != nil {
		return Draft{}, err
	}
	now := timestamp(time.Now())
	draft := Draft{
		DraftID:   draftID,
		Title:     title,
		CreatedAt: now,
		UpdatedAt: now,
		Binding:   DraftBindingUnbound,
	}
	raw, err := json.Marshal(draft)
	if err != nil {
		return Draft{}, fmt.Errorf("client session: encode draft %q: %w", draftID, err)
	}
	if err := j.kv.Put(draftKey(draftID), raw); err != nil {
		_ = j.removeDraftFromIndex(draftID)
		return Draft{}, err
	}
	return draft, nil
}

// EnsureFirstInputOperation returns the one operation identity this draft's
// first input uses. The first caller's candidate is stored; later callers get
// the stored id back, so a retry or a restart can never form a second session.
func (j *DraftJournal) EnsureFirstInputOperation(draftID, candidate string) (string, error) {
	if err := validateLabel("draft id", draftID); err != nil {
		return "", err
	}
	if err := validateLabel("first input operation id", candidate); err != nil {
		return "", err
	}
	draft, found, err := j.LoadDraft(draftID)
	if err != nil {
		return "", err
	}
	if !found {
		return "", ErrNotFound
	}
	if draft.FirstInputOperationID != "" {
		return draft.FirstInputOperationID, nil
	}
	draft.FirstInputOperationID = candidate
	draft.UpdatedAt = timestamp(time.Now())
	raw, err := json.Marshal(draft)
	if err != nil {
		return "", fmt.Errorf("client session: encode draft %q: %w", draftID, err)
	}
	if err := j.kv.Put(draftKey(draftID), raw); err != nil {
		return "", err
	}
	return candidate, nil
}

// ClearFirstInputOperation releases the first-input identity after a definite
// refusal and records the refusal code/reason. A definite refusal proves this
// identity formed nothing, so a corrected retry is free to use a new one. An
// outcome that may have been applied (sent or unknown) is never released this
// way: it stays pinned to its original identity.
func (j *DraftJournal) ClearFirstInputOperation(draftID, lastRefusal string) error {
	if err := validateLabel("draft id", draftID); err != nil {
		return err
	}
	lastRefusal = oneLine(lastRefusal)
	if lastRefusal != "" {
		if err := validateLabel("last refusal", lastRefusal); err != nil {
			return err
		}
	}
	draft, found, err := j.LoadDraft(draftID)
	if err != nil {
		return err
	}
	if !found {
		return ErrNotFound
	}
	if draft.Bound() {
		return fmt.Errorf("client session: draft %q is already bound", draftID)
	}
	draft.FirstInputOperationID = ""
	draft.LastRefusal = lastRefusal
	draft.UpdatedAt = timestamp(time.Now())
	raw, err := json.Marshal(draft)
	if err != nil {
		return fmt.Errorf("client session: encode draft %q: %w", draftID, err)
	}
	return j.kv.Put(draftKey(draftID), raw)
}

// BindDraft records the Agent session a draft's first input formed. Binding is
// immutable: repeating the same session is harmless, another session is a
// conflict. The bound draft leaves the unbound index, so the list shows the
// Agent session instead of the draft.
func (j *DraftJournal) BindDraft(draftID, sessionID string) error {
	if err := validateLabel("draft id", draftID); err != nil {
		return err
	}
	if err := validateLabel("session id", sessionID); err != nil {
		return err
	}
	if err := validatePathSegment("session id", sessionID); err != nil {
		return err
	}
	draft, found, err := j.LoadDraft(draftID)
	if err != nil {
		return err
	}
	if !found {
		return ErrNotFound
	}
	if draft.Bound() {
		if draft.BoundSessionID() != sessionID {
			return ErrDraftBindingConflict
		}
		_ = j.removeDraftFromIndex(draftID)
		return nil
	}
	draft.Binding = draftBindingBoundPrefix + sessionID
	draft.UpdatedAt = timestamp(time.Now())
	raw, err := json.Marshal(draft)
	if err != nil {
		return fmt.Errorf("client session: encode draft %q: %w", draftID, err)
	}
	if err := j.kv.Put(draftKey(draftID), raw); err != nil {
		return err
	}
	_ = j.removeDraftFromIndex(draftID)
	return nil
}

// UnboundDrafts returns the unbound drafts in creation order. A bound draft or
// an index id whose record is missing frees its slot on read; a failed cleanup
// write leaves the entry for the next read to try again.
func (j *DraftJournal) UnboundDrafts() ([]Draft, error) {
	idx, err := j.loadDraftIndex()
	if err != nil {
		return nil, err
	}
	out := make([]Draft, 0, len(idx.DraftIDs))
	stale := make([]string, 0)
	for _, draftID := range idx.DraftIDs {
		draft, found, err := j.LoadDraft(draftID)
		if errors.Is(err, ErrNotFound) {
			stale = append(stale, draftID)
			continue
		}
		if err != nil {
			return nil, err
		}
		if !found || draft.Bound() {
			stale = append(stale, draftID)
			continue
		}
		out = append(out, draft)
	}
	for _, draftID := range stale {
		_ = j.removeDraftFromIndex(draftID)
	}
	return out, nil
}

// draftIndex is the on-disk shape of the bounded draft index.
type draftIndex struct {
	DraftIDs []string `json:"draft_ids"`
}

func (j *DraftJournal) loadDraftIndex() (draftIndex, error) {
	raw, err := j.kv.Get(draftIndexKey)
	if errors.Is(err, ErrNotFound) {
		return draftIndex{DraftIDs: []string{}}, nil
	}
	if err != nil {
		return draftIndex{}, err
	}
	var idx draftIndex
	if err := json.Unmarshal(raw, &idx); err != nil {
		return draftIndex{}, fmt.Errorf("%w: %s is not a valid draft index: %v", ErrCorrupt, draftIndexKey, err)
	}
	seen := make(map[string]bool, len(idx.DraftIDs))
	out := make([]string, 0, len(idx.DraftIDs))
	for _, draftID := range idx.DraftIDs {
		if err := validateLabel("draft id", draftID); err != nil {
			return draftIndex{}, fmt.Errorf("%w: %s: %v", ErrCorrupt, draftIndexKey, err)
		}
		if err := validatePathSegment("draft id", draftID); err != nil {
			return draftIndex{}, fmt.Errorf("%w: %s: %v", ErrCorrupt, draftIndexKey, err)
		}
		if seen[draftID] {
			continue
		}
		seen[draftID] = true
		out = append(out, draftID)
	}
	if len(out) > maxDrafts {
		return draftIndex{}, fmt.Errorf("%w: %s holds %d drafts, above the %d limit", ErrCorrupt, draftIndexKey, len(out), maxDrafts)
	}
	return draftIndex{DraftIDs: out}, nil
}

func (j *DraftJournal) saveDraftIndex(idx draftIndex) error {
	if len(idx.DraftIDs) > maxDrafts {
		return fmt.Errorf("client session: %d drafts, above the %d limit", len(idx.DraftIDs), maxDrafts)
	}
	raw, err := json.Marshal(idx)
	if err != nil {
		return fmt.Errorf("client session: encode draft index: %w", err)
	}
	return j.kv.Put(draftIndexKey, raw)
}

func (j *DraftJournal) removeDraftFromIndex(draftID string) error {
	idx, err := j.loadDraftIndex()
	if err != nil {
		return err
	}
	out := make([]string, 0, len(idx.DraftIDs))
	for _, existing := range idx.DraftIDs {
		if existing != draftID {
			out = append(out, existing)
		}
	}
	if len(out) == len(idx.DraftIDs) {
		return nil
	}
	idx.DraftIDs = out
	return j.saveDraftIndex(idx)
}
