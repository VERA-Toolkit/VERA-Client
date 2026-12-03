// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
)

// testReceiptJSON is an opaque Agent admission receipt. The client stores it
// verbatim and does not restate its shape, so the test only needs a stable
// JSON value matching the contract's no-body receipt.
const testReceiptJSON = `{"operation":{"version":"agent-session-input-v1","scope":"dev:local","kind":"session-input","id":"op-1"},` +
	`"acceptance":{"fact":"accepted","stored_in":"agent-postgres","schema_version":4,"accepted_at":"2026-01-01T00:00:00Z"},` +
	`"target":{"mode":"existing","session_id":"11111111-1111-4111-8111-111111111111"},` +
	`"content":{"kind":"text","digest":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","length":5},` +
	`"session":{"session_id":"11111111-1111-4111-8111-111111111111","title":"Session 11111111","created_at":"2026-01-01T00:00:00Z"},` +
	`"processing":{"state":"accepted-not-executed"}}`

// testAgentInstance is the instance id the test host expects and the test client
// pins before any business request.
const testAgentInstance = "agent-test-1"

// hostRequest is one request the test host received.
type hostRequest struct {
	route  string
	path   string
	query  url.Values
	header http.Header
	body   []byte
}

// testHost is a loopback stand-in for the development host. It counts requests
// per route and answers with the configured status and body, so a test can
// prove how many times the sender actually talked to the host.
type testHost struct {
	mu       sync.Mutex
	requests []hostRequest
	admits   int
	lookups  int

	admitStatus  int
	admitBody    string
	lookupStatus int
	lookupBody   string

	srv *httptest.Server
}

func newTestHost(t *testing.T) *testHost {
	t.Helper()
	h := &testHost{
		admitStatus:  http.StatusOK,
		admitBody:    `{"outcome":"accepted","receipt":` + testReceiptJSON + `}`,
		lookupStatus: http.StatusOK,
		lookupBody:   `{"outcome":"found","kind":"session-input","finding":{"receipt":` + testReceiptJSON + `,"observed_at":"2026-01-01T00:00:02Z","coverage":["record"],"source":"agent-postgres"}}`,
	}
	mux := http.NewServeMux()
	admit := func(w http.ResponseWriter, r *http.Request) {
		h.record(r, "admit")
		h.mu.Lock()
		status, body := h.admitStatus, h.admitBody
		h.mu.Unlock()
		writeTestResponse(w, status, body)
	}
	mux.HandleFunc("POST /sessions/{id}/inputs", admit)
	mux.HandleFunc("POST "+HostRouteFirstInput, admit)
	mux.HandleFunc("GET /lookup", func(w http.ResponseWriter, r *http.Request) {
		h.record(r, "lookup")
		h.mu.Lock()
		status, body := h.lookupStatus, h.lookupBody
		h.mu.Unlock()
		writeTestResponse(w, status, body)
	})
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		h.record(r, "health")
		writeTestResponse(w, http.StatusOK, `{"status":"ok","instance_id":"`+testAgentInstance+`","schema_version":4,"contract_version":"agent-session-input-v1","model_calls":0,"tool_calls":0}`)
	})
	h.srv = httptest.NewServer(mux)
	t.Cleanup(h.srv.Close)
	return h
}

func (h *testHost) record(r *http.Request, route string) {
	body, _ := io.ReadAll(r.Body)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.requests = append(h.requests, hostRequest{
		route:  route,
		path:   r.URL.Path,
		query:  r.URL.Query(),
		header: r.Header.Clone(),
		body:   body,
	})
	switch route {
	case "admit":
		h.admits++
	case "lookup":
		h.lookups++
	}
}

func (h *testHost) URL() string { return h.srv.URL }

// answer sets the next admit and lookup answers.
func (h *testHost) answer(admitStatus int, admitBody string, lookupStatus int, lookupBody string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.admitStatus, h.admitBody = admitStatus, admitBody
	h.lookupStatus, h.lookupBody = lookupStatus, lookupBody
}

// counts returns how many admission and lookup requests the host received.
func (h *testHost) counts() (admits, lookups int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.admits, h.lookups
}

// lastRequest returns the most recent request for route.
func (h *testHost) lastRequest(t *testing.T, route string) hostRequest {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	for i := len(h.requests) - 1; i >= 0; i-- {
		if h.requests[i].route == route {
			return h.requests[i]
		}
	}
	t.Fatalf("no %s request was recorded", route)
	return hostRequest{}
}

func (h *testHost) client(t *testing.T) *HostClient {
	t.Helper()
	c, err := NewHostClient(h.URL())
	if err != nil {
		t.Fatalf("NewHostClient(%q): %v", h.URL(), err)
	}
	// The test host is the fixed development instance; business requests must
	// carry its id.
	c.PinAgentInstance(testAgentInstance)
	return c
}

