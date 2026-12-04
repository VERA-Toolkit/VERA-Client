// SPDX-License-Identifier: Apache-2.0

package client

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// The run event stream is the Client's reader for the Agent's per-run SSE
// stream (GET /runs/{run_id}/events). It owns the parts of the M1 contract that
// must not be left to a display: every event must name this run and carry the
// contract event identity (event_id equal to run_id:seq, with a matching frame
// id), frames are ordered by a positive, strictly increasing per-run seq, a
// duplicate or stale frame is dropped, a seq jump is a gap the caller must
// resynchronise, frame data is bounded while it is read, a terminal event is the
// only end of a run, and an EOF without a terminal event is a truncated
// (unknown) run. It never synthesizes an event identity or a terminal event and
// never re-runs a model or a tool.

// maxSSELineBytes bounds one SSE line. Event data of this batch is small; a
// larger line is a protocol failure, not something to buffer without bound.
const maxSSELineBytes = 256 << 10

// maxSSEDataBytes bounds the data of one frame. The bound is enforced while the
// data lines are appended, before they are joined, so a peer that keeps sending
// "data:" lines without ever dispatching a frame cannot grow a frame past it.
const maxSSEDataBytes = 512 << 10

// maxSSEDataLines bounds the number of data lines in one frame. The byte bound
// alone still lets very many empty data lines grow the line slice, so a frame
// also has a bounded line count.
const maxSSEDataLines = 8 << 10

// ErrStreamProtocol means the Agent's event stream violated the M1 event
// contract (unreadable frame, unknown type, wrong run, a missing or mismatched
// event identity, a non-increasing frame, an over-long line or frame data
// above its bound). A consumer must treat it as unknown, never as completed.
var ErrStreamProtocol = errors.New("client stream: protocol error")

// StreamItemKind is one item read from an open run stream.
type StreamItemKind uint8

const (
	// StreamItemEvent is one validated, ordered run event.
	StreamItemEvent StreamItemKind = iota + 1
	// StreamItemResumeUnavailable means the Agent cannot replay the requested
	// point. The caller must read the durable history snapshot instead; no
	// model or tool is re-run.
	StreamItemResumeUnavailable
	// StreamItemGap means an event seq was skipped. The caller must resynchronise
	// from LastSeq before it may treat any later event as contiguous.
	StreamItemGap
)

// StreamItem is one item returned by RunStream.Next. Event is set for
// StreamItemEvent; ExpectedSeq and GotSeq are set for StreamItemGap.
type StreamItem struct {
	Kind        StreamItemKind
	Event       RunEvent
	ExpectedSeq int64
	GotSeq      int64
}

// StreamOpenKind classifies one attempt to open a run stream.
type StreamOpenKind uint8

const (
	// StreamOpenOpened means the Agent accepted the stream request and the
	// caller may read items from Stream.
	StreamOpenOpened StreamOpenKind = iota + 1
	// StreamOpenResumeUnavailable means the requested replay point is outside
	// the Agent's bounded window. The caller must read the history snapshot.
	StreamOpenResumeUnavailable
	// StreamOpenRefused means the Agent refused the stream request for a domain
	// reason.
	StreamOpenRefused
	// StreamOpenIndeterminate means the answer could not be classified.
	StreamOpenIndeterminate
)

// StreamOpenResult is the classified outcome of one stream-open attempt. Exactly
// one branch is used: Stream for StreamOpenOpened, Refusal for
// StreamOpenRefused, and UnknownStage or Detail otherwise.
type StreamOpenResult struct {
	Kind             StreamOpenKind
	Stream           *RunStream
	Refusal          *Refusal
	UnknownStage     string
	Detail           string
	SnapshotRequired bool
	AfterSeq         int64
}

// RunStream is one open run event stream. It must be closed when the consumer
// stops reading. Next is safe only for one reader; the stream is not a general
// pub/sub transport.
type RunStream struct {
	body   io.ReadCloser
	reader *sseReader
	runID  string

	lastSeq           int64
	terminal          bool
	resumeUnavailable bool
	gap               bool
	eof               bool
	done              bool
	closed            bool
}

