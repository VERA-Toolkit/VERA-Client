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

// The input-content read seam is the Client's half of the Agent's
// GET /sessions/{session_id}/inputs route. It is read-only: it forwards the
// authenticated scope the host already fixed and never admits, resends,
// reconciles or stores an input body. The Agent remains the only authority for
// user text; this client reads it for display and keeps it nowhere.
//
// The answer is one bounded page of admitted inputs in acceptance order. Each
// entry is passed through verbatim, so a field the Agent adds later (for
// example a truncation marker for a body above its single-entry bound) reaches
// the page unchanged instead of being dropped here.

// InputListKind classifies one input-content read.
type InputListKind uint8

const (
	// InputListOK means the Agent returned one readable input page.
	InputListOK InputListKind = iota + 1
	// InputListGap means the Agent has no visible session for the reference. A
	// gap never proves the session or its inputs never existed in another
	// scope.
	InputListGap
	// InputListRefused means the Agent refused the read for a domain reason.
	InputListRefused
	// InputListIndeterminate means the answer proves neither a page nor a gap.
	InputListIndeterminate
)

// InputListResult is the classified outcome of one input-content read. Inputs
// is the Agent's own array (verbatim) and is set only for InputListOK; it is
// never synthesized, so an empty list stays distinguishable from a failed read.
type InputListResult struct {
	Kind         InputListKind
	Inputs       json.RawMessage
	Gap          *GapInfo
	Refusal      *Refusal
	UnknownStage string
	Detail       string
}

// inputListEnvelope covers the listed, gap and refused branches of the read.
type inputListEnvelope struct {
	Outcome string          `json:"outcome"`
	Inputs  json.RawMessage `json:"inputs"`
	Gap     *GapInfo        `json:"gap"`
	Refusal *Refusal        `json:"refusal"`
	Stage   string          `json:"stage"`
}

// refusalWire keeps the refusal branch usable by the shared classifier.
func (e inputListEnvelope) refusalWire() wireEnvelope {
	return wireEnvelope{Outcome: e.Outcome, Refusal: e.Refusal}
}

// stageWire keeps the technical stage usable by the shared classifier.
func (e inputListEnvelope) stageWire() wireEnvelope {
	return wireEnvelope{Stage: e.Stage}
}

// ListSessionInputs reads one bounded page of the inputs the Agent admitted to
// one session. limit 0 means the Agent's default (50); the Agent caps a page at
// 200. The call carries the fixed Agent instance id and never has a side
// effect: a read failure is returned as such, never as an empty page.
func (c *HostClient) ListSessionInputs(ctx context.Context, sessionID string, limit int) (InputListResult, error) {
	if err := validatePathSegment("session id", sessionID); err != nil {
		return InputListResult{}, err
	}
	if limit < 0 || limit > 200 {
		return InputListResult{}, fmt.Errorf("client sender: input list limit %d is outside 1..200", limit)
	}
	query := url.Values{}
	if limit > 0 {
		query.Set("limit", strconv.Itoa(limit))
	}
	status, raw, err := c.do(ctx, http.MethodGet, c.endpoint("/sessions/"+sessionID+"/inputs", query), nil, true)
	if err != nil {
		return InputListResult{}, err
	}
	return classifyInputList(status, raw), nil
}

// classifyInputList maps one input-content answer: a listed page, a gap, a
// refusal or an indeterminate result. A 2xx body whose inputs field is missing,
// null or not an array is indeterminate; it is never read as an empty list.
func classifyInputList(status int, raw []byte) InputListResult {
	var env inputListEnvelope
	_ = json.Unmarshal(raw, &env)
	if status >= 200 && status < 300 {
		switch env.Outcome {
		case "listed":
			var entries []json.RawMessage
			if len(env.Inputs) == 0 || json.Unmarshal(env.Inputs, &entries) != nil || entries == nil {
				return InputListResult{Kind: InputListIndeterminate, Detail: "missing_input_list"}
			}
			return InputListResult{Kind: InputListOK, Inputs: env.Inputs}
		case "gap":
			if env.Gap == nil {
				return InputListResult{Kind: InputListIndeterminate, Detail: "gap_without_reason"}
			}
			return InputListResult{Kind: InputListGap, Gap: env.Gap}
		}
		return InputListResult{Kind: InputListIndeterminate, Detail: "missing_input_list"}
	}
	if ref, refused := classifyRefusal(status, env.refusalWire()); refused {
		return InputListResult{Kind: InputListRefused, Refusal: ref}
	}
	return InputListResult{
		Kind:         InputListIndeterminate,
		UnknownStage: unknownStage(status, env.stageWire()),
		Detail:       statusCategory(status),
	}
}
