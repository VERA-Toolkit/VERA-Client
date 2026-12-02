// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"errors"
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
			if c.AgentInstance() != "" {
				t.Fatalf("a fresh client already has an instance id")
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
		stage  string
	}{
		{
			name:   "accepted",
			status: http.StatusOK,
			body:   `{"outcome":"accepted","receipt":` + testReceiptJSON + `}`,
			want:   AdmitAccepted,
		},
		{
			name:   "replayed",
			status: http.StatusOK,
			body:   `{"outcome":"replayed","receipt":` + testReceiptJSON + `}`,
			want:   AdmitAccepted,
		},
		{
			name:   "invalid",
			status: http.StatusBadRequest,
			body:   `{"outcome":"refused","refusal":{"code":"invalid","reason":"invalid_content"}}`,
			want:   AdmitRefused,
		},
		{
			name:   "denied",
			status: http.StatusForbidden,
			body:   `{"outcome":"refused","refusal":{"code":"denied","reason":"access_expired"}}`,
			want:   AdmitRefused,
		},
		{
			name:   "conflict",
			status: http.StatusConflict,
			body:   `{"outcome":"refused","refusal":{"code":"conflict","reason":"content_mismatch"}}`,
			want:   AdmitRefused,
		},
		{
			name:   "unsupported",
			status: http.StatusUnprocessableEntity,
			body:   `{"outcome":"refused","refusal":{"code":"unsupported","reason":"unsupported_version"}}`,
			want:   AdmitRefused,
		},
		{
			// A 503 unknown says the dependency is unavailable, not that the
			// input was refused. A receipt may exist, so this must stay unknown.
			name:   "503 unknown is not a refusal",
			status: http.StatusServiceUnavailable,
			body:   `{"outcome":"unknown","stage":"storage"}`,
			want:   AdmitIndeterminate,
			stage:  "storage",
		},
		{
			name:   "202 commit unknown",
			status: http.StatusAccepted,
			body:   `{"outcome":"unknown","stage":"commit"}`,
			want:   AdmitIndeterminate,
			stage:  "commit",
		},
		{
			// A 4xx is final whatever its body says: the status class decides,
			// not the word.
			name:   "4xx with an unknown body",
			status: http.StatusBadRequest,
			body:   `{"outcome":"unknown","stage":"commit"}`,
			want:   AdmitRefused,
		},
		{
			name:   "429 capacity denied",
			status: http.StatusTooManyRequests,
			body:   `{"outcome":"refused","refusal":{"code":"unavailable","reason":"capacity"}}`,
			want:   AdmitRefused,
		},
		{
			name:   "429 without a readable body",
			status: http.StatusTooManyRequests,
			body:   ``,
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
			body:   `{"outcome":"refused","refusal":{"code":"invalid","reason":"invalid_json"}}`,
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
			name:   "5xx with a refusal body",
			status: http.StatusServiceUnavailable,
			body:   `{"outcome":"refused","refusal":{"code":"denied","reason":"instance_mismatch"}}`,
			want:   AdmitIndeterminate,
		},
		{
			name:   "accepted without a receipt",
			status: http.StatusOK,
			body:   `{"outcome":"accepted"}`,
			want:   AdmitIndeterminate,
		},
		{
			name:   "2xx without an outcome",
			status: http.StatusOK,
			body:   `{}`,
			want:   AdmitIndeterminate,
		},
		{
			name:   "unreadable body",
			status: http.StatusBadGateway,
			body:   `<html>gateway</html>`,
			want:   AdmitIndeterminate,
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
				if got.Refusal == nil || got.Refusal.Code == "" {
					t.Fatalf("refused result carries no refusal code")
				}
			default:
				if tc.stage != "" && got.UnknownStage != tc.stage {
					t.Fatalf("unknown stage = %q, want %q", got.UnknownStage, tc.stage)
				}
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
			body:   `{"outcome":"found","kind":"session-input","finding":{"receipt":` + testReceiptJSON + `,"observed_at":"2026-01-01T00:00:02Z","coverage":["record"],"source":"agent-postgres"}}`,
			want:   LookupFound,
		},
		{
			name:   "gap unknown record",
			status: http.StatusOK,
			body:   `{"outcome":"gap","kind":"session-input","gap":{"reason":"unknown","scope":"record","observed_at":"t","source":"agent-postgres"}}`,
			want:   LookupGap,
		},
		{
			name:   "gap expired",
			status: http.StatusOK,
			body:   `{"outcome":"gap","kind":"session-input","gap":{"reason":"expired","scope":"record"}}`,
			want:   LookupGap,
		},
		{
			name:   "refused",
			status: http.StatusForbidden,
			body:   `{"outcome":"refused","refusal":{"code":"denied","reason":"access_missing"}}`,
			want:   LookupRefused,
		},
		{
			name:   "408 request timeout",
			status: http.StatusRequestTimeout,
			body:   ``,
			want:   LookupIndeterminate,
		},
		{
			name:   "400 invalid",
			status: http.StatusBadRequest,
			body:   `{"outcome":"refused","refusal":{"code":"invalid","reason":"missing_field"}}`,
			want:   LookupRefused,
		},
		{
			name:   "503 unknown storage",
			status: http.StatusServiceUnavailable,
			body:   `{"outcome":"unknown","stage":"storage"}`,
			want:   LookupIndeterminate,
		},
		{
			name:   "found without a receipt",
			status: http.StatusOK,
			body:   `{"outcome":"found","kind":"session-input","finding":{}}`,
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
			if tc.want == LookupGap && (got.Gap == nil || got.Gap.Reason == "") {
				t.Fatalf("gap result carries no gap description")
			}
			if tc.want == LookupFound && (len(got.Receipt) == 0 || len(got.Finding) == 0) {
				t.Fatalf("found result carries no receipt or finding")
			}
		})
	}
}

