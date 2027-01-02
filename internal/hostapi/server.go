// SPDX-License-Identifier: Apache-2.0

// Package hostapi is the local, development-only web host of VERA-Client. It
// serves one page and a small same-origin JSON API on loopback, forwards
// session creation/list/get, the session-title rename, input admission, the
// read-only input-content list and identity lookup to the Agent development
// host, forwards the M1
// turn/run/event-stream/Stop/history seam and the M3 human-review decision seam
// (five-class accept gate, by-candidate and by-task reads), and keeps the
// operation identities in the existing client store.
//
// It adds no authentication, authorization lifecycle, isolation or TLS, and it
// is not a security boundary. What it does check is the minimum wiring of the
// contract: only a loopback listener is accepted, every request must carry the
// actual loopback Host, every mutation must be same-origin, and every forwarded
// request carries the Agent instance id fixed at startup. The page and every
// response say local-development, loopback-only and same-origin-checked; that
// label is not a security control.
package hostapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	client "github.com/VERA-Toolkit/VERA-Client"
	"github.com/VERA-Toolkit/VERA-Client/internal/store"
	"github.com/VERA-Toolkit/VERA-Client/web"
)

const (
	// warning is set on every response, including errors, and is also printed by
	// the page. It is not a security control.
	warning = "local-development, loopback-only, same-origin-checked"

	// contractVersion is the L2 contract version this host speaks. It is the
	// same placeholder the Agent and the conformance fixtures use.
	contractVersion = "agent-session-input-v1"

	// agentLabel and scopeLabel are the non-secret labels stored with an input
	// association. They name the fixed development host; they are not sent.
	agentLabel = "agent:dev"
	scopeLabel = "dev:local"

	// devPremiseBasis is the development premise used when the page does not
	// choose one. The Agent's domain still validates it.
	devPremiseBasis = "dev-basis"

	maxBodyBytes = 1 << 20

	// maxLabelBytes bounds every non-secret label this host accepts for a store
	// key or an association, matching the store layer's bound.
	maxLabelBytes = 200

	// handshakeTimeout bounds the startup handshake and one health probe.
	handshakeTimeout = 3 * time.Second
)

// Config is the local host configuration. AgentBaseURL must be the loopback
// base URL of the Agent development host, and Store must be an opened client
// store. ListenAddr is the actual address the command is listening on; it fixes
// the allowed Host and Origin. When it is empty (tests), the handler derives the
// allowed host from the request's local address.
type Config struct {
	AgentBaseURL string
	Store        store.KVStore
	ListenAddr   string
}

// NewHandler builds the page and API handler. It rejects a missing agent URL or
// store instead of falling back to a default, validates ListenAddr when the
// command supplies it, then performs one bounded startup handshake. An
// unreachable Agent does not block startup: the health route reports degraded
// and business requests fail closed until the handshake succeeds.
func NewHandler(cfg Config) (http.Handler, error) {
	if cfg.Store == nil {
		return nil, errors.New("hostapi: client store is required")
	}
	if cfg.ListenAddr != "" {
		if err := validateLoopbackListenAddr(cfg.ListenAddr); err != nil {
			return nil, err
		}
	}
	host, err := client.NewHostClient(cfg.AgentBaseURL)
	if err != nil {
		return nil, err
	}
	clientInstanceID, err := newClientInstanceID()
	if err != nil {
		return nil, err
	}
	h := &handler{
		host:             host,
		journal:          client.NewSessionJournal(cfg.Store),
		drafts:           client.NewDraftJournal(cfg.Store),
		sessions:         client.NewSessionLifecycle(cfg.Store, host),
		sender:           client.NewSender(cfg.Store, host),
		listenAddr:       cfg.ListenAddr,
		clientInstanceID: clientInstanceID,
	}
	h.handshake(context.Background())

	mux := http.NewServeMux()
	mux.HandleFunc("GET /", h.page)
	mux.HandleFunc("GET /api/health", h.health)
	mux.HandleFunc("GET /api/sessions", h.listSessions)
	mux.HandleFunc("POST /api/sessions", h.createSession)
	mux.HandleFunc("GET /api/sessions/{id}", h.getSession)
	mux.HandleFunc("PATCH /api/sessions/{id}", h.renameSession)
	mux.HandleFunc("GET /api/sessions/{id}/inputs", h.listInputs)
	mux.HandleFunc("POST /api/sessions/{id}/inputs", h.sendInput)
	mux.HandleFunc("POST /api/sessions/{id}/turns", h.startTurn)
	mux.HandleFunc("GET /api/sessions/{id}/turns", h.listTurns)
	mux.HandleFunc("GET /api/runs/{run_id}", h.getRun)
	mux.HandleFunc("GET /api/runs/{run_id}/events", h.streamRunEvents)
	mux.HandleFunc("POST /api/runs/{run_id}/stop", h.stopRun)
	mux.HandleFunc("POST /api/m3/tasks", h.openM3Task)
	mux.HandleFunc("GET /api/m3/tasks/{id}", h.getM3Task)
	mux.HandleFunc("DELETE /api/m3/tasks/{id}", h.closeM3Task)
	mux.HandleFunc("GET /api/m3/tasks/{id}/candidate", h.getM3Candidate)
	mux.HandleFunc("GET /api/m3/tasks/{id}/evidence", h.getM3Evidence)
	mux.HandleFunc("POST /api/m3/tasks/{id}/turns", h.startM3Turn)
	mux.HandleFunc("GET /api/m3/tasks/{id}/runs/{rid}", h.getM3Run)
	mux.HandleFunc("GET /api/m3/tasks/{id}/runs/{rid}/events", h.streamM3RunEvents)
	mux.HandleFunc("POST /api/m3/tasks/{id}/runs/{rid}/stop", h.stopM3Run)
	mux.HandleFunc("GET /api/lookup", h.lookup)
	mux.HandleFunc("POST /api/review-decisions", h.createReviewDecision)
	mux.HandleFunc("GET /api/review-decisions", h.readReviewDecisions)
	return h.wrap(mux), nil
}

