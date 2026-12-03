// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func sessionCreateReceiptJSON(op string) string {
	return `{"operation":{"version":"agent-session-input-v1","scope":"dev:local","kind":"session-create","id":"` + op + `"},` +
		`"acceptance":{"fact":"accepted","stored_in":"agent-postgres","schema_version":4,"accepted_at":"2026-01-01T00:00:00Z"},` +
		`"target":{"mode":"new"},"content":{"kind":"none"},` +
		`"session":{"session_id":"s-1","title":"Session 11111111","created_at":"2026-01-01T00:00:00Z"},` +
		`"processing":{"state":"accepted-not-executed"}}`
}

// TestClassifyCreate checks the closed mapping from a creation answer to a
// session, a definite refusal, or an indeterminate outcome.
func TestClassifyCreate(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		body     string
		want     CreateKind
		session  string
		replayed bool
		stage    string
	}{
		{name: "created", status: http.StatusCreated, body: `{"outcome":"created","receipt":` + sessionCreateReceiptJSON("create-1") + `}`, want: CreateAccepted, session: "s-1"},
		{name: "replayed", status: http.StatusOK, body: `{"outcome":"replayed","receipt":` + sessionCreateReceiptJSON("create-1") + `}`, want: CreateAccepted, session: "s-1", replayed: true},
		{name: "refused", status: http.StatusUnprocessableEntity, body: `{"outcome":"refused","refusal":{"code":"unsupported","reason":"unsupported_version"}}`, want: CreateRefused},
		{name: "conflict", status: http.StatusConflict, body: `{"outcome":"refused","refusal":{"code":"conflict","reason":"target_mismatch"}}`, want: CreateRefused},
		{name: "timeout", status: http.StatusRequestTimeout, body: `{"outcome":"refused","refusal":{"code":"invalid"}}`, want: CreateIndeterminate},
		{name: "unknown commit", status: http.StatusAccepted, body: `{"outcome":"unknown","stage":"commit"}`, want: CreateIndeterminate, stage: "commit"},
		{name: "unknown storage", status: http.StatusServiceUnavailable, body: `{"outcome":"unknown","stage":"storage"}`, want: CreateIndeterminate, stage: "storage"},
		{name: "no receipt", status: http.StatusCreated, body: `{"outcome":"created"}`, want: CreateIndeterminate},
		{name: "receipt without a session", status: http.StatusCreated, body: `{"outcome":"created","receipt":{}}`, want: CreateIndeterminate},
		{name: "not json", status: http.StatusOK, body: `not json`, want: CreateIndeterminate},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyCreate(tc.status, []byte(tc.body))
			if got.Kind != tc.want {
				t.Fatalf("kind = %v, want %v (detail %q)", got.Kind, tc.want, got.Detail)
			}
			if got.Session.SessionID != tc.session || got.Replayed != tc.replayed {
				t.Fatalf("session = %+v replayed = %v", got.Session, got.Replayed)
			}
			if tc.want == CreateAccepted && (len(got.Receipt) == 0 || got.Session.Title == "") {
				t.Fatalf("accepted result lost the receipt or title: %+v", got)
			}
			if tc.stage != "" && got.UnknownStage != tc.stage {
				t.Fatalf("unknown stage = %q, want %q", got.UnknownStage, tc.stage)
			}
		})
	}
}

// TestClassifySessionList checks that an empty page is valid and an unreadable
// body is not mistaken for one.
func TestClassifySessionList(t *testing.T) {
	empty := classifySessionList(http.StatusOK, []byte(`{"outcome":"listed","sessions":[],"has_more":false}`))
	if empty.Kind != SessionListOK || empty.Page.Sessions == nil || len(empty.Page.Sessions) != 0 {
		t.Fatalf("empty page = %+v", empty)
	}
	page := classifySessionList(http.StatusOK, []byte(`{"outcome":"listed","sessions":[{"session_id":"s-1","title":"Session 11111111","created_at":"t"}],"next_cursor":"c","has_more":true}`))
	if page.Kind != SessionListOK || len(page.Page.Sessions) != 1 || page.Page.Sessions[0].SessionID != "s-1" || page.Page.Sessions[0].Title != "Session 11111111" || page.Page.NextCursor != "c" || !page.Page.HasMore {
		t.Fatalf("page = %+v", page)
	}
	if got := classifySessionList(http.StatusOK, []byte(`{}`)); got.Kind != SessionListIndeterminate {
		t.Fatalf("missing sessions field = %+v", got)
	}
	if got := classifySessionList(http.StatusOK, []byte(`{"outcome":"listed"}`)); got.Kind != SessionListIndeterminate {
		t.Fatalf("missing sessions array = %+v", got)
	}
	if got := classifySessionList(http.StatusOK, []byte(`{"outcome":"listed","sessions":[{"title":"t"}]}`)); got.Kind != SessionListIndeterminate {
		t.Fatalf("entry without id = %+v", got)
	}
	if got := classifySessionList(http.StatusForbidden, []byte(`{"outcome":"refused","refusal":{"code":"denied","reason":"access_expired"}}`)); got.Kind != SessionListRefused || got.Refusal.Reason != "access_expired" {
		t.Fatalf("refused = %+v", got)
	}
}

