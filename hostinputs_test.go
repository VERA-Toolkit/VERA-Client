// SPDX-License-Identifier: Apache-2.0

package client

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestClassifyInputList pins the fail-closed boundaries of the input-content
// read: only one array-valued inputs field is a page; everything else stays
// unknown instead of becoming an empty list.
func TestClassifyInputList(t *testing.T) {
	listed := classifyInputList(http.StatusOK, []byte(`{"outcome":"listed","inputs":[]}`))
	if listed.Kind != InputListOK || string(listed.Inputs) != "[]" {
		t.Fatalf("empty listed page = %+v", listed)
	}
	entries := classifyInputList(http.StatusOK, []byte(`{"outcome":"listed","inputs":[{"operation_id":"input-1","content":{"kind":"body","text":"hi","truncated":true}}]}`))
	if entries.Kind != InputListOK || string(entries.Inputs) != `[{"operation_id":"input-1","content":{"kind":"body","text":"hi","truncated":true}}]` {
		t.Fatalf("listed page did not pass through verbatim: %+v", entries)
	}
	for name, raw := range map[string]string{
		"no inputs":     `{"outcome":"listed"}`,
		"null inputs":   `{"outcome":"listed","inputs":null}`,
		"object inputs": `{"outcome":"listed","inputs":{}}`,
	} {
		if got := classifyInputList(http.StatusOK, []byte(raw)); got.Kind != InputListIndeterminate {
			t.Fatalf("%s = %+v, want indeterminate", name, got)
		}
	}
	gap := classifyInputList(http.StatusOK, []byte(`{"outcome":"gap","gap":{"reason":"unknown","scope":"session"}}`))
	if gap.Kind != InputListGap || gap.Gap == nil || gap.Gap.Scope != "session" {
		t.Fatalf("gap = %+v", gap)
	}
	refused := classifyInputList(http.StatusForbidden, []byte(`{"outcome":"refused","refusal":{"code":"denied","reason":"access_expired"}}`))
	if refused.Kind != InputListRefused || refused.Refusal == nil || refused.Refusal.Code != "denied" {
		t.Fatalf("refused = %+v", refused)
	}
	if got := classifyInputList(http.StatusServiceUnavailable, []byte(`{"outcome":"unknown","stage":"storage"}`)); got.Kind != InputListIndeterminate || got.UnknownStage != "storage" {
		t.Fatalf("storage unknown = %+v", got)
	}
}

// TestListSessionInputsWire covers the exported read from a caller's
// perspective: one GET on the session path, the page bound as a query value, the
// pinned instance header, and the Agent's array passed through unchanged.
func TestListSessionInputsWire(t *testing.T) {
	host := newM1Host(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.Method != http.MethodGet || r.URL.Path != "/sessions/s-1/inputs" {
			t.Errorf("unexpected route %s %s", r.Method, r.URL.Path)
		}
		writeM1JSON(w, http.StatusOK, `{"outcome":"listed","inputs":[{"operation_id":"in-1","state":"accepted","created_at":"2026-01-01T00:00:01Z","content":{"kind":"body","text":"hi","truncated":true}}]}`)
	})
	c := host.client(t)

	result, err := c.ListSessionInputs(t.Context(), "s-1", 50)
	if err != nil {
		t.Fatalf("ListSessionInputs: %v", err)
	}
	if result.Kind != InputListOK {
		t.Fatalf("kind = %v, want ok", result.Kind)
	}
	want := `[{"operation_id":"in-1","state":"accepted","created_at":"2026-01-01T00:00:01Z","content":{"kind":"body","text":"hi","truncated":true}}]`
	if string(result.Inputs) != want {
		t.Fatalf("inputs = %s, want %s", result.Inputs, want)
	}

	req := host.last(t)
	if got := req.header.Get(agentInstanceHeader); got != "agent-test-1" {
		t.Fatalf("instance header = %q, want agent-test-1", got)
	}
	if got := req.query.Get("limit"); got != "50" {
		t.Fatalf("limit = %q, want 50", got)
	}
	if got := req.query.Get("scope"); got != "" {
		t.Fatalf("request carried a self-asserted scope = %q", got)
	}
	if len(req.body) != 0 {
		t.Fatalf("read carried a request body: %s", req.body)
	}
}

