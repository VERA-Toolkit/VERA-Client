// SPDX-License-Identifier: Apache-2.0

package client

import (
	"net/http"
	"strings"
	"testing"
	"unicode/utf8"
)

// TestNewHostClientValidation checks the loopback-only, plain-HTTP,
// credential-free rule at construction time.
func TestNewHostClientValidation(t *testing.T) {
	accepted := []string{
		"http://127.0.0.1:8080",
		"http://127.0.0.1:1",
		"http://127.0.0.1:9/",
	}
	for _, raw := range accepted {
		t.Run("accept "+raw, func(t *testing.T) {
			c, err := NewHostClient(raw)
			if err != nil {
				t.Fatalf("NewHostClient(%q) = %v, want a client", raw, err)
			}
			if c.base.Hostname() != hostLoopbackHost {
				t.Fatalf("client host = %q", c.base.Hostname())
			}
			if c.http == nil || c.http.Timeout <= 0 {
				t.Fatalf("client has no bounded timeout")
			}
		})
	}

	rejected := map[string]string{
		"empty":            "",
		"no scheme":        "127.0.0.1:8080",
		"localhost name":   "http://localhost:8080",
		"wildcard address": "http://0.0.0.0:8080",
		"ipv6 loopback":    "http://[::1]:8080",
		"tls":              "https://127.0.0.1:8080",
		"credentials":      "http://user:secret@127.0.0.1:8080",
		"path":             "http://127.0.0.1:8080/api",
		"query":            "http://127.0.0.1:8080/?debug=1",
		"fragment":         "http://127.0.0.1:8080/#frag",
		"no port":          "http://127.0.0.1",
		"malformed":        "://not-a-url",
	}
	for name, raw := range rejected {
		t.Run("reject "+name, func(t *testing.T) {
			if _, err := NewHostClient(raw); err == nil {
				t.Fatalf("NewHostClient(%q) accepted an unsupported host URL", raw)
			}
		})
	}
}

