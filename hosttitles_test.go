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

// TestValidateSessionTitle checks the client-side mirror of the rename title
// rule: 1-80 code points, one line, no control characters, no surrounding
// whitespace, and an 80-rune bound counted in runes rather than bytes.
func TestValidateSessionTitle(t *testing.T) {
	valid := []string{
		"x",
		"Renamed title",
		"a b",
		strings.Repeat("字", MaxSessionTitleCodePoints),
		"😀" + strings.Repeat("a", MaxSessionTitleCodePoints-1),
	}
	for _, title := range valid {
		if err := ValidateSessionTitle(title); err != nil {
			t.Fatalf("ValidateSessionTitle(%q) = %v", title, err)
		}
	}
	invalid := map[string]string{
		"empty":               "",
		"leading space":       " leading",
		"trailing space":      "trailing ",
		"leading tab":         "\ttitle",
		"newline":             "line\nbreak",
		"carriage return":     "line\rbreak",
		"nul":                 "nul\x00byte",
		"line separator":      "line\u2028separator",
		"paragraph separator": "line\u2029separator",
		"too long":            strings.Repeat("字", MaxSessionTitleCodePoints+1),
	}
	for name, title := range invalid {
		if err := ValidateSessionTitle(title); err == nil {
			t.Fatalf("ValidateSessionTitle(%s) accepted the title", name)
		}
	}
}

// TestClassifyRename checks the closed mapping from a rename answer to a stored
// title, a gap, a definite refusal or an indeterminate outcome.
func TestClassifyRename(t *testing.T) {
	renamed := `{"outcome":"renamed","session":{"session_id":"s-1","title":"New title","title_source":"user","title_version":3,"title_updated_at":"2026-12-13T10:00:00Z","created_at":"2026-12-13T09:00:00Z"}}`
	got := classifyRename(http.StatusOK, []byte(renamed))
	if got.Kind != RenameSucceeded || got.Session.SessionID != "s-1" || got.Session.Title != "New title" {
		t.Fatalf("renamed = %+v", got)
	}
	if got.Session.TitleSource != "user" || got.Session.TitleVersion != 3 || got.Session.TitleUpdatedAt == "" || got.Session.CreatedAt == "" {
		t.Fatalf("renamed metadata = %+v", got.Session)
	}

	for name, body := range map[string]string{
		"renamed without session": `{"outcome":"renamed"}`,
		"renamed without title":   `{"outcome":"renamed","session":{"session_id":"s-1"}}`,
		"renamed without id":      `{"outcome":"renamed","session":{"title":"New title"}}`,
		"missing branch":          `{"outcome":"listed"}`,
		"not json":                `not json`,
	} {
		if got := classifyRename(http.StatusOK, []byte(body)); got.Kind != RenameIndeterminate {
			t.Fatalf("%s = %+v", name, got)
		}
	}

	gap := classifyRename(http.StatusOK, []byte(`{"outcome":"gap","gap":{"reason":"unknown","scope":"record"}}`))
	if gap.Kind != RenameGap || gap.Gap == nil || gap.Gap.Reason != "unknown" || gap.Gap.Scope != "record" {
		t.Fatalf("gap = %+v", gap)
	}
	if got := classifyRename(http.StatusOK, []byte(`{"outcome":"gap"}`)); got.Kind != RenameIndeterminate {
		t.Fatalf("gap without reason = %+v", got)
	}

	refused := classifyRename(http.StatusConflict, []byte(`{"outcome":"refused","refusal":{"code":"conflict","reason":"title_version_mismatch"}}`))
	if refused.Kind != RenameRefused || refused.Refusal == nil || refused.Refusal.Code != "conflict" || refused.Refusal.Reason != "title_version_mismatch" {
		t.Fatalf("conflict = %+v", refused)
	}
	if got := classifyRename(http.StatusBadRequest, []byte(`not json`)); got.Kind != RenameRefused || got.Refusal.Code != "invalid" {
		t.Fatalf("4xx without body = %+v", got)
	}
	if got := classifyRename(http.StatusRequestTimeout, []byte(`{"outcome":"refused","refusal":{"code":"invalid"}}`)); got.Kind != RenameIndeterminate {
		t.Fatalf("408 = %+v", got)
	}

	storage := classifyRename(http.StatusServiceUnavailable, []byte(`{"outcome":"unknown","stage":"storage"}`))
	if storage.Kind != RenameIndeterminate || storage.UnknownStage != "storage" {
		t.Fatalf("storage = %+v", storage)
	}
	failed := classifyRename(http.StatusInternalServerError, []byte(`{"outcome":"unknown","stage":"commit"}`))
	if failed.Kind != RenameIndeterminate || failed.UnknownStage != "commit" || failed.Detail != "status_500" {
		t.Fatalf("500 = %+v", failed)
	}
	if got := classifyRename(http.StatusInternalServerError, []byte(`not json`)); got.Kind != RenameIndeterminate || got.UnknownStage != "commit" {
		t.Fatalf("500 unreadable = %+v", got)
	}
}

