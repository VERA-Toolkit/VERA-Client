// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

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
	}{
		{name: "created", status: http.StatusCreated, body: `{"session_id":"s-1","created_at":"2026-01-01T00:00:00Z"}`, want: CreateAccepted, session: "s-1"},
		{name: "replayed", status: http.StatusOK, body: `{"session_id":"s-1","created_at":"2026-01-01T00:00:00Z","replayed":true}`, want: CreateAccepted, session: "s-1", replayed: true},
		{name: "refused", status: http.StatusUnprocessableEntity, body: `{"error":"unsupported","reason":"unsupported"}`, want: CreateRefused},
		{name: "conflict", status: http.StatusConflict, body: `{"error":"conflict","reason":"conflict"}`, want: CreateRefused},
		{name: "timeout", status: http.StatusRequestTimeout, body: `{"error":"timeout"}`, want: CreateIndeterminate},
		{name: "unavailable", status: http.StatusServiceUnavailable, body: `{"error":"indeterminate","outcome":"indeterminate"}`, want: CreateIndeterminate},
		{name: "no session id", status: http.StatusCreated, body: `{"created_at":"2026-01-01T00:00:00Z"}`, want: CreateIndeterminate},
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
		})
	}
}

// TestClassifySessionList checks that an empty page is valid and an unreadable
// body is not mistaken for one.
func TestClassifySessionList(t *testing.T) {
	empty := classifySessionList(http.StatusOK, []byte(`{"sessions":[],"has_more":false}`))
	if empty.Kind != SessionListOK || empty.Page.Sessions == nil || len(empty.Page.Sessions) != 0 {
		t.Fatalf("empty page = %+v", empty)
	}
	page := classifySessionList(http.StatusOK, []byte(`{"sessions":[{"session_id":"s-1","created_at":"t"}],"next_cursor":"c","has_more":true}`))
	if page.Kind != SessionListOK || len(page.Page.Sessions) != 1 || page.Page.Sessions[0].SessionID != "s-1" || page.Page.NextCursor != "c" || !page.Page.HasMore {
		t.Fatalf("page = %+v", page)
	}
	if got := classifySessionList(http.StatusOK, []byte(`{}`)); got.Kind != SessionListIndeterminate {
		t.Fatalf("missing sessions field = %+v", got)
	}
	if got := classifySessionList(http.StatusOK, []byte(`{"sessions":[{"created_at":"t"}]}`)); got.Kind != SessionListIndeterminate {
		t.Fatalf("entry without id = %+v", got)
	}
	if got := classifySessionList(http.StatusForbidden, []byte(`{"error":"denied","reason":"denied"}`)); got.Kind != SessionListRefused {
		t.Fatalf("refused = %+v", got)
	}
}

// TestClassifySessionRead checks the found, gap, refusal and indeterminate
// branches of a single-session read.
func TestClassifySessionRead(t *testing.T) {
	found := classifySessionRead(http.StatusOK, []byte(`{"session_id":"s-1","created_at":"t"}`))
	if found.Kind != SessionReadFound || found.Session.SessionID != "s-1" {
		t.Fatalf("found = %+v", found)
	}
	gap := classifySessionRead(http.StatusNotFound, []byte(`{"found":false,"gap":{"reason":"unknown","scope":"record"}}`))
	if gap.Kind != SessionReadGap || gap.Gap != "unknown/record" {
		t.Fatalf("gap = %+v", gap)
	}
	if got := classifySessionRead(http.StatusForbidden, []byte(`{"error":"denied","reason":"denied"}`)); got.Kind != SessionReadRefused {
		t.Fatalf("refused = %+v", got)
	}
	if got := classifySessionRead(http.StatusServiceUnavailable, []byte(`{}`)); got.Kind != SessionReadIndeterminate {
		t.Fatalf("indeterminate = %+v", got)
	}
}

// TestClassifyCreationLookup checks that a found creation carries a session and
// that a found answer without one is indeterminate.
func TestClassifyCreationLookup(t *testing.T) {
	found := classifyCreationLookup(http.StatusOK, []byte(`{"kind":"session-create","found":true,"session":{"session_id":"s-1","created_at":"t"}}`))
	if found.Kind != SessionReadFound || found.Session.SessionID != "s-1" {
		t.Fatalf("found = %+v", found)
	}
	empty := classifyCreationLookup(http.StatusOK, []byte(`{"found":true}`))
	if empty.Kind != SessionReadIndeterminate {
		t.Fatalf("found without session = %+v", empty)
	}
	gap := classifyCreationLookup(http.StatusNotFound, []byte(`{"found":false,"gap":{"reason":"unknown","scope":"record"}}`))
	if gap.Kind != SessionReadGap || gap.Gap != "unknown/record" {
		t.Fatalf("gap = %+v", gap)
	}
	refused := classifyCreationLookup(http.StatusForbidden, []byte(`{"error":"denied","reason":"denied"}`))
	if refused.Kind != SessionReadRefused {
		t.Fatalf("refused = %+v", refused)
	}
}

// TestSessionRoutesWire checks the request shapes the client sends for the
// three directory routes and the creation lookup.
func TestSessionRoutesWire(t *testing.T) {
	type capture struct {
		method string
		path   string
		query  string
		body   string
	}
	var (
		mu       sync.Mutex
		captures []capture
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		captures = append(captures, capture{method: r.Method, path: r.URL.Path, query: r.URL.RawQuery, body: string(raw)})
		mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/sessions":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"session_id":"s-1","created_at":"t"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/sessions":
			_, _ = w.Write([]byte(`{"sessions":[],"has_more":false}`))
		case r.Method == http.MethodGet && r.URL.Path == "/sessions/s-1":
			_, _ = w.Write([]byte(`{"session_id":"s-1","created_at":"t"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/lookup":
			_, _ = w.Write([]byte(`{"found":true,"session":{"session_id":"s-1","created_at":"t"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	host, err := NewHostClient(srv.URL)
	if err != nil {
		t.Fatalf("NewHostClient: %v", err)
	}
	ctx := context.Background()
	if got, err := host.CreateSession(ctx, "create-1"); err != nil || got.Kind != CreateAccepted {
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
}

// TestSessionRoutesRejectUnsafeSessionID checks that a session id that is not a
// single path segment is refused before any request is built.
func TestSessionRoutesRejectUnsafeSessionID(t *testing.T) {
	host, err := NewHostClient("http://127.0.0.1:1")
	if err != nil {
		t.Fatalf("NewHostClient: %v", err)
	}
	for _, id := range []string{"", ".", "..", "a/b", `a\b`, "a\nb"} {
		if _, err := host.GetSession(context.Background(), id); err == nil {
			t.Fatalf("GetSession(%q) accepted an unsafe segment", id)
		}
	}
}