// OpenRunStream opens the event stream of one run. afterSeq is the last seq the
// caller already has (0 for none); lastEventID is the EventSource Last-Event-ID
// value sent on a reconnect, used only when it names a later point. The request
// carries the fixed Agent instance id and is the only long-lived request of
// this client.
//
// It returns a non-nil error only when no answer was obtained (transport
// failure, missing instance or an invalid argument). A classified answer is
// returned in the result, so a refusal or a resume-unavailable answer is not a
// transport error.
func (c *HostClient) OpenRunStream(ctx context.Context, runID string, afterSeq int64, lastEventID string) (StreamOpenResult, error) {
	if err := validatePathSegment("run id", runID); err != nil {
		return StreamOpenResult{}, err
	}
	if afterSeq < 0 {
		return StreamOpenResult{}, fmt.Errorf("client stream: after seq %d is negative", afterSeq)
	}
	if parsed, ok := parseLastEventID(lastEventID); ok && parsed > afterSeq {
		afterSeq = parsed
	}
	query := url.Values{}
	resumeHeader := ""
	if afterSeq > 0 {
		// The query and the Last-Event-ID header name the same resume point so
		// an Agent that reads either one cannot replay from a different seq.
		resumeHeader = strconv.FormatInt(afterSeq, 10)
		query.Set("after_seq", resumeHeader)
	}
	resp, err := c.openStream(ctx, c.endpoint("/runs/"+runID+"/events", query), resumeHeader)
	if err != nil {
		return StreamOpenResult{}, err
	}
	if resp.StatusCode == http.StatusOK && isEventStream(resp.Header.Get("Content-Type")) {
		return StreamOpenResult{
			Kind: StreamOpenOpened,
			Stream: &RunStream{
				body:    resp.Body,
				reader:  newSSEReader(resp.Body),
				runID:   runID,
				lastSeq: afterSeq,
			},
		}, nil
	}
	defer func() { _ = resp.Body.Close() }()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if readErr != nil {
		log.Printf("client stream: read %s %s answer failed", http.MethodGet, resp.Request.URL.Path)
		return StreamOpenResult{}, ErrAgentResponseUnreadable
	}
	return classifyStreamOpen(resp.StatusCode, raw), nil
}

// openStream performs the long-lived GET. It is separate from do because it
// must not have the single-exchange request timeout and it must not read the
// body.
func (c *HostClient) openStream(ctx context.Context, u *url.URL, lastEventID string) (*http.Response, error) {
	instance := c.AgentInstance()
	if instance == "" {
		return nil, ErrAgentInstanceUnpinned
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		log.Printf("client stream: build %s %s failed: %v", http.MethodGet, u.Path, err)
		return nil, errors.New("client stream: request build failed")
	}
	req.Header.Set("Accept", "text/event-stream")
	if lastEventID != "" {
		req.Header.Set("Last-Event-ID", lastEventID)
	}
	req.Header.Set(agentInstanceHeader, instance)
	client := c.streamHTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		log.Printf("client stream: %s %s transport failure: %v", http.MethodGet, u.Path, err)
		return nil, ErrAgentUnreachable
	}
	return resp, nil
}

