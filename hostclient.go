// SPDX-License-Identifier: Apache-2.0

package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"
)

// The development host speaks one contract version and two operation kinds.
// The upstream module marks these values as Go-side placeholders rather than a
// frozen wire encoding, so this client mirrors them as local constants and does
// not treat them as a freeze of its own.
//
// Recorded consequence: a stored association does not keep the version or kind
// (it stores only the agreed fields), so an unknown association is reconciled by
// reusing these two constants. If the upstream module renames or renumbers them,
// associations left in the unknown state by an older build can no longer be
// reconciled by lookup; they would stay unknown and their gap would have to be
// explained from outside this client. Nothing in this client migrates or
// rewrites them.
const (
	hostContractVersion  = "agent-session-input-v1"
	hostKindSessionInput = "session-input"
)

// hostLoopbackHost is the only host this client talks to. The development host
// is loopback-only, unauthenticated and unisolated.
const hostLoopbackHost = "127.0.0.1"

// hostRequestTimeout bounds one HTTP exchange. It is a single attempt bound,
// not a retry budget: a timeout ends the attempt and leaves the outcome
// unknown.
const hostRequestTimeout = 30 * time.Second

// maxResponseBytes bounds one response body read.
const maxResponseBytes = 1 << 20

// AdmitKind classifies one admission attempt by what this client can prove.
type AdmitKind uint8

const (
	// AdmitAccepted means the host returned an admission receipt.
	AdmitAccepted AdmitKind = iota + 1
	// AdmitRefused means the host returned a domain refusal, so the input was
	// not admitted.
	AdmitRefused
	// AdmitIndeterminate means the answer does not prove the input was not
	// admitted: a technical failure, an unreadable body, an unexpected status
	// or a transport error.
	AdmitIndeterminate
)

// AdmitRequest is one session-input admission for an existing session. It
// carries no scope and no operation kind (the host fixes both) and no content
// reference (the client does not use that branch).
type AdmitRequest struct {
	OperationID  string
	SessionID    string
	PremiseBasis string
	ContentText  string
}

// AdmitResult is the classified outcome of one admission attempt. Exactly one
// branch is used: Receipt for AdmitAccepted, Refusal for AdmitRefused, and
// Detail otherwise.
type AdmitResult struct {
	Kind    AdmitKind
	Receipt json.RawMessage
	Refusal string
	Detail  string
}

// LookupKind classifies one identity lookup.
type LookupKind uint8

const (
	// LookupFound means the host returned the original receipt.
	LookupFound LookupKind = iota + 1
	// LookupGap means the host has no receipt for the identity, or cannot read
	// all of it. A gap never proves the input was not admitted.
	LookupGap
	// LookupRefused means the host refused the query for a domain reason.
	LookupRefused
	// LookupIndeterminate means the answer could not be classified.
	LookupIndeterminate
)

// LookupResult is the classified outcome of one lookup. Exactly one branch is
// used: Receipt for LookupFound, Gap or Refusal for their kinds, and Detail
// otherwise.
type LookupResult struct {
	Kind    LookupKind
	Receipt json.RawMessage
	Gap     string
	Refusal string
	Detail  string
}

// HostClient is the thin HTTP client for the development host. It speaks the
// two routes this step needs, POST /sessions/{id}/inputs and GET /lookup, from
// the host's frozen five-route set; it adds no other route, no connection pool,
// no retry framework and no credentials.
//
// It uses the standard library's default transport and adds no retry loop of
// its own, so one call issues at most one HTTP request that this package
// controls. An admission POST carries a body and is not replayable by the
// transport; a GET lookup may be retried by the transport only when a reused
// idle connection breaks, which cannot duplicate a write.
type HostClient struct {
	base *url.URL
	http *http.Client
}

// NewHostClient validates baseURL and returns a client for it. Only a plain
// HTTP URL on 127.0.0.1 with no user information, path, query or fragment is
// accepted: the development host has no transport security and no
// authentication, and this client refuses to pretend otherwise.
func NewHostClient(baseURL string) (*HostClient, error) {
	u, err := url.Parse(baseURL)
	if err != nil {
		return nil, fmt.Errorf("client sender: parse host URL: %w", err)
	}
	if u.Scheme != "http" {
		return nil, fmt.Errorf("client sender: host URL must use http, got %q", u.Scheme)
	}
	if u.User != nil {
		return nil, fmt.Errorf("client sender: host URL must not carry credentials")
	}
	if u.Hostname() != hostLoopbackHost {
		return nil, fmt.Errorf("client sender: host must be %s, got %q", hostLoopbackHost, u.Hostname())
	}
	if port := u.Port(); port == "" {
		return nil, fmt.Errorf("client sender: host URL must name a port")
	}
	if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery {
		return nil, fmt.Errorf("client sender: host URL must not carry a path, query or fragment")
	}
	return &HostClient{
		base: u,
		http: &http.Client{Timeout: hostRequestTimeout},
	}, nil
}

