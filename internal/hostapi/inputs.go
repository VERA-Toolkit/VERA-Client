// SPDX-License-Identifier: Apache-2.0

package hostapi

import (
	"encoding/json"
	"net/http"
	"strconv"

	client "github.com/VERA-Toolkit/VERA-Client"
)

// inputsResponse is the listed branch of GET /api/sessions/{id}/inputs. The
// inputs array is the Agent's own document, passed through verbatim: the page
// needs operation_id/state/created_at/content, and a field the Agent adds later
// (for example a truncation marker) must reach it without this host dropping
// it. The host never rewrites, resolves or caches the text.
type inputsResponse struct {
	Outcome string          `json:"outcome"`
	Inputs  json.RawMessage `json:"inputs,omitempty"`
}

// listInputs proxies one bounded, read-only read of the inputs the Agent
// admitted to the session. It reads no local content, writes nothing, and never
// admits or resends an input. A refused, gapped or failed read keeps its own
// branch: it is never answered as an empty list.
func (h *handler) listInputs(w http.ResponseWriter, r *http.Request) {
	if rejectSelfAssertedQuery(w, r) {
		return
	}
	sessionID := r.PathValue("id")
	if !validSessionSegment(sessionID) {
		writeRefused(w, http.StatusBadRequest, "invalid", "invalid_session_id")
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

	// An unbound draft has no Agent session and therefore no admitted input:
	// that is a known empty page with zero Agent calls, not a failed read.
	draft, found, err := h.drafts.LoadDraft(sessionID)
	if err != nil {
		writeTechnicalUnknown(w, http.StatusServiceUnavailable, "storage")
		return
	}
	if found {
		if !draft.Bound() {
			writeJSON(w, http.StatusOK, inputsResponse{Outcome: "listed", Inputs: json.RawMessage("[]")})
			return
		}
		sessionID = draft.BoundSessionID()
	}

	if !h.ensureAgentInstance(r.Context()) {
		writeRefused(w, http.StatusBadGateway, "unavailable", "agent_instance_not_pinned")
		return
	}
	result, err := h.host.ListSessionInputs(r.Context(), sessionID, limit)
	if err != nil {
		writeTechnicalUnknown(w, http.StatusBadGateway, "agent-unreachable")
		return
	}
	switch result.Kind {
	case client.InputListOK:
		writeJSON(w, http.StatusOK, inputsResponse{Outcome: "listed", Inputs: result.Inputs})
	case client.InputListGap:
		writeJSON(w, http.StatusOK, gapResponse{Outcome: "gap", Gap: result.Gap})
	case client.InputListRefused:
		h.writeAgentRefusal(w, result.Refusal)
	default:
		writeTechnicalUnknown(w, http.StatusBadGateway, "agent-unreachable")
	}
}