// TestListSessionInputsRejectsBadArguments refuses an unusable session id or
// page bound before any request leaves the process.
func TestListSessionInputsRejectsBadArguments(t *testing.T) {
	host := newM1Host(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
	})
	c := host.client(t)

	for _, sessionID := range []string{"", ".", "..", "a/b", `a\b`, "a\nb"} {
		if _, err := c.ListSessionInputs(t.Context(), sessionID, 0); err == nil {
			t.Fatalf("ListSessionInputs accepted session id %q", sessionID)
		}
	}
	for _, limit := range []int{-1, 201} {
		if _, err := c.ListSessionInputs(t.Context(), "s-1", limit); err == nil {
			t.Fatalf("ListSessionInputs accepted limit %d", limit)
		}
	}
	if got := host.count(); got != 0 {
		t.Fatalf("invalid arguments issued %d request(s)", got)
	}
}

// TestListSessionInputsUnpinned fails closed before any request when no Agent
// instance id has been fixed.
func TestListSessionInputsUnpinned(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
	}))
	t.Cleanup(srv.Close)
	c, err := NewHostClient(srv.URL)
	if err != nil {
		t.Fatalf("NewHostClient: %v", err)
	}
	if _, err := c.ListSessionInputs(t.Context(), "s-1", 0); !errors.Is(err, ErrAgentInstanceUnpinned) {
		t.Fatalf("unpinned error = %v, want ErrAgentInstanceUnpinned", err)
	}
}

// TestListSessionInputsTransportFailure reports an unreachable Agent as that
// category, never as a page.
func TestListSessionInputsTransportFailure(t *testing.T) {
	host := newM1Host(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
	})
	c := host.client(t)
	host.srv.Close()
	if _, err := c.ListSessionInputs(t.Context(), "s-1", 0); !errors.Is(err, ErrAgentUnreachable) {
		t.Fatalf("transport error = %v, want ErrAgentUnreachable", err)
	}
}

// TestListSessionInputsErrorAnswers keeps the refused, gap and indeterminate
// branches distinct at the caller boundary.
func TestListSessionInputsErrorAnswers(t *testing.T) {
	cases := map[string]struct {
		status int
		reply  string
		check  func(t *testing.T, result InputListResult)
	}{
		"refused": {
			http.StatusForbidden,
			`{"outcome":"refused","refusal":{"code":"denied","reason":"access_expired"}}`,
			func(t *testing.T, result InputListResult) {
				if result.Kind != InputListRefused || result.Refusal == nil || result.Refusal.Code != "denied" {
					t.Fatalf("refused = %+v", result)
				}
			},
		},
		"gap": {
			http.StatusOK,
			`{"outcome":"gap","gap":{"reason":"unknown","scope":"session"}}`,
			func(t *testing.T, result InputListResult) {
				if result.Kind != InputListGap || result.Gap == nil || result.Gap.Scope != "session" {
					t.Fatalf("gap = %+v", result)
				}
			},
		},
		"missing inputs": {
			http.StatusOK,
			`{"outcome":"listed"}`,
			func(t *testing.T, result InputListResult) {
				if result.Kind != InputListIndeterminate || result.Detail != "missing_input_list" {
					t.Fatalf("missing inputs = %+v", result)
				}
			},
		},
		"storage unknown": {
			http.StatusServiceUnavailable,
			`{"outcome":"unknown","stage":"storage"}`,
			func(t *testing.T, result InputListResult) {
				if result.Kind != InputListIndeterminate || result.UnknownStage != "storage" {
					t.Fatalf("storage unknown = %+v", result)
				}
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			host := newM1Host(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
				writeM1JSON(w, tc.status, tc.reply)
			})
			c := host.client(t)
			result, err := c.ListSessionInputs(t.Context(), "s-1", 0)
			if err != nil {
				t.Fatalf("ListSessionInputs: %v", err)
			}
			tc.check(t, result)
		})
	}
}
