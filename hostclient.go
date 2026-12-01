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

// statusClientClosedRequest is the non-standard 499 some servers use when the
// client (or an intermediary) closed the connection before the answer was
// written. It is never proof that the input was not admitted.
const statusClientClosedRequest = 499

// conflictReasons is the closed set that makes a 409 a refusal of this
// attempt. A 409 is not blanket-refused: it can also mean that an admission
// record already exists for this identity, and that record is what a
// reconciliation should return rather than something to overwrite with a
// failure.
var conflictReasons = map[string]bool{
	"conflict":          true, // development host refusal reason
	"binding_conflict":  true, // managed-call wire code
	"position_conflict": true, // managed-call wire code
}

// refusalFor answers whether an answer is a definite refusal, and how to label
// it. The decision is made by the status class, never by the wording of a body
// alone:
//
//   - a 4xx answer is a definite refusal, except 408 and 499. The peer rejected
//     the request itself and processed nothing: 400 malformed, missing or
//     invalid (for example `invalid_request` + `missing_identity`), 401/403 not
//     permitted, 422 unsupported. A body word cannot make such a 4xx any less
//     final, and an unreadable body is still a refusal, so a rejected request is
//     recorded as failed instead of waiting for a receipt that cannot exist.
//   - 408 Request Timeout and the non-standard 499 are the two 4xx answers that
//     are not proof of non-admission: the peer can send them after it has
//     received the request (the read timed out, or the client or an intermediary
//     closed the exchange before the answer was written). The input may already
//     have been admitted, so they stay unknown and are reconciled by identity.
//   - a 409 conflict is the other 4xx that needs its closed reason: when the
//     body names one, this attempt was not admitted and it is a refusal;
//     otherwise an admission record may already exist for the identity and must
//     be reconciled.
//   - a 429 is always a definite refusal: the status is reserved for
//     capacity_denied and resource_denied, so it is final even without a body.
//   - a 5xx answer is never proof of non-admission: 503 recording or
//     verification unavailable, 504 operation timeout and an indeterminate
//     commit all leave the input possibly admitted, so it stays unknown and is
//     reconciled by identity.
//   - a 2xx is handled by the caller, and anything else is indeterminate.
//
// A word such as "unavailable" therefore never decides on its own: the same
// word can describe a missing dependency in a 5xx answer, which must stay
// reconcilable.
func refusalFor(status int, failure errorBody) (string, bool) {
	if status < http.StatusBadRequest || status >= http.StatusInternalServerError {
		return "", false
	}
	switch status {
	case http.StatusRequestTimeout, statusClientClosedRequest:
		// The answer arrived after the exchange stopped being conclusive, so it
		// says nothing about whether the input was admitted.
		return "", false
	case http.StatusConflict:
		if !conflictReasons[failure.Reason] && !conflictReasons[failure.Error] {
			return "", false
		}
	case http.StatusTooManyRequests:
		// Reserved for capacity/resource denial: refuse even without a body.
	}
	return oneLine(refusalLabel(status, failure)), true
}

// refusalLabel renders "<code>/<reason>" from the fields the body actually sets,
// always as one bounded line. It only labels a refusal; the status class decides
// that it is one. A 429 without a usable body is labelled by the closed meaning
// its status carries.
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

// classifyAdmit maps one answer to a definite acceptance, a definite refusal or
// an indeterminate outcome, by the status rule documented on refusalFor.
// Anything this client cannot prove is indeterminate, never a silent success and
// never a silent failure.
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
	_ = json.Unmarshal(raw, &failure) // best effort: the body labels a refusal, the status decides it
	if label, refused := refusalFor(status, failure); refused {
		return AdmitResult{Kind: AdmitRefused, Refusal: label}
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
	if label, refused := refusalFor(status, failure); refused {
		return LookupResult{Kind: LookupRefused, Refusal: label}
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