type handler struct {
	host     *client.HostClient
	journal  *client.SessionJournal
	drafts   *client.DraftJournal
	sessions *client.SessionLifecycle
	sender   *client.Sender

	// listenAddr is the actual loopback listen address, or empty when the
	// handler derives it from the request.
	listenAddr string
	// clientInstanceID is this host's non-secret instance id, reported by
	// /api/health. It is generated at startup and never sent to the Agent.
	clientInstanceID string

	// mu serializes the read-modify-write of the session journal and the
	// terminal transitions of one operation. The KV store has no compare-and-
	// swap, so one local page at a time is the supported concurrency.
	mu sync.Mutex
}

// handshake performs the one startup health probe and fixes the Agent instance
// id. A failure leaves the id empty; a later business request fails closed and
// a later health probe may complete the handshake.
func (h *handler) handshake(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()
	health, err := h.host.Health(ctx)
	if err != nil {
		log.Printf("hostapi: Agent health probe failed, business requests fail closed until it succeeds")
		return
	}
	if health.InstanceID != "" {
		h.host.PinAgentInstance(health.InstanceID)
	}
}

// ensureAgentInstance refuses to forward anything before the handshake fixed an
// instance id. It retries only the read-only health probe, never a mutation.
func (h *handler) ensureAgentInstance(ctx context.Context) bool {
	if h.host.AgentInstance() != "" {
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()
	health, err := h.host.Health(ctx)
	if err != nil || health.InstanceID == "" {
		return false
	}
	h.host.PinAgentInstance(health.InstanceID)
	return true
}

// wrap marks every answer as development-only, checks the actual loopback Host
// on every request, requires a same-origin Origin on every mutation, keeps
// answers out of caches and turns a panic into a JSON 500 instead of dropping
// the connection.
func (h *handler) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-VERA-Warning", warning)
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		defer func() {
			if rec := recover(); rec != nil {
				log.Printf("hostapi: panic serving %s %s: %v", r.Method, r.URL.Path, rec)
				// A panic may have happened after the request left the process,
				// so it is an unknown outcome, never a 500 not-sent.
				writeUnknown(w, http.StatusBadGateway, "commit", operationIdentity{Version: contractVersion, Scope: scopeLabel})
			}
		}()

		allowed := h.allowedHost(r)
		if allowed == "" || r.Host != allowed {
			writeRefused(w, http.StatusBadRequest, "invalid", "host_not_allowed")
			return
		}
		if isMutation(r.Method) && !sameOrigin(r, allowed) {
			writeRefused(w, http.StatusForbidden, "denied", "origin_not_allowed")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// allowedHost returns the actual listen address. The command passes it in; in
// tests it is read from the request's local address, which is the same value
// the server accepted the connection on.
func (h *handler) allowedHost(r *http.Request) string {
	if h.listenAddr != "" {
		return h.listenAddr
	}
	if addr, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr); ok {
		return addr.String()
	}
	return ""
}

// isMutation reports whether a request can change local or Agent state.
func isMutation(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	default:
		return true
	}
}

// sameOrigin checks that a mutation carries exactly one loopback Origin and,
// when the browser supplies it, a same-origin or user-initiated Sec-Fetch-Site.
// A duplicated Origin header is refused even when one copy matches: the header
// must name one source, not a set to choose from.
func sameOrigin(r *http.Request, allowedHost string) bool {
	origins := r.Header.Values("Origin")
	if len(origins) != 1 {
		return false
	}
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
		return false
	}
	return origins[0] == "http://"+allowedHost
}

// page serves the one embedded page. Any other non-API path is a 404, so the
// host does not expose files from the working directory.
func (h *handler) page(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		writeRefused(w, http.StatusNotFound, "invalid", "not_found")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(web.IndexHTML)
}

type createRequest struct {
	OperationID string `json:"operation_id,omitempty"`
	Title       string `json:"title,omitempty"`
}

type inputRequest struct {
	OperationID  string `json:"operation_id,omitempty"`
	PremiseBasis string `json:"premise_basis,omitempty"`
	ContentText  string `json:"content_text,omitempty"`
}

// operationIdentity is the non-secret identity echoed by an unknown branch.
type operationIdentity struct {
	Version string `json:"version"`
	Scope   string `json:"scope"`
	Kind    string `json:"kind"`
	ID      string `json:"id"`
}

func newOperation(kind, id string) operationIdentity {
	return operationIdentity{Version: contractVersion, Scope: scopeLabel, Kind: kind, ID: id}
}

// refusalResponse is the single refused branch of every L2 route.
type refusalResponse struct {
	Outcome string         `json:"outcome"`
	Refusal client.Refusal `json:"refusal"`
}

// unknownResponse is the unknown branch of a mutation. Stage is commit or
// preflight; it never carries a receipt.
type unknownResponse struct {
	Outcome   string            `json:"outcome"`
	Stage     string            `json:"stage"`
	Operation operationIdentity `json:"operation"`
}

// technicalUnknownResponse is the unknown branch for a call that failed after it
// was sent (transport or a 5xx that is not a preflight storage answer). It has
// no operation identity because the route may not own one (list/get).
type technicalUnknownResponse struct {
	Outcome    string `json:"outcome"`
	Stage      string `json:"stage"`
	ObservedAt string `json:"observed_at"`
}

// notSentResponse is the only answer that proves zero requests.
type notSentResponse struct {
	Outcome string `json:"outcome"`
	Reason  string `json:"reason"`
}

// draftView is the local new-session draft. It is not an Agent fact and carries
// no receipt: only the local id, the optional title, the times and the binding
// state. No body text or credential is stored in or returned from a draft.
type draftView struct {
	DraftID     string `json:"draft_id"`
	Title       string `json:"title"`
	CreatedAt   string `json:"created_at"`
	Binding     string `json:"binding"`
	LastRefusal string `json:"last_refusal,omitempty"`
}