func writeTestResponse(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-VERA-Warning", "local-development, loopback-only, same-origin-checked")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

// newTestSender opens a real store in a package-private directory and returns a
// sender talking to host. The store is closed and the directory removed by
// t.Cleanup.
func newTestSender(t *testing.T, host *testHost) (*Sender, *Store) {
	t.Helper()
	requireWindowsStore(t)
	dir := testStoreDir(t)
	store, _, err := Open(dir)
	if err != nil {
		t.Fatalf("Open(%q): %v", dir, err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return NewSender(store, host.client(t)), store
}

// storedAssociation reads one association back from the store as raw JSON so a
// test can check the persisted shape, not just the returned value.
func storedAssociation(t *testing.T, store *Store, operationID string) map[string]any {
	t.Helper()
	raw, err := store.Get(associationKey(operationID))
	if err != nil {
		t.Fatalf("Get(%q): %v", associationKey(operationID), err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("stored association is not JSON: %v", err)
	}
	return decoded
}

// requireReceipt compares the stored receipt with the host receipt by JSON
// value, not by byte layout.
func requireReceipt(t *testing.T, got json.RawMessage, want string) {
	t.Helper()
	if len(got) == 0 {
		t.Fatalf("no receipt was stored")
	}
	var gotValue, wantValue any
	if err := json.Unmarshal(got, &gotValue); err != nil {
		t.Fatalf("stored receipt is not JSON: %v", err)
	}
	if err := json.Unmarshal([]byte(want), &wantValue); err != nil {
		t.Fatalf("expected receipt is not JSON: %v", err)
	}
	if !reflect.DeepEqual(gotValue, wantValue) {
		t.Fatalf("receipt = %s, want %s", got, want)
	}
}

func testSendRequest() SendRequest {
	return SendRequest{
		OperationID:  "op-1",
		SessionID:    "11111111-1111-4111-8111-111111111111",
		TargetAgent:  "agent:local",
		TargetScope:  "dev:local",
		PremiseBasis: "basis-7",
		ContentText:  "hello",
	}
}

// TestSenderPersistFailureSendsNothing is acceptance ①: when the association
// cannot be made durable, the host is never contacted.
func TestSenderPersistFailureSendsNothing(t *testing.T) {
	t.Run("closed store", func(t *testing.T) {
		host := newTestHost(t)
		sender, store := newTestSender(t, host)
		if err := store.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		if _, err := sender.Send(context.Background(), testSendRequest()); !errors.Is(err, ErrNotSent) {
			t.Fatalf("Send error = %v, want ErrNotSent", err)
		}
		if admits, lookups := host.counts(); admits != 0 || lookups != 0 {
			t.Fatalf("host received %d admissions and %d lookups, want none", admits, lookups)
		}
	})

	t.Run("sent marker not durable", func(t *testing.T) {
		host := newTestHost(t)
		// Fail the second Put, which is the sent marker. The pending write
		// succeeded, so the association must stay pending and nothing may be
		// sent.
		kv := &failingKV{failPutAt: 2}
		sender := NewSender(kv, host.client(t))

		rec, err := sender.Send(context.Background(), testSendRequest())
		if !errors.Is(err, ErrNotSent) {
			t.Fatalf("Send error = %v, want ErrNotSent", err)
		}
		if admits, lookups := host.counts(); admits != 0 || lookups != 0 {
			t.Fatalf("host received %d admissions and %d lookups, want none", admits, lookups)
		}
		if rec.State != StatePending {
			t.Fatalf("in-memory state = %q, want %q", rec.State, StatePending)
		}

		raw, ok := kv.value(associationKey("op-1"))
		if !ok {
			t.Fatalf("pending association was not stored")
		}
		var stored Association
		if err := json.Unmarshal(raw, &stored); err != nil {
			t.Fatalf("stored association: %v", err)
		}
		if stored.State != StatePending {
			t.Fatalf("stored state = %q, want %q", stored.State, StatePending)
		}
		if stored.TargetAgent != testSendRequest().TargetAgent || stored.TargetScope != testSendRequest().TargetScope {
			t.Fatalf("pending record does not carry the target agent and scope before sending: %+v", stored)
		}
		if want := []State{StatePending, StateSent}; !reflect.DeepEqual(kv.attempts, want) {
			t.Fatalf("write attempts = %v, want %v", kv.attempts, want)
		}
		if want := []State{StatePending}; !reflect.DeepEqual(kv.written, want) {
			t.Fatalf("durable writes = %v, want %v: only the pending record may precede a failed sent marker", kv.written, want)
		}
	})

	t.Run("no pending record at all", func(t *testing.T) {
		host := newTestHost(t)
		kv := &failingKV{failPutAt: 1}
		sender := NewSender(kv, host.client(t))

		if _, err := sender.Send(context.Background(), testSendRequest()); !errors.Is(err, ErrNotSent) {
			t.Fatalf("Send error = %v, want ErrNotSent", err)
		}
		if admits, _ := host.counts(); admits != 0 {
			t.Fatalf("host received %d admissions, want none", admits)
		}
		if kv.puts != 1 {
			t.Fatalf("store received %d writes, want 1", kv.puts)
		}
		if len(kv.written) != 0 {
			t.Fatalf("failed first write still left %v durable", kv.written)
		}
		if want := []State{StatePending}; !reflect.DeepEqual(kv.attempts, want) {
			t.Fatalf("write attempts = %v, want %v: the pending record is written first", kv.attempts, want)
		}
	})
}

// TestSenderAcceptedOnceAndReceiptPersisted is acceptance ②: one accepted send
// stores the receipt, and a replay of the same request sends nothing again.
func TestSenderAcceptedOnceAndReceiptPersisted(t *testing.T) {
	host := newTestHost(t)
	sender, store := newTestSender(t, host)

	rec, err := sender.Send(context.Background(), testSendRequest())
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if rec.State != StateAccepted {
		t.Fatalf("state = %q, want %q (last error: %s)", rec.State, StateAccepted, rec.LastError)
	}
	requireReceipt(t, rec.Receipt, testReceiptJSON)

	admits, lookups := host.counts()
	if admits != 1 || lookups != 0 {
		t.Fatalf("host received %d admissions and %d lookups, want exactly one admission", admits, lookups)
	}

	stored := storedAssociation(t, store, "op-1")
	if stored["state"] != string(StateAccepted) {
		t.Fatalf("stored state = %v, want %q", stored["state"], StateAccepted)
	}
	if stored["operation_id"] != "op-1" || stored["session_id"] != testSendRequest().SessionID {
		t.Fatalf("stored association does not name the operation and session: %v", stored)
	}
	if stored["target_agent"] != testSendRequest().TargetAgent || stored["target_scope"] != testSendRequest().TargetScope {
		t.Fatalf("stored association does not name the target agent and scope: %v", stored)
	}
	if stored["request_digest"] == "" || stored["request_digest"] == nil {
		t.Fatalf("stored association has no request digest: %v", stored)
	}
	receipt, err := json.Marshal(stored["receipt"])
	if err != nil {
		t.Fatalf("re-encode stored receipt: %v", err)
	}
	requireReceipt(t, receipt, testReceiptJSON)

	// The admission carried only the four fields the development host accepts.
	var body map[string]any
	if err := json.Unmarshal(host.lastRequest(t, "admit").body, &body); err != nil {
		t.Fatalf("admit body: %v", err)
	}
	wantKeys := map[string]bool{
		"contract_version": true,
		"operation_id":     true,
		"premise_basis":    true,
		"content_text":     true,
	}
	if len(body) != len(wantKeys) {
		t.Fatalf("admit body has %d fields, want %d: %v", len(body), len(wantKeys), body)
	}
	for key := range wantKeys {
		if _, ok := body[key]; !ok {
			t.Fatalf("admit body is missing %q: %v", key, body)
		}
	}
	if body["operation_id"] != "op-1" || body["premise_basis"] != "basis-7" || body["content_text"] != "hello" {
		t.Fatalf("admit body carries the wrong request: %v", body)
	}
	if got := host.lastRequest(t, "admit").path; got != "/sessions/"+testSendRequest().SessionID+"/inputs" {
		t.Fatalf("admit path = %q", got)
	}
	if auth := host.lastRequest(t, "admit").header.Get("Authorization"); auth != "" {
		t.Fatalf("admit carried credentials %q, want none", auth)
	}

	// Replaying the same request is answered from the store.
	again, err := sender.Send(context.Background(), testSendRequest())
	if err != nil {
		t.Fatalf("replay Send: %v", err)
	}
	if again.State != StateAccepted {
		t.Fatalf("replay state = %q, want %q", again.State, StateAccepted)
	}
	if admits, lookups := host.counts(); admits != 1 || lookups != 0 {
		t.Fatalf("replay reached the host: %d admissions and %d lookups, want one admission total", admits, lookups)
	}
}

// TestSenderStoresNoContentText checks the secret-isolation rule at the
// durable store: the original UTF-8 content text never appears in the SQLite
// value or in the stored receipt.
func TestSenderStoresNoContentText(t *testing.T) {
	host := newTestHost(t)
	sender, store := newTestSender(t, host)
	rec, err := sender.Send(context.Background(), testSendRequest())
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if strings.Contains(string(rec.Receipt), "hello") {
		t.Fatalf("receipt carries the content text: %s", rec.Receipt)
	}
	raw, err := store.Get(associationKey("op-1"))
	if err != nil {
		t.Fatalf("Get stored association: %v", err)
	}
	if strings.Contains(string(raw), "hello") {
		t.Fatalf("stored association carries the content text: %s", raw)
	}
}

// TestSenderUnknownThenLookupMissStaysUnknown is acceptance ③ and the miss half
// of ④: an indeterminate answer becomes unknown, one identity lookup follows,
// and a second Send neither resends nor forgets the gap.
func TestSenderUnknownThenLookupMissStaysUnknown(t *testing.T) {
	host := newTestHost(t)
	sender, store := newTestSender(t, host)
	host.answer(
		http.StatusServiceUnavailable,
		`{"outcome":"unknown","stage":"commit"}`,
		http.StatusOK,
		`{"outcome":"gap","kind":"session-input","gap":{"reason":"unknown","scope":"record"}}`,
	)

	rec, err := sender.Send(context.Background(), testSendRequest())
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	// The call count is the point: one admission, one identity lookup, no
	// resend.
	if admits, lookups := host.counts(); admits != 1 || lookups != 1 {
		t.Fatalf("host received %d admissions and %d lookups, want one of each", admits, lookups)
	}
	if rec.State != StateUnknown {
		t.Fatalf("state = %q, want %q (last error: %s)", rec.State, StateUnknown, rec.LastError)
	}
	if len(rec.Receipt) != 0 {
		t.Fatalf("unknown association kept a receipt: %s", rec.Receipt)
	}
	if want := "lookup gap: unknown/record"; rec.LastError != want {
		t.Fatalf("last error = %q, want %q", rec.LastError, want)
	}
	query := host.lastRequest(t, "lookup").query
	if query.Get("id") != "op-1" || query.Get("version") != hostContractVersion || query.Get("kind") != hostKindSessionInput {
		t.Fatalf("lookup query does not replay the original identity: %v", query)
	}
	if query.Has("scope") {
		t.Fatalf("lookup query carries a scope, want none: %v", query)
	}

	stored := storedAssociation(t, store, "op-1")
	if stored["state"] != string(StateUnknown) {
		t.Fatalf("stored state = %v, want %q", stored["state"], StateUnknown)
	}
	if stored["last_error"] != "lookup gap: unknown/record" {
		t.Fatalf("stored last_error = %v", stored["last_error"])
	}

	// No blind resend: the second call only reconciles by identity again.
	if _, err := sender.Send(context.Background(), testSendRequest()); err != nil {
		t.Fatalf("second Send: %v", err)
	}
	if admits, lookups := host.counts(); admits != 1 || lookups != 2 {
		t.Fatalf("second Send received %d admissions and %d lookups, want one admission and two lookups", admits, lookups)
	}
}

// TestSenderUnknownLookupHitBecomesAccepted is the hit half of ④: the identity
// lookup returns the original receipt, which is stored and turns the
// association into accepted without a resend.
func TestSenderUnknownLookupHitBecomesAccepted(t *testing.T) {
	host := newTestHost(t)
	sender, store := newTestSender(t, host)
	host.answer(
		http.StatusServiceUnavailable,
		`{"outcome":"unknown","stage":"storage"}`,
		http.StatusOK,
		`{"outcome":"found","kind":"session-input","finding":{"receipt":`+testReceiptJSON+`}}`,
	)

	rec, err := sender.Send(context.Background(), testSendRequest())
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if rec.State != StateAccepted {
		t.Fatalf("state = %q, want %q (last error: %s)", rec.State, StateAccepted, rec.LastError)
	}
	if rec.LastError != "" {
		t.Fatalf("accepted association kept last error %q", rec.LastError)
	}
	requireReceipt(t, rec.Receipt, testReceiptJSON)

	admits, lookups := host.counts()
	if admits != 1 || lookups != 1 {
		t.Fatalf("host received %d admissions and %d lookups, want one of each", admits, lookups)
	}
	stored := storedAssociation(t, store, "op-1")
	if stored["state"] != string(StateAccepted) {
		t.Fatalf("stored state = %v, want %q", stored["state"], StateAccepted)
	}
	receipt, err := json.Marshal(stored["receipt"])
	if err != nil {
		t.Fatalf("re-encode stored receipt: %v", err)
	}
	requireReceipt(t, receipt, testReceiptJSON)
}

// TestSenderBrokenExchangeIsUnknown covers the transport half of "sent but
// unknown": the host accepts the request and then the connection dies, so the
// client must record unknown and must not claim zero sends.
func TestSenderBrokenExchangeIsUnknown(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /sessions/{id}/inputs", breakConnection)
	mux.HandleFunc("GET /lookup", breakConnection)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	client, err := NewHostClient(srv.URL)
	if err != nil {
		t.Fatalf("NewHostClient: %v", err)
	}
	client.PinAgentInstance(testAgentInstance)
	kv := &failingKV{}
	sender := NewSender(kv, client)

	rec, err := sender.Send(context.Background(), testSendRequest())
	if err != nil {
		t.Fatalf("Send returned %v, want an unknown association and no error", err)
	}
	if rec.State != StateUnknown {
		t.Fatalf("state = %q, want %q", rec.State, StateUnknown)
	}
	if rec.LastError == "" {
		t.Fatalf("unknown association did not record why")
	}
	if strings.Contains(rec.LastError, "http://") || strings.Contains(rec.LastError, "127.0.0.1") {
		t.Fatalf("last_error carries the request URL: %q", rec.LastError)
	}
	raw, ok := kv.value(associationKey("op-1"))
	if !ok {
		t.Fatalf("unknown association was not stored")
	}
	var stored Association
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatalf("stored association: %v", err)
	}
	if stored.State != StateUnknown {
		t.Fatalf("stored state = %q, want %q", stored.State, StateUnknown)
	}
}

// breakConnection hijacks and closes the connection after the request has been
// read, so the host received the request but the client cannot see an answer.
func breakConnection(w http.ResponseWriter, r *http.Request) {
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		return
	}
	conn, _, err := hijacker.Hijack()
	if err != nil {
		return
	}
	_ = conn.Close()
}

// TestSenderUnavailableStaysUnknown is the C7 fix for 503: "unavailable" is
// not a definite refusal, so the association must go unknown and be reconciled
// by one lookup instead of being failed and losing a receipt that may exist.
func TestSenderUnavailableStaysUnknown(t *testing.T) {
	host := newTestHost(t)
	sender, store := newTestSender(t, host)
	host.answer(
		http.StatusServiceUnavailable,
		`{"outcome":"unknown","stage":"storage"}`,
		http.StatusOK,
		`{"outcome":"gap","kind":"session-input","gap":{"reason":"unknown","scope":"record"}}`,
	)

	rec, err := sender.Send(context.Background(), testSendRequest())
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if rec.State != StateUnknown {
		t.Fatalf("state = %q, want %q (last error: %s)", rec.State, StateUnknown, rec.LastError)
	}
	if admits, lookups := host.counts(); admits != 1 || lookups != 1 {
		t.Fatalf("host received %d admissions and %d lookups, want one admission and one reconciliation lookup", admits, lookups)
	}
	if stored := storedAssociation(t, store, "op-1"); stored["state"] != string(StateUnknown) {
		t.Fatalf("stored state = %v, want %q: a 503 must not be recorded as failed", stored["state"], StateUnknown)
	}

	// Still unknown, still reconciling, never resent and never failed.
	if _, err := sender.Send(context.Background(), testSendRequest()); err != nil {
		t.Fatalf("second Send: %v", err)
	}
	if admits, lookups := host.counts(); admits != 1 || lookups != 2 {
		t.Fatalf("second Send received %d admissions and %d lookups, want one admission and two lookups", admits, lookups)
	}
	if stored := storedAssociation(t, store, "op-1"); stored["state"] != string(StateUnknown) {
		t.Fatalf("stored state after replay = %v, want %q", stored["state"], StateUnknown)
	}
}

// TestSenderBadRequestIsFailed is the review fix for 400: the development
// host's `invalid_request` / `missing_identity` answer is a definite refusal, so
// the association must be failed with no lookup, never unknown forever.
func TestSenderBadRequestIsFailed(t *testing.T) {
	host := newTestHost(t)
	sender, store := newTestSender(t, host)
	host.answer(
		http.StatusBadRequest,
		`{"outcome":"refused","refusal":{"code":"invalid","reason":"missing_identity"}}`,
		http.StatusOK,
		`{"outcome":"found","kind":"session-input","finding":{"receipt":`+testReceiptJSON+`}}`,
	)

	rec, err := sender.Send(context.Background(), testSendRequest())
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if rec.State != StateFailed {
		t.Fatalf("state = %q, want %q (last error: %s)", rec.State, StateFailed, rec.LastError)
	}
	if want := "refused: invalid/missing_identity"; rec.LastError != want {
		t.Fatalf("last error = %q, want %q", rec.LastError, want)
	}
	if len(rec.Receipt) != 0 {
		t.Fatalf("failed association kept a receipt: %s", rec.Receipt)
	}
	// Zero lookups: no receipt can exist for a rejected request, so there is
	// nothing to reconcile and the association must not sit in unknown.
	if admits, lookups := host.counts(); admits != 1 || lookups != 0 {
		t.Fatalf("host received %d admissions and %d lookups, want one admission and no lookup", admits, lookups)
	}
	stored := storedAssociation(t, store, "op-1")
	if stored["state"] != string(StateFailed) {
		t.Fatalf("stored state = %v, want %q", stored["state"], StateFailed)
	}
	if stored["last_error"] != "refused: invalid/missing_identity" {
		t.Fatalf("stored last_error = %v", stored["last_error"])
	}

	// A refused identity is never retried.
	if _, err := sender.Send(context.Background(), testSendRequest()); err != nil {
		t.Fatalf("second Send: %v", err)
	}
	if admits, lookups := host.counts(); admits != 1 || lookups != 0 {
		t.Fatalf("rejected identity was retried: %d admissions and %d lookups", admits, lookups)
	}
}

// TestSenderTimeoutStaysUnknown is the review fix for 408 and 499: both can
// arrive after the peer received the request, so neither proves non-admission.
// They must become unknown and be reconciled by exactly one lookup, never
// failed with zero lookups.
func TestSenderTimeoutStaysUnknown(t *testing.T) {
	cases := map[string]int{
		"408 request timeout": http.StatusRequestTimeout,
		"499 client closed":   statusClientClosedRequest,
	}
	for name, status := range cases {
		t.Run(name, func(t *testing.T) {
			host := newTestHost(t)
			sender, store := newTestSender(t, host)
			host.answer(
				status,
				"",
				http.StatusOK,
				`{"outcome":"gap","kind":"session-input","gap":{"reason":"unknown","scope":"record"}}`,
			)

			rec, err := sender.Send(context.Background(), testSendRequest())
			if err != nil {
				t.Fatalf("Send: %v", err)
			}
			if rec.State != StateUnknown {
				t.Fatalf("state = %q, want %q (last error: %s)", rec.State, StateUnknown, rec.LastError)
			}
			if len(rec.Receipt) != 0 {
				t.Fatalf("unknown association kept a receipt: %s", rec.Receipt)
			}
			// Exactly one lookup, never zero: a timeout does not prove that
			// nothing was admitted, so the receipt must be sought by identity.
			if admits, lookups := host.counts(); admits != 1 || lookups != 1 {
				t.Fatalf("host received %d admissions and %d lookups, want one of each", admits, lookups)
			}
			if want := "lookup gap: unknown/record"; rec.LastError != want {
				t.Fatalf("last error = %q, want %q", rec.LastError, want)
			}
			stored := storedAssociation(t, store, "op-1")
			if stored["state"] != string(StateUnknown) {
				t.Fatalf("stored state = %v, want %q: a timeout must not be recorded as failed", stored["state"], StateUnknown)
			}

			// Replaying only reconciles again: no resend.
			if _, err := sender.Send(context.Background(), testSendRequest()); err != nil {
				t.Fatalf("second Send: %v", err)
			}
			if admits, lookups := host.counts(); admits != 1 || lookups != 2 {
				t.Fatalf("second Send received %d admissions and %d lookups, want one admission and two lookups", admits, lookups)
			}
		})
	}
}

// TestSenderCapacityDeniedIsFailed covers 429 capacity/resource denial: it is a
// definite refusal, so the association is failed, no lookup is owed, and the
// identity is not sent again.
func TestSenderCapacityDeniedIsFailed(t *testing.T) {
	host := newTestHost(t)
	sender, store := newTestSender(t, host)
	host.answer(
		http.StatusTooManyRequests,
		`{"outcome":"refused","refusal":{"code":"unavailable","reason":"capacity_denied"}}`,
		http.StatusOK,
		`{"outcome":"found","kind":"session-input","finding":{"receipt":`+testReceiptJSON+`}}`,
	)

	rec, err := sender.Send(context.Background(), testSendRequest())
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if rec.State != StateFailed {
		t.Fatalf("state = %q, want %q (last error: %s)", rec.State, StateFailed, rec.LastError)
	}
	if want := "refused: unavailable/capacity_denied"; rec.LastError != want {
		t.Fatalf("last error = %q, want %q", rec.LastError, want)
	}
	if admits, lookups := host.counts(); admits != 1 || lookups != 0 {
		t.Fatalf("host received %d admissions and %d lookups, want one admission and no lookup", admits, lookups)
	}
	if stored := storedAssociation(t, store, "op-1"); stored["state"] != string(StateFailed) {
		t.Fatalf("stored state = %v, want %q", stored["state"], StateFailed)
	}

	if _, err := sender.Send(context.Background(), testSendRequest()); err != nil {
		t.Fatalf("second Send: %v", err)
	}
	if admits, lookups := host.counts(); admits != 1 || lookups != 0 {
		t.Fatalf("capacity-denied identity was retried: %d admissions and %d lookups", admits, lookups)
	}
}

// TestSenderBoundsEveryLastErrorBranch checks that no branch can store a large
// or multi-line last_error: the lookup gap and the refusal paths both go through
// the same one-line bound.
func TestSenderBoundsEveryLastErrorBranch(t *testing.T) {
	huge := strings.Repeat("9", 4096)
	multiline := "first line\nsecond line\r\nthird line"

	t.Run("lookup gap", func(t *testing.T) {
		host := newTestHost(t)
		sender, store := newTestSender(t, host)
		host.answer(
			http.StatusServiceUnavailable,
			`{"outcome":"unknown","stage":"commit"}`,
			http.StatusOK,
			`{"outcome":"gap","kind":"session-input","gap":{"reason":"`+huge+multiline+`","scope":"record"}}`,
		)
		if _, err := sender.Send(context.Background(), testSendRequest()); err != nil {
			t.Fatalf("Send: %v", err)
		}
		stored := storedAssociation(t, store, "op-1")
		msg, _ := stored["last_error"].(string)
		if len(msg) > maxLastErrorLength+3 {
			t.Fatalf("stored last_error is %d bytes, want at most %d", len(msg), maxLastErrorLength+3)
		}
		if strings.ContainsAny(msg, "\n\r") {
			t.Fatalf("stored last_error is not one line: %q", msg)
		}
	})

	t.Run("refusal", func(t *testing.T) {
		host := newTestHost(t)
		sender, store := newTestSender(t, host)
		host.answer(
			http.StatusBadRequest,
			`{"outcome":"refused","refusal":{"code":"invalid","reason":"`+huge+multiline+`"}}`,
			http.StatusOK,
			`{}`,
		)
		if _, err := sender.Send(context.Background(), testSendRequest()); err != nil {
			t.Fatalf("Send: %v", err)
		}
		stored := storedAssociation(t, store, "op-1")
		msg, _ := stored["last_error"].(string)
		if len(msg) > maxLastErrorLength+3 {
			t.Fatalf("stored last_error is %d bytes, want at most %d", len(msg), maxLastErrorLength+3)
		}
		if strings.ContainsAny(msg, "\n\r") {
			t.Fatalf("stored last_error is not one line: %q", msg)
		}
	})

	t.Run("transport", func(t *testing.T) {
		kv := &failingKV{}
		sender := NewSender(kv, hostClientForClosedListener(t))
		if _, err := sender.Send(context.Background(), testSendRequest()); err != nil {
			t.Fatalf("Send: %v", err)
		}
		raw, ok := kv.value(associationKey("op-1"))
		if !ok {
			t.Fatalf("association was not stored")
		}
		var stored Association
		if err := json.Unmarshal(raw, &stored); err != nil {
			t.Fatalf("stored association: %v", err)
		}
		if len(stored.LastError) > maxLastErrorLength+3 {
			t.Fatalf("stored last_error is %d bytes", len(stored.LastError))
		}
		if strings.ContainsAny(stored.LastError, "\n\r") {
			t.Fatalf("stored last_error is not one line: %q", stored.LastError)
		}
	})
}

// hostClientForClosedListener returns a client whose listener is already gone,
// so every exchange fails in transport.
func hostClientForClosedListener(t *testing.T) *HostClient {
	t.Helper()
	srv := httptest.NewServer(http.NotFoundHandler())
	addr := srv.URL
	srv.Close()
	client, err := NewHostClient(addr)
	if err != nil {
		t.Fatalf("NewHostClient(%q): %v", addr, err)
	}
	client.PinAgentInstance(testAgentInstance)
	return client
}

// TestSenderRefusedIsFailed checks a definite domain refusal: it is recorded as
// failed, never sent again, and never looked up.
func TestSenderRefusedIsFailed(t *testing.T) {
	host := newTestHost(t)
	sender, store := newTestSender(t, host)
	host.answer(
		http.StatusUnprocessableEntity,
		`{"outcome":"refused","refusal":{"code":"unsupported","reason":"unsupported_version"}}`,
		http.StatusOK,
		`{"outcome":"found","kind":"session-input","finding":{"receipt":`+testReceiptJSON+`}}`,
	)

	rec, err := sender.Send(context.Background(), testSendRequest())
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if rec.State != StateFailed {
		t.Fatalf("state = %q, want %q", rec.State, StateFailed)
	}
	if want := "refused: unsupported/unsupported_version"; rec.LastError != want {
		t.Fatalf("last error = %q, want %q", rec.LastError, want)
	}
	if admits, lookups := host.counts(); admits != 1 || lookups != 0 {
		t.Fatalf("host received %d admissions and %d lookups, want one admission and no lookup", admits, lookups)
	}
	if stored := storedAssociation(t, store, "op-1"); stored["state"] != string(StateFailed) {
		t.Fatalf("stored state = %v, want %q", stored["state"], StateFailed)
	}

	if _, err := sender.Send(context.Background(), testSendRequest()); err != nil {
		t.Fatalf("second Send: %v", err)
	}
	if admits, lookups := host.counts(); admits != 1 || lookups != 0 {
		t.Fatalf("refused identity was retried: %d admissions and %d lookups", admits, lookups)
	}
}

// TestSenderConflictDoesNotSend checks that an operation identity is bound to
// one request: different content is refused locally, without a send.
func TestSenderConflictDoesNotSend(t *testing.T) {
	host := newTestHost(t)
	sender, store := newTestSender(t, host)

	if _, err := sender.Send(context.Background(), testSendRequest()); err != nil {
		t.Fatalf("Send: %v", err)
	}
	before := storedAssociation(t, store, "op-1")

	changed := testSendRequest()
	changed.ContentText = "hello again"
	if _, err := sender.Send(context.Background(), changed); !errors.Is(err, ErrAssociationConflict) {
		t.Fatalf("Send error = %v, want ErrAssociationConflict", err)
	}
	if admits, lookups := host.counts(); admits != 1 || lookups != 0 {
		t.Fatalf("conflict reached the host: %d admissions and %d lookups", admits, lookups)
	}
	if after := storedAssociation(t, store, "op-1"); !reflect.DeepEqual(before, after) {
		t.Fatalf("conflict rewrote the association:\nbefore %v\nafter  %v", before, after)
	}
}

// TestSenderRejectsIncompleteRequest checks that an unusable request is refused
// before the store or the host is touched.
func TestSenderRejectsIncompleteRequest(t *testing.T) {
	host := newTestHost(t)
	sender, store := newTestSender(t, host)

	cases := map[string]func(*SendRequest){
		"no operation id":   func(r *SendRequest) { r.OperationID = "" },
		"no session id":     func(r *SendRequest) { r.SessionID = "" },
		"session id escape": func(r *SendRequest) { r.SessionID = "../../lookup" },
		"session id dotdot": func(r *SendRequest) { r.SessionID = ".." },
		"no target agent":   func(r *SendRequest) { r.TargetAgent = "" },
		"no target scope":   func(r *SendRequest) { r.TargetScope = "" },
		"long operation id": func(r *SendRequest) { r.OperationID = strings.Repeat("a", maxLabelLength+1) },
		"no premise basis":  func(r *SendRequest) { r.PremiseBasis = "" },
		"no content text":   func(r *SendRequest) { r.ContentText = "" },
		"control character": func(r *SendRequest) { r.OperationID = "op\n1" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			req := testSendRequest()
			mutate(&req)
			if _, err := sender.Send(context.Background(), req); err == nil {
				t.Fatalf("Send accepted an incomplete request")
			}
		})
	}
	if admits, lookups := host.counts(); admits != 0 || lookups != 0 {
		t.Fatalf("incomplete requests reached the host: %d admissions and %d lookups", admits, lookups)
	}
	if _, err := store.Get(associationKey("op-1")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("incomplete request wrote an association: %v", err)
	}
}

// failingKV is an in-memory KVStore that can fail one write, so a test can
// inject a persistence failure at an exact point in the send sequence.
type failingKV struct {
	data      map[string][]byte
	failPutAt int
	puts      int
	attempts  []State
	written   []State
}

func (k *failingKV) Get(key string) ([]byte, error) {
	v, ok := k.data[key]
	if !ok {
		return nil, ErrNotFound
	}
	return append([]byte(nil), v...), nil
}

func (k *failingKV) Put(key string, value []byte) error {
	k.puts++
	var rec Association
	_ = json.Unmarshal(value, &rec)
	k.attempts = append(k.attempts, rec.State)
	if k.puts == k.failPutAt {
		return errors.New("injected persistence failure")
	}
	if k.data == nil {
		k.data = make(map[string][]byte)
	}
	k.data[key] = append([]byte(nil), value...)
	k.written = append(k.written, rec.State)
	return nil
}

func (k *failingKV) value(key string) ([]byte, bool) {
	v, ok := k.data[key]
	return v, ok
}

// TestSenderDoesNotReplayAcrossModes proves that an existing-session association
// and a first-input association cannot be replayed as each other.
func TestSenderDoesNotReplayAcrossModes(t *testing.T) {
	ctx := context.Background()

	t.Run("existing association rejects a new-mode replay", func(t *testing.T) {
		host := newTestHost(t)
		sender, _ := newTestSender(t, host)
		if _, err := sender.Send(ctx, testSendRequest()); err != nil {
			t.Fatalf("existing Send = %v", err)
		}

		fresh := testSendRequest()
		fresh.Mode = "new"
		fresh.SessionID = ""
		_, err := sender.Send(ctx, fresh)
		var conflict *AssociationConflictError
		if !errors.As(err, &conflict) || conflict.Reason != "target_mismatch" {
			t.Fatalf("new-mode replay = %v, want target_mismatch", err)
		}
		if admits, _ := host.counts(); admits != 1 {
			t.Fatalf("admits = %d; the replay must not reach the host", admits)
		}
	})

	t.Run("new association rejects an existing-mode replay", func(t *testing.T) {
		host := newTestHost(t)
		sender, _ := newTestSender(t, host)
		fresh := testSendRequest()
		fresh.Mode = "new"
		fresh.SessionID = ""
		if err := sender.store(associationKey("op-1"), Association{
			OperationID:   fresh.OperationID,
			Mode:          "new",
			TargetAgent:   fresh.TargetAgent,
			TargetScope:   fresh.TargetScope,
			RequestDigest: fresh.digest(),
			ContentDigest: fresh.contentDigest(),
			PremiseDigest: fresh.premiseDigest(),
			State:         StateAccepted,
			CreatedAt:     "2026-01-01T00:00:00Z",
			UpdatedAt:     "2026-01-01T00:00:00Z",
			Receipt:       json.RawMessage(testReceiptJSON),
		}); err != nil {
			t.Fatalf("seed new-mode association: %v", err)
		}

		_, err := sender.Send(ctx, testSendRequest())
		var conflict *AssociationConflictError
		if !errors.As(err, &conflict) || conflict.Reason != "target_mismatch" {
			t.Fatalf("existing-mode replay = %v, want target_mismatch", err)
		}
		if admits, _ := host.counts(); admits != 0 {
			t.Fatalf("admits = %d; the replay must not reach the host", admits)
		}
	})
}