// TestClassifyAdmit covers the closed mapping from an admission answer to a
// definite acceptance, a definite refusal, or an indeterminate outcome.
func TestClassifyAdmit(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   AdmitKind
	}{
		{
			name:   "accepted",
			status: http.StatusOK,
			body:   `{"accepted":true,"receipt":` + testReceiptJSON + `}`,
			want:   AdmitAccepted,
		},
		{
			name:   "invalid",
			status: http.StatusBadRequest,
			body:   `{"error":"invalid_request","reason":"invalid"}`,
			want:   AdmitRefused,
		},
		{
			name:   "denied",
			status: http.StatusForbidden,
			body:   `{"error":"denied","reason":"denied"}`,
			want:   AdmitRefused,
		},
		{
			name:   "conflict",
			status: http.StatusConflict,
			body:   `{"error":"conflict","reason":"conflict"}`,
			want:   AdmitRefused,
		},
		{
			// C7: 503 says the dependency is unavailable, not that the input
			// was refused. A receipt may exist, so this must stay unknown.
			name:   "503 unavailable is not a definite refusal",
			status: http.StatusServiceUnavailable,
			body:   `{"error":"unavailable","reason":"unavailable"}`,
			want:   AdmitIndeterminate,
		},
		{
			// A 4xx is final whatever its body says: the status class decides,
			// not the word. The same word on a 503 stays unknown (case below).
			name:   "4xx with the unavailable name",
			status: http.StatusBadRequest,
			body:   `{"error":"unavailable","reason":"unavailable"}`,
			want:   AdmitRefused,
		},
		{
			name:   "503 recording unavailable",
			status: http.StatusServiceUnavailable,
			body:   `{"error":"recording_unavailable"}`,
			want:   AdmitIndeterminate,
		},
		{
			name:   "504 operation timeout",
			status: http.StatusGatewayTimeout,
			body:   `{"error":"operation_timeout"}`,
			want:   AdmitIndeterminate,
		},
		{
			name:   "429 capacity denied",
			status: http.StatusTooManyRequests,
			body:   `{"error":"capacity_denied","reason":"capacity"}`,
			want:   AdmitRefused,
		},
		{
			name:   "429 resource denied",
			status: http.StatusTooManyRequests,
			body:   `{"error":"resource_denied","reason":"resource"}`,
			want:   AdmitRefused,
		},
		{
			// 429 is reserved for capacity/resource denial, so the status is a
			// definite refusal even when the body cannot be read: a terminal
			// denial must not leave the association in unknown forever.
			name:   "429 without a readable body",
			status: http.StatusTooManyRequests,
			body:   ``,
			want:   AdmitRefused,
		},
		{
			// The development host's 400 shape: the error code and the reason are
			// both outside any refusal vocabulary, and the status alone makes it
			// final. It must not sit in unknown forever.
			name:   "400 invalid_request missing_identity",
			status: http.StatusBadRequest,
			body:   `{"error":"invalid_request","reason":"missing_identity"}`,
			want:   AdmitRefused,
		},
		{
			name:   "400 invalid_json",
			status: http.StatusBadRequest,
			body:   `{"error":"invalid_request","reason":"invalid_json","message":"unexpected end of JSON input"}`,
			want:   AdmitRefused,
		},
		{
			name:   "400 without a readable body",
			status: http.StatusBadRequest,
			body:   ``,
			want:   AdmitRefused,
		},
		{
			// 408 can arrive after the request was received: the read timed out,
			// so it proves nothing about admission.
			name:   "408 request timeout",
			status: http.StatusRequestTimeout,
			body:   `{"error":"invalid_request","reason":"missing_identity"}`,
			want:   AdmitIndeterminate,
		},
		{
			// 499 is the non-standard "client closed request", sent when the
			// exchange ended before an answer was written.
			name:   "499 client closed request",
			status: statusClientClosedRequest,
			body:   ``,
			want:   AdmitIndeterminate,
		},
		{
			name:   "409 without a conflict reason is not blanket-refused",
			status: http.StatusConflict,
			body:   `{"error":"something_else"}`,
			want:   AdmitIndeterminate,
		},
		{
			name:   "409 binding conflict",
			status: http.StatusConflict,
			body:   `{"error":"binding_conflict","reason":"binding_conflict"}`,
			want:   AdmitRefused,
		},
		{
			name:   "wire invalid envelope",
			status: http.StatusBadRequest,
			body:   `{"error":"invalid_envelope"}`,
			want:   AdmitRefused,
		},
		{
			// A 5xx body that happens to name a refusal is still not proof that
			// the input was not admitted.
			name:   "5xx with a refusal name",
			status: http.StatusServiceUnavailable,
			body:   `{"error":"denied","reason":"denied"}`,
			want:   AdmitIndeterminate,
		},
		{
			name:   "indeterminate commit",
			status: http.StatusServiceUnavailable,
			body:   `{"error":"indeterminate","outcome":"indeterminate","stage":"commit"}`,
			want:   AdmitIndeterminate,
		},
		{
			name:   "storage unavailable without a domain reason",
			status: http.StatusServiceUnavailable,
			body:   `{"error":"storage_unavailable","message":"persistence is unavailable"}`,
			want:   AdmitIndeterminate,
		},
		{
			name:   "accepted without a receipt",
			status: http.StatusOK,
			body:   `{"accepted":true}`,
			want:   AdmitIndeterminate,
		},
		{
			name:   "not accepted",
			status: http.StatusOK,
			body:   `{"accepted":false}`,
			want:   AdmitIndeterminate,
		},
		{
			name:   "unreadable body",
			status: http.StatusBadGateway,
			body:   `<html>gateway</html>`,
			want:   AdmitIndeterminate,
		},
		{
			// No word list gates a 4xx any more: an unrecognized reason is still
			// a refusal, it only labels the recorded failure differently.
			name:   "400 with an unrecognized reason",
			status: http.StatusBadRequest,
			body:   `{"error":"invalid_request","reason":"not-a-known-reason"}`,
			want:   AdmitRefused,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyAdmit(tc.status, []byte(tc.body))
			if got.Kind != tc.want {
				t.Fatalf("classifyAdmit = %v, want %v", got.Kind, tc.want)
			}
			switch tc.want {
			case AdmitAccepted:
				if len(got.Receipt) == 0 {
					t.Fatalf("accepted result carries no receipt")
				}
			case AdmitRefused:
				if got.Refusal == "" {
					t.Fatalf("refused result carries no refusal reason")
				}
			default:
				if got.Detail == "" {
					t.Fatalf("indeterminate result carries no detail")
				}
			}
		})
	}
}

