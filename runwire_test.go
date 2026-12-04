// SPDX-License-Identifier: Apache-2.0

package client

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// m1Request is one request an M1 fake Agent received.
type m1Request struct {
	method string
	path   string
	query  url.Values
	header http.Header
	body   []byte
}

// m1Host is a scripted Agent development host for the M1 routes.
type m1Host struct {
	mu       sync.Mutex
	requests []m1Request
	srv      *httptest.Server
}

func newM1Host(t *testing.T, handler func(w http.ResponseWriter, r *http.Request, body []byte)) *m1Host {
	t.Helper()
	h := &m1Host{}
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		h.mu.Lock()
		h.requests = append(h.requests, m1Request{
			method: r.Method,
			path:   r.URL.Path,
			query:  r.URL.Query(),
			header: r.Header.Clone(),
			body:   raw,
		})
		h.mu.Unlock()
		handler(w, r, raw)
	}))
	t.Cleanup(h.srv.Close)
	return h
}

func (h *m1Host) client(t *testing.T) *HostClient {
	t.Helper()
	c, err := NewHostClient(h.srv.URL)
	if err != nil {
		t.Fatalf("NewHostClient: %v", err)
	}
	c.PinAgentInstance("agent-test-1")
	return c
}

func (h *m1Host) last(t *testing.T) m1Request {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.requests) == 0 {
		t.Fatal("no request reached the fake Agent")
	}
	return h.requests[len(h.requests)-1]
}

func (h *m1Host) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.requests)
}

func writeM1JSON(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

const (
	m1TurnJSON    = `{"turn_id":"t1","run_id":"r1","session_id":"s1","input_operation_id":"in1","state":"turn-started","created_at":"2026-01-01T00:00:00Z","started_at":"2026-01-01T00:00:01Z","ended_at":null,"summary":""}`
	m1MessageJSON = `{"run_id":"r1","message_id":"m1","role":"assistant","state":"completed","text":"hello","digest":"sha256:aa","length":5,"created_at":"2026-01-01T00:00:02Z","completed_at":"2026-01-01T00:00:03Z"}`
)

func TestStartTurnWire(t *testing.T) {
	var reply string
	host := newM1Host(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.Method != http.MethodPost || r.URL.Path != "/sessions/s1/turns" {
			t.Errorf("unexpected route %s %s", r.Method, r.URL.Path)
		}
		writeM1JSON(w, http.StatusCreated, reply)
	})
	client := host.client(t)

	reply = `{"outcome":"started","turn":` + m1TurnJSON + `}`
	result, err := client.StartTurn(t.Context(), "s1", "op-1", "in1")
	if err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	if result.Kind != TurnStartStarted || result.Replayed {
		t.Fatalf("result = %+v, want started and not replayed", result)
	}
	if result.Turn.RunID != "r1" || result.Turn.TurnID != "t1" || result.Turn.InputOperationID != "in1" {
		t.Fatalf("turn = %+v", result.Turn)
	}
	req := host.last(t)
	if got := req.header.Get(agentInstanceHeader); got != "agent-test-1" {
		t.Fatalf("instance header = %q", got)
	}
	var sent startTurnBody
	if err := json.Unmarshal(req.body, &sent); err != nil {
		t.Fatalf("decode request body: %v", err)
	}
	if sent.OperationID != "op-1" || sent.InputOperationID != "in1" {
		t.Fatalf("request body = %+v", sent)
	}
	if strings.Contains(string(req.body), "content_text") {
		t.Fatalf("turn start must not carry content text: %s", req.body)
	}

	reply = `{"outcome":"replayed","turn":` + m1TurnJSON + `}`
	result, err = client.StartTurn(t.Context(), "s1", "op-1", "in1")
	if err != nil {
		t.Fatalf("StartTurn replay: %v", err)
	}
	if result.Kind != TurnStartStarted || !result.Replayed {
		t.Fatalf("replay result = %+v", result)
	}
}

