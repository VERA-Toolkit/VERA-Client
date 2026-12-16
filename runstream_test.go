// SPDX-License-Identifier: Apache-2.0

package client

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

// m1Event renders one run event envelope.
func m1Event(seq int64, typ, payload string) string {
	return fmt.Sprintf(`{"event_id":"r1:%d","run_id":"r1","turn_id":"t1","seq":%d,"type":%q,"at":"2026-01-01T00:00:00Z","payload":%s}`, seq, seq, typ, payload)
}

// sseFrame renders one SSE frame with the bare seq as its id.
func m1SSEFrame(name string, seq int64, data string) string {
	return fmt.Sprintf("id: %d\nevent: %s\ndata: %s\n\n", seq, name, data)
}

// serveSSE writes the given frames as an event stream.
func serveSSE(w http.ResponseWriter, frames ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	for _, frame := range frames {
		_, _ = io.WriteString(w, frame)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}
}

func openStream(t *testing.T, host *m1Host, runID string, afterSeq int64, lastEventID string) *RunStream {
	t.Helper()
	result, err := host.client(t).OpenRunStream(t.Context(), runID, afterSeq, lastEventID)
	if err != nil {
		t.Fatalf("OpenRunStream: %v", err)
	}
	if result.Kind != StreamOpenOpened {
		t.Fatalf("stream did not open: %+v", result)
	}
	t.Cleanup(func() { _ = result.Stream.Close() })
	return result.Stream
}

func readEvents(t *testing.T, stream *RunStream) []RunEvent {
	t.Helper()
	var events []RunEvent
	for {
		item, err := stream.Next()
		if errors.Is(err, io.EOF) {
			return events
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		if item.Kind != StreamItemEvent {
			t.Fatalf("unexpected stream item %+v", item)
		}
		events = append(events, item.Event)
	}
}

func TestRunStreamOrderedDedupedTerminal(t *testing.T) {
	host := newM1Host(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if got := r.Header.Get(agentInstanceHeader); got != "agent-test-1" {
			t.Errorf("instance header = %q", got)
		}
		if !isEventStream(r.Header.Get("Accept")) {
			t.Errorf("Accept = %q", r.Header.Get("Accept"))
		}
		if got := r.URL.Query().Get("after_seq"); got != "" {
			t.Errorf("first open must not carry after_seq, got %q", got)
		}
		serveSSE(w,
			": heartbeat\n\n",
			m1SSEFrame("turn.started", 1, m1Event(1, "turn.started", `{"turn_id":"t1"}`)),
			m1SSEFrame("message.started", 2, m1Event(2, "message.started", `{"message_id":"m1"}`)),
			m1SSEFrame("message.started", 2, m1Event(2, "message.started", `{"message_id":"m1"}`)),
			m1SSEFrame("message.delta", 3, m1Event(3, "message.delta", `{"message_id":"m1","text":"hello"}`)),
			m1SSEFrame("turn.completed", 4, m1Event(4, "turn.completed", `{"outcome":"completed","reason":"completed"}`)),
		)
	})
	stream := openStream(t, host, "r1", 0, "")
	events := readEvents(t, stream)
	if len(events) != 4 {
		t.Fatalf("events = %d, want 4 (duplicate dropped): %+v", len(events), events)
	}
	want := []RunEventType{RunEventTurnStarted, RunEventMessageStarted, RunEventMessageDelta, RunEventTurnCompleted}
	for i, typ := range want {
		if events[i].Type != typ || events[i].Seq != int64(i+1) {
			t.Fatalf("event %d = %+v, want %s seq %d", i, events[i], typ, i+1)
		}
	}
	if !stream.TerminalSeen() || stream.LastSeq() != 4 || stream.Truncated() {
		t.Fatalf("terminal=%v last=%d truncated=%v", stream.TerminalSeen(), stream.LastSeq(), stream.Truncated())
	}
	if events[3].EventID != "r1:4" {
		t.Fatalf("event id = %q", events[3].EventID)
	}
}

