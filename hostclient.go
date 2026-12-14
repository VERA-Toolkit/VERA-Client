// SPDX-License-Identifier: Apache-2.0

package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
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

	// HostRouteFirstInput is the Agent route a first input uses to form a
	// session. It is exported so a conformance driver and the request builder
	// share one value instead of hard-coding the path in two places.
	HostRouteFirstInput = "/sessions/inputs"

	// agentInstanceHeader carries the instance id fixed at the startup
	// handshake. The Agent rejects a request without it or with another id.
	agentInstanceHeader = "X-VERA-Agent-Instance"
)

// hostLoopbackHost is the only host this client talks to. The Agent development
// host is loopback-only and development-only.
const hostLoopbackHost = "127.0.0.1"

const (
	// hostRequestTimeout bounds one HTTP exchange. It is a single attempt bound,
	// not a retry budget: a timeout ends the attempt and leaves the outcome
	// unknown.
	hostRequestTimeout = 30 * time.Second

	// healthRequestTimeout bounds the startup handshake and one health probe.
	// A slow Agent must not make the local page wait like a business request.
	healthRequestTimeout = 3 * time.Second

	// maxHostRedirects bounds one redirect chain. It mirrors the standard
	// library's default limit, but only within the fixed loopback origin: a hop
	// that would leave it is never followed at all.
	maxHostRedirects = 10
)

// maxResponseBytes bounds one response body read. It is the shared review
// response bound: the by-candidate review answer returns the full record (a
// 1 MiB candidate manifest plus 256 KiB of evidence content plus the envelope),
// so the review seam needs more than the ordinary 1 MiB API answer. Every other
// route stays far below it, except the M3 candidate read below.
const maxResponseBytes = MaxReviewResponseBytes

// maxCandidateResponseBytes bounds the M3 candidate read instead of the shared
// bound. The Agent caps one candidate diff at 4 MiB, and the same answer also
// carries the manifest, the file list and the key, so a valid candidate can
// exceed the shared review bound. Twice that cap leaves the envelope room; a
// larger answer still reads as a fail-closed indeterminate with detail
// answer_too_large, never as a silently truncated diff.
const maxCandidateResponseBytes = 8 << 20

// ErrAgentInstanceUnpinned means no Agent instance id has been fixed yet, so no
// business request may be sent. The local host turns it into a fail-closed
// 502 and never retries the request.
var ErrAgentInstanceUnpinned = errors.New("client sender: no Agent instance id has been fixed")

// ErrAgentUnreachable is the category returned for a transport failure. The
// original network error is logged, not returned or stored: an association's
// last_error keeps only this category.
var ErrAgentUnreachable = errors.New("client sender: agent unreachable")

// ErrAgentResponseUnreadable is the category returned when the exchange
// happened but the answer could not be read. The original error is logged, not
// stored.
var ErrAgentResponseUnreadable = errors.New("client sender: agent response unreadable")

// Refusal is the Agent's closed refusal body. Code is one of invalid,
// unsupported, denied, conflict or unavailable; Reason is the more specific
// label from the same contract.
type Refusal struct {
	Code   string `json:"code"`
	Reason string `json:"reason,omitempty"`
}

// Label renders the refusal as "<code>/<reason>", or just the code.
func (r *Refusal) Label() string {
	if r == nil {
		return ""
	}
	if r.Reason == "" {
		return r.Code
	}
	return r.Code + "/" + r.Reason
}

// AgentInstanceMismatch reports whether the Agent refused a request because the
// instance id did not match the one it is running. The local host maps that to
// 502 refused/unavailable with reason agent_instance_changed.
func AgentInstanceMismatch(r *Refusal) bool {
	return r != nil && r.Code == "denied" && r.Reason == "instance_mismatch"
}

// GapInfo is the Agent's gap branch. ObservedAt and Source are present on a
// lookup gap and absent on a single-session gap.
type GapInfo struct {
	Reason     string `json:"reason"`
	Scope      string `json:"scope"`
	ObservedAt string `json:"observed_at,omitempty"`
	Source     string `json:"source,omitempty"`
}