func TestStartTurnClassification(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		want   TurnStartKind
		stage  string
		detail string
	}{
		{"conflict", http.StatusConflict, `{"outcome":"refused","refusal":{"code":"conflict","reason":"operation_mismatch"}}`, TurnStartRefused, "", ""},
		{"denied", http.StatusForbidden, `{"outcome":"refused","refusal":{"code":"denied"}}`, TurnStartRefused, "", ""},
		{"storage", http.StatusServiceUnavailable, `{"outcome":"unknown","stage":"storage"}`, TurnStartIndeterminate, "storage", ""},
		{"missing turn", http.StatusCreated, `{"outcome":"started"}`, TurnStartIndeterminate, "", "missing_turn"},
		{"missing run", http.StatusCreated, `{"outcome":"started","turn":{"turn_id":"t1"}}`, TurnStartIndeterminate, "", "missing_turn_identity"},
		{"wrong input", http.StatusCreated, `{"outcome":"started","turn":{"turn_id":"t1","run_id":"r1","input_operation_id":"other"}}`, TurnStartIndeterminate, "", "turn_input_mismatch"},
		{"bad state", http.StatusCreated, `{"outcome":"started","turn":{"turn_id":"t1","run_id":"r1","state":"exploded"}}`, TurnStartIndeterminate, "", "unexpected_turn_state"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			host := newM1Host(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
				writeM1JSON(w, tt.status, tt.body)
			})
			result, err := host.client(t).StartTurn(t.Context(), "s1", "op-1", "in1")
			if err != nil {
				t.Fatalf("StartTurn: %v", err)
			}
			if result.Kind != tt.want {
				t.Fatalf("kind = %v, want %v (%+v)", result.Kind, tt.want, result)
			}
			if tt.stage != "" && result.UnknownStage != tt.stage {
				t.Fatalf("stage = %q, want %q", result.UnknownStage, tt.stage)
			}
			if tt.detail != "" && result.Detail != tt.detail {
				t.Fatalf("detail = %q, want %q", result.Detail, tt.detail)
			}
		})
	}
}

func TestStartTurnRejectsUnsafeIDsWithoutSending(t *testing.T) {
	host := newM1Host(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		t.Errorf("unsafe id must not be sent")
	})
	client := host.client(t)
	if _, err := client.StartTurn(t.Context(), "../s1", "op-1", "in1"); err == nil {
		t.Fatal("unsafe session id accepted")
	}
	if _, err := client.StartTurn(t.Context(), "s1", "", "in1"); err == nil {
		t.Fatal("empty operation id accepted")
	}
	if host.count() != 0 {
		t.Fatalf("fake Agent received %d requests", host.count())
	}
}

func TestStopRunWire(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		want   StopKind
		wantSt RunState
	}{
		{"requested", http.StatusAccepted, `{"outcome":"stop-requested","run":{"run_id":"r1","state":"stopping"}}`, StopRequested, RunStateStopping},
		{"stopped", http.StatusOK, `{"outcome":"stopped","run":{"run_id":"r1","state":"stopped"}}`, StopStopped, RunStateStopped},
		{"already", http.StatusOK, `{"outcome":"already-finished","run":{"run_id":"r1","state":"completed"}}`, StopAlreadyFinished, RunStateCompleted},
		{"unknown", http.StatusAccepted, `{"outcome":"stop-unknown","run":{"run_id":"r1","state":"unknown"}}`, StopUnknownOutcome, RunStateUnknown},
		{"gap", http.StatusOK, `{"outcome":"gap","gap":{"reason":"unknown","scope":"run"}}`, StopGap, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			host := newM1Host(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
				if r.Method != http.MethodPost || r.URL.Path != "/runs/r1/stop" {
					t.Errorf("unexpected route %s %s", r.Method, r.URL.Path)
				}
				writeM1JSON(w, tt.status, tt.body)
			})
			result, err := host.client(t).StopRun(t.Context(), "r1", "stop-op-1")
			if err != nil {
				t.Fatalf("StopRun: %v", err)
			}
			if result.Kind != tt.want {
				t.Fatalf("kind = %v, want %v (%+v)", result.Kind, tt.want, result)
			}
			if result.State != tt.wantSt {
				t.Fatalf("state = %q, want %q", result.State, tt.wantSt)
			}
			if result.RunID != "r1" || result.OperationID != "stop-op-1" {
				t.Fatalf("result identity = %+v", result)
			}
			var sent stopRunBody
			if err := json.Unmarshal(host.last(t).body, &sent); err != nil || sent.OperationID != "stop-op-1" {
				t.Fatalf("request body = %s (%v)", host.last(t).body, err)
			}
		})
	}
}

