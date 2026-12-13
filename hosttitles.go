// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxSessionTitleCodePoints is the Agent's title bound: a title is 1-80 Unicode
// code points, so one emoji or CJK character counts once rather than by bytes.
const MaxSessionTitleCodePoints = 80

// ValidateSessionTitle checks the rename contract before one byte is sent.
//
// The Agent trims surrounding whitespace and then requires 1-80 code points
// without control characters. This client is deliberately stricter: it sends
// the title exactly as given, so surrounding whitespace is refused instead of
// being silently trimmed, and U+2028/U+2029 are refused because they render as
// line breaks even though they are not Unicode control characters. The page
// trims the input before it calls this, so a normal edit never hits the rule.
func ValidateSessionTitle(title string) error {
	switch {
	case title == "":
		return fmt.Errorf("client sender: session title is empty")
	case title != strings.TrimSpace(title):
		return fmt.Errorf("client sender: session title must not start or end with whitespace")
	case strings.IndexFunc(title, sessionTitleForbiddenRune) >= 0:
		return fmt.Errorf("client sender: session title must be one line without control characters")
	case utf8.RuneCountInString(title) > MaxSessionTitleCodePoints:
		return fmt.Errorf("client sender: session title is longer than %d code points", MaxSessionTitleCodePoints)
	}
	return nil
}

// sessionTitleForbiddenRune reports a rune that would break the single-line
// rule. Control characters cover newline, carriage return, tab and NUL;
// U+2028/U+2029 are the two Unicode line/paragraph separators.
func sessionTitleForbiddenRune(r rune) bool {
	return unicode.IsControl(r) || r == '\u2028' || r == '\u2029'
}

// RenameKind classifies one session-title update attempt.
type RenameKind uint8

const (
	// RenameSucceeded means the Agent stored the new title and returned the
	// session's title metadata.
	RenameSucceeded RenameKind = iota + 1
	// RenameGap means the Agent has no visible session for the request or
	// cannot read it (200 gap). A gap never proves a title was not changed in
	// another scope, so a caller must not report it as a definite failure.
	RenameGap
	// RenameRefused means the Agent returned a definite 4xx refusal; nothing
	// was written.
	RenameRefused
	// RenameIndeterminate means the answer cannot prove the rename happened or
	// did not happen.
	RenameIndeterminate
)

// SessionTitleInfo is the session fact of a rename answer. The rename response
// is the only surface that returns the title metadata; list and single-session
// reads keep their existing shapes.
type SessionTitleInfo struct {
	SessionID      string `json:"session_id"`
	Title          string `json:"title"`
	TitleSource    string `json:"title_source"`
	TitleVersion   int32  `json:"title_version"`
	TitleUpdatedAt string `json:"title_updated_at"`
	CreatedAt      string `json:"created_at"`
}

// RenameResult is the classified outcome of one rename. Exactly one branch is
// used: Session for RenameSucceeded, Gap for RenameGap, Refusal for
// RenameRefused, and UnknownStage or Detail otherwise.
type RenameResult struct {
	Kind         RenameKind
	Session      SessionTitleInfo
	Gap          *GapInfo
	Refusal      *Refusal
	UnknownStage string
	Detail       string
}

// renameSessionBody is the whole body of PATCH /sessions/{id}. It carries no
// scope and no contract version: the Agent fixes both and validates the title
// itself.
type renameSessionBody struct {
	Title           string `json:"title"`
	ExpectedVersion *int32 `json:"expected_version,omitempty"`
}

// renameEnvelope covers the renamed, gap, refused and technical branches of one
// rename answer. The session shape is the rename-only title metadata.
type renameEnvelope struct {
	Outcome string            `json:"outcome"`
	Session *SessionTitleInfo `json:"session"`
	Refusal *Refusal          `json:"refusal"`
	Gap     *GapInfo          `json:"gap"`
	Stage   string            `json:"stage"`
	Unknown *wireUnknown      `json:"unknown"`
}

// RenameSession sends one PATCH /sessions/{id}. A nil expectedVersion is an
// unconditional update; a non-nil one is a compare-and-swap precondition, and
// version 0 is a real value that is sent. The title is validated before the
// request is built, so an invalid title never reaches the Agent.
func (c *HostClient) RenameSession(ctx context.Context, sessionID, title string, expectedVersion *int32) (RenameResult, error) {
	if err := validatePathSegment("session id", sessionID); err != nil {
		return RenameResult{}, err
	}
	if err := ValidateSessionTitle(title); err != nil {
		return RenameResult{}, err
	}
	body, err := json.Marshal(renameSessionBody{Title: title, ExpectedVersion: expectedVersion})
	if err != nil {
		return RenameResult{}, fmt.Errorf("client sender: encode session rename: %w", err)
	}
	status, raw, err := c.do(ctx, http.MethodPatch, c.endpoint("/sessions/"+sessionID, nil), body, true)
	if err != nil {
		return RenameResult{}, err
	}
	result := classifyRename(status, raw)
	if result.Kind == RenameSucceeded && result.Session.SessionID != sessionID {
		// A session fact for another id never proves this rename. It stays an
		// honest unknown, exactly like a mismatched receipt.
		return RenameResult{Kind: RenameIndeterminate, UnknownStage: "commit", Detail: "session_identity_mismatch"}, nil
	}
	return result, nil
}

// classifyRename maps one rename answer to a stored title, a gap, a definite
// refusal or an indeterminate outcome. A 2xx answer without the renamed branch
// or without a session id/title is indeterminate, never a silent success.
func classifyRename(status int, raw []byte) RenameResult {
	var env renameEnvelope
	_ = json.Unmarshal(raw, &env)
	if status >= 200 && status < 300 {
		switch env.Outcome {
		case "renamed":
			if env.Session == nil || env.Session.SessionID == "" || env.Session.Title == "" {
				return RenameResult{Kind: RenameIndeterminate, Detail: "renamed_without_session"}
			}
			return RenameResult{Kind: RenameSucceeded, Session: *env.Session}
		case "gap":
			if env.Gap == nil {
				return RenameResult{Kind: RenameIndeterminate, Detail: "gap_without_reason"}
			}
			return RenameResult{Kind: RenameGap, Gap: env.Gap}
		}
		return RenameResult{Kind: RenameIndeterminate, Detail: "missing_rename_branch"}
	}
	if ref, refused := classifyRefusal(status, wireEnvelope{Outcome: env.Outcome, Refusal: env.Refusal}); refused {
		return RenameResult{Kind: RenameRefused, Refusal: ref}
	}
	stage := unknownStage(status, wireEnvelope{Stage: env.Stage, Unknown: env.Unknown})
	return RenameResult{Kind: RenameIndeterminate, UnknownStage: stage, Detail: statusCategory(status)}
}
