// SPDX-License-Identifier: Apache-2.0

package client

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/VERA-Toolkit/VERA-Core/contracts"
)

// TestRunVocabularyAliasesSharedContracts pins that the client's exported run
// vocabulary is the same type and constant set as the shared contracts package,
// including the two compaction events missing from the old hand-copied table.
func TestRunVocabularyAliasesSharedContracts(t *testing.T) {
	var state RunState = contracts.RunStateCompleted
	var contractState contracts.RunState = RunStateCompleted
	if state != contractState || !state.Terminal() || state.Active() {
		t.Fatalf("RunState alias mismatch: state=%q contract=%q", state, contractState)
	}
	if !RunStateStreaming.Active() || RunStateStreaming.Terminal() {
		t.Fatal("streaming must be a valid active state")
	}

	var eventType RunEventType = contracts.EventContextCompacted
	var contractType contracts.EventType = RunEventContextCompactionFailed
	if eventType != contracts.EventContextCompacted || contractType != contracts.EventContextCompactionFailed {
		t.Fatalf("RunEventType alias mismatch: %q / %q", eventType, contractType)
	}
	all := []RunEventType{
		RunEventTurnStarted, RunEventMessageStarted, RunEventMessageDelta,
		RunEventMessageCompleted, RunEventTurnStopping, RunEventTurnCompleted,
		RunEventTurnStopped, RunEventTurnFailed, RunEventTurnUnknown,
		RunEventToolCallSettled, RunEventToolBatchSettled,
		RunEventContextCompacted, RunEventContextCompactionFailed,
	}
	want := contracts.EventTypes()
	if len(all) != 13 || len(want) != 13 {
		t.Fatalf("event vocabulary sizes: client=%d contracts=%d, want 13 each", len(all), len(want))
	}
	for i := range want {
		if all[i] != want[i] || !all[i].Valid() {
			t.Fatalf("event type %d: client=%q contracts=%q", i, all[i], want[i])
		}
	}
}