// AgentHealth is one GET /health answer of the Agent development host.
type AgentHealth struct {
	Status          string `json:"status"`
	InstanceID      string `json:"instance_id"`
	SchemaVersion   int    `json:"schema_version"`
	ContractVersion string `json:"contract_version"`
	ModelCalls      int64  `json:"model_calls"`
	ToolCalls       int64  `json:"tool_calls"`
}

// Health calls the Agent once. It is the startup handshake and the live probe
// behind the local /api/health. It carries no instance header and never changes
// the fixed instance id itself.
func (c *HostClient) Health(ctx context.Context) (AgentHealth, error) {
	status, raw, err := c.do(ctx, http.MethodGet, c.endpoint("/health", nil), nil, false)
	if err != nil {
		return AgentHealth{}, err
	}
	if status != http.StatusOK {
		return AgentHealth{}, fmt.Errorf("client sender: GET /health: status %d", status)
	}
	var h AgentHealth
	if err := json.Unmarshal(raw, &h); err != nil {
		return AgentHealth{}, fmt.Errorf("client sender: decode /health: %w", err)
	}
	if h.InstanceID == "" {
		return AgentHealth{}, errors.New("client sender: /health did not name an instance id")
	}
	return h, nil
}

// PinAgentInstance fixes the instance id the startup handshake returned. Every
// later business request carries it. Re-pinning is possible only through this
// method, which the local host calls from the startup handshake or a health
// probe that found no id yet; a business request never changes it.
func (c *HostClient) PinAgentInstance(id string) {
	c.mu.Lock()
	c.instanceID = id
	c.mu.Unlock()
}

// AgentInstance returns the fixed instance id, or the empty string before the
// handshake succeeded.
func (c *HostClient) AgentInstance() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.instanceID
}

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

// AdmitNewRequest is the first input of a new session. It names no session: the
// Agent forms the session and admits this input in the same commit, and the
// receipt names the new session id.
type AdmitNewRequest struct {
	OperationID  string
	PremiseBasis string
	ContentText  string
}