// The M2 tool settlements are ordinary run facts, not protocol violations. A
// closed event-type table used to reject them as ErrStreamProtocol, which killed
// the live stream before any tool row could be rendered.
func TestRunStreamForwardsToolSettlements(t *testing.T) {
	const callPayload = `{"tool_call_id":"call-1","tool":"read_file","tool_disposition":"executed","output_bytes":12}`
	const batchPayload = `{"batch_id":"b-1","round":1,"calls":1,"executed":1,"dispositions":{"executed":1}}`
	host := newM1Host(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		serveSSE(w,
			m1SSEFrame("turn.started", 1, m1Event(1, "turn.started", `{"turn_id":"t1"}`)),
			m1SSEFrame("tool_call.settled", 2, m1Event(2, "tool_call.settled", callPayload)),
			m1SSEFrame("tool_batch.settled", 3, m1Event(3, "tool_batch.settled", batchPayload)),
			m1SSEFrame("turn.completed", 4, m1Event(4, "turn.completed", `{"outcome":"completed"}`)),
		)
	})
	stream := openStream(t, host, "r1", 0, "")
	events := readEvents(t, stream)
	if len(events) != 4 {
		t.Fatalf("events = %d, want 4: %+v", len(events), events)
	}
	if events[1].Type != RunEventToolCallSettled {
		t.Fatalf("event 2 type = %q, want %q", events[1].Type, RunEventToolCallSettled)
	}
	if events[2].Type != RunEventToolBatchSettled {
		t.Fatalf("event 3 type = %q, want %q", events[2].Type, RunEventToolBatchSettled)
	}
	if string(events[1].Payload) != callPayload {
		t.Fatalf("call payload = %s, want %s", events[1].Payload, callPayload)
	}
	if string(events[2].Payload) != batchPayload {
		t.Fatalf("batch payload = %s, want %s", events[2].Payload, batchPayload)
	}
	if events[1].Type.Terminal() || events[2].Type.Terminal() {
		t.Fatal("a tool settlement must not be terminal")
	}
	if !stream.TerminalSeen() || stream.Truncated() {
		t.Fatalf("terminal=%v truncated=%v", stream.TerminalSeen(), stream.Truncated())
	}
}

func TestRunStreamResumePoint(t *testing.T) {
	tests := []struct {
		name        string
		afterSeq    int64
		lastEventID string
		wantAfter   string
	}{
		{"explicit after seq", 2, "", "2"},
		{"last event id only", 0, "2", "2"},
		{"explicit wins when later", 5, "3", "5"},
		{"header wins when later", 0, "run-1:5", "5"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			start, err := strconv.ParseInt(tt.wantAfter, 10, 64)
			if err != nil {
				t.Fatalf("bad test table: %v", err)
			}
			host := newM1Host(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
				if got := r.URL.Query().Get("after_seq"); got != tt.wantAfter {
					t.Errorf("after_seq = %q, want %q", got, tt.wantAfter)
				}
				if got := r.Header.Get("Last-Event-ID"); got != tt.wantAfter {
					t.Errorf("Last-Event-ID = %q, want %q", got, tt.wantAfter)
				}
				serveSSE(w,
					m1SSEFrame("message.delta", start+1, m1Event(start+1, "message.delta", `{}`)),
					m1SSEFrame("turn.completed", start+2, m1Event(start+2, "turn.completed", `{"outcome":"completed"}`)),
				)
			})
			stream := openStream(t, host, "r1", tt.afterSeq, tt.lastEventID)
			events := readEvents(t, stream)
			if len(events) != 2 || events[0].Seq != start+1 || events[1].Seq != start+2 {
				t.Fatalf("events = %+v", events)
			}
		})
	}
}

func TestRunStreamDedupesReplay(t *testing.T) {
	host := newM1Host(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		serveSSE(w,
			m1SSEFrame("turn.started", 1, m1Event(1, "turn.started", `{}`)),
			m1SSEFrame("message.started", 2, m1Event(2, "message.started", `{}`)),
			m1SSEFrame("message.delta", 3, m1Event(3, "message.delta", `{}`)),
			m1SSEFrame("turn.completed", 4, m1Event(4, "turn.completed", `{}`)),
		)
	})
	// A resume at 2 replays 1 and 2; both are stale and must be dropped.
	stream := openStream(t, host, "r1", 2, "")
	events := readEvents(t, stream)
	if len(events) != 2 || events[0].Seq != 3 || events[1].Seq != 4 {
		t.Fatalf("events = %+v", events)
	}
}