// TestRunStreamForwardsCompactionEvents pins that both context-compaction
// events are ordinary non-terminal run facts: they are delivered with their
// payload untouched and the stream keeps reading until the known terminal.
func TestRunStreamForwardsCompactionEvents(t *testing.T) {
	tests := []struct {
		name    string
		typ     RunEventType
		payload string
	}{
		{"compacted", RunEventContextCompacted, `{"outcome":"compacted","prefix_hash":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","snapshot_bytes":2048,"segment":{"id":"derived:0123","kind":"llm-summary-v0","version":"v1","governance_version":"gov-1","base_prefix_hash":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","text":"Summary.","created_at":"2026-01-01T00:00:01Z"}}`},
		{"compaction failed", RunEventContextCompactionFailed, `{"outcome":"failed","reason":"summary_finish_reason_length"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.typ.Terminal() || !tt.typ.Valid() {
				t.Fatalf("%q must be a known non-terminal event", tt.typ)
			}
			host := newM1Host(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
				serveSSE(w,
					m1SSEFrame("turn.started", 1, m1Event(1, "turn.started", `{"turn_id":"t1"}`)),
					m1SSEFrame("message.completed", 2, m1Event(2, "message.completed", `{"message_id":"m1"}`)),
					m1SSEFrame(string(tt.typ), 3, m1Event(3, string(tt.typ), tt.payload)),
					m1SSEFrame("turn.completed", 4, m1Event(4, "turn.completed", `{"outcome":"completed"}`)),
				)
			})
			stream := openStream(t, host, "r1", 0, "")
			events := readEvents(t, stream)
			if len(events) != 4 {
				t.Fatalf("events = %d, want 4: %+v", len(events), events)
			}
			if events[2].Type != tt.typ || string(events[2].Payload) != tt.payload {
				t.Fatalf("compaction event = %+v", events[2])
			}
			if !stream.TerminalSeen() || stream.Truncated() || stream.LastSeq() != 4 {
				t.Fatalf("terminal=%v truncated=%v last=%d", stream.TerminalSeen(), stream.Truncated(), stream.LastSeq())
			}
		})
	}
}

// TestRunStreamUnknownFutureEventPassesThrough pins forward compatibility: a
// non-terminal type this version does not define is delivered untouched, does
// not validate as a known type, does not mark the stream terminal and does not
// stop reading later events.
func TestRunStreamUnknownFutureEventPassesThrough(t *testing.T) {
	const futureType = "future.context_snapshot"
	const futurePayload = `{"schema":"v2","detail":{"nested":[1,2,3]}}`
	host := newM1Host(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		serveSSE(w,
			m1SSEFrame("turn.started", 1, m1Event(1, "turn.started", `{"turn_id":"t1"}`)),
			m1SSEFrame(futureType, 2, m1Event(2, futureType, futurePayload)),
			m1SSEFrame("message.delta", 3, m1Event(3, "message.delta", `{"message_id":"m1","text":"still here"}`)),
			m1SSEFrame("turn.completed", 4, m1Event(4, "turn.completed", `{"outcome":"completed"}`)),
		)
	})
	stream := openStream(t, host, "r1", 0, "")
	var events []RunEvent
	for {
		item, err := stream.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		if item.Kind != StreamItemEvent {
			t.Fatalf("unexpected item %+v", item)
		}
		events = append(events, item.Event)
		if item.Event.Seq == 2 {
			if stream.TerminalSeen() || stream.Truncated() || stream.GapDetected() {
				t.Fatalf("unknown non-terminal ended the stream: terminal=%v truncated=%v gap=%v",
					stream.TerminalSeen(), stream.Truncated(), stream.GapDetected())
			}
		}
	}
	if len(events) != 4 || events[1].Type != RunEventType(futureType) || events[2].Type != RunEventMessageDelta || events[3].Type != RunEventTurnCompleted {
		t.Fatalf("events = %+v", events)
	}
	if events[1].Type.Valid() || events[1].Type.Class() != contracts.EventClassUnknown || events[1].Type.Terminal() {
		t.Fatalf("future type classification = (%v, %v, %v)", events[1].Type.Valid(), events[1].Type.Class(), events[1].Type.Terminal())
	}
	if string(events[1].Payload) != futurePayload {
		t.Fatalf("future payload = %s, want %s", events[1].Payload, futurePayload)
	}
	if !stream.TerminalSeen() || stream.Truncated() || stream.LastSeq() != 4 {
		t.Fatalf("terminal=%v truncated=%v last=%d", stream.TerminalSeen(), stream.Truncated(), stream.LastSeq())
	}
}

// TestRunStreamKnownTerminalEnds pins that each known terminal event ends the
// stream at once: later frames are not delivered and the stream is not
// truncated.
func TestRunStreamKnownTerminalEnds(t *testing.T) {
	terminals := []RunEventType{
		RunEventTurnCompleted, RunEventTurnStopped, RunEventTurnFailed, RunEventTurnUnknown,
	}
	for _, typ := range terminals {
		t.Run(string(typ), func(t *testing.T) {
			if !typ.Valid() || !typ.Terminal() {
				t.Fatalf("%q must be a known terminal event", typ)
			}
			host := newM1Host(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
				serveSSE(w,
					m1SSEFrame(string(typ), 1, m1Event(1, string(typ), `{}`)),
					m1SSEFrame("message.delta", 2, m1Event(2, "message.delta", `{}`)),
				)
			})
			stream := openStream(t, host, "r1", 0, "")
			item, err := stream.Next()
			if err != nil || item.Kind != StreamItemEvent || item.Event.Type != typ {
				t.Fatalf("terminal item = %+v (%v)", item, err)
			}
			if !stream.TerminalSeen() || stream.Truncated() || stream.LastSeq() != 1 {
				t.Fatalf("terminal=%v truncated=%v last=%d", stream.TerminalSeen(), stream.Truncated(), stream.LastSeq())
			}
			if _, err := stream.Next(); !errors.Is(err, io.EOF) {
				t.Fatalf("Next after terminal = %v, want EOF", err)
			}
		})
	}
}

const (
	agentFixtureRunID     = "00000000-0000-4000-8000-00000000103c"
	agentFixtureTurnID    = "00000000-0000-4000-8000-00000000103b"
	agentFixtureSessionID = "00000000-0000-4000-8000-000000001038"
	agentFixtureInputID   = "00000000-0000-4000-8000-000000001039"
	agentFixtureMessageID = "00000000-0000-4000-8000-00000000103d"
)

type agentFixtureEvent struct {
	typ     string
	payload string
}

// agentFixtureEvents mirrors one real Agent run shape: a turn that performs two
// read_file tool rounds, streams and completes one assistant message, appends a
// context.compacted derived segment and ends with turn.completed. The payloads
// use the field names of the Agent runflow event records.
func agentFixtureEvents() []agentFixtureEvent {
	turnStarted := fmt.Sprintf(`{"turn_id":%q,"run_id":%q,"session_id":%q,"input_operation_id":%q}`,
		agentFixtureTurnID, agentFixtureRunID, agentFixtureSessionID, agentFixtureInputID)
	messageStarted := fmt.Sprintf(`{"message_id":%q}`, agentFixtureMessageID)
	delta := func(text string) string {
		return fmt.Sprintf(`{"message_id":%q,"text":%q}`, agentFixtureMessageID, text)
	}
	call1 := `{"tool_call_id":"call-1","tool":"read_file","tool_version":1,"tool_disposition":"executed","output_ref":"tool-output/call-1","output_bytes":12,"batch_id":"batch-1","partial":false,"result":{"tool_call_id":"call-1","tool":"read_file","tool_version":1,"tool_disposition":"executed","output":{"path":"a.txt","bytes":12}}}`
	batch1 := `{"batch_id":"batch-1","round":1,"calls":1,"executed":1,"partial":false,"dispositions":{"executed":1}}`
	call2 := `{"tool_call_id":"call-2","tool":"read_file","tool_version":1,"tool_disposition":"executed","output_ref":"tool-output/call-2","output_bytes":28,"batch_id":"batch-2","partial":false,"result":{"tool_call_id":"call-2","tool":"read_file","tool_version":1,"tool_disposition":"executed","output":{"path":"b.txt","bytes":28}}}`
	batch2 := `{"batch_id":"batch-2","round":2,"calls":1,"executed":1,"partial":false,"dispositions":{"executed":1}}`
	completed := fmt.Sprintf(`{"message_id":%q,"digest":"sha256:415a11fe4adf09711664e685b9db85a54814e1a5582e42fdecfba0b5dd81d44e","length":55}`, agentFixtureMessageID)
	compacted := `{"outcome":"compacted","prefix_hash":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","snapshot_bytes":2048,"segment":{"id":"derived:1111111111111111111111111111111111111111111111111111111111111111","kind":"llm-summary-v0","version":"v1","governance_version":"gov-1","base_prefix_hash":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","text":"Summary of the earlier context.","created_at":"2026-12-16T02:00:01.200Z"}}`
	return []agentFixtureEvent{
		{"turn.started", turnStarted},
		{"message.started", messageStarted},
		{"message.delta", delta("Looking up ")},
		{"tool_call.settled", call1},
		{"tool_batch.settled", batch1},
		{"message.delta", delta("Checking the result. ")},
		{"tool_call.settled", call2},
		{"tool_batch.settled", batch2},
		{"message.delta", delta("All done. ")},
		{"message.delta", delta("Final answer.")},
		{"message.completed", completed},
		{"context.compacted", compacted},
		{"turn.completed", `{"outcome":"completed","reason":"completed"}`},
	}
}

// agentFixtureFrame renders one frame exactly as the Agent devhttp SSE writer
// does: bare seq id, event name equal to the type, full seven-field envelope.
func agentFixtureFrame(seq int64, typ, payload string) string {
	at := time.Date(2026, 12, 16, 2, 0, 0, 0, time.UTC).Add(time.Duration(seq) * 100 * time.Millisecond).Format(time.RFC3339Nano)
	data := fmt.Sprintf(`{"event_id":%q,"run_id":%q,"turn_id":%q,"seq":%d,"type":%q,"at":%q,"payload":%s}`,
		contracts.EventID(agentFixtureRunID, seq), agentFixtureRunID, agentFixtureTurnID, seq, typ, at, payload)
	return fmt.Sprintf("id: %d\nevent: %s\ndata: %s\n\n", seq, typ, data)
}

// TestRunStreamAgentStyleThirteenEventFixture decodes a real Agent-shaped SSE
// stream (turn, message, two tool rounds, compaction and terminal) and compares
// the delivered events field for field with the fixture, including payloads.
func TestRunStreamAgentStyleThirteenEventFixture(t *testing.T) {
	fixture := agentFixtureEvents()
	if len(fixture) != 13 {
		t.Fatalf("fixture events = %d, want 13", len(fixture))
	}
	frames := make([]string, 0, len(fixture))
	for i, ev := range fixture {
		frames = append(frames, agentFixtureFrame(int64(i+1), ev.typ, ev.payload))
	}
	host := newM1Host(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		serveSSE(w, frames...)
	})
	stream := openStream(t, host, agentFixtureRunID, 0, "")
	var got []RunEvent
	for {
		item, err := stream.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Next at seq %d: %v", len(got)+1, err)
		}
		if item.Kind != StreamItemEvent {
			t.Fatalf("unexpected item %+v", item)
		}
		got = append(got, item.Event)
		if item.Event.Type == RunEventContextCompacted {
			if stream.TerminalSeen() || stream.Truncated() {
				t.Fatalf("compaction marked the stream ended: terminal=%v truncated=%v", stream.TerminalSeen(), stream.Truncated())
			}
		}
	}
	if len(got) != len(fixture) {
		t.Fatalf("delivered events = %d, want %d", len(got), len(fixture))
	}
	for i, want := range fixture {
		ev := got[i]
		seq := int64(i + 1)
		if ev.EventID != contracts.EventID(agentFixtureRunID, seq) || ev.RunID != agentFixtureRunID ||
			ev.TurnID != agentFixtureTurnID || ev.Seq != seq || string(ev.Type) != want.typ {
			t.Fatalf("event %d envelope = %+v, want type %q", i+1, ev, want.typ)
		}
		if string(ev.Payload) != want.payload {
			t.Fatalf("event %d payload = %s, want %s", i+1, ev.Payload, want.payload)
		}
		if ev.Type.Terminal() != (i == len(fixture)-1) {
			t.Fatalf("event %d type %q terminal=%v", i+1, ev.Type, ev.Type.Terminal())
		}
	}
	if !stream.TerminalSeen() || stream.Truncated() || stream.GapDetected() || stream.LastSeq() != 13 {
		t.Fatalf("terminal=%v truncated=%v gap=%v last=%d", stream.TerminalSeen(), stream.Truncated(), stream.GapDetected(), stream.LastSeq())
	}
}

// TestRunStreamAgentStyleCompactionFailureFixture covers the other real Agent
// compaction outcome: context.compaction_failed is non-terminal, followed by
// the unchanged turn.completed terminal.
func TestRunStreamAgentStyleCompactionFailureFixture(t *testing.T) {
	payload := `{"outcome":"failed","reason":"summary_finish_reason_content_filter"}`
	frames := []string{
		agentFixtureFrame(1, "turn.started", `{}`),
		agentFixtureFrame(2, "message.completed", `{}`),
		agentFixtureFrame(3, "context.compaction_failed", payload),
		agentFixtureFrame(4, "turn.completed", `{"outcome":"completed","reason":"completed"}`),
	}
	host := newM1Host(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		serveSSE(w, frames...)
	})
	stream := openStream(t, host, agentFixtureRunID, 0, "")
	var got []RunEvent
	for {
		item, err := stream.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		got = append(got, item.Event)
	}
	if len(got) != 4 || got[2].Type != RunEventContextCompactionFailed || string(got[2].Payload) != payload {
		t.Fatalf("events = %+v", got)
	}
	if !stream.TerminalSeen() || stream.Truncated() || stream.LastSeq() != 4 {
		t.Fatalf("terminal=%v truncated=%v last=%d", stream.TerminalSeen(), stream.Truncated(), stream.LastSeq())
	}
}