// AdmitResult is the classified outcome of one admission attempt. Exactly one
// branch is used: Receipt for AdmitAccepted, Refusal for AdmitRefused, and
// Stage or Detail otherwise. SessionID is read from an accepted receipt's
// session fact; it is the Agent session the input belongs to.
type AdmitResult struct {
	Kind         AdmitKind
	Receipt      json.RawMessage
	SessionID    string
	Replayed     bool
	Refusal      *Refusal
	UnknownStage string
	Detail       string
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
// used: Finding (and Receipt) for LookupFound, Gap for LookupGap, Refusal for
// LookupRefused, and Stage or Detail otherwise.
type LookupResult struct {
	Kind         LookupKind
	Receipt      json.RawMessage
	Finding      json.RawMessage
	Gap          *GapInfo
	Refusal      *Refusal
	UnknownStage string
	Detail       string
}

// HostClient is the thin HTTP client for the development host. It speaks the
// host's five-route set, POST /sessions, GET /sessions, GET /sessions/{id},
// POST /sessions/{id}/inputs and GET /lookup, plus GET /health for the
// handshake. It adds no connection pool, no retry framework and no credentials.
//
// It uses the standard library's default transport and adds no retry loop of
// its own. Both of its HTTP clients install the same redirect policy: a 3xx is
// followed only within the fixed loopback origin (same scheme, host and port),
// and a redirect that would leave it is not followed at all, so the request
// body and every header — including X-VERA-Agent-Instance — stay on the
// configured origin. A refused redirect is handed back as the ordinary 3xx
// answer and classified like any other answer. One call therefore issues at
// most one request per followed loopback hop; a GET lookup may be retried by
// the transport only when a reused idle connection breaks, which cannot
// duplicate a write.
type HostClient struct {
	base *url.URL
	http *http.Client

	// streamHTTP serves the long-lived run event stream. It has no total
	// request timeout: the stream lasts as long as the run does, and the
	// caller's context is the only cancellation.
	streamHTTP *http.Client

	mu         sync.RWMutex
	instanceID string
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
	c := &HostClient{base: u}
	// The redirect policy closes over c so it can compare every hop with the
	// base URL it was constructed for; neither client is ever used before this
	// point.
	c.http = &http.Client{Timeout: hostRequestTimeout, CheckRedirect: c.redirectAllowed}
	c.streamHTTP = &http.Client{CheckRedirect: c.redirectAllowed}
	return c, nil
}

// redirectAllowed is the CheckRedirect policy shared by both HTTP clients. A
// redirect is followed only when it stays on the exact fixed loopback origin:
// the same scheme, loopback host and port the client was constructed for. A
// redirect anywhere else is not followed — leaving the request, its body and
// its headers, including the instance header, on the configured host — and the
// 3xx answer is classified by the caller like any other answer. The hop count
// stays bounded even inside one origin.
func (c *HostClient) redirectAllowed(req *http.Request, via []*http.Request) error {
	if len(via) >= maxHostRedirects {
		return fmt.Errorf("client sender: stopped after %d redirects", maxHostRedirects)
	}
	if !sameLoopbackOrigin(c.base, req.URL) {
		return http.ErrUseLastResponse
	}
	return nil
}

// sameLoopbackOrigin reports whether target is the same scheme, loopback host
// and port as the validated base. A redirect that changes any of the three would
// send the request, its body or its headers to a different origin, so it is
// never followed.
func sameLoopbackOrigin(base, target *url.URL) bool {
	if base == nil || target == nil || target.User != nil {
		return false
	}
	return target.Scheme == base.Scheme &&
		target.Hostname() == base.Hostname() &&
		target.Port() == base.Port()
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
	status, raw, err := c.do(ctx, http.MethodPost, u, body, true)
	if err != nil {
		return AdmitResult{}, err
	}
	result := classifyAdmit(status, raw)
	if result.Kind == AdmitAccepted && !receiptMatches(result.Receipt, hostKindSessionInput, req.OperationID) {
		// A receipt for another identity never turns this request into an
		// acceptance; it stays an honest unknown.
		return AdmitResult{Kind: AdmitIndeterminate, UnknownStage: "commit", Detail: "receipt_identity_mismatch"}, nil
	}
	if result.Kind == AdmitAccepted {
		result.SessionID = sessionIDFromReceipt(result.Receipt)
	}
	return result, nil
}

// AdmitNew posts the first input of a new session. The request names no session
// and carries target.mode=new; the Agent forms the session and admits the input
// in one commit. The returned receipt names the new session, so a caller can
// bind its local draft to it. The classification and identity check are the same
// as Admit's.
func (c *HostClient) AdmitNew(ctx context.Context, req AdmitNewRequest) (AdmitResult, error) {
	if err := validateLabel("operation id", req.OperationID); err != nil {
		return AdmitResult{}, err
	}
	body, err := json.Marshal(admitFirstInputBody{
		ContractVersion: hostContractVersion,
		OperationID:     req.OperationID,
		Target:          inputTarget{Mode: "new"},
		PremiseBasis:    req.PremiseBasis,
		ContentText:     req.ContentText,
	})
	if err != nil {
		return AdmitResult{}, fmt.Errorf("client sender: encode first input: %w", err)
	}
	status, raw, err := c.do(ctx, http.MethodPost, c.endpoint(HostRouteFirstInput, nil), body, true)
	if err != nil {
		return AdmitResult{}, err
	}
	result := classifyAdmit(status, raw)
	if result.Kind == AdmitAccepted && !receiptMatches(result.Receipt, hostKindSessionInput, req.OperationID) {
		return AdmitResult{Kind: AdmitIndeterminate, UnknownStage: "commit", Detail: "receipt_identity_mismatch"}, nil
	}
	if result.Kind == AdmitAccepted {
		result.SessionID = sessionIDFromReceipt(result.Receipt)
		if result.SessionID == "" {
			// A first input that names no session cannot be bound; it stays an
			// honest unknown instead of a silent half-acceptance.
			return AdmitResult{Kind: AdmitIndeterminate, UnknownStage: "commit", Detail: "receipt_without_session"}, nil
		}
	}
	return result, nil
}

// Lookup asks the host what happened to one operation identity. The identity is
// the same one the admission used; the lookup never needs the original body.
func (c *HostClient) Lookup(ctx context.Context, operationID string) (LookupResult, error) {
	u := c.endpoint("/lookup", url.Values{
		"version": {hostContractVersion},
		"kind":    {hostKindSessionInput},
		"id":      {operationID},
	})
	status, raw, err := c.do(ctx, http.MethodGet, u, nil, true)
	if err != nil {
		return LookupResult{}, err
	}
	result := classifyLookup(status, raw)
	if result.Kind == LookupFound && !receiptMatches(result.Receipt, hostKindSessionInput, operationID) {
		return LookupResult{Kind: LookupIndeterminate, Detail: "receipt_identity_mismatch"}, nil
	}
	return result, nil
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

// do performs exactly one exchange and reads a bounded body. A business request
// carries the fixed instance id; without one it is not sent at all. A redirect
// off the fixed loopback origin is refused before it is sent, so a 3xx answer
// here can never have carried this request to another host. Its read is
// unchanged from before: it returns at most the route's bound and drops the
// truncation fact. Only the M3 candidate read, which must classify a cut answer
// distinctly, calls doBounded directly.
func (c *HostClient) do(ctx context.Context, method string, u *url.URL, body []byte, withInstance bool) (int, []byte, error) {
	resp, err := c.exchange(ctx, method, u, body, withInstance)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, responseReadLimit(u.Path)))
	if err != nil {
		log.Printf("client sender: read %s %s response failed: %v", method, u.Path, err)
		return resp.StatusCode, nil, ErrAgentResponseUnreadable
	}
	return resp.StatusCode, raw, nil
}

