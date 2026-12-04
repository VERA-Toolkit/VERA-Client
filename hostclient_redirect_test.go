// SPDX-License-Identifier: Apache-2.0

package client

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// TestRedirectPolicyRefusesLeavingLoopbackOrigin is the #259 regression: a 3xx
// pointing at another loopback origin or at a non-loopback host is not followed,
// so the admission body and the instance header never leave the configured
// origin, and the unfollowed 3xx is classified as an unknown answer.
func TestRedirectPolicyRefusesLeavingLoopbackOrigin(t *testing.T) {
	var leaked atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked.Add(1)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = io.WriteString(w, `{"outcome":"accepted","receipt":`+testReceiptJSON+`}`)
	}))
	t.Cleanup(other.Close)

	cases := map[string]string{
		"another loopback origin": other.URL + "/sessions/inputs",
		"non-loopback host":       "http://example.com/sessions/inputs",
	}
	for name, target := range cases {
		t.Run(name, func(t *testing.T) {
			front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, target, http.StatusTemporaryRedirect)
			}))
			t.Cleanup(front.Close)
			c, err := NewHostClient(front.URL)
			if err != nil {
				t.Fatalf("NewHostClient: %v", err)
			}
			c.PinAgentInstance(testAgentInstance)

			result, err := c.Admit(t.Context(), AdmitRequest{
				OperationID:  "op-1",
				SessionID:    "s-1",
				PremiseBasis: "basis-7",
				ContentText:  "hello",
			})
			if err != nil {
				t.Fatalf("Admit: %v", err)
			}
			if result.Kind != AdmitIndeterminate || result.Detail != "status_307" {
				t.Fatalf("Admit result = %+v, want the unfollowed 307 classified as indeterminate", result)
			}

			open, err := c.OpenRunStream(t.Context(), "r-1", 0, "")
			if err != nil {
				t.Fatalf("OpenRunStream: %v", err)
			}
			if open.Kind != StreamOpenIndeterminate || open.Detail != "status_307" {
				t.Fatalf("stream result = %+v, want the unfollowed 307 classified as indeterminate", open)
			}
		})
	}
	if got := leaked.Load(); got != 0 {
		t.Fatalf("a redirect leaving the loopback origin reached another server %d time(s)", got)
	}
}

// TestRedirectPolicyFollowsSameLoopbackOrigin keeps the normal loopback path:
// the same-origin 307 is followed, the method and body are preserved and the
// instance header is still sent.
func TestRedirectPolicyFollowsSameLoopbackOrigin(t *testing.T) {
	var replayed atomic.Int32
	var instanceSeen atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("/sessions/inputs", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/sessions/inputs-moved", http.StatusTemporaryRedirect)
	})
	mux.HandleFunc("/sessions/inputs-moved", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if len(body) > 0 {
			replayed.Add(1)
		}
		if r.Header.Get(agentInstanceHeader) == testAgentInstance {
			instanceSeen.Store(true)
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = io.WriteString(w, `{"outcome":"accepted","receipt":`+testReceiptJSON+`}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	c, err := NewHostClient(srv.URL)
	if err != nil {
		t.Fatalf("NewHostClient: %v", err)
	}
	c.PinAgentInstance(testAgentInstance)
	result, err := c.AdmitNew(t.Context(), AdmitNewRequest{
		OperationID:  "op-1",
		PremiseBasis: "basis-7",
		ContentText:  "hello",
	})
	if err != nil {
		t.Fatalf("AdmitNew: %v", err)
	}
	if result.Kind != AdmitAccepted {
		t.Fatalf("result = %+v, want the same-origin redirect to be followed", result)
	}
	if replayed.Load() != 1 {
		t.Fatalf("the redirected admission did not carry its body once: %d", replayed.Load())
	}
	if !instanceSeen.Load() {
		t.Fatalf("the redirected same-origin admission lost the instance header")
	}
}