// createResponse is the created or replayed branch of POST /api/sessions. The
// Agent is not contacted: the answer names the local draft.
type createResponse struct {
	Outcome string     `json:"outcome"`
	Draft   *draftView `json:"draft"`
}

// sessionView is one directory entry: the Agent's session fact plus what this
// client knows locally. A local draft is shown with Draft set and binding
// unbound; it is not an Agent session yet.
type sessionView struct {
	SessionID   string     `json:"session_id"`
	Title       string     `json:"title"`
	CreatedAt   string     `json:"created_at"`
	Draft       bool       `json:"draft,omitempty"`
	Binding     string     `json:"binding,omitempty"`
	LastRefusal string     `json:"last_refusal,omitempty"`
	Local       *localView `json:"local,omitempty"`
}

// localInputView is the contract's non-secret local input reference: identity
// and state only.
type localInputView struct {
	OperationID string `json:"operation_id"`
	State       string `json:"state"`
}

// localView is the contract's optional local association view. It holds only
// the original creation identity, times and input states: no receipt body, no
// content text and no secret.
type localView struct {
	CreateOperationID string           `json:"create_operation_id,omitempty"`
	CreatedAt         string           `json:"created_at,omitempty"`
	Inputs            []localInputView `json:"inputs"`
	Error             string           `json:"error,omitempty"`
}

// unresolvedView is the bounded local index entry shown by the list. It holds
// no receipt and no body.
type unresolvedView struct {
	OperationID string `json:"operation_id"`
	State       string `json:"state"`
	SessionID   string `json:"session_id,omitempty"`
	Title       string `json:"title,omitempty"`
	CreatedAt   string `json:"created_at,omitempty"`
	LastError   string `json:"last_error,omitempty"`
}

type listResponse struct {
	Outcome  string        `json:"outcome"`
	Sessions []sessionView `json:"sessions"`
	HasMore  bool          `json:"has_more"`
	// NextCursor is present only when HasMore is true.
	NextCursor string `json:"next_cursor,omitempty"`
	// UnresolvedCreations is read from the bounded local index, never guessed
	// from the Agent list. It is always a list so an empty index is
	// distinguishable from a failed read.
	UnresolvedCreations      []unresolvedView `json:"unresolved_creations"`
	UnresolvedCreationsError string           `json:"unresolved_creations_error,omitempty"`
	// DraftsError reports a local draft index that could not be read. It is
	// separate from the Agent page, so an unreadable draft index never hides an
	// Agent session.
	DraftsError string `json:"drafts_error,omitempty"`
	// AgentError is set when the Agent page could not be read but the local
	// drafts are still returned: agent_instance_not_pinned,
	// agent_instance_changed or agent-unreachable. Its presence means Sessions
	// holds local drafts only.
	AgentError string `json:"agent_error,omitempty"`
}

// getResponse is the found or gap branch of GET /api/sessions/{id}.
type getResponse struct {
	Outcome string          `json:"outcome"`
	Session *sessionView    `json:"session,omitempty"`
	Gap     *client.GapInfo `json:"gap,omitempty"`
	Local   *localView      `json:"local,omitempty"`
}

// inputResponse is the accepted or replayed branch of an input admission.
type inputResponse struct {
	Outcome string          `json:"outcome"`
	Receipt json.RawMessage `json:"receipt"`
}

// lookupResponse is the found or gap branch of GET /api/lookup.
type lookupResponse struct {
	Outcome string          `json:"outcome"`
	Kind    string          `json:"kind,omitempty"`
	Finding json.RawMessage `json:"finding,omitempty"`
	Gap     *client.GapInfo `json:"gap,omitempty"`
}

// lookupUnknownResponse is the technical-failure branch of GET /api/lookup.
// The contract carries stage and observed_at at the top level, next to outcome
// and kind, not inside a nested object.
type lookupUnknownResponse struct {
	Outcome    string `json:"outcome"`
	Kind       string `json:"kind,omitempty"`
	Stage      string `json:"stage"`
	ObservedAt string `json:"observed_at"`
}

// healthResponse is GET /api/health. agent is omitted when the Agent cannot be
// reached, and agent_error then says unreachable.
type healthResponse struct {
	Status           string           `json:"status"`
	ClientInstanceID string           `json:"client_instance_id"`
	DevelopmentOnly  bool             `json:"development_only"`
	ContractVersion  string           `json:"contract_version"`
	Agent            *agentHealthView `json:"agent,omitempty"`
	AgentError       string           `json:"agent_error"`
}

type agentHealthView struct {
	Status          string `json:"status"`
	InstanceID      string `json:"instance_id"`
	SchemaVersion   int    `json:"schema_version"`
	ContractVersion string `json:"contract_version"`
	ModelCalls      int64  `json:"model_calls"`
	ToolCalls       int64  `json:"tool_calls"`
}

// health reports this host and one live Agent probe. It never blocks startup and
// never has a business side effect.
func (h *handler) health(w http.ResponseWriter, r *http.Request) {
	resp := healthResponse{
		Status:           "degraded",
		ClientInstanceID: h.clientInstanceID,
		DevelopmentOnly:  true,
		ContractVersion:  contractVersion,
		AgentError:       "unreachable",
	}
	ctx, cancel := context.WithTimeout(r.Context(), handshakeTimeout)
	defer cancel()
	agent, err := h.host.Health(ctx)
	if err != nil {
		writeJSON(w, http.StatusOK, resp)
		return
	}
	if h.host.AgentInstance() == "" && agent.InstanceID != "" {
		// A health probe is the only read-only place a missing startup
		// handshake may be completed.
		h.host.PinAgentInstance(agent.InstanceID)
	}
	status := agent.Status
	if status == "" {
		status = "ok"
	}
	resp.Agent = &agentHealthView{
		Status:          status,
		InstanceID:      agent.InstanceID,
		SchemaVersion:   agent.SchemaVersion,
		ContractVersion: agent.ContractVersion,
		ModelCalls:      agent.ModelCalls,
		ToolCalls:       agent.ToolCalls,
	}
	resp.AgentError = ""
	if status != "ok" {
		resp.Status = "degraded"
		writeJSON(w, http.StatusOK, resp)
		return
	}
	resp.Status = "ok"
	writeJSON(w, http.StatusOK, resp)
}