// responseReadLimit selects the response bound for one path. The M3 candidate
// route gets its own larger bound; every other route keeps the shared review
// bound unchanged.
func responseReadLimit(path string) int64 {
	if strings.HasSuffix(path, "/candidate") {
		return maxCandidateResponseBytes
	}
	return maxResponseBytes
}

// readBounded reads at most limit bytes and reports whether the body had more.
// Reading one extra byte makes the truncation fact observable: a body of exactly
// limit bytes is complete, while any byte beyond limit means the bound cut the
// answer. The returned bytes are capped at limit, as before.
func readBounded(r io.Reader, limit int64) ([]byte, bool, error) {
	raw, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, false, err
	}
	if int64(len(raw)) > limit {
		return raw[:limit], true, nil
	}
	return raw, false, nil
}

// doBounded performs exactly one exchange and reads a bounded body, reporting
// whether the peer sent bytes beyond limit. The bound is explicit so the caller
// that needs the truncation fact cannot lose it to a path-based choice. raw is
// capped at limit bytes and truncated is true only when the body exceeded it.
func (c *HostClient) doBounded(ctx context.Context, method string, u *url.URL, body []byte, withInstance bool, limit int64) (int, []byte, bool, error) {
	resp, err := c.exchange(ctx, method, u, body, withInstance)
	if err != nil {
		return 0, nil, false, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, truncated, err := readBounded(resp.Body, limit)
	if err != nil {
		log.Printf("client sender: read %s %s response failed: %v", method, u.Path, err)
		return resp.StatusCode, nil, false, ErrAgentResponseUnreadable
	}
	return resp.StatusCode, raw, truncated, nil
}

// exchange sends one request and returns the received response. A business
// request carries the fixed instance id; without one it is not sent at all.
// Transport failures are logged and reduced to their category. The caller owns
// closing resp.Body.
func (c *HostClient) exchange(ctx context.Context, method string, u *url.URL, body []byte, withInstance bool) (*http.Response, error) {
	var instance string
	if withInstance {
		instance = c.AgentInstance()
		if instance == "" {
			return nil, ErrAgentInstanceUnpinned
		}
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), reader)
	if err != nil {
		log.Printf("client sender: build %s %s failed: %v", method, u.Path, err)
		return nil, errors.New("client sender: request build failed")
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if withInstance {
		req.Header.Set(agentInstanceHeader, instance)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		// The original error can carry the loopback URL and the network error,
		// but it is diagnostic text: it goes to the log only, never into a stored
		// association or a response.
		log.Printf("client sender: %s %s transport failure: %v", method, u.Path, err)
		return nil, ErrAgentUnreachable
	}
	return resp, nil
}

// statusClientClosedRequest is the non-standard 499 some servers use when the
// client (or an intermediary) closed the connection before the answer was
// written. It is never proof that the input was not admitted.
const statusClientClosedRequest = 499

// wireEnvelope covers the discriminator and every branch field of one Agent
// answer. Exactly one branch is read per outcome.
type wireEnvelope struct {
	Outcome    string          `json:"outcome"`
	Receipt    json.RawMessage `json:"receipt"`
	Refusal    *Refusal        `json:"refusal"`
	Unknown    *wireUnknown    `json:"unknown"`
	Stage      string          `json:"stage"`
	Finding    json.RawMessage `json:"finding"`
	Gap        *GapInfo        `json:"gap"`
	Session    *SessionInfo    `json:"session"`
	Sessions   []SessionInfo   `json:"sessions"`
	HasMore    bool            `json:"has_more"`
	NextCursor string          `json:"next_cursor"`
}

// wireUnknown is the technical-failure branch shared by the L1 routes.
type wireUnknown struct {
	Stage string `json:"stage"`
}

// wireFinding is the found branch of GET /lookup. The raw finding is passed
// through by the local host; this view only extracts what the client stores.
type wireFinding struct {
	Receipt    json.RawMessage `json:"receipt"`
	Session    *SessionInfo    `json:"session,omitempty"`
	ObservedAt string          `json:"observed_at,omitempty"`
	Coverage   []string        `json:"coverage,omitempty"`
	Source     string          `json:"source,omitempty"`
}

// statusCode labels a 4xx answer by its status class when the body does not
// name a code. The status class is what makes it a refusal.
func statusCode(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "invalid"
	case http.StatusUnauthorized, http.StatusForbidden:
		return "denied"
	case http.StatusConflict:
		return "conflict"
	case http.StatusUnprocessableEntity:
		return "unsupported"
	case http.StatusTooManyRequests:
		return "capacity_denied"
	default:
		return fmt.Sprintf("status_%d", status)
	}
}

