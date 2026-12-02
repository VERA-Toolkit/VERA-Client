// SPDX-License-Identifier: Apache-2.0

// Package hostapi is the local, development-only web host of VERA-Client. It
// serves one page and a small same-origin JSON API on loopback, forwards
// session creation/list/get and input admission to the Agent development host,
// and keeps the operation identities in the existing client store.
//
// It adds no authentication, authorization, isolation, TLS or CORS: the page and
// every response say development-only, unauthenticated and unisolated, and the
// command refuses a non-loopback listener.
package hostapi

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"unicode"

	client "github.com/VERA-Toolkit/VERA-Client"
	"github.com/VERA-Toolkit/VERA-Client/web"
)

const (
	// warning is set on every response, including errors, and is also printed by
	// the page. It is not a security control.
	warning = "development-only, unauthenticated, unisolated"

	// agentLabel and scopeLabel are the non-secret labels stored with an input
	// association. They name the fixed development host; they are not sent.
	agentLabel = "agent:dev"
	scopeLabel = "dev:local"

	// devPremiseBasis is the development premise used when the page does not
	// choose one. The Agent's domain still validates it.
	devPremiseBasis = "dev-basis"

	maxBodyBytes = 1 << 20
)

// Config is the local host configuration. AgentBaseURL must be the loopback
// base URL of the Agent development host, and Store must be an opened client
// store.
type Config struct {
	AgentBaseURL string
	Store        client.KVStore
}

