// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
)

// hostKindSessionCreate is the operation kind of an independent empty-session
// creation. It is the same local placeholder the development host fixes, not a
// frozen wire value.
const hostKindSessionCreate = "session-create"

// CreateKind classifies one session-creation attempt by what this client can
// prove.
type CreateKind uint8

const (
	// CreateAccepted means the host returned a session (created or replayed).
	CreateAccepted CreateKind = iota + 1
	// CreateRefused means the host returned a definite domain refusal; no
	// session exists for the identity.
	CreateRefused
	// CreateIndeterminate means the answer does not prove a session was not
	// created: a technical failure, an unreadable body or an unexpected status.
	CreateIndeterminate
)

// SessionInfo is one session fact returned by the development host. It is kept
// verbatim instead of being restated as a client-side session model.
type SessionInfo struct {
	SessionID string `json:"session_id"`
	CreatedAt string `json:"created_at"`
}

// CreateResult is the classified outcome of one creation attempt. Exactly one
// branch is used: Session and Replayed for CreateAccepted, Refusal for
// CreateRefused, Detail otherwise.
type CreateResult struct {
	Kind     CreateKind
	Session  SessionInfo
	Replayed bool
	Refusal  string
	Detail   string
}

// SessionReadKind classifies one session read (by id or by creation identity).
type SessionReadKind uint8

const (
	// SessionReadFound means the host returned one session.
	SessionReadFound SessionReadKind = iota + 1
	// SessionReadGap means the host has no visible session for the request. A
	// gap never proves the session was not created in another scope.
	SessionReadGap
	// SessionReadRefused means the host refused the query for a domain reason.
	SessionReadRefused
	// SessionReadIndeterminate means the answer could not be classified.
	SessionReadIndeterminate
)

// SessionReadResult is the classified outcome of one session read.
type SessionReadResult struct {
	Kind    SessionReadKind
	Session SessionInfo
	Gap     string
	Refusal string
	Detail  string
}

// SessionPage is one classified page of the session directory. Sessions is
// always non-nil for a successful page, so an empty list stays distinguishable
// from a failed read.
type SessionPage struct {
	Sessions   []SessionInfo
	NextCursor string
	HasMore    bool
}

// SessionListKind classifies one directory page.
type SessionListKind uint8

const (
	SessionListOK SessionListKind = iota + 1
	SessionListRefused
	SessionListIndeterminate
)

// SessionListResult is the classified outcome of one directory page.
type SessionListResult struct {
	Kind    SessionListKind
	Page    SessionPage
	Refusal string
	Detail  string
}

// The session-directory routes are the three of the development host's frozen
// five-route set that this client adds for the local web host. They use the
// same HostClient, timeout, bounded read and loopback rule as Admit/Lookup.

// CreateSession posts one independent empty-session creation. The operation id
// is the whole identity: reusing it is an idempotent replay and never creates a
// second session.
func (c *HostClient) CreateSession(ctx context.Context, operationID string) (CreateResult, error) {
	if err := validateLabel("operation id", operationID); err != nil {
		return CreateResult{}, err
	}
	body, err := json.Marshal(createSessionBody{
		ContractVersion: hostContractVersion,
		OperationID:     operationID,
	})
	if err != nil {
		return CreateResult{}, fmt.Errorf("client sender: encode session creation: %w", err)
	}
	status, raw, err := c.do(ctx, http.MethodPost, c.endpoint("/sessions", nil), body)
	if err != nil {
		return CreateResult{}, err
	}
	return classifyCreate(status, raw), nil
}

// ListSessions reads one bounded page of the session directory. limit 0 means
// the host's default; cursor is the host's opaque value from a previous page.
func (c *HostClient) ListSessions(ctx context.Context, limit int, cursor string) (SessionListResult, error) {
	query := url.Values{}
	if limit > 0 {
		query.Set("limit", strconv.Itoa(limit))
	}
	if cursor != "" {
		query.Set("cursor", cursor)
	}
	status, raw, err := c.do(ctx, http.MethodGet, c.endpoint("/sessions", query), nil)
	if err != nil {
		return SessionListResult{}, err
	}
	return classifySessionList(status, raw), nil
}

// GetSession reads one session by id.
func (c *HostClient) GetSession(ctx context.Context, sessionID string) (SessionReadResult, error) {
	if err := validatePathSegment("session id", sessionID); err != nil {
		return SessionReadResult{}, err
	}
	status, raw, err := c.do(ctx, http.MethodGet, c.endpoint("/sessions/"+sessionID, nil), nil)
	if err != nil {
		return SessionReadResult{}, err
	}
	return classifySessionRead(status, raw), nil
}

// LookupSessionCreation asks the host which session an original creation
// operation produced. It never creates a session or resends anything.
func (c *HostClient) LookupSessionCreation(ctx context.Context, operationID string) (SessionReadResult, error) {
	if err := validateLabel("operation id", operationID); err != nil {
		return SessionReadResult{}, err
	}
	status, raw, err := c.do(ctx, http.MethodGet, c.endpoint("/lookup", url.Values{
		"version": {hostContractVersion},
		"kind":    {hostKindSessionCreate},
		"id":      {operationID},
	}), nil)
	if err != nil {
		return SessionReadResult{}, err
	}
	return classifyCreationLookup(status, raw), nil
}

