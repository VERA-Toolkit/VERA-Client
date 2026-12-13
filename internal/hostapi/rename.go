// SPDX-License-Identifier: Apache-2.0

package hostapi

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	client "github.com/VERA-Toolkit/VERA-Client"
)

// renameRequest is the whole body of PATCH /api/sessions/{id}. Only the title
// and the optional compare-and-swap precondition are accepted; the scope and
// the title source are the Agent's to derive, never the caller's to assert.
type renameRequest struct {
	Title           string          `json:"title"`
	ExpectedVersion json.RawMessage `json:"expected_version"`
}

// renameResponse is the renamed branch. The session object is the Agent's title
// metadata passed through: session_id, title, title_source, title_version,
// title_updated_at and created_at.
type renameResponse struct {
	Outcome string                   `json:"outcome"`
	Session *client.SessionTitleInfo `json:"session"`
}

// renameGapResponse is the unknown/cross-scope branch. The Agent answers 200
// gap with no session object, so the page cannot tell the two cases apart.
type renameGapResponse struct {
	Outcome string          `json:"outcome"`
	Gap     *client.GapInfo `json:"gap"`
}

// renameSession proxies one title update to the Agent and maps its answer
// as-is: renamed, the closed refusal classes (including
// conflict/title_version_mismatch), the gap branch, and an honest technical
// unknown. The title and the expected version are validated locally first, so
// an unusable request never reaches the Agent; nothing is stored locally, so
// there is no local title to roll back or fake on the server side.
func (h *handler) renameSession(w http.ResponseWriter, r *http.Request) {
	if rejectSelfAssertedQuery(w, r) {
		return
	}
	sessionID, title, expectedVersion, ok := parseRenameRequest(w, r)
	if !ok {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	sessionID, ok = h.resolveRenameSession(w, sessionID)
	if !ok {
		return
	}
	h.forwardRename(w, r, sessionID, title, expectedVersion)
}

// parseRenameRequest validates everything the host can decide without touching
// the store or the Agent: the path segment, the body shape, the title rule and
// the precondition's int32 range.
func parseRenameRequest(w http.ResponseWriter, r *http.Request) (string, string, *int32, bool) {
	sessionID := r.PathValue("id")
	if !validSessionSegment(sessionID) {
		writeRefused(w, http.StatusBadRequest, "invalid", "invalid_session_id")
		return "", "", nil, false
	}
	var req renameRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeRefused(w, http.StatusBadRequest, "invalid", "invalid_json")
		return "", "", nil, false
	}
	if err := client.ValidateSessionTitle(req.Title); err != nil {
		writeRefused(w, http.StatusBadRequest, "invalid", "invalid_title")
		return "", "", nil, false
	}
	expectedVersion, ok := parseExpectedVersion(req.ExpectedVersion)
	if !ok {
		writeRefused(w, http.StatusBadRequest, "invalid", "invalid_expected_version")
		return "", "", nil, false
	}
	return sessionID, req.Title, expectedVersion, true
}

// resolveRenameSession maps an unbound draft to a local refusal and a bound
// draft to the session it formed. The caller holds h.mu.
func (h *handler) resolveRenameSession(w http.ResponseWriter, sessionID string) (string, bool) {
	draft, found, err := h.drafts.LoadDraft(sessionID)
	if err != nil {
		writeTechnicalUnknown(w, http.StatusServiceUnavailable, "storage")
		return "", false
	}
	if !found {
		return sessionID, true
	}
	if !draft.Bound() {
		writeRefused(w, http.StatusBadRequest, "invalid", "draft_not_renamable")
		return "", false
	}
	return draft.BoundSessionID(), true
}

// forwardRename sends the validated request with the pinned instance and maps
// the answer. The caller holds h.mu.
func (h *handler) forwardRename(w http.ResponseWriter, r *http.Request, sessionID, title string, expectedVersion *int32) {
	if !h.ensureAgentInstance(r.Context()) {
		writeRefused(w, http.StatusBadGateway, "unavailable", "agent_instance_not_pinned")
		return
	}
	result, err := h.host.RenameSession(r.Context(), sessionID, title, expectedVersion)
	if err != nil {
		writeTechnicalUnknown(w, http.StatusBadGateway, "agent-unreachable")
		return
	}
	switch result.Kind {
	case client.RenameSucceeded:
		session := result.Session
		writeJSON(w, http.StatusOK, renameResponse{Outcome: "renamed", Session: &session})
	case client.RenameGap:
		writeJSON(w, http.StatusOK, renameGapResponse{Outcome: "gap", Gap: result.Gap})
	case client.RenameRefused:
		h.writeRenameRefusal(w, result.Refusal)
	default:
		// The Agent's 503 storage answer is a preflight failure that wrote
		// nothing; every other technical failure is an unknown outcome.
		if result.UnknownStage == "storage" {
			writeTechnicalUnknown(w, http.StatusServiceUnavailable, "storage")
			return
		}
		writeTechnicalUnknown(w, http.StatusBadGateway, "agent-unreachable")
	}
}

// writeRenameRefusal keeps the closed refusal code/reason and maps an instance
// mismatch to the L2 fail-closed 502.
func (h *handler) writeRenameRefusal(w http.ResponseWriter, refusal *client.Refusal) {
	if client.AgentInstanceMismatch(refusal) {
		writeRefused(w, http.StatusBadGateway, "unavailable", "agent_instance_changed")
		return
	}
	code, reason := "invalid", ""
	if refusal != nil {
		if refusal.Code != "" {
			code = refusal.Code
		}
		reason = refusal.Reason
	}
	writeRefused(w, refusalStatus(code), code, reason)
}

// parseExpectedVersion validates the optional compare-and-swap precondition at
// the host boundary. The Agent accepts only a non-negative 32-bit integer, so a
// negative, fractional, exponent-form or out-of-range literal is a local 400
// instead of a backend-specific upstream answer. null and an absent field both
// mean "unconditional".
func parseExpectedVersion(raw json.RawMessage) (*int32, bool) {
	text := strings.TrimSpace(string(raw))
	if text == "" || text == "null" {
		return nil, true
	}
	if strings.HasPrefix(text, "-") || strings.ContainsAny(text, ".eE+") {
		return nil, false
	}
	n, err := strconv.ParseUint(text, 10, 31)
	if err != nil {
		return nil, false
	}
	version := int32(n)
	return &version, true
}