// NewHandler builds the page and API handler. It rejects a missing agent URL or
// store instead of falling back to a default.
func NewHandler(cfg Config) (http.Handler, error) {
	if cfg.Store == nil {
		return nil, errors.New("hostapi: client store is required")
	}
	host, err := client.NewHostClient(cfg.AgentBaseURL)
	if err != nil {
		return nil, err
	}
	h := &handler{
		host:     host,
		journal:  client.NewSessionJournal(cfg.Store),
		sessions: client.NewSessionLifecycle(cfg.Store, host),
		sender:   client.NewSender(cfg.Store, host),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /", h.page)
	mux.HandleFunc("GET /api/sessions", h.listSessions)
	mux.HandleFunc("POST /api/sessions", h.createSession)
	mux.HandleFunc("GET /api/sessions/{id}", h.getSession)
	mux.HandleFunc("POST /api/sessions/{id}/inputs", h.sendInput)
	mux.HandleFunc("POST /api/creations/{id}/reconcile", h.reconcileCreation)
	mux.HandleFunc("GET /api/lookup", h.lookup)
	return h.wrap(mux), nil
}

type handler struct {
	host     *client.HostClient
	journal  *client.SessionJournal
	sessions *client.SessionLifecycle
	sender   *client.Sender

	// mu serializes the read-modify-write of the session journal and the
	// terminal transitions of one operation. The KV store has no compare-and-
	// swap, so one local page at a time is the supported concurrency.
	mu sync.Mutex
}

// wrap marks every answer as development-only and keeps it out of caches. It
// turns a panic into a JSON 500 instead of dropping the connection.
func (h *handler) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-VERA-Warning", warning)
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		defer func() {
			if rec := recover(); rec != nil {
				log.Printf("hostapi: panic serving %s %s: %v", r.Method, r.URL.Path, rec)
				writeError(w, http.StatusInternalServerError, "internal", "internal error")
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// page serves the one embedded page. Any other non-API path is a 404, so the
// host does not expose files from the working directory.
func (h *handler) page(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		writeError(w, http.StatusNotFound, "not_found", "only / is served")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(web.IndexHTML)
}

type createRequest struct {
	OperationID string `json:"operation_id"`
}

type inputRequest struct {
	OperationID  string `json:"operation_id"`
	PremiseBasis string `json:"premise_basis,omitempty"`
	ContentText  string `json:"content_text"`
}

// creationResponse is the local answer to POST /api/sessions. State is the
// authoritative outcome: "accepted" carries a session, "failed" is a definite
// refusal and "unknown" means the session may or may not exist.
type creationResponse struct {
	OperationID string `json:"operation_id"`
	State       string `json:"state"`
	SessionID   string `json:"session_id,omitempty"`
	CreatedAt   string `json:"created_at,omitempty"`
	Replayed    bool   `json:"replayed,omitempty"`
	LastError   string `json:"last_error,omitempty"`
	Error       string `json:"error,omitempty"`
}

// sessionView is one directory entry plus what this client knows locally.
type sessionView struct {
	SessionID string     `json:"session_id"`
	CreatedAt string     `json:"created_at"`
	Local     *localView `json:"local"`
}

// localView is the recovered local state of one session. Inputs is always a
// list, so the page can tell "none known" from "not read".
type localView struct {
	CreateOperationID string               `json:"create_operation_id,omitempty"`
	CreatedAt         string               `json:"created_at,omitempty"`
	Inputs            []client.InputRecord `json:"inputs"`
	Error             string               `json:"error,omitempty"`
}

type listResponse struct {
	Sessions   []sessionView `json:"sessions"`
	NextCursor string        `json:"next_cursor,omitempty"`
	HasMore    bool          `json:"has_more"`
	// Unresolved is read from the bounded local index, never guessed from the
	// Agent list. It is always a list so an empty index is distinguishable from
	// a failed read.
	Unresolved      []client.CreationRecord `json:"unresolved_creations"`
	UnresolvedError string                  `json:"unresolved_creations_error,omitempty"`
}

type sessionResponse struct {
	State     string     `json:"state"`
	SessionID string     `json:"session_id,omitempty"`
	CreatedAt string     `json:"created_at,omitempty"`
	Detail    string     `json:"detail,omitempty"`
	Local     *localView `json:"local,omitempty"`
}

type inputResponse struct {
	OperationID string          `json:"operation_id"`
	State       string          `json:"state"`
	Receipt     json.RawMessage `json:"receipt,omitempty"`
	LastError   string          `json:"last_error,omitempty"`
	Detail      string          `json:"detail,omitempty"`
	Error       string          `json:"error,omitempty"`
}

type lookupResponse struct {
	Kind    string              `json:"kind"`
	Outcome string              `json:"outcome"`
	Receipt json.RawMessage     `json:"receipt,omitempty"`
	Session *client.SessionInfo `json:"session,omitempty"`
	Gap     string              `json:"gap,omitempty"`
	Refusal string              `json:"refusal,omitempty"`
	Detail  string              `json:"detail,omitempty"`
}

// createSession stores the creation identity, forwards it, and returns the
// durable state. Reusing the operation id is safe: the client never issues a
// second creation request for an identity it has already marked as sent.
func (h *handler) createSession(w http.ResponseWriter, r *http.Request) {
	var req createRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	operationID := strings.TrimSpace(req.OperationID)
	if operationID == "" {
		id, err := newOperationID()
		if err != nil {
			writeError(w, http.StatusInternalServerError, "internal", "cannot generate an operation id")
			return
		}
		operationID = id
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	rec, err := h.sessions.Create(r.Context(), operationID)
	resp := creationResponse{OperationID: operationID, State: string(rec.State), SessionID: rec.SessionID, LastError: rec.LastError}
	if err != nil {
		resp.Error = err.Error()
		if rec.State != client.StateAccepted {
			// No request was issued, or the outcome could not be recorded. An
			// index failure on a pending/empty record proves zero sends; a
			// sent/unknown record keeps its honest state.
			if errors.Is(err, client.ErrCreationIndexFull) && (rec.State == "" || rec.State == client.StatePending) {
				resp.State = "not-sent"
				writeJSON(w, http.StatusInsufficientStorage, resp)
				return
			}
			if rec.State == "" || rec.State == client.StatePending {
				resp.State = "not-sent"
			}
			writeJSON(w, http.StatusInternalServerError, resp)
			return
		}
	}
	switch rec.State {
	case client.StateAccepted:
		writeJSON(w, http.StatusOK, resp)
	case client.StateFailed:
		writeJSON(w, http.StatusConflict, resp)
	default:
		// 202 is not success: the body state is "unknown" and the page must
		// reconcile the same identity rather than create a new one.
		writeJSON(w, http.StatusAccepted, resp)
	}
}

// listSessions forwards one bounded Agent page and merges only the local state
// of those session ids. It never scans the client store.
func (h *handler) listSessions(w http.ResponseWriter, r *http.Request) {
	limit := 0
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 200 {
			writeError(w, http.StatusBadRequest, "invalid_request", "limit must be an integer in [1,200]")
			return
		}
		limit = n
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	result, err := h.host.ListSessions(r.Context(), limit, r.URL.Query().Get("cursor"))
	if err != nil {
		writeError(w, http.StatusBadGateway, "agent_unreachable", err.Error())
		return
	}
	if result.Kind != client.SessionListOK {
		detail := result.Detail
		if result.Refusal != "" {
			detail = "refused: " + result.Refusal
		}
		writeJSON(w, http.StatusBadGateway, sessionResponse{State: "indeterminate", Detail: detail})
		return
	}
	out := listResponse{Sessions: make([]sessionView, 0, len(result.Page.Sessions)), NextCursor: result.Page.NextCursor, HasMore: result.Page.HasMore}
	for _, s := range result.Page.Sessions {
		out.Sessions = append(out.Sessions, sessionView{SessionID: s.SessionID, CreatedAt: s.CreatedAt, Local: h.localView(s.SessionID)})
	}
	unresolved, unresolvedErr := h.sessions.Unresolved()
	if unresolvedErr != nil {
		out.UnresolvedError = unresolvedErr.Error()
	}
	if unresolved == nil {
		unresolved = []client.CreationRecord{}
	}
	out.Unresolved = unresolved
	writeJSON(w, http.StatusOK, out)
}

// getSession reads one session from the Agent and returns the recovered local
// state even when the Agent reports a gap: the gap and local facts are both
// shown, not merged into a false success.
func (h *handler) getSession(w http.ResponseWriter, r *http.Request) {
	sessionID := r.PathValue("id")

	h.mu.Lock()
	defer h.mu.Unlock()
	result, err := h.host.GetSession(r.Context(), sessionID)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, sessionResponse{State: "indeterminate", Detail: err.Error(), Local: h.localView(sessionID)})
		return
	}
	local := h.localView(sessionID)
	switch result.Kind {
	case client.SessionReadFound:
		writeJSON(w, http.StatusOK, sessionResponse{State: "found", SessionID: result.Session.SessionID, CreatedAt: result.Session.CreatedAt, Local: local})
	case client.SessionReadGap:
		writeJSON(w, http.StatusNotFound, sessionResponse{State: "gap", Detail: result.Gap, Local: local})
	case client.SessionReadRefused:
		writeJSON(w, http.StatusForbidden, sessionResponse{State: "refused", Detail: result.Refusal, Local: local})
	default:
		writeJSON(w, http.StatusBadGateway, sessionResponse{State: "indeterminate", Detail: result.Detail, Local: local})
	}
}

// sendInput records the input operation in the session index before the
// existing Sender stores and sends it. The Sender owns the association state
// machine; this handler only mirrors its terminal state into the index.
func (h *handler) sendInput(w http.ResponseWriter, r *http.Request) {
	sessionID := r.PathValue("id")
	var req inputRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	operationID := strings.TrimSpace(req.OperationID)
	if operationID == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "operation_id is required; a generated id could not be reconciled after a reload")
		return
	}
	if req.ContentText == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "content_text is required")
		return
	}
	premiseBasis := req.PremiseBasis
	if premiseBasis == "" {
		premiseBasis = devPremiseBasis
	}

	if !validSessionSegment(sessionID) {
		writeError(w, http.StatusBadRequest, "invalid_request", "session id must be one path segment")
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	// Refuse an operation already bound to another session before writing a
	// pending entry into this session's index. The single-host lock and h.mu make
	// this pre-check reliable; the post-Send check below remains as a guard.
	if existing, found, err := h.sender.Association(operationID); err != nil {
		writeError(w, http.StatusInternalServerError, "local_state_unreadable", err.Error()+"; no request was issued")
		return
	} else if found && existing.SessionID != "" && existing.SessionID != sessionID {
		writeError(w, http.StatusConflict, "association_conflict", "this operation id belongs to another session")
		return
	}

	if _, err := h.journal.NoteInput(sessionID, operationID, client.StatePending, ""); err != nil {
		writeError(w, http.StatusInternalServerError, "local_state_not_durable", err.Error()+"; no request was issued")
		return
	}

	assoc, sendErr := h.sender.Send(r.Context(), client.SendRequest{
		OperationID:  operationID,
		SessionID:    sessionID,
		TargetAgent:  agentLabel,
		TargetScope:  scopeLabel,
		PremiseBasis: premiseBasis,
		ContentText:  req.ContentText,
	})
	if sendErr != nil && assoc.SessionID != "" && assoc.SessionID != sessionID {
		writeError(w, http.StatusConflict, "association_conflict", "this operation id belongs to another session")
		return
	}

	resp := inputResponse{OperationID: operationID, State: string(assoc.State), Receipt: assoc.Receipt, LastError: assoc.LastError}
	if sendErr != nil {
		resp.Error = sendErr.Error()
	}
	if errors.Is(sendErr, client.ErrNotSent) {
		// The sender proved zero sends, even when a pending record exists.
		resp.State = "not-sent"
		writeJSON(w, http.StatusInternalServerError, resp)
		return
	}
	if assoc.State == "" {
		resp.State = "not-sent"
		writeJSON(w, http.StatusInternalServerError, resp)
		return
	}
	if _, err := h.journal.NoteInput(sessionID, operationID, assoc.State, assoc.LastError); err != nil {
		resp.Error = "local state not recorded: " + err.Error()
		writeJSON(w, http.StatusInternalServerError, resp)
		return
	}

	switch {
	case assoc.State == client.StateAccepted:
		writeJSON(w, http.StatusOK, resp)
	case assoc.State == client.StateFailed:
		writeJSON(w, http.StatusConflict, resp)
	default:
		writeJSON(w, http.StatusAccepted, resp)
	}
}