// statusCategory is the only description of a non-domain technical answer that
// may be stored or returned: the status class, never the upstream body.
func statusCategory(status int) string {
	return fmt.Sprintf("status_%d", status)
}

// receiptIdentity is the identity block of a contract receipt. Only the
// operation id and kind are used to bind a receipt to the request that
// produced it; scope and version remain the Agent's to state.
type receiptIdentity struct {
	Operation struct {
		Version string `json:"version"`
		Scope   string `json:"scope"`
		Kind    string `json:"kind"`
		ID      string `json:"id"`
	} `json:"operation"`
}

// receiptMatches reports whether a receipt names the expected operation kind and
// id. A receipt for another identity is not accepted as this request's fact.
func receiptMatches(raw json.RawMessage, kind, id string) bool {
	var rec receiptIdentity
	if len(raw) == 0 || json.Unmarshal(raw, &rec) != nil {
		return false
	}
	return rec.Operation.Kind == kind && rec.Operation.ID == id
}

// classifyRefusal answers whether an answer is a definite refusal, and its
// closed code/reason. The decision is made by the status class, never by the
// wording of a body alone:
//
//   - a 4xx answer is a definite refusal, except 408 and 499. The peer rejected
//     the request itself and processed nothing: 400 malformed, missing or
//     invalid, 401/403 not permitted, 409 same identity with a different
//     content/target/premise, 422 unsupported. An unreadable body is still a
//     refusal.
//   - 408 Request Timeout and 499 are not proof of non-admission: the peer can
//     send them after it has received the request, so they stay unknown.
//   - a 429 is a definite capacity/resource refusal even without a body.
//   - a 5xx answer is never proof of non-admission.
func classifyRefusal(status int, env wireEnvelope) (*Refusal, bool) {
	if status < http.StatusBadRequest || status >= http.StatusInternalServerError {
		return nil, false
	}
	switch status {
	case http.StatusRequestTimeout, statusClientClosedRequest:
		return nil, false
	}
	if status == http.StatusTooManyRequests {
		ref := &Refusal{Code: "capacity_denied"}
		if env.Refusal != nil {
			if env.Refusal.Code != "" {
				ref.Code = oneLine(env.Refusal.Code)
			}
			ref.Reason = oneLine(env.Refusal.Reason)
		}
		return ref, true
	}
	if env.Outcome == "refused" && env.Refusal != nil {
		code := env.Refusal.Code
		if code == "" {
			code = statusCode(status)
		}
		return &Refusal{Code: oneLine(code), Reason: oneLine(env.Refusal.Reason)}, true
	}
	return &Refusal{Code: statusCode(status)}, true
}