func TestStopRunRefusalAndUnknown(t *testing.T) {
	host := newM1Host(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		writeM1JSON(w, http.StatusBadRequest, `{"outcome":"refused","refusal":{"code":"invalid","reason":"invalid_operation_id"}}`)
	})
	result, err := host.client(t).StopRun(t.Context(), "r1", "op-1")
	if err != nil {
		t.Fatalf("StopRun: %v", err)
	}
	if result.Kind != StopRefused || result.Refusal == nil || result.Refusal.Code != "invalid" {
		t.Fatalf("result = %+v", result)
	}

	host = newM1Host(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		writeM1JSON(w, http.StatusBadGateway, `{"outcome":"unknown","stage":"storage"}`)
	})
	result, err = host.client(t).StopRun(t.Context(), "r1", "op-1")
	if err != nil {
		t.Fatalf("StopRun: %v", err)
	}
	if result.Kind != StopIndeterminate || result.UnknownStage != "storage" {
		t.Fatalf("result = %+v", result)
	}
}

func TestGetRunWire(t *testing.T) {
	host := newM1Host(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.Method != http.MethodGet || r.URL.Path != "/runs/r1" {
			t.Errorf("unexpected route %s %s", r.Method, r.URL.Path)
		}
		writeM1JSON(w, http.StatusOK, `{"outcome":"found","turn":`+m1TurnJSON+`,"messages":[`+m1MessageJSON+`]}`)
	})
	result, err := host.client(t).GetRun(t.Context(), "r1")
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if result.Kind != RunReadFound || result.Turn.RunID != "r1" || result.Turn.State != RunStateTurnStarted {
		t.Fatalf("result = %+v", result)
	}
	if len(result.Messages) != 1 || result.Messages[0].Text != "hello" || result.Messages[0].MessageID != "m1" {
		t.Fatalf("messages = %+v", result.Messages)
	}
	if got := host.last(t).header.Get(agentInstanceHeader); got != "agent-test-1" {
		t.Fatalf("instance header = %q", got)
	}
}

func TestGetRunClassification(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		want   RunReadKind
		detail string
	}{
		{"gap", http.StatusOK, `{"outcome":"gap","gap":{"reason":"unknown","scope":"run"}}`, RunReadGap, ""},
		{"missing turn", http.StatusOK, `{"outcome":"found"}`, RunReadIndeterminate, "found_without_turn"},
		{"refused", http.StatusForbidden, `{"outcome":"refused","refusal":{"code":"denied"}}`, RunReadRefused, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			host := newM1Host(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
				writeM1JSON(w, tt.status, tt.body)
			})
			result, err := host.client(t).GetRun(t.Context(), "r1")
			if err != nil {
				t.Fatalf("GetRun: %v", err)
			}
			if result.Kind != tt.want {
				t.Fatalf("kind = %v, want %v", result.Kind, tt.want)
			}
			if tt.detail != "" && result.Detail != tt.detail {
				t.Fatalf("detail = %q, want %q", result.Detail, tt.detail)
			}
		})
	}
}