// Admit posts one session input and classifies the answer. A non-nil error
// means the exchange itself failed or the session id could not name one path
// segment, so the outcome is unknown: it never proves the input was not
// admitted.
func (c *HostClient) Admit(ctx context.Context, req AdmitRequest) (AdmitResult, error) {
	if err := validatePathSegment("session id", req.SessionID); err != nil {
		return AdmitResult{}, err
	}
	body, err := json.Marshal(admitInputBody{
		ContractVersion: hostContractVersion,
		OperationID:     req.OperationID,
		PremiseBasis:    req.PremiseBasis,
		ContentText:     req.ContentText,
	})
	if err != nil {
		return AdmitResult{}, fmt.Errorf("client sender: encode admission: %w", err)
	}
	u := c.endpoint("/sessions/"+req.SessionID+"/inputs", nil)
	status, raw, err := c.do(ctx, http.MethodPost, u, body)
	if err != nil {
		return AdmitResult{}, err
	}
	return classifyAdmit(status, raw), nil
}

// Lookup asks the host what happened to one operation identity. The identity is
// the same one the admission used; the lookup never needs the original body.
func (c *HostClient) Lookup(ctx context.Context, operationID string) (LookupResult, error) {
	u := c.endpoint("/lookup", url.Values{
		"version": {hostContractVersion},
		"kind":    {hostKindSessionInput},
		"id":      {operationID},
	})
	status, raw, err := c.do(ctx, http.MethodGet, u, nil)
	if err != nil {
		return LookupResult{}, err
	}
	return classifyLookup(status, raw), nil
}

// validatePathSegment rejects a value that could change the request target
// instead of naming exactly one path segment.
func validatePathSegment(name, value string) error {
	if value == "" {
		return fmt.Errorf("client sender: %s is empty", name)
	}
	if value == "." || value == ".." || strings.ContainsAny(value, "/\\") || strings.IndexFunc(value, unicode.IsControl) >= 0 {
		return fmt.Errorf("client sender: %s %q is not a single path segment", name, value)
	}
	return nil
}

// endpoint resolves a route against the validated base. The path is passed raw
// and escaped when the URL is rendered; query values are escaped by url.Values.
func (c *HostClient) endpoint(route string, query url.Values) *url.URL {
	target := &url.URL{Path: route}
	if query != nil {
		target.RawQuery = query.Encode()
	}
	return c.base.ResolveReference(target)
}

// do performs exactly one exchange and reads a bounded body.
func (c *HostClient) do(ctx context.Context, method string, u *url.URL, body []byte) (int, []byte, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), reader)
	if err != nil {
		return 0, nil, fmt.Errorf("client sender: build %s %s: %w", method, u.Path, err)
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("client sender: %s %s: %w", method, u.Path, err)
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return resp.StatusCode, nil, fmt.Errorf("client sender: read %s %s response: %w", method, u.Path, err)
	}
	return resp.StatusCode, raw, nil
}

// definiteRefusals is the closed set of names that prove the host decided not
// to admit the input, so no receipt can exist for this identity and a lookup is
// not owed.
//
// The names come from two closed tables, and a body may name one in either its
// `error` or its `reason` field:
//
//   - the development host's refusal reasons (sessioninput.RefusalReason):
//     invalid, unsupported, denied, conflict;
//   - the managed-call wire's closed error table, kept with the same meaning:
//     invalid_envelope, unauthenticated, forbidden, binding_conflict,
//     position_conflict, generation_closed, unsupported_contract,
//     unsupported_protocol, capacity, capacity_denied, resource,
//     resource_denied.
//
// Deliberately absent: unavailable, recording_unavailable,
// verification_unavailable, operation_timeout, storage_unavailable and
// indeterminate. Those say the dependency or the outcome is unclear, so the
// input may have been admitted and must be reconciled by identity instead of
// being called failed. Treating one of them as a refusal would discard a
// receipt that may exist.
var definiteRefusals = map[string]bool{
	"invalid":              true,
	"unsupported":          true,
	"denied":               true,
	"conflict":             true,
	"invalid_envelope":     true,
	"unauthenticated":      true,
	"forbidden":            true,
	"binding_conflict":     true,
	"position_conflict":    true,
	"generation_closed":    true,
	"unsupported_contract": true,
	"unsupported_protocol": true,
	"capacity":             true,
	"capacity_denied":      true,
	"resource":             true,
	"resource_denied":      true,
}

// definiteRefusal reports whether a body names one of those refusals.
func definiteRefusal(failure errorBody) bool {
	return definiteRefusals[failure.Reason] || definiteRefusals[failure.Error]
}