// unknownStage names the technical stage an Agent answer reports. The contract
// carries it at the top level; a nested unknown.stage is still read as a
// fallback for an older L1 answer, and a bare 503 defaults to storage.
func unknownStage(status int, env wireEnvelope) string {
	if env.Stage != "" {
		return env.Stage
	}
	if env.Unknown != nil && env.Unknown.Stage != "" {
		return env.Unknown.Stage
	}
	if status == http.StatusServiceUnavailable {
		return "storage"
	}
	return "commit"
}

// classifyAdmit maps one answer to a definite acceptance, a definite refusal or
// an indeterminate outcome. Anything this client cannot prove is indeterminate,
// never a silent success and never a silent failure.
func classifyAdmit(status int, raw []byte) AdmitResult {
	var env wireEnvelope
	_ = json.Unmarshal(raw, &env) // best effort: the discriminator and status class decide
	if status >= 200 && status < 300 {
		if (env.Outcome == "accepted" || env.Outcome == "replayed") && len(env.Receipt) > 0 {
			return AdmitResult{Kind: AdmitAccepted, Receipt: env.Receipt, Replayed: env.Outcome == "replayed"}
		}
		return AdmitResult{
			Kind:         AdmitIndeterminate,
			UnknownStage: unknownStage(status, env),
			Detail:       "missing_receipt",
		}
	}
	if ref, refused := classifyRefusal(status, env); refused {
		return AdmitResult{Kind: AdmitRefused, Refusal: ref}
	}
	return AdmitResult{
		Kind:         AdmitIndeterminate,
		UnknownStage: unknownStage(status, env),
		Detail:       statusCategory(status),
	}
}

// classifyLookup maps one answer to a receipt, a gap, a refusal or an
// indeterminate result.
func classifyLookup(status int, raw []byte) LookupResult {
	var env wireEnvelope
	_ = json.Unmarshal(raw, &env)
	if status >= 200 && status < 300 {
		switch env.Outcome {
		case "found":
			var finding wireFinding
			if json.Unmarshal(env.Finding, &finding) == nil && len(finding.Receipt) > 0 {
				return LookupResult{Kind: LookupFound, Receipt: finding.Receipt, Finding: env.Finding}
			}
			return LookupResult{Kind: LookupIndeterminate, Detail: "found_without_receipt"}
		case "gap":
			if env.Gap != nil {
				return LookupResult{Kind: LookupGap, Gap: env.Gap}
			}
			return LookupResult{Kind: LookupIndeterminate, Detail: "gap_without_reason"}
		}
		return LookupResult{Kind: LookupIndeterminate, Detail: "missing_lookup_branch"}
	}
	if ref, refused := classifyRefusal(status, env); refused {
		return LookupResult{Kind: LookupRefused, Refusal: ref}
	}
	return LookupResult{
		Kind:         LookupIndeterminate,
		UnknownStage: unknownStage(status, env),
		Detail:       statusCategory(status),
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

// inputTarget is the typed target branch of an input request. Only mode new is
// sent here: an existing-session input names its session in the path.
type inputTarget struct {
	Mode string `json:"mode"`
}

// admitFirstInputBody is the whole request body of POST /sessions/inputs. It
// carries no session id: the Agent forms the session in the same commit.
type admitFirstInputBody struct {
	ContractVersion string      `json:"contract_version"`
	OperationID     string      `json:"operation_id"`
	Target          inputTarget `json:"target"`
	PremiseBasis    string      `json:"premise_basis"`
	ContentText     string      `json:"content_text"`
}

// receiptSessionView is the session fact of a contract receipt. Only the id is
// used here; the receipt itself is stored and returned verbatim.
type receiptSessionView struct {
	Session struct {
		SessionID string `json:"session_id"`
	} `json:"session"`
}

// sessionIDFromReceipt reads the session id of an accepted receipt. A missing or
// unreadable session fact returns the empty string; the caller then treats the
// answer as unknown instead of inventing one.
func sessionIDFromReceipt(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var view receiptSessionView
	if json.Unmarshal(raw, &view) != nil {
		return ""
	}
	return view.Session.SessionID
}