func TestRunStreamGap(t *testing.T) {
	host := newM1Host(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		serveSSE(w,
			m1SSEFrame("turn.started", 1, m1Event(1, "turn.started", `{}`)),
			m1SSEFrame("message.delta", 2, m1Event(2, "message.delta", `{}`)),
			m1SSEFrame("turn.completed", 4, m1Event(4, "turn.completed", `{}`)),
		)
	})
	stream := openStream(t, host, "r1", 0, "")
	var got []RunEvent
	for {
		item, err := stream.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		if item.Kind == StreamItemGap {
			if item.ExpectedSeq != 3 || item.GotSeq != 4 {
				t.Fatalf("gap item = %+v", item)
			}
			break
		}
		got = append(got, item.Event)
	}
	if len(got) != 2 || !stream.GapDetected() || stream.LastSeq() != 2 {
		t.Fatalf("events=%d gap=%v last=%d", len(got), stream.GapDetected(), stream.LastSeq())
	}
}

func TestRunStreamTruncated(t *testing.T) {
	host := newM1Host(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		serveSSE(w,
			m1SSEFrame("turn.started", 1, m1Event(1, "turn.started", `{}`)),
			m1SSEFrame("message.delta", 2, m1Event(2, "message.delta", `{}`)),
		)
	})
	stream := openStream(t, host, "r1", 0, "")
	events := readEvents(t, stream)
	if len(events) != 2 {
		t.Fatalf("events = %+v", events)
	}
	if stream.TerminalSeen() || !stream.Truncated() {
		t.Fatalf("terminal=%v truncated=%v", stream.TerminalSeen(), stream.Truncated())
	}
}

func TestRunStreamResumeUnavailableAnswers(t *testing.T) {
	const body = `{"outcome":"resume_unavailable","snapshot_required":true,"after_seq":3}`
	tests := []struct {
		name   string
		status int
	}{
		{"conflict", http.StatusConflict},
		{"ok json", http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			host := newM1Host(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
				writeM1JSON(w, tt.status, body)
			})
			result, err := host.client(t).OpenRunStream(t.Context(), "r1", 3, "")
			if err != nil {
				t.Fatalf("OpenRunStream: %v", err)
			}
			if result.Kind != StreamOpenResumeUnavailable || !result.SnapshotRequired || result.AfterSeq != 3 {
				t.Fatalf("result = %+v", result)
			}
		})
	}
}

func TestRunStreamResumeUnavailableInStream(t *testing.T) {
	host := newM1Host(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		serveSSE(w,
			m1SSEFrame("turn.started", 1, m1Event(1, "turn.started", `{}`)),
			"event: resume_unavailable\ndata: {\"snapshot_required\":true}\n\n",
		)
	})
	stream := openStream(t, host, "r1", 0, "")
	first, err := stream.Next()
	if err != nil || first.Kind != StreamItemEvent {
		t.Fatalf("first item = %+v (%v)", first, err)
	}
	second, err := stream.Next()
	if err != nil || second.Kind != StreamItemResumeUnavailable {
		t.Fatalf("second item = %+v (%v)", second, err)
	}
	if !stream.ResumeUnavailable() || stream.Truncated() {
		t.Fatalf("resume=%v truncated=%v", stream.ResumeUnavailable(), stream.Truncated())
	}
}