// Next reads the next item of the stream. It returns io.EOF after a terminal
// event or at the end of the answer; EOF without a terminal event leaves
// Truncated true. A protocol failure returns ErrStreamProtocol.
func (s *RunStream) Next() (StreamItem, error) {
	for {
		if s.done {
			return StreamItem{}, io.EOF
		}
		frame, err := s.reader.next()
		if err != nil {
			s.done = true
			if errors.Is(err, io.EOF) {
				s.eof = true
				return StreamItem{}, io.EOF
			}
			return StreamItem{}, err
		}
		if frame.Event == "resume_unavailable" {
			s.resumeUnavailable = true
			s.done = true
			return StreamItem{Kind: StreamItemResumeUnavailable}, nil
		}
		if strings.TrimSpace(frame.Data) == "" {
			// A comment or a keep-alive frame carries no event and does not
			// consume a seq.
			continue
		}
		var event RunEvent
		if err := json.Unmarshal([]byte(frame.Data), &event); err != nil {
			return StreamItem{}, fmt.Errorf("%w: event data is not a JSON object", ErrStreamProtocol)
		}
		if event.Seq <= 0 {
			return StreamItem{}, fmt.Errorf("%w: event seq %d is not positive", ErrStreamProtocol, event.Seq)
		}
		if event.RunID == "" {
			return StreamItem{}, fmt.Errorf("%w: event carries no run id, expected %q", ErrStreamProtocol, s.runID)
		}
		if event.RunID != s.runID {
			return StreamItem{}, fmt.Errorf("%w: event names run %q, expected %q", ErrStreamProtocol, event.RunID, s.runID)
		}
		// The contract fixes event_id to run_id + ":" + seq. It is neither
		// optional nor synthesized here: a missing or different identity is a
		// protocol failure, so a consumer can trust it as a stable key.
		wantEventID := s.runID + ":" + strconv.FormatInt(event.Seq, 10)
		if event.EventID == "" {
			return StreamItem{}, fmt.Errorf("%w: event carries no event id, expected %q", ErrStreamProtocol, wantEventID)
		}
		if event.EventID != wantEventID {
			return StreamItem{}, fmt.Errorf("%w: event id %q does not match %q", ErrStreamProtocol, event.EventID, wantEventID)
		}
		if !event.Type.Valid() {
			return StreamItem{}, fmt.Errorf("%w: unknown event type %q", ErrStreamProtocol, event.Type)
		}
		if frame.Event != "" && frame.Event != "message" && frame.Event != string(event.Type) {
			return StreamItem{}, fmt.Errorf("%w: frame event name %q does not match the envelope type %q", ErrStreamProtocol, frame.Event, event.Type)
		}
		// The frame id is the bare seq (a run_id:seq form is accepted as the
		// same compatibility fallback as Last-Event-ID). When present it must
		// point at this event, so the two identity channels cannot disagree.
		if frame.ID != "" && !frameIDMatchesSeq(frame.ID, s.runID, event.Seq) {
			return StreamItem{}, fmt.Errorf("%w: frame id %q does not match seq %d", ErrStreamProtocol, frame.ID, event.Seq)
		}
		if event.Seq <= s.lastSeq {
			// A duplicate or an over-replayed stale event is dropped, never
			// shown twice and never reordered behind a newer one.
			continue
		}
		if event.Seq > s.lastSeq+1 {
			s.gap = true
			s.done = true
			return StreamItem{Kind: StreamItemGap, ExpectedSeq: s.lastSeq + 1, GotSeq: event.Seq}, nil
		}
		s.lastSeq = event.Seq
		if event.Type.Terminal() {
			s.terminal = true
			s.done = true
		}
		return StreamItem{Kind: StreamItemEvent, Event: event}, nil
	}
}

// TerminalSeen reports whether a terminal event was delivered.
func (s *RunStream) TerminalSeen() bool { return s.terminal }

// ResumeUnavailable reports whether the Agent said the replay point was outside
// its bounded window.
func (s *RunStream) ResumeUnavailable() bool { return s.resumeUnavailable }

// GapDetected reports whether a seq jump was detected.
func (s *RunStream) GapDetected() bool { return s.gap }

// LastSeq is the last contiguous seq delivered, or the requested after_seq
// before the first event.
func (s *RunStream) LastSeq() int64 { return s.lastSeq }

// Truncated reports whether the answer ended without a terminal event and
// without an explicit resume-unavailable or gap answer. A truncated run is
// unknown to the consumer: it is never shown as completed and never re-run.
func (s *RunStream) Truncated() bool {
	return s.eof && !s.terminal && !s.resumeUnavailable && !s.gap
}

// Close releases the stream. It is safe to call more than once.
func (s *RunStream) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	s.done = true
	if s.body == nil {
		return nil
	}
	return s.body.Close()
}

// classifyStreamOpen maps an answer that did not open an event stream.
func classifyStreamOpen(status int, raw []byte) StreamOpenResult {
	var env runEnvelope
	_ = json.Unmarshal(raw, &env)
	if env.Outcome == "resume_unavailable" &&
		(status == http.StatusOK || status == http.StatusConflict || status == http.StatusGone || status == http.StatusRequestedRangeNotSatisfiable) {
		// The answer is a normal resume result, not a refusal: the caller must
		// take the durable history snapshot instead of asking again.
		return StreamOpenResult{
			Kind:             StreamOpenResumeUnavailable,
			SnapshotRequired: true,
			AfterSeq:         env.AfterSeq,
			Detail:           "resume_unavailable",
		}
	}
	if status >= 200 && status < 300 {
		return StreamOpenResult{Kind: StreamOpenIndeterminate, Detail: "missing_event_stream"}
	}
	if ref, refused := classifyRefusal(status, env.refusalWire()); refused {
		return StreamOpenResult{Kind: StreamOpenRefused, Refusal: ref}
	}
	return StreamOpenResult{
		Kind:         StreamOpenIndeterminate,
		UnknownStage: unknownStage(status, env.stageWire()),
		Detail:       statusCategory(status),
	}
}