// createSession stores a local draft and answers created or replayed. It never
// contacts the Agent: the draft becomes a session only when its first input is
// admitted.
func (h *handler) createSession(w http.ResponseWriter, r *http.Request) {
	if rejectSelfAssertedQuery(w, r) {
		return
	}
	var req createRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeRefused(w, http.StatusBadRequest, "invalid", "invalid_json")
		return
	}
	title := strings.TrimSpace(req.Title)
	if !validDraftTitle(title) {
		writeRefused(w, http.StatusBadRequest, "invalid", "invalid_title")
		return
	}
	operationID := strings.TrimSpace(req.OperationID)
	if operationID == "" {
		id, err := newOperationID()
		if err != nil {
			writeNotSent(w, "association_not_durable")
			return
		}
		operationID = id
	}
	// The operation id becomes the draft id, which is also the selectable path
	// segment (/api/sessions/{id}), so it must be safe as one segment.
	if !validSessionSegment(operationID) {
		writeRefused(w, http.StatusBadRequest, "invalid", "invalid_operation_id")
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	draft, err := h.drafts.CreateDraft(operationID, title)
	if err != nil {
		reason := "association_not_durable"
		if errors.Is(err, client.ErrDraftIndexFull) {
			reason = "creation_index_full"
		}
		writeNotSent(w, reason)
		return
	}
	status, outcome := http.StatusCreated, "created"
	if draft.Replayed {
		status, outcome = http.StatusOK, "replayed"
	}
	writeJSON(w, status, createResponse{Outcome: outcome, Draft: draftViewOf(draft)})
}

// draftViewOf renders one stored draft. The title stays empty when the caller
// omitted it; only the list gives an unbound draft a temporary display name.
func draftViewOf(draft client.Draft) *draftView {
	return &draftView{
		DraftID:     draft.DraftID,
		Title:       draft.Title,
		CreatedAt:   draft.CreatedAt,
		Binding:     draft.Binding,
		LastRefusal: draft.LastRefusal,
	}
}

// draftSessionView renders an unbound draft as a new-session list entry. The
// draft id stands in for the session id until the first input binds a real one.
func draftSessionView(draft client.Draft) sessionView {
	title := draft.Title
	if title == "" {
		title = "New session " + shortIdentifier(draft.DraftID)
	}
	return sessionView{
		SessionID:   draft.DraftID,
		Title:       title,
		CreatedAt:   draft.CreatedAt,
		Draft:       true,
		Binding:     client.DraftBindingUnbound,
		LastRefusal: draft.LastRefusal,
	}
}

// draftSessionViewPtr is draftSessionView as the optional found branch payload.
func draftSessionViewPtr(draft client.Draft) *sessionView {
	view := draftSessionView(draft)
	return &view
}