func TestRunStreamOpenRefusedAndUnknown(t *testing.T) {
	host := newM1Host(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		writeM1JSON(w, http.StatusForbidden, `{"outcome":"refused","refusal":{"code":"denied"}}`)
	})
	result, err := host.client(t).OpenRunStream(t.Context(), "r1", 0, "")
	if err != nil {
		t.Fatalf("OpenRunStream: %v", err)
	}
	if result.Kind != StreamOpenRefused || result.Refusal == nil || result.Refusal.Code != "denied" {
		t.Fatalf("result = %+v", result)
	}

	host = newM1Host(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		writeM1JSON(w, http.StatusInternalServerError, `{"outcome":"unknown","stage":"storage"}`)
	})
	result, err = host.client(t).OpenRunStream(t.Context(), "r1", 0, "")
	if err != nil {
		t.Fatalf("OpenRunStream: %v", err)
	}
	if result.Kind != StreamOpenIndeterminate || result.UnknownStage != "storage" {
		t.Fatalf("result = %+v", result)
	}
}

func TestRunStreamProtocolErrors(t *testing.T) {
	tests := []struct {
		name    string
		frame   string
		wantErr string
	}{
		{
			"wrong run",
			m1SSEFrame("turn.started", 1, `{"event_id":"other:1","run_id":"other","turn_id":"t1","seq":1,"type":"turn.started","at":"2026-01-01T00:00:00Z","payload":{}}`),
			"names run",
		},
		{
			"zero seq",
			m1SSEFrame("turn.started", 0, `{"event_id":"r1:0","run_id":"r1","turn_id":"t1","seq":0,"type":"turn.started","at":"2026-01-01T00:00:00Z","payload":{}}`),
			"must be positive",
		},
		{"bad json", m1SSEFrame("turn.started", 1, `not-json`), "not a JSON object"},
		{"mismatched name", m1SSEFrame("message.delta", 1, m1Event(1, "turn.started", `{}`)), "frame event name"},
		{
			"missing turn id",
			m1SSEFrame("turn.started", 1, `{"event_id":"r1:1","run_id":"r1","seq":1,"type":"turn.started","at":"2026-01-01T00:00:00Z","payload":{}}`),
			"turn_id",
		},
		{
			"bad timestamp",
			m1SSEFrame("turn.started", 1, `{"event_id":"r1:1","run_id":"r1","turn_id":"t1","seq":1,"type":"turn.started","at":"not-a-time","payload":{}}`),
			"RFC 3339",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			host := newM1Host(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
				serveSSE(w, tt.frame)
			})
			stream := openStream(t, host, "r1", 0, "")
			_, err := stream.Next()
			if !errors.Is(err, ErrStreamProtocol) {
				t.Fatalf("error = %v, want ErrStreamProtocol", err)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %v, want the %q branch", err, tt.wantErr)
			}
		})
	}
}

func TestRunStreamCloseIsIdempotent(t *testing.T) {
	host := newM1Host(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		serveSSE(w, m1SSEFrame("turn.completed", 1, m1Event(1, "turn.completed", `{}`)))
	})
	stream := openStream(t, host, "r1", 0, "")
	if _, err := stream.Next(); err != nil {
		t.Fatalf("read terminal: %v", err)
	}
	if _, err := stream.Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("after terminal Next = %v, want EOF", err)
	}
	if err := stream.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := stream.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestOpenRunStreamTransportFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := srv.URL
	srv.Close()
	client, err := NewHostClient(url)
	if err != nil {
		t.Fatalf("NewHostClient: %v", err)
	}
	client.PinAgentInstance("agent-test-1")
	if _, err := client.OpenRunStream(t.Context(), "r1", 0, ""); !errors.Is(err, ErrAgentUnreachable) {
		t.Fatalf("OpenRunStream error = %v, want ErrAgentUnreachable", err)
	}
}

func TestParseLastEventID(t *testing.T) {
	tests := []struct {
		in   string
		want int64
		ok   bool
	}{
		{"4", 4, true},
		{"run-1:4", 4, true},
		{" 4 ", 4, true},
		{"", 0, false},
		{"-1", 0, false},
		{"nope", 0, false},
	}
	for _, tt := range tests {
		got, ok := parseLastEventID(tt.in)
		if got != tt.want || ok != tt.ok {
			t.Fatalf("parseLastEventID(%q) = (%d,%v), want (%d,%v)", tt.in, got, ok, tt.want, tt.ok)
		}
	}
}