// reconcileCreation recovers one unresolved creation by its original identity.
// It never posts a creation request: the lifecycle method only performs the
// creation-identity lookup, so this route cannot create a second session.
func (h *handler) reconcileCreation(w http.ResponseWriter, r *http.Request) {
	operationID := strings.TrimSpace(r.PathValue("id"))
	if operationID == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "operation id is required")
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	rec, err := h.sessions.Reconcile(r.Context(), operationID)
	resp := creationResponse{OperationID: operationID, State: string(rec.State), SessionID: rec.SessionID, CreatedAt: rec.CreatedAt, LastError: rec.LastError}
	if err != nil {
		resp.Error = err.Error()
		if errors.Is(err, client.ErrNoCreationRecord) {
			writeJSON(w, http.StatusNotFound, resp)
			return
		}
		if rec.State == "" || rec.State == client.StatePending {
			resp.State = "not-sent"
		}
		writeJSON(w, http.StatusInternalServerError, resp)
		return
	}
	switch rec.State {
	case client.StateAccepted:
		writeJSON(w, http.StatusOK, resp)
	case client.StateFailed:
		writeJSON(w, http.StatusConflict, resp)
	default:
		writeJSON(w, http.StatusAccepted, resp)
	}
}

// lookup forwards one original-identity lookup. It is read-only on both sides:
// it never creates a session and never resends an input.
func (h *handler) lookup(w http.ResponseWriter, r *http.Request) {
	kind := r.URL.Query().Get("kind")
	operationID := strings.TrimSpace(r.URL.Query().Get("id"))
	if kind == "" || operationID == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "kind and id are required")
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	switch kind {
	case "session-input":
		result, err := h.host.Lookup(r.Context(), operationID)
		if err != nil {
			writeError(w, http.StatusBadGateway, "agent_unreachable", err.Error())
			return
		}
		resp := lookupResponse{Kind: kind}
		switch result.Kind {
		case client.LookupFound:
			resp.Outcome, resp.Receipt = "found", result.Receipt
		case client.LookupGap:
			resp.Outcome, resp.Gap = "gap", result.Gap
		case client.LookupRefused:
			resp.Outcome, resp.Refusal = "refused", result.Refusal
		default:
			resp.Outcome, resp.Detail = "indeterminate", result.Detail
		}
		writeJSON(w, http.StatusOK, resp)
	case "session-create":
		result, err := h.host.LookupSessionCreation(r.Context(), operationID)
		if err != nil {
			writeError(w, http.StatusBadGateway, "agent_unreachable", err.Error())
			return
		}
		resp := lookupResponse{Kind: kind}
		switch result.Kind {
		case client.SessionReadFound:
			resp.Outcome, resp.Session = "found", &result.Session
		case client.SessionReadGap:
			resp.Outcome, resp.Gap = "gap", result.Gap
		case client.SessionReadRefused:
			resp.Outcome, resp.Refusal = "refused", result.Refusal
		default:
			resp.Outcome, resp.Detail = "indeterminate", result.Detail
		}
		writeJSON(w, http.StatusOK, resp)
	default:
		writeError(w, http.StatusBadRequest, "unsupported_kind", "kind must be session-input or session-create")
	}
}

// localView reads the deterministic state:v1:<session_id> key. A read failure
// is reported in the view instead of being shown as "no local state".
func (h *handler) localView(sessionID string) *localView {
	st, found, err := h.journal.LoadSession(sessionID)
	if err != nil {
		return &localView{Inputs: []client.InputRecord{}, Error: err.Error()}
	}
	if !found {
		return nil
	}
	inputs := st.Inputs
	if inputs == nil {
		inputs = []client.InputRecord{}
	}
	return &localView{CreateOperationID: st.CreateOperationID, CreatedAt: st.CreatedAt, Inputs: inputs}
}

// validSessionSegment rejects a session id that could change a request target
// or a store key shape instead of naming exactly one segment.
func validSessionSegment(id string) bool {
	if id == "" || id == "." || id == ".." {
		return false
	}
	return !strings.ContainsAny(id, "/\\") && strings.IndexFunc(id, unicode.IsControl) < 0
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

func writeError(w http.ResponseWriter, status int, code, detail string) {
	writeJSON(w, status, map[string]string{"state": "error", "error": code, "detail": detail})
}