// TestClassifyLookup covers the mapping from a lookup answer to a receipt, a
// gap, a refusal or an indeterminate result.
func TestClassifyLookup(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   LookupKind
	}{
		{
			name:   "found",
			status: http.StatusOK,
			body:   `{"kind":"session-input","found":true,"receipt":` + testReceiptJSON + `}`,
			want:   LookupFound,
		},
		{
			name:   "gap unknown record",
			status: http.StatusNotFound,
			body:   `{"kind":"session-input","found":false,"gap":{"reason":"unknown","scope":"record"}}`,
			want:   LookupGap,
		},
		{
			name:   "gap unavailable content",
			status: http.StatusServiceUnavailable,
			body:   `{"kind":"session-input","found":false,"gap":{"reason":"unavailable","scope":"content"}}`,
			want:   LookupGap,
		},
		{
			name:   "refused",
			status: http.StatusForbidden,
			body:   `{"error":"denied","reason":"denied"}`,
			want:   LookupRefused,
		},
		{
			name:   "408 request timeout",
			status: http.StatusRequestTimeout,
			body:   ``,
			want:   LookupIndeterminate,
		},
		{
			name:   "400 invalid_request",
			status: http.StatusBadRequest,
			body:   `{"error":"invalid_request","reason":"missing_identity"}`,
			want:   LookupRefused,
		},
		{
			name:   "409 without a conflict reason",
			status: http.StatusConflict,
			body:   `{"error":"something_else"}`,
			want:   LookupIndeterminate,
		},
		{
			name:   "429 capacity denied",
			status: http.StatusTooManyRequests,
			body:   `{"error":"capacity_denied","reason":"capacity"}`,
			want:   LookupRefused,
		},
		{
			name:   "503 is not a refusal",
			status: http.StatusServiceUnavailable,
			body:   `{"error":"verification_unavailable"}`,
			want:   LookupIndeterminate,
		},
		{
			name:   "found without a receipt",
			status: http.StatusOK,
			body:   `{"found":true}`,
			want:   LookupIndeterminate,
		},
		{
			name:   "unreadable body",
			status: http.StatusOK,
			body:   `not json`,
			want:   LookupIndeterminate,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyLookup(tc.status, []byte(tc.body))
			if got.Kind != tc.want {
				t.Fatalf("classifyLookup = %v, want %v", got.Kind, tc.want)
			}
			if tc.want == LookupGap && got.Gap == "" {
				t.Fatalf("gap result carries no gap description")
			}
			if tc.want == LookupFound && len(got.Receipt) == 0 {
				t.Fatalf("found result carries no receipt")
			}
		})
	}
}

// TestLookupRequestShape checks the lookup query replays the original identity
// and carries nothing else: no scope, no credentials, no route beyond /lookup.
func TestLookupRequestShape(t *testing.T) {
	host := newTestHost(t)
	client := host.client(t)

	if _, err := client.Lookup(t.Context(), "op-9"); err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	req := host.lastRequest(t, "lookup")
	if req.path != "/lookup" {
		t.Fatalf("lookup path = %q, want /lookup", req.path)
	}
	want := map[string]string{
		"version": hostContractVersion,
		"kind":    hostKindSessionInput,
		"id":      "op-9",
	}
	if len(req.query) != len(want) {
		t.Fatalf("lookup query has %d parameters, want %d: %v", len(req.query), len(want), req.query)
	}
	for key, value := range want {
		if got := req.query.Get(key); got != value {
			t.Fatalf("lookup query %q = %q, want %q", key, got, value)
		}
	}
	if auth := req.header.Get("Authorization"); auth != "" {
		t.Fatalf("lookup carried credentials %q, want none", auth)
	}
}

// TestAdmitRefusesPathEscape checks that a session id cannot retarget the
// request to another route.
func TestAdmitRefusesPathEscape(t *testing.T) {
	host := newTestHost(t)
	client := host.client(t)

	if _, err := client.Admit(t.Context(), AdmitRequest{
		OperationID:  "op-1",
		SessionID:    "../../lookup",
		PremiseBasis: "basis-7",
		ContentText:  "hello",
	}); err == nil {
		t.Fatalf("Admit accepted a session id that is not one path segment")
	}
	if admits, lookups := host.counts(); admits != 0 || lookups != 0 {
		t.Fatalf("path escape reached the host: %d admissions and %d lookups", admits, lookups)
	}
}

// TestOneLineIsBounded checks that a host answer cannot grow a stored
// last_error without bound, cannot inject line breaks, and is never cut in the
// middle of a UTF-8 sequence.
func TestOneLineIsBounded(t *testing.T) {
	got := oneLine(strings.Repeat("x", 4096))
	if len(got) > maxLastErrorLength+3 {
		t.Fatalf("oneLine kept %d bytes, want at most %d plus an ellipsis", len(got), maxLastErrorLength)
	}
	if !strings.HasSuffix(got, "...") {
		t.Fatalf("oneLine did not mark the truncation: %q", got)
	}
	if got := oneLine("a\nb\rc\td"); got != "a b c d" {
		t.Fatalf("oneLine did not flatten control whitespace: %q", got)
	}
	if got := oneLine("  padded  "); got != "padded" {
		t.Fatalf("oneLine did not trim: %q", got)
	}
	multibyte := oneLine(strings.Repeat("\u00e9", maxLastErrorLength))
	if !utf8.ValidString(multibyte) {
		t.Fatalf("oneLine produced invalid UTF-8: %q", multibyte)
	}
	if len(multibyte) > maxLastErrorLength+3 {
		t.Fatalf("oneLine kept %d bytes of multi-byte text", len(multibyte))
	}
}