func TestListTurnsWire(t *testing.T) {
	listed := `{"outcome":"listed","turns":[{"turn":` + m1TurnJSON + `,"messages":[` + m1MessageJSON + `]}],"has_more":true,"next_cursor":"cur-2"}`
	host := newM1Host(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.Method != http.MethodGet || r.URL.Path != "/sessions/s1/turns" {
			t.Errorf("unexpected route %s %s", r.Method, r.URL.Path)
		}
		writeM1JSON(w, http.StatusOK, listed)
	})
	result, err := host.client(t).ListTurns(t.Context(), "s1", 2, "cur-1")
	if err != nil {
		t.Fatalf("ListTurns: %v", err)
	}
	if result.Kind != TurnListOK || len(result.Page.Turns) != 1 || !result.Page.HasMore || result.Page.NextCursor != "cur-2" {
		t.Fatalf("result = %+v", result)
	}
	if len(result.Page.Turns[0].Messages) != 1 || result.Page.Turns[0].Messages[0].Digest != "sha256:aa" {
		t.Fatalf("messages = %+v", result.Page.Turns[0].Messages)
	}
	req := host.last(t)
	if got := req.query.Get("limit"); got != "2" {
		t.Fatalf("limit query = %q", got)
	}
	if got := req.query.Get("cursor"); got != "cur-1" {
		t.Fatalf("cursor query = %q", got)
	}
}

func TestListTurnsEmptyAndRejects(t *testing.T) {
	host := newM1Host(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		writeM1JSON(w, http.StatusOK, `{"outcome":"listed","turns":[],"has_more":false}`)
	})
	result, err := host.client(t).ListTurns(t.Context(), "s1", 0, "")
	if err != nil {
		t.Fatalf("ListTurns: %v", err)
	}
	if result.Kind != TurnListOK || result.Page.Turns == nil || len(result.Page.Turns) != 0 {
		t.Fatalf("result = %+v", result)
	}
	if _, err := host.client(t).ListTurns(t.Context(), "s1", 201, ""); err == nil {
		t.Fatal("limit above 200 accepted")
	}
}

func TestListTurnsClassification(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		want   TurnListKind
	}{
		{"missing turns", http.StatusOK, `{"outcome":"listed"}`, TurnListIndeterminate},
		{"refused", http.StatusForbidden, `{"outcome":"refused","refusal":{"code":"denied"}}`, TurnListRefused},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			host := newM1Host(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
				writeM1JSON(w, tt.status, tt.body)
			})
			result, err := host.client(t).ListTurns(t.Context(), "s1", 0, "")
			if err != nil {
				t.Fatalf("ListTurns: %v", err)
			}
			if result.Kind != tt.want {
				t.Fatalf("kind = %v, want %v", result.Kind, tt.want)
			}
		})
	}
}

func TestM1RoutesRefuseToSendWithoutInstance(t *testing.T) {
	host := newM1Host(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		t.Errorf("request sent without a pinned instance")
	})
	client, err := NewHostClient(host.srv.URL)
	if err != nil {
		t.Fatalf("NewHostClient: %v", err)
	}
	if _, err := client.StartTurn(t.Context(), "s1", "op-1", "in1"); err != ErrAgentInstanceUnpinned {
		t.Fatalf("StartTurn error = %v", err)
	}
	if _, err := client.StopRun(t.Context(), "r1", "op-1"); err != ErrAgentInstanceUnpinned {
		t.Fatalf("StopRun error = %v", err)
	}
	if _, err := client.GetRun(t.Context(), "r1"); err != ErrAgentInstanceUnpinned {
		t.Fatalf("GetRun error = %v", err)
	}
	if _, err := client.ListTurns(t.Context(), "s1", 0, ""); err != ErrAgentInstanceUnpinned {
		t.Fatalf("ListTurns error = %v", err)
	}
	if _, err := client.OpenRunStream(t.Context(), "r1", 0, ""); err != ErrAgentInstanceUnpinned {
		t.Fatalf("OpenRunStream error = %v", err)
	}
	if host.count() != 0 {
		t.Fatalf("fake Agent received %d requests", host.count())
	}
}