// TestClassifySessionRead checks the found, gap, refusal and indeterminate
// branches of a single-session read.
func TestClassifySessionRead(t *testing.T) {
	found := classifySessionRead(http.StatusOK, []byte(`{"outcome":"found","session":{"session_id":"s-1","title":"Session 11111111","created_at":"t"}}`))
	if found.Kind != SessionReadFound || found.Session.SessionID != "s-1" || found.Session.Title != "Session 11111111" {
		t.Fatalf("found = %+v", found)
	}
	gap := classifySessionRead(http.StatusOK, []byte(`{"outcome":"gap","gap":{"reason":"unknown","scope":"record"}}`))
	if gap.Kind != SessionReadGap || gap.Gap.Reason != "unknown" || gap.Gap.Scope != "record" {
		t.Fatalf("gap = %+v", gap)
	}
	if got := classifySessionRead(http.StatusForbidden, []byte(`{"outcome":"refused","refusal":{"code":"denied","reason":"access_expired"}}`)); got.Kind != SessionReadRefused {
		t.Fatalf("refused = %+v", got)
	}
	if got := classifySessionRead(http.StatusServiceUnavailable, []byte(`{"outcome":"unknown","stage":"storage"}`)); got.Kind != SessionReadIndeterminate {
		t.Fatalf("indeterminate = %+v", got)
	}
}

// TestClassifyCreationLookup checks that a found creation carries a session and
// a receipt, and that a found answer without a session is indeterminate.
func TestClassifyCreationLookup(t *testing.T) {
	found := classifyCreationLookup(http.StatusOK, []byte(`{"outcome":"found","kind":"session-create","finding":{"receipt":`+sessionCreateReceiptJSON("create-1")+`,"session":{"session_id":"s-1","title":"Session 11111111","created_at":"t"},"observed_at":"t","coverage":["record"],"source":"agent-postgres"}}`))
	if found.Kind != SessionReadFound || found.Session.SessionID != "s-1" || len(found.Receipt) == 0 || len(found.Finding) == 0 {
		t.Fatalf("found = %+v", found)
	}
	empty := classifyCreationLookup(http.StatusOK, []byte(`{"outcome":"found","kind":"session-create","finding":{}}`))
	if empty.Kind != SessionReadIndeterminate {
		t.Fatalf("found without session = %+v", empty)
	}
	gap := classifyCreationLookup(http.StatusOK, []byte(`{"outcome":"gap","kind":"session-create","gap":{"reason":"expired","scope":"record"}}`))
	if gap.Kind != SessionReadGap || gap.Gap.Reason != "expired" {
		t.Fatalf("gap = %+v", gap)
	}
	refused := classifyCreationLookup(http.StatusForbidden, []byte(`{"outcome":"refused","refusal":{"code":"denied","reason":"access_expired"}}`))
	if refused.Kind != SessionReadRefused {
		t.Fatalf("refused = %+v", refused)
	}
}

