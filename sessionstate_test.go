// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// memKV is a concurrency-safe in-memory KVStore for the lifecycle tests.
type memKV struct {
	mu sync.Mutex
	m  map[string][]byte
}

func newMemKV() *memKV { return &memKV{m: map[string][]byte{}} }

func (k *memKV) Get(key string) ([]byte, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	raw, ok := k.m[key]
	if !ok {
		return nil, ErrNotFound
	}
	return append([]byte(nil), raw...), nil
}

func (k *memKV) Put(key string, value []byte) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.m[key] = append([]byte(nil), value...)
	return nil
}

func (k *memKV) raw(key string) string {
	raw, err := k.Get(key)
	if err != nil {
		return ""
	}
	return string(raw)
}

// sessionHost is a scripted Agent-side server for the lifecycle tests. It
// records the durable client record visible at request time, so store-before-
// send can be asserted rather than assumed.
type sessionHost struct {
	mu sync.Mutex
	kv *memKV

	creates, lookups int
	createOp         string
	lookupOp         string
	stateAtCreate    string
	createStatus     int
	createBody       string
	lookupStatus     int
	lookupBody       string
}

func (h *sessionHost) start(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		defer h.mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/sessions":
			h.creates++
			h.stateAtCreate = h.kv.raw(creationKey("op-1"))
			raw, _ := io.ReadAll(r.Body)
			var body struct {
				OperationID string `json:"operation_id"`
			}
			_ = json.Unmarshal(raw, &body)
			h.createOp = body.OperationID
			w.WriteHeader(h.createStatus)
			_, _ = w.Write([]byte(h.createBody))
		case r.Method == http.MethodGet && r.URL.Path == "/lookup":
			h.lookups++
			h.lookupOp = r.URL.Query().Get("id")
			w.WriteHeader(h.lookupStatus)
			_, _ = w.Write([]byte(h.lookupBody))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (h *sessionHost) counts() (int, int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.creates, h.lookups
}

func newSessionLifecycle(t *testing.T, h *sessionHost) (*SessionLifecycle, *memKV) {
	t.Helper()
	h.kv = newMemKV()
	srv := h.start(t)
	host, err := NewHostClient(srv.URL)
	if err != nil {
		t.Fatalf("NewHostClient: %v", err)
	}
	return NewSessionLifecycle(h.kv, host), h.kv
}

// TestSessionLifecycleStoresBeforeSendAndReplays checks that the creation
// record is already sent-state when the request arrives, that an accepted
// identity is replayed without a second request, and that the session index is
// written.
func TestSessionLifecycleStoresBeforeSendAndReplays(t *testing.T) {
	h := &sessionHost{createStatus: http.StatusCreated, createBody: `{"session_id":"s-1","created_at":"t"}`}
	life, kv := newSessionLifecycle(t, h)

	rec, err := life.Create(context.Background(), "op-1")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if rec.State != StateAccepted || rec.SessionID != "s-1" {
		t.Fatalf("record = %+v", rec)
	}
	if !strings.Contains(h.stateAtCreate, `"state":"sent"`) {
		t.Fatalf("record at request time = %q, want a durable sent state", h.stateAtCreate)
	}
	if got := kv.raw(sessionStateKey("s-1")); !strings.Contains(got, `"create_operation_id":"op-1"`) {
		t.Fatalf("session index = %q", got)
	}
	if creates, lookups := h.counts(); creates != 1 || lookups != 0 {
		t.Fatalf("requests = create %d lookup %d", creates, lookups)
	}

	again, err := life.Create(context.Background(), "op-1")
	if err != nil || again.State != StateAccepted || again.SessionID != "s-1" {
		t.Fatalf("replay = %+v, %v", again, err)
	}
	if creates, lookups := h.counts(); creates != 1 || lookups != 0 {
		t.Fatalf("replay issued requests: create %d lookup %d", creates, lookups)
	}
}

// TestSessionLifecycleUnknownReconcilesBySameIdentity checks that an unclear
// creation answer is looked up by the original identity and is never resent.
func TestSessionLifecycleUnknownReconcilesBySameIdentity(t *testing.T) {
	h := &sessionHost{
		createStatus: http.StatusServiceUnavailable,
		createBody:   `{"error":"indeterminate","outcome":"indeterminate"}`,
		lookupStatus: http.StatusOK,
		lookupBody:   `{"found":true,"session":{"session_id":"s-9","created_at":"t"}}`,
	}
	life, _ := newSessionLifecycle(t, h)

	rec, err := life.Create(context.Background(), "op-1")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if rec.State != StateAccepted || rec.SessionID != "s-9" {
		t.Fatalf("record = %+v", rec)
	}
	if h.createOp != "op-1" || h.lookupOp != "op-1" {
		t.Fatalf("identities = create %q lookup %q", h.createOp, h.lookupOp)
	}
	if creates, lookups := h.counts(); creates != 1 || lookups != 1 {
		t.Fatalf("requests = create %d lookup %d", creates, lookups)
	}
}

// TestSessionLifecycleGapStaysUnknown checks that a lookup gap leaves the
// record unknown and that a retry looks up again instead of creating.
func TestSessionLifecycleGapStaysUnknown(t *testing.T) {
	h := &sessionHost{
		createStatus: http.StatusServiceUnavailable,
		createBody:   `{"error":"indeterminate"}`,
		lookupStatus: http.StatusNotFound,
		lookupBody:   `{"found":false,"gap":{"reason":"unknown","scope":"record"}}`,
	}
	life, kv := newSessionLifecycle(t, h)

	rec, err := life.Create(context.Background(), "op-1")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if rec.State != StateUnknown {
		t.Fatalf("record = %+v, want unknown", rec)
	}
	if !strings.Contains(kv.raw(creationKey("op-1")), `"state":"unknown"`) {
		t.Fatalf("durable creation record = %q", kv.raw(creationKey("op-1")))
	}

	again, err := life.Create(context.Background(), "op-1")
	if err != nil || again.State != StateUnknown {
		t.Fatalf("retry = %+v, %v", again, err)
	}
	if creates, lookups := h.counts(); creates != 1 || lookups != 2 {
		t.Fatalf("requests = create %d lookup %d; a retry must not create", creates, lookups)
	}
}

// TestSessionLifecycleRefusedIsFinal checks that a definite refusal is stored
// and never re-attempted or looked up.
func TestSessionLifecycleRefusedIsFinal(t *testing.T) {
	h := &sessionHost{
		createStatus: http.StatusBadRequest,
		createBody:   `{"error":"invalid_request","reason":"invalid"}`,
	}
	life, _ := newSessionLifecycle(t, h)

	rec, err := life.Create(context.Background(), "op-1")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if rec.State != StateFailed || !strings.Contains(rec.LastError, "invalid") {
		t.Fatalf("record = %+v", rec)
	}
	if _, err := life.Create(context.Background(), "op-1"); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if creates, lookups := h.counts(); creates != 1 || lookups != 0 {
		t.Fatalf("requests = create %d lookup %d", creates, lookups)
	}
}

// TestSessionLifecycleCorruptRecordDoesNotSend checks that an unreadable
// creation record proves zero sends.
func TestSessionLifecycleCorruptRecordDoesNotSend(t *testing.T) {
	h := &sessionHost{createStatus: http.StatusCreated, createBody: `{"session_id":"s-1","created_at":"t"}`}
	life, kv := newSessionLifecycle(t, h)
	if err := kv.Put(creationKey("op-1"), []byte("not json")); err != nil {
		t.Fatalf("seed: %v", err)
	}

	if _, err := life.Create(context.Background(), "op-1"); !errors.Is(err, ErrCreationNotSent) {
		t.Fatalf("Create error = %v, want ErrCreationNotSent", err)
	}
	if creates, _ := h.counts(); creates != 0 {
		t.Fatalf("creates = %d, want 0", creates)
	}
}

// TestSessionJournalInputIndex checks append, update and the bounded input
// index, and that a foreign creation identity is refused.
func TestSessionJournalInputIndex(t *testing.T) {
	kv := newMemKV()
	j := NewSessionJournal(kv)
	if creationKey("op-1") != "create:v1:op-1" || sessionStateKey("s-1") != "state:v1:s-1" {
		t.Fatalf("key shapes changed")
	}

	if err := j.RecordCreation("s-1", "create-1", "t"); err != nil {
		t.Fatalf("RecordCreation: %v", err)
	}
	if err := j.RecordCreation("s-1", "create-1", "t"); err != nil {
		t.Fatalf("idempotent RecordCreation: %v", err)
	}
	if err := j.RecordCreation("s-1", "create-2", "t"); err == nil {
		t.Fatalf("RecordCreation accepted a second creation identity")
	}

	for i := 0; i < maxTrackedInputs+5; i++ {
		if _, err := j.NoteInput("s-1", fmt.Sprintf("input-%02d", i), StatePending, ""); err != nil {
			t.Fatalf("NoteInput %d: %v", i, err)
		}
	}
	st, found, err := j.LoadSession("s-1")
	if err != nil || !found {
		t.Fatalf("LoadSession = %+v, %v, %v", st, found, err)
	}
	if len(st.Inputs) != maxTrackedInputs {
		t.Fatalf("tracked inputs = %d, want %d", len(st.Inputs), maxTrackedInputs)
	}
	if st.Inputs[len(st.Inputs)-1].OperationID != "input-24" || st.Inputs[0].OperationID != "input-05" {
		t.Fatalf("oldest/newest = %q/%q", st.Inputs[0].OperationID, st.Inputs[len(st.Inputs)-1].OperationID)
	}
	if _, err := j.NoteInput("s-1", "input-24", StateAccepted, ""); err != nil {
		t.Fatalf("update: %v", err)
	}
	st, _, _ = j.LoadSession("s-1")
	if st.Inputs[len(st.Inputs)-1].State != StateAccepted {
		t.Fatalf("updated state = %q", st.Inputs[len(st.Inputs)-1].State)
	}

	// A session known only from the directory gets a local index without an
	// invented creation identity.
	if _, err := j.NoteInput("s-2", "input-1", StatePending, ""); err != nil {
		t.Fatalf("NoteInput s-2: %v", err)
	}
	other, _, _ := j.LoadSession("s-2")
	if other.CreateOperationID != "" {
		t.Fatalf("invented creation identity = %q", other.CreateOperationID)
	}
}

// TestSessionJournalRejectsUnsafeIDs checks that ids that are not a single
// label never reach a store key.
func TestSessionJournalRejectsUnsafeIDs(t *testing.T) {
	j := NewSessionJournal(newMemKV())
	for _, id := range []string{"", "a\nb", strings.Repeat("x", maxLabelLength+1)} {
		if err := j.SaveSession(SessionState{SessionID: id, Inputs: []InputRecord{}}); err == nil {
			t.Fatalf("SaveSession accepted session id %q", id)
		}
		if _, _, err := j.LoadSession(id); err == nil {
			t.Fatalf("LoadSession accepted session id %q", id)
		}
	}
	if err := j.SaveCreation(CreationRecord{OperationID: "op-1", State: State("sent-ish")}); err == nil {
		t.Fatalf("SaveCreation accepted an unknown state")
	}
}

// TestSessionStateEncodingStaysSmall checks that a stored state can be decoded
// and that the bound is enforced on write.
func TestSessionStateEncodingStaysSmall(t *testing.T) {
	kv := newMemKV()
	j := NewSessionJournal(kv)
	inputs := make([]InputRecord, maxTrackedInputs+1)
	for i := range inputs {
		inputs[i] = InputRecord{OperationID: fmt.Sprintf("op-%d", i), State: StatePending}
	}
	if err := j.SaveSession(SessionState{SessionID: "s-1", Inputs: inputs}); err == nil {
		t.Fatalf("SaveSession accepted %d inputs", len(inputs))
	}
	raw, err := json.Marshal(SessionState{SessionID: "s-1", Inputs: []InputRecord{{OperationID: "op-1", State: StateAccepted}}})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := kv.Put(sessionStateKey("s-1"), raw); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if st, found, err := j.LoadSession("s-1"); err != nil || !found || len(st.Inputs) != 1 {
		t.Fatalf("LoadSession = %+v, %v, %v", st, found, err)
	}
}

// TestSessionJournalDoesNotDowngradeInputState checks that writing pending
// again for an accepted input (for example a retry) keeps the known outcome.
func TestSessionJournalDoesNotDowngradeInputState(t *testing.T) {
	j := NewSessionJournal(newMemKV())
	if _, err := j.NoteInput("s-1", "input-1", StatePending, ""); err != nil {
		t.Fatalf("NoteInput: %v", err)
	}
	if _, err := j.NoteInput("s-1", "input-1", StateAccepted, ""); err != nil {
		t.Fatalf("accept: %v", err)
	}
	st, err := j.NoteInput("s-1", "input-1", StatePending, "")
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if st.Inputs[0].State != StateAccepted {
		t.Fatalf("state = %q, want accepted", st.Inputs[0].State)
	}
	if _, err := j.NoteInput("s-1", "input-2", StateUnknown, "gap"); err != nil {
		t.Fatalf("unknown: %v", err)
	}
	st, err = j.NoteInput("s-1", "input-2", StatePending, "")
	if err != nil {
		t.Fatalf("unknown retry: %v", err)
	}
	if st.Inputs[1].State != StateUnknown {
		t.Fatalf("unknown was downgraded to %q", st.Inputs[1].State)
	}
}

// failIndexKV fails only writes to the unresolved creation index, so a test can
// prove that an index persistence failure issues no request.
type failIndexKV struct {
	*memKV
}

func (k *failIndexKV) Put(key string, value []byte) error {
	if key == creationIndexKey {
		return errors.New("index write failed")
	}
	return k.memKV.Put(key, value)
}

// TestSessionLifecycleIndexWriteFailureSendsNothing checks the store-before-send
// order for the index: a failed index Put returns before any HTTP request.
func TestSessionLifecycleIndexWriteFailureSendsNothing(t *testing.T) {
	base := newMemKV()
	kv := &failIndexKV{memKV: base}
	h := &sessionHost{createStatus: http.StatusCreated, createBody: `{"session_id":"s-1","created_at":"t"}`}
	h.kv = base
	srv := h.start(t)
	host, err := NewHostClient(srv.URL)
	if err != nil {
		t.Fatalf("NewHostClient: %v", err)
	}
	life := NewSessionLifecycle(kv, host)

	rec, err := life.Create(context.Background(), "op-1")
	if !errors.Is(err, ErrCreationNotSent) {
		t.Fatalf("Create error = %v, want ErrCreationNotSent; record = %+v", err, rec)
	}
	if creates, lookups := h.counts(); creates != 0 || lookups != 0 {
		t.Fatalf("requests = create %d lookup %d, want zero", creates, lookups)
	}
	if got := base.raw(creationKey("op-1")); !strings.Contains(got, `"state":"pending"`) {
		t.Fatalf("creation record = %q, want a durable pending record", got)
	}
	if _, err := base.Get(creationIndexKey); !errors.Is(err, ErrNotFound) {
		t.Fatalf("creation index exists after a failed write: %v", err)
	}
}

// TestSessionLifecycleIndexFullRefusesBeforeSend checks the bound: a full index
// refuses a new creation before its record or any request exists.
func TestSessionLifecycleIndexFullRefusesBeforeSend(t *testing.T) {
	h := &sessionHost{createStatus: http.StatusCreated, createBody: `{"session_id":"s-1","created_at":"t"}`}
	life, kv := newSessionLifecycle(t, h)
	j := NewSessionJournal(kv)
	for i := 0; i < maxUnresolvedCreations; i++ {
		op := fmt.Sprintf("full-%02d", i)
		if err := j.SaveCreation(CreationRecord{OperationID: op, State: StatePending}); err != nil {
			t.Fatalf("seed record %d: %v", i, err)
		}
		if err := j.addUnresolvedCreation(op); err != nil {
			t.Fatalf("seed index %d: %v", i, err)
		}
	}

	if _, err := life.Create(context.Background(), "overflow-1"); !errors.Is(err, ErrCreationIndexFull) {
		t.Fatalf("Create error = %v, want ErrCreationIndexFull", err)
	}
	if creates, lookups := h.counts(); creates != 0 || lookups != 0 {
		t.Fatalf("requests = create %d lookup %d, want zero", creates, lookups)
	}
	if _, found, _ := j.LoadCreation("overflow-1"); found {
		t.Fatalf("a full index left a pending record for the refused operation")
	}
}

// TestSessionLifecycleConcurrentCreatesKeepBothIndexEntries checks that the
// lifecycle's lock protects the index read-modify-write.
func TestSessionLifecycleConcurrentCreatesKeepBothIndexEntries(t *testing.T) {
	kv := newMemKV()
	var (
		mu      sync.Mutex
		creates int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/sessions":
			mu.Lock()
			creates++
			mu.Unlock()
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"indeterminate"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/lookup":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"found":false,"gap":{"reason":"unknown","scope":"record"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	host, err := NewHostClient(srv.URL)
	if err != nil {
		t.Fatalf("NewHostClient: %v", err)
	}
	life := NewSessionLifecycle(kv, host)

	var wg sync.WaitGroup
	for _, op := range []string{"op-a", "op-b"} {
		wg.Add(1)
		go func(op string) {
			defer wg.Done()
			if _, err := life.Create(context.Background(), op); err != nil {
				t.Errorf("Create(%q): %v", op, err)
			}
		}(op)
	}
	wg.Wait()

	unresolved, err := life.Unresolved()
	if err != nil {
		t.Fatalf("Unresolved: %v", err)
	}
	if len(unresolved) != 2 {
		t.Fatalf("unresolved = %+v, want both operations", unresolved)
	}
	seen := map[string]bool{}
	for _, rec := range unresolved {
		seen[rec.OperationID] = true
	}
	if !seen["op-a"] || !seen["op-b"] {
		t.Fatalf("index lost an operation: %+v", unresolved)
	}
	mu.Lock()
	defer mu.Unlock()
	if creates != 2 {
		t.Fatalf("creates = %d, want 2", creates)
	}
}

// TestSessionLifecycleReconcileOnlyLooksUp checks that recovery issues only the
// original-identity lookup and never a second creation request.
func TestSessionLifecycleReconcileOnlyLooksUp(t *testing.T) {
	h := &sessionHost{
		createStatus: http.StatusServiceUnavailable,
		createBody:   `{"error":"indeterminate"}`,
		lookupStatus: http.StatusNotFound,
		lookupBody:   `{"found":false,"gap":{"reason":"unknown","scope":"record"}}`,
	}
	life, kv := newSessionLifecycle(t, h)
	if rec, err := life.Create(context.Background(), "op-1"); err != nil || rec.State != StateUnknown {
		t.Fatalf("Create = %+v, %v", rec, err)
	}

	h.mu.Lock()
	h.lookupStatus = http.StatusOK
	h.lookupBody = `{"found":true,"session":{"session_id":"s-9","created_at":"t"}}`
	h.mu.Unlock()

	rec, err := life.Reconcile(context.Background(), "op-1")
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if rec.State != StateAccepted || rec.SessionID != "s-9" {
		t.Fatalf("reconciled record = %+v", rec)
	}
	if creates, lookups := h.counts(); creates != 1 || lookups != 2 {
		t.Fatalf("requests = create %d lookup %d; reconcile must not create", creates, lookups)
	}
	if got := kv.raw(sessionStateKey("s-9")); !strings.Contains(got, `"create_operation_id":"op-1"`) {
		t.Fatalf("session index = %q", got)
	}
	unresolved, err := life.Unresolved()
	if err != nil || len(unresolved) != 0 {
		t.Fatalf("unresolved = %+v, %v", unresolved, err)
	}
}

// TestSessionLifecyclePendingReconcileStaysPending checks that a lookup gap does
// not turn "never sent" into "may have been sent".
func TestSessionLifecyclePendingReconcileStaysPending(t *testing.T) {
	h := &sessionHost{
		lookupStatus: http.StatusNotFound,
		lookupBody:   `{"found":false,"gap":{"reason":"unknown","scope":"record"}}`,
	}
	life, kv := newSessionLifecycle(t, h)
	j := NewSessionJournal(kv)
	if err := j.SaveCreation(CreationRecord{OperationID: "pending-1", State: StatePending}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := j.addUnresolvedCreation("pending-1"); err != nil {
		t.Fatalf("seed index: %v", err)
	}

	rec, err := life.Reconcile(context.Background(), "pending-1")
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if rec.State != StatePending {
		t.Fatalf("state = %q, want pending", rec.State)
	}
	if creates, lookups := h.counts(); creates != 0 || lookups != 1 {
		t.Fatalf("requests = create %d lookup %d", creates, lookups)
	}
}

// TestSessionLifecycleUnresolvedCleansTerminalEntries checks the explicit
// cleanup rule: a terminal record frees its index slot on read.
func TestSessionLifecycleUnresolvedCleansTerminalEntries(t *testing.T) {
	h := &sessionHost{}
	life, kv := newSessionLifecycle(t, h)
	j := NewSessionJournal(kv)
	if err := j.SaveCreation(CreationRecord{OperationID: "done-1", State: StateAccepted, SessionID: "s-1"}); err != nil {
		t.Fatalf("seed record: %v", err)
	}
	if err := j.addUnresolvedCreation("done-1"); err != nil {
		t.Fatalf("seed index: %v", err)
	}
	unresolved, err := life.Unresolved()
	if err != nil || len(unresolved) != 0 {
		t.Fatalf("unresolved = %+v, %v", unresolved, err)
	}
	idx, err := j.loadCreationIndex()
	if err != nil || len(idx.OperationIDs) != 0 {
		t.Fatalf("index = %+v, %v", idx, err)
	}
}

// TestSessionLifecyclePendingReconcileFindsSession checks that a pending record
// can be reconciled to a session created by another actor: pending still proves
// this client sent nothing, and recovery performs only the lookup.
func TestSessionLifecyclePendingReconcileFindsSession(t *testing.T) {
	h := &sessionHost{
		lookupStatus: http.StatusOK,
		lookupBody:   `{"found":true,"session":{"session_id":"s-9","created_at":"t"}}`,
	}
	life, kv := newSessionLifecycle(t, h)
	j := NewSessionJournal(kv)
	if err := j.SaveCreation(CreationRecord{OperationID: "pending-1", State: StatePending}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := j.addUnresolvedCreation("pending-1"); err != nil {
		t.Fatalf("seed index: %v", err)
	}

	rec, err := life.Reconcile(context.Background(), "pending-1")
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if rec.State != StateAccepted || rec.SessionID != "s-9" {
		t.Fatalf("record = %+v", rec)
	}
	if creates, lookups := h.counts(); creates != 0 || lookups != 1 {
		t.Fatalf("requests = create %d lookup %d", creates, lookups)
	}
	if got := kv.raw(sessionStateKey("s-9")); !strings.Contains(got, `"create_operation_id":"pending-1"`) {
		t.Fatalf("session index = %q", got)
	}
}