// classifyCreate maps one creation answer to a session, a definite refusal or
// an indeterminate outcome. A 2xx answer without a usable session is
// indeterminate, never a silent success.
func classifyCreate(status int, raw []byte) CreateResult {
	if status >= 200 && status < 300 {
		var ok sessionResponseBody
		if json.Unmarshal(raw, &ok) == nil && ok.SessionID != "" {
			return CreateResult{
				Kind:     CreateAccepted,
				Session:  SessionInfo{SessionID: ok.SessionID, CreatedAt: ok.CreatedAt},
				Replayed: ok.Replayed,
			}
		}
		return CreateResult{
			Kind:   CreateIndeterminate,
			Detail: fmt.Sprintf("status %d without a session id", status),
		}
	}
	var failure errorBody
	_ = json.Unmarshal(raw, &failure)
	if label, refused := refusalFor(status, failure); refused {
		return CreateResult{Kind: CreateRefused, Refusal: label}
	}
	return CreateResult{
		Kind:   CreateIndeterminate,
		Detail: fmt.Sprintf("status %d: %s", status, oneLine(string(raw))),
	}
}

// classifySessionList maps one directory answer. An empty sessions array is a
// valid page; a 2xx body without the field is indeterminate.
func classifySessionList(status int, raw []byte) SessionListResult {
	if status >= 200 && status < 300 {
		var page listSessionsBody
		if err := json.Unmarshal(raw, &page); err == nil && page.Sessions != nil {
			out := SessionPage{Sessions: make([]SessionInfo, 0, len(page.Sessions)), NextCursor: page.NextCursor, HasMore: page.HasMore}
			for _, s := range page.Sessions {
				if s.SessionID == "" {
					return SessionListResult{Kind: SessionListIndeterminate, Detail: "page contains a session without an id"}
				}
				out.Sessions = append(out.Sessions, SessionInfo{SessionID: s.SessionID, CreatedAt: s.CreatedAt})
			}
			return SessionListResult{Kind: SessionListOK, Page: out}
		}
		return SessionListResult{
			Kind:   SessionListIndeterminate,
			Detail: fmt.Sprintf("status %d without a session list", status),
		}
	}
	var failure errorBody
	_ = json.Unmarshal(raw, &failure)
	if label, refused := refusalFor(status, failure); refused {
		return SessionListResult{Kind: SessionListRefused, Refusal: label}
	}
	return SessionListResult{
		Kind:   SessionListIndeterminate,
		Detail: fmt.Sprintf("status %d: %s", status, oneLine(string(raw))),
	}
}

// classifySessionRead maps one single-session answer: a found session, a gap,
// a refusal or an indeterminate result.
func classifySessionRead(status int, raw []byte) SessionReadResult {
	if status >= 200 && status < 300 {
		var ok sessionResponseBody
		if json.Unmarshal(raw, &ok) == nil && ok.SessionID != "" {
			return SessionReadResult{Kind: SessionReadFound, Session: SessionInfo{SessionID: ok.SessionID, CreatedAt: ok.CreatedAt}}
		}
		return SessionReadResult{Kind: SessionReadIndeterminate, Detail: "found without a session id"}
	}
	var resp sessionLookupBody
	if json.Unmarshal(raw, &resp) == nil {
		if resp.Gap != nil {
			return SessionReadResult{Kind: SessionReadGap, Gap: oneLine(resp.Gap.Reason + "/" + resp.Gap.Scope)}
		}
	}
	var failure errorBody
	_ = json.Unmarshal(raw, &failure)
	if label, refused := refusalFor(status, failure); refused {
		return SessionReadResult{Kind: SessionReadRefused, Refusal: label}
	}
	return SessionReadResult{
		Kind:   SessionReadIndeterminate,
		Detail: fmt.Sprintf("status %d: %s", status, oneLine(string(raw))),
	}
}

// classifyCreationLookup maps one creation-identity lookup answer. A found
// answer without a session is indeterminate, not "not created".
func classifyCreationLookup(status int, raw []byte) SessionReadResult {
	var resp sessionLookupBody
	_ = json.Unmarshal(raw, &resp)
	if resp.Found {
		if resp.Session != nil && resp.Session.SessionID != "" {
			return SessionReadResult{Kind: SessionReadFound, Session: SessionInfo{
				SessionID: resp.Session.SessionID,
				CreatedAt: resp.Session.CreatedAt,
			}}
		}
		return SessionReadResult{Kind: SessionReadIndeterminate, Detail: "found without a session"}
	}
	if resp.Gap != nil {
		return SessionReadResult{Kind: SessionReadGap, Gap: oneLine(resp.Gap.Reason + "/" + resp.Gap.Scope)}
	}
	failure := errorBody{Error: resp.Error, Reason: resp.Reason}
	if label, refused := refusalFor(status, failure); refused {
		return SessionReadResult{Kind: SessionReadRefused, Refusal: label}
	}
	return SessionReadResult{
		Kind:   SessionReadIndeterminate,
		Detail: fmt.Sprintf("status %d: %s", status, oneLine(string(raw))),
	}
}

// createSessionBody is the whole body of POST /sessions.
type createSessionBody struct {
	ContractVersion string `json:"contract_version"`
	OperationID     string `json:"operation_id"`
}

// sessionResponseBody covers both a created session and a single-session read.
type sessionResponseBody struct {
	SessionID string `json:"session_id"`
	CreatedAt string `json:"created_at"`
	Replayed  bool   `json:"replayed,omitempty"`
}

// listSessionsBody is one directory page. Sessions stays nil when the field is
// absent, so an unreadable body is not mistaken for an empty page.
type listSessionsBody struct {
	Sessions   []sessionResponseBody `json:"sessions"`
	NextCursor string                `json:"next_cursor,omitempty"`
	HasMore    bool                  `json:"has_more"`
}

// sessionLookupBody covers the found, gap and refusal branches of a
// session-create lookup.
type sessionLookupBody struct {
	Found   bool                 `json:"found"`
	Session *sessionResponseBody `json:"session,omitempty"`
	Gap     *gapBody             `json:"gap,omitempty"`
	Error   string               `json:"error"`
	Reason  string               `json:"reason"`
}