// isEventStream reports whether a Content-Type names the SSE media type.
func isEventStream(contentType string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(contentType)), "text/event-stream")
}

// parseLastEventID reads an EventSource Last-Event-ID header value. The M1
// stream uses the bare seq as the frame id; a "run_id:seq" form is accepted as a
// compatibility fallback. A value that is not a non-negative integer is ignored
// and the explicit after_seq, if any, still wins.
func parseLastEventID(value string) (int64, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, false
	}
	if i := strings.LastIndexByte(value, ':'); i >= 0 {
		value = value[i+1:]
	}
	n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// frameIDMatchesSeq reports whether an SSE frame id names a seq. The contract
// uses the bare seq; the run_id:seq form is accepted as the same compatibility
// fallback as Last-Event-ID so an older Agent is not rejected for the spelling.
func frameIDMatchesSeq(id, runID string, seq int64) bool {
	if id == strconv.FormatInt(seq, 10) {
		return true
	}
	return id == runID+":"+strconv.FormatInt(seq, 10)
}

// sseFrame is one dispatched server-sent-events frame.
type sseFrame struct {
	ID    string
	Event string
	Data  string
}

// sseReader turns an SSE byte stream into frames. Comments (including the
// heartbeat) are skipped; data lines are joined with newlines.
type sseReader struct {
	br *bufio.Reader
}

func newSSEReader(r io.Reader) *sseReader {
	return &sseReader{br: bufio.NewReaderSize(r, 32<<10)}
}

// next returns the next complete frame, or io.EOF. A frame is dispatched on a
// blank line, per the SSE grammar. A protocol failure is returned as
// ErrStreamProtocol.
func (r *sseReader) next() (sseFrame, error) {
	var frame sseFrame
	var data []string
	var dataBytes int
	var idSet, eventSet bool
	for {
		line, err := r.readLine()
		if err != nil {
			return sseFrame{}, err
		}
		if line == "" {
			if !idSet && !eventSet && len(data) == 0 {
				continue
			}
			frame.Data = strings.Join(data, "\n")
			return frame, nil
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, value := line, ""
		if i := strings.IndexByte(line, ':'); i >= 0 {
			field, value = line[:i], line[i+1:]
			value = strings.TrimPrefix(value, " ")
		}
		switch field {
		case "id":
			frame.ID, idSet = value, true
		case "event":
			frame.Event, eventSet = value, true
		case "data":
			// Account for the line before it is kept: the joined data adds one
			// newline per line after the first, so both bounds are checked
			// against the prospective frame, not against a frame that was
			// already buffered.
			if len(data) >= maxSSEDataLines {
				return sseFrame{}, fmt.Errorf("%w: event data exceeds %d lines", ErrStreamProtocol, maxSSEDataLines)
			}
			next := dataBytes + len(value)
			if len(data) > 0 {
				next++
			}
			if next > maxSSEDataBytes {
				return sseFrame{}, fmt.Errorf("%w: event data exceeds %d bytes", ErrStreamProtocol, maxSSEDataBytes)
			}
			dataBytes = next
			data = append(data, value)
		default:
			// retry and extension fields are ignored; they never change the
			// ordering rules owned by RunStream.
		}
	}
}

// readLine reads one line without its terminator. A line longer than
// maxSSELineBytes is a protocol failure instead of an unbounded allocation.
func (r *sseReader) readLine() (string, error) {
	var buf []byte
	for {
		chunk, err := r.br.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			buf = append(buf, chunk...)
			if len(buf) > maxSSELineBytes {
				return "", fmt.Errorf("%w: SSE line exceeds %d bytes", ErrStreamProtocol, maxSSELineBytes)
			}
			continue
		}
		if err != nil {
			if errors.Is(err, io.EOF) && len(buf)+len(chunk) > 0 {
				// A final line without a newline is still a line; its frame
				// never dispatches without the blank terminator, which is the
				// SSE rule and keeps a half-written frame from becoming an
				// event.
				return trimSSELine(string(append(buf, chunk...))), nil
			}
			return "", err
		}
		buf = append(buf, chunk...)
		return trimSSELine(string(buf)), nil
	}
}

// trimSSELine removes the line terminator (LF or CRLF).
func trimSSELine(line string) string {
	line = strings.TrimSuffix(line, "\n")
	return strings.TrimSuffix(line, "\r")
}