// TestSessionRoutesWire checks the request shapes the client sends for the
// three directory routes and the creation lookup, including the fixed Agent
// instance header.
func TestSessionRoutesWire(t *testing.T) {
	type capture struct {
		method   string
		path     string
		query    string
		body     string
		instance string
	}
	var (
		mu       sync.Mutex
		captures []capture
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		captures = append(captures, capture{method: r.Method, path: r.URL.Path, query: r.URL.RawQuery, body: string(raw), instance: r.Header.Get(agentInstanceHeader)})
		mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/sessions":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"outcome":"created","receipt":` + sessionCreateReceiptJSON("create-1") + `}`))
		case r.Method == http.MethodGet && r.URL.Path == "/sessions":
			_, _ = w.Write([]byte(`{"outcome":"listed","sessions":[],"has_more":false}`))
		case r.Method == http.MethodGet && r.URL.Path == "/sessions/s-1":
			_, _ = w.Write([]byte(`{"outcome":"found","session":{"session_id":"s-1","title":"Session 11111111","created_at":"t"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/lookup":
			_, _ = w.Write([]byte(`{"outcome":"found","kind":"session-create","finding":{"receipt":` + sessionCreateReceiptJSON("create-1") + `,"session":{"session_id":"s-1","title":"Session 11111111","created_at":"t"},"observed_at":"t","coverage":["record"],"source":"agent-postgres"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	host, err := NewHostClient(srv.URL)
	if err != nil {
		t.Fatalf("NewHostClient: %v", err)
	}
	host.PinAgentInstance(testAgentInstance)
	ctx := context.Background()
	if got, err := host.CreateSession(ctx, "create-1"); err != nil || got.Kind != CreateAccepted || got.Session.Title == "" {
		t.Fatalf("CreateSession = %+v, %v", got, err)
	}
	if got, err := host.ListSessions(ctx, 7, "cursor-1"); err != nil || got.Kind != SessionListOK {
		t.Fatalf("ListSessions = %+v, %v", got, err)
	}
	if got, err := host.GetSession(ctx, "s-1"); err != nil || got.Kind != SessionReadFound {
		t.Fatalf("GetSession = %+v, %v", got, err)
	}
	if got, err := host.LookupSessionCreation(ctx, "create-1"); err != nil || got.Kind != SessionReadFound {
		t.Fatalf("LookupSessionCreation = %+v, %v", got, err)
	}

	if len(captures) != 4 {
		t.Fatalf("captures = %+v", captures)
	}
	if captures[0].body != `{"contract_version":"agent-session-input-v1","operation_id":"create-1"}` {
		t.Fatalf("create body = %q", captures[0].body)
	}
	if !strings.Contains(captures[1].query, "limit=7") || !strings.Contains(captures[1].query, "cursor=cursor-1") {
		t.Fatalf("list query = %q", captures[1].query)
	}
	if captures[2].path != "/sessions/s-1" {
		t.Fatalf("get path = %q", captures[2].path)
	}
	if !strings.Contains(captures[3].query, "kind=session-create") || !strings.Contains(captures[3].query, "id=create-1") {
		t.Fatalf("lookup query = %q", captures[3].query)
	}
	for _, c := range captures {
		if c.instance != testAgentInstance {
			t.Fatalf("%s %s carried instance %q", c.method, c.path, c.instance)
		}
	}
}

// TestAdmitNewWire checks the first-input request shape: no session path, the
// target mode new in the body, the fixed instance header, and the session id
// read back from the receipt.
func TestAdmitNewWire(t *testing.T) {
	const receipt = `{"operation":{"version":"agent-session-input-v1","scope":"dev:local","kind":"session-input","id":"op-new"},` +
		`"acceptance":{"fact":"accepted","stored_in":"agent-postgres","schema_version":4,"accepted_at":"2026-01-01T00:00:01Z"},` +
		`"target":{"mode":"new"},` +
		`"content":{"kind":"text","digest":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","length":5},` +
		`"session":{"session_id":"s-new","title":"Session 12345678","created_at":"2026-01-01T00:00:00Z"},` +
		`"processing":{"state":"accepted-not-executed"}}`

	var (
		mu    sync.Mutex
		calls []capture
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		calls = append(calls, capture{path: r.URL.Path, body: string(raw), instance: r.Header.Get(agentInstanceHeader)})
		mu.Unlock()
		_, _ = w.Write([]byte(`{"outcome":"accepted","receipt":` + receipt + `}`))
	}))
	defer srv.Close()

	host, err := NewHostClient(srv.URL)
	if err != nil {
		t.Fatalf("NewHostClient: %v", err)
	}

	// Without a pinned instance the request is not sent at all.
	if _, err := host.AdmitNew(context.Background(), AdmitNewRequest{OperationID: "op-new", PremiseBasis: "dev-basis", ContentText: "hello"}); !errors.Is(err, ErrAgentInstanceUnpinned) {
		t.Fatalf("AdmitNew without an instance = %v, want ErrAgentInstanceUnpinned", err)
	}
	if len(calls) != 0 {
		t.Fatalf("AdmitNew without an instance reached the Agent: %+v", calls)
	}

	host.PinAgentInstance(testAgentInstance)
	got, err := host.AdmitNew(context.Background(), AdmitNewRequest{OperationID: "op-new", PremiseBasis: "dev-basis", ContentText: "hello"})
	if err != nil || got.Kind != AdmitAccepted || got.SessionID != "s-new" || got.Replayed {
		t.Fatalf("AdmitNew = %+v, %v", got, err)
	}
	if len(calls) != 1 {
		t.Fatalf("AdmitNew calls = %+v", calls)
	}
	if calls[0].path != HostRouteFirstInput {
		t.Fatalf("AdmitNew path = %q", calls[0].path)
	}
	wantBody := `{"contract_version":"agent-session-input-v1","operation_id":"op-new","target":{"mode":"new"},"premise_basis":"dev-basis","content_text":"hello"}`
	if calls[0].body != wantBody {
		t.Fatalf("AdmitNew body = %q, want %q", calls[0].body, wantBody)
	}
	if calls[0].instance != testAgentInstance {
		t.Fatalf("AdmitNew instance header = %q", calls[0].instance)
	}
}

type capture struct {
	path     string
	body     string
	instance string
}

// TestSessionRoutesRejectUnsafeSessionID checks that a session id that is not a
// single path segment is refused before any request is built.
func TestSessionRoutesRejectUnsafeSessionID(t *testing.T) {
	host, err := NewHostClient("http://127.0.0.1:1")
	if err != nil {
		t.Fatalf("NewHostClient: %v", err)
	}
	host.PinAgentInstance(testAgentInstance)
	for _, id := range []string{"", ".", "..", "a/b", `a\b`, "a\nb"} {
		if _, err := host.GetSession(context.Background(), id); err == nil {
			t.Fatalf("GetSession(%q) accepted an unsafe segment", id)
		}
	}
}