// TestRenameSessionWire checks the request shape the client sends: one PATCH on
// the session path, the title and the optional version, no other field, the
// fixed instance header, and the session-id identity check on the answer.
func TestRenameSessionWire(t *testing.T) {
	type capture struct {
		method   string
		path     string
		body     string
		instance string
	}
	var (
		mu       sync.Mutex
		captures []capture
		session  = "s-1"
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		captures = append(captures, capture{method: r.Method, path: r.URL.Path, body: string(raw), instance: r.Header.Get(agentInstanceHeader)})
		current := session
		mu.Unlock()
		_, _ = w.Write([]byte(`{"outcome":"renamed","session":{"session_id":"` + current + `","title":"New title","title_source":"user","title_version":4,"title_updated_at":"2026-12-13T10:00:00Z","created_at":"2026-12-13T09:00:00Z"}}`))
	}))
	defer srv.Close()

	host, err := NewHostClient(srv.URL)
	if err != nil {
		t.Fatalf("NewHostClient: %v", err)
	}
	ctx := context.Background()

	// Without a pinned instance nothing is sent.
	if _, err := host.RenameSession(ctx, "s-1", "New title", nil); !errors.Is(err, ErrAgentInstanceUnpinned) {
		t.Fatalf("RenameSession without an instance = %v, want ErrAgentInstanceUnpinned", err)
	}
	if len(captures) != 0 {
		t.Fatalf("RenameSession without an instance reached the Agent: %+v", captures)
	}

	host.PinAgentInstance(testAgentInstance)
	zero := int32(0)
	got, err := host.RenameSession(ctx, "s-1", "New title", &zero)
	if err != nil || got.Kind != RenameSucceeded || got.Session.TitleVersion != 4 {
		t.Fatalf("RenameSession = %+v, %v", got, err)
	}
	if len(captures) != 1 {
		t.Fatalf("captures = %+v", captures)
	}
	if captures[0].method != http.MethodPatch || captures[0].path != "/sessions/s-1" {
		t.Fatalf("request = %s %s", captures[0].method, captures[0].path)
	}
	if captures[0].body != `{"title":"New title","expected_version":0}` {
		t.Fatalf("body with version 0 = %q", captures[0].body)
	}
	if captures[0].instance != testAgentInstance {
		t.Fatalf("instance header = %q", captures[0].instance)
	}

	if _, err := host.RenameSession(ctx, "s-1", "New title", nil); err != nil {
		t.Fatalf("RenameSession without a version: %v", err)
	}
	if captures[1].body != `{"title":"New title"}` {
		t.Fatalf("body without version = %q", captures[1].body)
	}

	// A session fact for another id never proves this rename.
	mu.Lock()
	session = "s-2"
	mu.Unlock()
	mismatch, err := host.RenameSession(ctx, "s-1", "New title", nil)
	if err != nil || mismatch.Kind != RenameIndeterminate || mismatch.Detail != "session_identity_mismatch" {
		t.Fatalf("mismatched rename = %+v, %v", mismatch, err)
	}

	// Unsafe ids and titles are refused before a request is built.
	before := len(captures)
	for _, id := range []string{"", ".", "..", "a/b", `a\b`, "a\nb"} {
		if _, err := host.RenameSession(ctx, id, "New title", nil); err == nil {
			t.Fatalf("RenameSession(%q) accepted an unsafe segment", id)
		}
	}
	for _, title := range []string{"", " x", "x\n", strings.Repeat("x", MaxSessionTitleCodePoints+1)} {
		if _, err := host.RenameSession(ctx, "s-1", title, nil); err == nil {
			t.Fatalf("RenameSession accepted the title %q", title)
		}
	}
	if len(captures) != before {
		t.Fatalf("a refused rename reached the Agent: %+v", captures)
	}
}