// refusalName decides whether an answer is a definite refusal, and under which
// rule:
//
//   - 429 is reserved for capacity_denied and resource_denied, so the status
//     alone is a definite refusal even when the body is unreadable. A denial
//     that is terminal must not leave the association in unknown forever.
//   - any 5xx is never proof of non-admission: 503/504 mean the recording,
//     verification or operation is unavailable or timed out, and a status code
//     is not evidence that the input was not admitted.
//   - a 4xx that names a closed refusal in its body is a definite refusal.
//   - a 2xx is handled by the caller, and anything else is indeterminate.
func refusalName(status int, failure errorBody) string {
	if status == http.StatusTooManyRequests {
		return oneLine(refusalLabel(status, failure))
	}
	if status >= http.StatusInternalServerError || status < http.StatusBadRequest {
		return ""
	}
	if !definiteRefusal(failure) {
		return ""
	}
	return oneLine(refusalLabel(status, failure))
}

// refusalLabel renders "<code>/<reason>" from the fields the body actually sets,
// always as one bounded line. A 429 without a usable body is labelled by the
// status it is reserved for.
func refusalLabel(status int, failure errorBody) string {
	code, reason := oneLine(failure.Error), oneLine(failure.Reason)
	if code == "" && status == http.StatusTooManyRequests {
		code = "capacity_denied"
	}
	switch {
	case code != "" && reason != "":
		return code + "/" + reason
	case code != "":
		return code
	case reason != "":
		return reason
	default:
		return fmt.Sprintf("status %d", status)
	}
}

// classifyAdmit maps one answer to a definite acceptance, a definite domain
// refusal, or an indeterminate outcome. Anything this client cannot prove is
// indeterminate, never a silent success or a silent failure.
func classifyAdmit(status int, raw []byte) AdmitResult {
	if status >= 200 && status < 300 {
		var ok admitInputResponse
		if json.Unmarshal(raw, &ok) == nil && ok.Accepted && len(ok.Receipt) > 0 {
			return AdmitResult{Kind: AdmitAccepted, Receipt: ok.Receipt}
		}
		return AdmitResult{
			Kind:   AdmitIndeterminate,
			Detail: fmt.Sprintf("status %d without an acceptance receipt", status),
		}
	}
	var failure errorBody
	_ = json.Unmarshal(raw, &failure) // best effort: an unreadable body is not a refusal, except on 429
	if name := refusalName(status, failure); name != "" {
		return AdmitResult{Kind: AdmitRefused, Refusal: name}
	}
	return AdmitResult{
		Kind:   AdmitIndeterminate,
		Detail: fmt.Sprintf("status %d: %s", status, oneLine(string(raw))),
	}
}

// classifyLookup maps one answer to a receipt, a gap, a refusal or an
// indeterminate result.
func classifyLookup(status int, raw []byte) LookupResult {
	var resp lookupResponse
	if json.Unmarshal(raw, &resp) == nil {
		if resp.Found {
			if len(resp.Receipt) > 0 {
				return LookupResult{Kind: LookupFound, Receipt: resp.Receipt}
			}
			return LookupResult{Kind: LookupIndeterminate, Detail: "found without an admission receipt"}
		}
		if resp.Gap != nil {
			return LookupResult{Kind: LookupGap, Gap: oneLine(resp.Gap.Reason + "/" + resp.Gap.Scope)}
		}
	}
	failure := errorBody{Error: resp.Error, Reason: resp.Reason}
	if name := refusalName(status, failure); name != "" {
		return LookupResult{Kind: LookupRefused, Refusal: name}
	}
	return LookupResult{
		Kind:   LookupIndeterminate,
		Detail: fmt.Sprintf("status %d: %s", status, oneLine(string(raw))),
	}
}

// admitInputBody is the whole request body of POST /sessions/{id}/inputs. The
// host fixes scope and kind and rejects content references, so this client
// sends none of them.
type admitInputBody struct {
	ContractVersion string `json:"contract_version"`
	OperationID     string `json:"operation_id"`
	PremiseBasis    string `json:"premise_basis"`
	ContentText     string `json:"content_text"`
}

// admitInputResponse is the accepted branch of the admission answer. Receipt is
// kept verbatim instead of being restated as a client-side struct.
type admitInputResponse struct {
	Accepted bool            `json:"accepted"`
	Receipt  json.RawMessage `json:"receipt"`
}

// lookupResponse covers the found, gap and refusal branches of GET /lookup.
type lookupResponse struct {
	Found   bool            `json:"found"`
	Receipt json.RawMessage `json:"receipt"`
	Gap     *gapBody        `json:"gap"`
	Error   string          `json:"error"`
	Reason  string          `json:"reason"`
}

// gapBody is the host's gap reason and the part of the receipt it affects.
type gapBody struct {
	Reason string `json:"reason"`
	Scope  string `json:"scope"`
}

// errorBody is the host's error shape. Outcome and Stage are read only to keep
// the mapping honest: a body without a domain reason stays indeterminate.
type errorBody struct {
	Error   string `json:"error"`
	Reason  string `json:"reason"`
	Outcome string `json:"outcome"`
	Stage   string `json:"stage"`
}