// TestLookupRequestShape checks the lookup query replays the original identity
// and carries the fixed instance id.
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
	if got := req.header.Get(agentInstanceHeader); got != testAgentInstance {
		t.Fatalf("lookup instance header = %q, want %q", got, testAgentInstance)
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

// TestHostClientRefusesToSendWithoutInstance checks the fail-closed rule: no
// business request leaves before the handshake fixed an instance id.
func TestHostClientRefusesToSendWithoutInstance(t *testing.T) {
	host := newTestHost(t)
	client, err := NewHostClient(host.URL())
	if err != nil {
		t.Fatalf("NewHostClient: %v", err)
	}
	if _, err := client.Admit(context.Background(), AdmitRequest{
		OperationID:  "op-1",
		SessionID:    "s-1",
		PremiseBasis: "basis-7",
		ContentText:  "hello",
	}); !errors.Is(err, ErrAgentInstanceUnpinned) {
		t.Fatalf("Admit error = %v, want ErrAgentInstanceUnpinned", err)
	}
	if admits, lookups := host.counts(); admits != 0 || lookups != 0 {
		t.Fatalf("unpinned client reached the host: %d admissions and %d lookups", admits, lookups)
	}
}

// TestAgentInstanceMismatchLabel checks the exported classifier the local host
// uses to turn the Agent refusal into its own fail-closed branch.
func TestAgentInstanceMismatchLabel(t *testing.T) {
	if !AgentInstanceMismatch(&Refusal{Code: "denied", Reason: "instance_mismatch"}) {
		t.Fatalf("instance_mismatch was not recognized")
	}
	for _, other := range []*Refusal{nil, {Code: "denied", Reason: "access_expired"}, {Code: "conflict", Reason: "instance_mismatch"}} {
		if AgentInstanceMismatch(other) {
			t.Fatalf("AgentInstanceMismatch(%+v) = true", other)
		}
	}
}

// TestTechnicalDetailHasNoUpstreamText checks T6: the detail carried into a
// stored last_error is a category, never the upstream body or a local path.
func TestTechnicalDetailHasNoUpstreamText(t *testing.T) {
	body := []byte(`{"error":"boom","detail":"C:\\Users\\owner\\secret.txt","message":"provider-key"}`)
	for name, detail := range map[string]string{
		"admit":  classifyAdmit(http.StatusInternalServerError, body).Detail,
		"lookup": classifyLookup(http.StatusInternalServerError, body).Detail,
		"create": classifyCreate(http.StatusInternalServerError, body).Detail,
		"list":   classifySessionList(http.StatusInternalServerError, body).Detail,
		"read":   classifySessionRead(http.StatusInternalServerError, body).Detail,
	} {
		for _, forbidden := range []string{"C:\\", "secret.txt", "provider-key", "boom"} {
			if strings.Contains(detail, forbidden) {
				t.Fatalf("%s detail carries upstream text %q: %q", name, forbidden, detail)
			}
		}
		if detail == "" {
			t.Fatalf("%s detail is empty", name)
		}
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