// shortIdentifier renders the first eight bytes of an id for a display name.
func shortIdentifier(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// validDraftTitle accepts an empty title or a bounded control-free label.
func validDraftTitle(title string) bool {
	if title == "" {
		return true
	}
	return len(title) <= maxLabelBytes && strings.IndexFunc(title, unicode.IsControl) < 0
}

// listSessions forwards one bounded Agent page and merges only the local state
// of those session ids. It never scans the client store.
func (h *handler) listSessions(w http.ResponseWriter, r *http.Request) {
	if rejectSelfAssertedQuery(w, r) {
		return
	}
	limit := 0
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 200 {
			writeRefused(w, http.StatusBadRequest, "invalid", "invalid_limit")
			return
		}
		limit = n
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	cursor := r.URL.Query().Get("cursor")
	out := listResponse{Outcome: "listed", Sessions: []sessionView{}, UnresolvedCreations: []unresolvedView{}}
	// Local drafts are a local fact. Read them before the Agent so an
	// unavailable Agent cannot hide the new sessions the user may select; they
	// are merged only on the first page, so the Agent cursor still addresses the
	// Agent directory.
	if cursor == "" {
		drafts, draftErr := h.drafts.UnboundDrafts()
		if draftErr != nil {
			out.DraftsError = client.OneLine(draftErr.Error())
		}
		out.Sessions = draftSessionViews(drafts)
	}
	// localOnly answers with the local drafts and the Agent failure instead of a
	// bare 502, unless there is nothing local to show.
	localOnly := func(agentError string) bool {
		if len(out.Sessions) == 0 && out.DraftsError == "" {
			return false
		}
		out.AgentError = agentError
		writeJSON(w, http.StatusOK, out)
		return true
	}

	if !h.ensureAgentInstance(r.Context()) {
		if localOnly("agent_instance_not_pinned") {
			return
		}
		writeRefused(w, http.StatusBadGateway, "unavailable", "agent_instance_not_pinned")
		return
	}
	result, err := h.host.ListSessions(r.Context(), limit, cursor)
	if err != nil {
		if localOnly("agent-unreachable") {
			return
		}
		writeTechnicalUnknown(w, http.StatusBadGateway, "agent-unreachable")
		return
	}
	switch result.Kind {
	case client.SessionListOK:
	case client.SessionListRefused:
		if client.AgentInstanceMismatch(result.Refusal) {
			if localOnly("agent_instance_changed") {
				return
			}
			writeRefused(w, http.StatusBadGateway, "unavailable", "agent_instance_changed")
			return
		}
		// A domain refusal is about the Agent page itself, not about the local
		// drafts; keep its closed status and code.
		code, reason := "unavailable", ""
		if result.Refusal != nil {
			if result.Refusal.Code != "" {
				code = result.Refusal.Code
			}
			reason = result.Refusal.Reason
		}
		writeRefused(w, refusalStatus(code), code, reason)
		return
	default:
		if localOnly("agent-unreachable") {
			return
		}
		writeTechnicalUnknown(w, http.StatusBadGateway, "agent-unreachable")
		return
	}

	for _, s := range result.Page.Sessions {
		out.Sessions = append(out.Sessions, sessionView{
			SessionID: s.SessionID,
			Title:     s.Title,
			CreatedAt: s.CreatedAt,
			Local:     h.localView(s.SessionID),
		})
	}
	out.HasMore = result.Page.HasMore
	if result.Page.HasMore {
		out.NextCursor = result.Page.NextCursor
	}
	unresolved, unresolvedErr := h.sessions.Unresolved()
	if unresolvedErr != nil {
		out.UnresolvedCreationsError = client.OneLine(unresolvedErr.Error())
	} else {
		out.UnresolvedCreations = make([]unresolvedView, 0, len(unresolved))
		for _, rec := range unresolved {
			out.UnresolvedCreations = append(out.UnresolvedCreations, unresolvedView{
				OperationID: rec.OperationID,
				State:       string(rec.State),
				SessionID:   rec.SessionID,
				Title:       rec.Title,
				CreatedAt:   rec.CreatedAt,
				LastError:   rec.LastError,
			})
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// draftSessionViews renders the unbound drafts as new-session list entries.
func draftSessionViews(drafts []client.Draft) []sessionView {
	out := make([]sessionView, 0, len(drafts))
	for _, draft := range drafts {
		out = append(out, draftSessionView(draft))
	}
	return out
}

// getSession reads one session from the Agent and answers the contract's found
// or gap branch. A local draft is answered from the store without contacting the
// Agent; a bound draft resolves to its Agent session. A selection/refresh never
// creates a session.
func (h *handler) getSession(w http.ResponseWriter, r *http.Request) {
	sessionID := r.PathValue("id")
	if !validSessionSegment(sessionID) {
		writeRefused(w, http.StatusBadRequest, "invalid", "invalid_session_id")
		return
	}

	draft, found, err := h.drafts.LoadDraft(sessionID)
	if err != nil {
		writeTechnicalUnknown(w, http.StatusServiceUnavailable, "storage")
		return
	}
	if found {
		if !draft.Bound() {
			writeJSON(w, http.StatusOK, getResponse{Outcome: "found", Session: draftSessionViewPtr(draft)})
			return
		}
		sessionID = draft.BoundSessionID()
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.ensureAgentInstance(r.Context()) {
		writeRefused(w, http.StatusBadGateway, "unavailable", "agent_instance_not_pinned")
		return
	}
	result, err := h.host.GetSession(r.Context(), sessionID)
	if err != nil {
		writeTechnicalUnknown(w, http.StatusBadGateway, "agent-unreachable")
		return
	}
	switch result.Kind {
	case client.SessionReadFound:
		writeJSON(w, http.StatusOK, getResponse{
			Outcome: "found",
			Session: &sessionView{SessionID: result.Session.SessionID, Title: result.Session.Title, CreatedAt: result.Session.CreatedAt},
			Local:   h.localView(sessionID),
		})
	case client.SessionReadGap:
		writeJSON(w, http.StatusOK, getResponse{Outcome: "gap", Gap: result.Gap})
	case client.SessionReadRefused:
		if client.AgentInstanceMismatch(result.Refusal) {
			writeRefused(w, http.StatusBadGateway, "unavailable", "agent_instance_changed")
			return
		}
		code := "denied"
		reason := ""
		if result.Refusal != nil {
			if result.Refusal.Code != "" {
				code = result.Refusal.Code
			}
			reason = result.Refusal.Reason
		}
		writeRefused(w, refusalStatus(code), code, reason)
	default:
		writeTechnicalUnknown(w, http.StatusBadGateway, "agent-unreachable")
	}
}

// sendInput stores the local association before sending and answers the
// contract's accepted, replayed, conflict, refused, not-sent or unknown branch.
func (h *handler) sendInput(w http.ResponseWriter, r *http.Request) {
	if rejectSelfAssertedQuery(w, r) {
		return
	}
	sessionID := r.PathValue("id")
	if !validSessionSegment(sessionID) {
		writeRefused(w, http.StatusBadRequest, "invalid", "invalid_session_id")
		return
	}
	var req inputRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeRefused(w, http.StatusBadRequest, "invalid", "invalid_json")
		return
	}
	operationID := strings.TrimSpace(req.OperationID)
	if operationID == "" {
		writeRefused(w, http.StatusBadRequest, "invalid", "missing_field")
		return
	}
	if !validLabel(operationID) {
		writeRefused(w, http.StatusBadRequest, "invalid", "invalid_operation_id")
		return
	}
	if req.ContentText == "" {
		writeRefused(w, http.StatusBadRequest, "invalid", "invalid_content")
		return
	}
	premiseBasis := req.PremiseBasis
	if premiseBasis == "" {
		premiseBasis = devPremiseBasis
	}
	if !validLabel(premiseBasis) {
		writeRefused(w, http.StatusBadRequest, "invalid", "invalid_premise")
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	// A draft id names a local new session: its first input forms the Agent
	// session. A bound draft resolves to its Agent session id, except that a
	// retry of the identity that formed it replays that original operation.
	draft, found, draftErr := h.drafts.LoadDraft(sessionID)
	if draftErr != nil {
		writeNotSent(w, "association_unreadable")
		return
	}
	if found {
		if !draft.Bound() {
			h.sendFirstInput(w, r, draft, operationID, premiseBasis, req.ContentText)
			return
		}
		if draft.FirstInputOperationID != "" && draft.FirstInputOperationID == operationID {
			h.replayBoundFirstInput(w, r, draft, operationID, premiseBasis, req.ContentText)
			return
		}
		sessionID = draft.BoundSessionID()
	}
	h.sendExistingInput(w, r, sessionID, operationID, premiseBasis, req.ContentText)
}

// sendFirstInput sends the one request that forms a new Agent session and
// admits its first input. The draft's stored operation identity always wins, so
// a retry or a restart cannot send a second new-session request. The draft
// stays unbound unless an accepted receipt (or the identity lookup) names a
// session.
func (h *handler) sendFirstInput(w http.ResponseWriter, r *http.Request, draft client.Draft, candidateOperationID, premiseBasis, contentText string) {
	operationID, err := h.drafts.EnsureFirstInputOperation(draft.DraftID, candidateOperationID)
	if err != nil {
		writeNotSent(w, "association_not_durable")
		return
	}
	if !h.ensureAgentInstance(r.Context()) {
		writeRefused(w, http.StatusBadGateway, "unavailable", "agent_instance_not_pinned")
		return
	}
	assoc, sendErr := h.sender.Send(r.Context(), client.SendRequest{
		OperationID:  operationID,
		Mode:         "new",
		TargetAgent:  agentLabel,
		TargetScope:  scopeLabel,
		PremiseBasis: premiseBasis,
		ContentText:  contentText,
	})
	if errors.Is(sendErr, client.ErrAssociationConflict) {
		writeRefused(w, http.StatusConflict, "conflict", conflictReason(sendErr))
		return
	}
	if errors.Is(sendErr, client.ErrNotSent) {
		writeNotSent(w, "association_not_durable")
		return
	}
	if assoc.State == client.StateFailed {
		// A definite refusal proves this identity formed nothing. Release it so
		// a corrected retry can use a fresh operation id instead of replaying
		// the same terminal refusal forever. The refusal is kept on the draft as
		// a verifiable fact for the page.
		refusal := (&client.Refusal{Code: assoc.RefusalCode, Reason: assoc.RefusalReason}).Label()
		if clearErr := h.drafts.ClearFirstInputOperation(draft.DraftID, refusal); clearErr != nil {
			log.Printf("hostapi: could not release the failed first-input identity: %v", clearErr)
		}
	}
	h.writeInputResult(w, assoc, operationID, "", func(sessionID string) error {
		return h.drafts.BindDraft(draft.DraftID, sessionID)
	})
}

// replayBoundFirstInput answers a retry of the operation identity that formed a
// draft. That identity was created for the new-session mode, so re-targeting it
// at the session it formed would look like a different request and be refused as
// target_mismatch. Instead it replays the stored receipt (or reconciles the
// original identity). It never issues a second Agent first-input request and
// never changes the immutable binding.
func (h *handler) replayBoundFirstInput(w http.ResponseWriter, r *http.Request, draft client.Draft, operationID, premiseBasis, contentText string) {
	if !h.ensureAgentInstance(r.Context()) {
		writeRefused(w, http.StatusBadGateway, "unavailable", "agent_instance_not_pinned")
		return
	}
	assoc, found, err := h.sender.Association(operationID)
	if err != nil {
		writeNotSent(w, "association_unreadable")
		return
	}
	if found {
		// The stored association must be the original new-session request that
		// formed this exact session.
		if assoc.Mode != "new" || (assoc.SessionID != "" && assoc.SessionID != draft.BoundSessionID()) {
			writeRefused(w, http.StatusConflict, "conflict", "target_mismatch")
			return
		}
		if assoc.State == client.StatePending {
			// A merely pending first input contradicts the durable binding: fail
			// closed instead of risking a second new-session request.
			writeUnknown(w, http.StatusAccepted, "commit", newOperation("session-input", operationID))
			return
		}
		// The Sender replays an accepted record, returns a failed one unchanged
		// and reconciles a sent/unknown one; with a matching digest it never
		// sends. A changed content/premise is still the contract's 409.
		h.sendFirstInput(w, r, draft, operationID, premiseBasis, contentText)
		return
	}
	// The local association is gone but the binding is not. Reconcile by the
	// original identity only: a found lookup replays the original receipt, and
	// no admission is ever sent for a bound draft's first input.
	result, lookupErr := h.host.Lookup(r.Context(), operationID)
	if lookupErr != nil {
		writeTechnicalUnknown(w, http.StatusBadGateway, "agent-unreachable")
		return
	}
	switch result.Kind {
	case client.LookupFound:
		_, _ = h.journal.NoteInput(draft.BoundSessionID(), operationID, client.StateAccepted, "")
		writeJSON(w, http.StatusOK, inputResponse{Outcome: "replayed", Receipt: result.Receipt})
	case client.LookupGap:
		writeUnknown(w, http.StatusAccepted, "commit", newOperation("session-input", operationID))
	case client.LookupRefused:
		h.writeLookupRefusal(w, result.Refusal)
	default:
		writeTechnicalUnknown(w, http.StatusBadGateway, "agent-unreachable")
	}
}

// sendExistingInput sends one input to an existing Agent session.
func (h *handler) sendExistingInput(w http.ResponseWriter, r *http.Request, sessionID, operationID, premiseBasis, contentText string) {
	if !h.ensureAgentInstance(r.Context()) {
		writeRefused(w, http.StatusBadGateway, "unavailable", "agent_instance_not_pinned")
		return
	}

	// Refuse an operation already bound to another session before writing a
	// pending entry into this session's index.
	if existing, found, err := h.sender.Association(operationID); err != nil {
		writeNotSent(w, "association_unreadable")
		return
	} else if found && existing.SessionID != "" && existing.SessionID != sessionID {
		writeRefused(w, http.StatusConflict, "conflict", "target_mismatch")
		return
	}

	if _, err := h.journal.NoteInput(sessionID, operationID, client.StatePending, ""); err != nil {
		// The pending index entry could not be made durable, so nothing was sent.
		writeNotSent(w, "association_not_durable")
		return
	}

	assoc, sendErr := h.sender.Send(r.Context(), client.SendRequest{
		OperationID:  operationID,
		SessionID:    sessionID,
		TargetAgent:  agentLabel,
		TargetScope:  scopeLabel,
		PremiseBasis: premiseBasis,
		ContentText:  contentText,
	})
	if errors.Is(sendErr, client.ErrAssociationConflict) {
		writeRefused(w, http.StatusConflict, "conflict", conflictReason(sendErr))
		return
	}
	if errors.Is(sendErr, client.ErrNotSent) {
		writeNotSent(w, "association_not_durable")
		return
	}
	h.writeInputResult(w, assoc, operationID, sessionID, nil)
}

// writeInputResult maps one durable association to the L2 branches. bind, when
// non-nil, records the first input's draft binding before the acceptance is
// answered; a failed bind keeps the answer unknown so a retry can bind again.
func (h *handler) writeInputResult(w http.ResponseWriter, assoc client.Association, operationID, sessionID string, bind func(string) error) {
	if assoc.SessionID != "" {
		sessionID = assoc.SessionID
	}
	switch assoc.State {
	case client.StateAccepted:
		if sessionID == "" {
			writeUnknown(w, http.StatusAccepted, "commit", newOperation("session-input", operationID))
			return
		}
		if bind != nil {
			if err := bind(sessionID); err != nil {
				writeUnknown(w, http.StatusAccepted, "commit", newOperation("session-input", operationID))
				return
			}
		}
		_, _ = h.journal.NoteInput(sessionID, operationID, client.StateAccepted, "")
		if len(assoc.Receipt) == 0 {
			writeUnknown(w, http.StatusAccepted, "commit", newOperation("session-input", operationID))
			return
		}
		outcome := "accepted"
		if assoc.Replayed {
			outcome = "replayed"
		}
		writeJSON(w, http.StatusOK, inputResponse{Outcome: outcome, Receipt: assoc.Receipt})
	case client.StateFailed:
		if sessionID != "" {
			_, _ = h.journal.NoteInput(sessionID, operationID, client.StateFailed, assoc.LastError)
		}
		refusal := &client.Refusal{Code: assoc.RefusalCode, Reason: assoc.RefusalReason}
		if client.AgentInstanceMismatch(refusal) {
			writeRefused(w, http.StatusBadGateway, "unavailable", "agent_instance_changed")
			return
		}
		if refusal.Code == "" {
			refusal.Code = "invalid"
		}
		writeRefused(w, refusalStatus(refusal.Code), refusal.Code, refusal.Reason)
	default:
		if sessionID != "" {
			_, _ = h.journal.NoteInput(sessionID, operationID, client.StateUnknown, assoc.LastError)
		}
		// A storage/preflight unknown proves the Agent did not write the input;
		// an explicit commit unknown stays 202; anything else is a transport or
		// unreadable call and is reported as agent-unreachable.
		switch assoc.UnknownStage {
		case "preflight", "storage":
			writeTechnicalUnknown(w, http.StatusServiceUnavailable, "storage")
		case "commit":
			writeUnknown(w, http.StatusAccepted, "commit", newOperation("session-input", operationID))
		default:
			writeTechnicalUnknown(w, http.StatusBadGateway, "agent-unreachable")
		}
	}
}

// conflictReason names the part of a replayed identity that no longer matches.
func conflictReason(err error) string {
	var conflict *client.AssociationConflictError
	if errors.As(err, &conflict) && conflict.Reason != "" {
		return conflict.Reason
	}
	return "content_mismatch"
}

// lookup forwards one original-identity lookup. It is read-only on both sides:
// it never creates a session and never resends an input.
func (h *handler) lookup(w http.ResponseWriter, r *http.Request) {
	if rejectSelfAssertedQuery(w, r) {
		return
	}
	kind := r.URL.Query().Get("kind")
	operationID := strings.TrimSpace(r.URL.Query().Get("id"))
	if kind == "" || operationID == "" {
		writeRefused(w, http.StatusBadRequest, "invalid", "missing_field")
		return
	}
	if kind != "session-input" && kind != "session-create" {
		writeRefused(w, http.StatusUnprocessableEntity, "unsupported", "unsupported_kind")
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.ensureAgentInstance(r.Context()) {
		writeRefused(w, http.StatusBadGateway, "unavailable", "agent_instance_not_pinned")
		return
	}

	if kind == "session-input" {
		result, err := h.host.Lookup(r.Context(), operationID)
		if err != nil {
			writeLookupUnknown(w, kind, "agent-unreachable")
			return
		}
		switch result.Kind {
		case client.LookupFound:
			writeJSON(w, http.StatusOK, lookupResponse{Outcome: "found", Kind: kind, Finding: result.Finding})
		case client.LookupGap:
			writeJSON(w, http.StatusOK, lookupResponse{Outcome: "gap", Kind: kind, Gap: result.Gap})
		case client.LookupRefused:
			h.writeLookupRefusal(w, result.Refusal)
		default:
			writeLookupUnknown(w, kind, lookupUnknownStageOf(result.UnknownStage))
		}
		return
	}

	result, err := h.host.LookupSessionCreation(r.Context(), operationID)
	if err != nil {
		writeLookupUnknown(w, kind, "agent-unreachable")
		return
	}
	switch result.Kind {
	case client.SessionReadFound:
		writeJSON(w, http.StatusOK, lookupResponse{Outcome: "found", Kind: kind, Finding: result.Finding})
	case client.SessionReadGap:
		writeJSON(w, http.StatusOK, lookupResponse{Outcome: "gap", Kind: kind, Gap: result.Gap})
	case client.SessionReadRefused:
		h.writeLookupRefusal(w, result.Refusal)
	default:
		writeLookupUnknown(w, kind, lookupUnknownStageOf(result.UnknownStage))
	}
}

// writeLookupRefusal maps a lookup refusal. An instance mismatch is the L2
// fail-closed 502; everything else keeps its closed code and status.
func (h *handler) writeLookupRefusal(w http.ResponseWriter, refusal *client.Refusal) {
	if client.AgentInstanceMismatch(refusal) {
		writeRefused(w, http.StatusBadGateway, "unavailable", "agent_instance_changed")
		return
	}
	if refusal == nil || refusal.Code == "" {
		writeRefused(w, http.StatusBadGateway, "unavailable", "agent_unreachable")
		return
	}
	writeRefused(w, refusalStatus(refusal.Code), refusal.Code, refusal.Reason)
}

// lookupUnknownStageOf narrows an Agent stage to the two lookup stages the L2
// contract allows.
func lookupUnknownStageOf(stage string) string {
	if stage == "storage" {
		return "storage"
	}
	return "agent-unreachable"
}

// localView reads the deterministic state:v1:<session_id> key. A read failure
// is reported in the view instead of being shown as "no local state".
func (h *handler) localView(sessionID string) *localView {
	st, found, err := h.journal.LoadSession(sessionID)
	if err != nil {
		return &localView{Inputs: []localInputView{}, Error: client.OneLine(err.Error())}
	}
	if !found {
		return nil
	}
	inputs := make([]localInputView, 0, len(st.Inputs))
	for _, in := range st.Inputs {
		inputs = append(inputs, localInputView{OperationID: in.OperationID, State: string(in.State)})
	}
	return &localView{CreateOperationID: st.CreateOperationID, CreatedAt: st.CreatedAt, Inputs: inputs}
}

// rejectSelfAssertedQuery refuses a request that tries to supply a value the
// server must derive from a trusted source.
func rejectSelfAssertedQuery(w http.ResponseWriter, r *http.Request) bool {
	for _, key := range []string{"scope", "role", "access", "approved"} {
		if r.URL.Query().Has(key) {
			writeRefused(w, http.StatusBadRequest, "invalid", "unknown_field")
			return true
		}
	}
	return false
}

// refusalStatus maps a closed refusal code to the contract's status class.
func refusalStatus(code string) int {
	switch code {
	case "invalid":
		return http.StatusBadRequest
	case "denied":
		return http.StatusForbidden
	case "conflict":
		return http.StatusConflict
	case "unsupported":
		return http.StatusUnprocessableEntity
	case "unavailable":
		return http.StatusBadGateway
	default:
		return http.StatusBadRequest
	}
}

// validSessionSegment rejects a session id that could change a request target
// or a store key shape instead of naming exactly one segment.
func validSessionSegment(id string) bool {
	if id == "" || id == "." || id == ".." {
		return false
	}
	return len(id) <= maxLabelBytes && !strings.ContainsAny(id, "/\\") && strings.IndexFunc(id, unicode.IsControl) < 0
}

// validLabel reports whether a non-secret label may become part of a store key
// or an association. It is the same 200-byte, control-free bound the store
// layer uses, checked here so an unusable request is a 400 instead of a local
// persistence failure.
func validLabel(value string) bool {
	return value != "" && len(value) <= maxLabelBytes && strings.IndexFunc(value, unicode.IsControl) < 0
}

// newClientInstanceID returns a random non-secret instance id for this host.
func newClientInstanceID() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("hostapi: generate client instance id: %w", err)
	}
	return "client-" + hex.EncodeToString(b[:]), nil
}

// newOperationID returns a random UUIDv4-shaped operation id. It is used only
// when a caller omits operation_id; the page always supplies one and keeps it.
func newOperationID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return errors.New("request body must contain exactly one JSON object")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeRefused writes the single refused branch. reason may be empty. Both
// labels are bounded and flattened: a legacy stored refusal cannot echo an
// unbounded upstream line.
func writeRefused(w http.ResponseWriter, status int, code, reason string) {
	writeJSON(w, status, refusalResponse{Outcome: "refused", Refusal: client.Refusal{
		Code:   client.OneLine(code),
		Reason: client.OneLine(reason),
	}})
}

// writeNotSent writes the only branch that proves zero Agent requests. reason
// distinguishes the local failure: association_not_durable,
// association_unreadable or creation_index_full.
func writeNotSent(w http.ResponseWriter, reason string) {
	writeJSON(w, http.StatusInternalServerError, notSentResponse{Outcome: "not-sent", Reason: reason})
}

// writeUnknown writes the unknown branch of a mutation.
func writeUnknown(w http.ResponseWriter, status int, stage string, operation operationIdentity) {
	writeJSON(w, status, unknownResponse{Outcome: "unknown", Stage: stage, Operation: operation})
}

// writeTechnicalUnknown writes the unknown branch of a call that failed after it
// was sent. It carries the stage and observation time only.
func writeTechnicalUnknown(w http.ResponseWriter, status int, stage string) {
	writeJSON(w, status, technicalUnknownResponse{Outcome: "unknown", Stage: stage, ObservedAt: timestampNow()})
}

// writeLookupUnknown writes the unknown branch of a lookup. A storage failure
// answers 503; anything else is the 502 agent-unreachable case.
func writeLookupUnknown(w http.ResponseWriter, kind, stage string) {
	status := http.StatusBadGateway
	if stage == "storage" {
		status = http.StatusServiceUnavailable
	}
	writeJSON(w, status, lookupUnknownResponse{
		Outcome:    "unknown",
		Kind:       kind,
		Stage:      stage,
		ObservedAt: timestampNow(),
	})
}

// timestampNow renders the observation time of a technical failure.
func timestampNow() string {
	return time.Now().UTC().Format(time.RFC3339Nano)
}

// validateLoopbackListenAddr rejects a ListenAddr that is not an explicit
// 127.0.0.1 host with a valid port. The command also validates its listener;
// this check keeps a directly constructed handler honest.
func validateLoopbackListenAddr(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("hostapi: invalid listen address %q: %w", addr, err)
	}
	if host != "127.0.0.1" {
		return fmt.Errorf("hostapi: listen address must be 127.0.0.1, got %q", host)
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 0 || n > 65535 {
		return fmt.Errorf("hostapi: invalid listen port %q", port)
	}
	return nil
}
