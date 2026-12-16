// SPDX-License-Identifier: Apache-2.0

package client

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

// TestRunStreamIdentityIsEnforced is the #260 regression for the event identity:
// every event must name this run and carry event_id equal to run_id:seq, and a
// frame id must point at the same seq. A missing or different identity is a
// protocol failure; the client never synthesizes one and never accepts one.
func TestRunStreamIdentityIsEnforced(t *testing.T) {
	tests := []struct {
		name    string
		frame   string
		wantErr string
	}{
		{
			name:    "missing run id",
			frame:   m1SSEFrame("turn.started", 1, `{"event_id":"r1:1","turn_id":"t1","seq":1,"type":"turn.started","at":"2026-01-01T00:00:00Z","payload":{}}`),
			wantErr: "run_id",
		},
		{
			name:    "wrong run id",
			frame:   m1SSEFrame("turn.started", 1, `{"event_id":"other:1","run_id":"other","turn_id":"t1","seq":1,"type":"turn.started","at":"2026-01-01T00:00:00Z","payload":{}}`),
			wantErr: "names run",
		},
		{
			name:    "missing event id",
			frame:   m1SSEFrame("turn.started", 1, `{"run_id":"r1","turn_id":"t1","seq":1,"type":"turn.started","at":"2026-01-01T00:00:00Z","payload":{}}`),
			wantErr: "event_id",
		},
		{
			name:    "event id for another seq",
			frame:   m1SSEFrame("turn.started", 1, `{"event_id":"r1:2","run_id":"r1","turn_id":"t1","seq":1,"type":"turn.started","at":"2026-01-01T00:00:00Z","payload":{}}`),
			wantErr: "must equal",
		},
		{
			name:    "event id for another run",
			frame:   m1SSEFrame("turn.started", 1, `{"event_id":"other:1","run_id":"r1","turn_id":"t1","seq":1,"type":"turn.started","at":"2026-01-01T00:00:00Z","payload":{}}`),
			wantErr: "must equal",
		},
		{
			name:    "frame id mismatch",
			frame:   "id: 2\nevent: turn.started\ndata: " + m1Event(1, "turn.started", `{}`) + "\n\n",
			wantErr: "frame id",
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
				t.Fatalf("Next error = %v, want ErrStreamProtocol", err)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Next error = %v, want the %q branch", err, tt.wantErr)
			}
		})
	}
}

// TestRunStreamAcceptsMultiLineData keeps the normal path honest: a frame whose
// JSON is split over several data lines is still one event.
func TestRunStreamAcceptsMultiLineData(t *testing.T) {
	lineOne := `data: {"event_id":"r1:1","run_id":"r1","turn_id":"t1",`
	lineTwo := `data: "seq":1,"type":"turn.started","at":"2026-01-01T00:00:00Z","payload":{}}`
	host := newM1Host(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "id: 1\nevent: turn.started\n"+lineOne+"\n"+lineTwo+"\n\n")
	})
	stream := openStream(t, host, "r1", 0, "")
	item, err := stream.Next()
	if err != nil || item.Kind != StreamItemEvent {
		t.Fatalf("item = %+v (%v)", item, err)
	}
	if item.Event.EventID != "r1:1" || item.Event.Seq != 1 {
		t.Fatalf("event = %+v", item.Event)
	}
}

// TestRunStreamCumulativeDataCap is the #260 regression for unbounded frame
// growth: a peer that keeps sending data lines without a blank line is cut off
// while the lines are appended, before the joined data exists.
func TestRunStreamCumulativeDataCap(t *testing.T) {
	const chunk = 64 << 10
	host := newM1Host(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		line := "data: " + strings.Repeat("x", chunk) + "\n"
		for i := 0; i < 10; i++ { // 640 KiB of data lines, never a blank line
			if _, err := io.WriteString(w, line); err != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
	})
	stream := openStream(t, host, "r1", 0, "")
	_, err := stream.Next()
	if !errors.Is(err, ErrStreamProtocol) {
		t.Fatalf("Next error = %v, want ErrStreamProtocol at the frame byte bound", err)
	}
	if !strings.Contains(err.Error(), "event data exceeds") {
		t.Fatalf("error = %v, want the frame data bound", err)
	}
}

// TestRunStreamDataLineCap bounds the line slice as well: many empty data lines
// stay below the byte bound but must not grow one frame without limit.
func TestRunStreamDataLineCap(t *testing.T) {
	host := newM1Host(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		for i := 0; i < maxSSEDataLines+1; i++ {
			if _, err := io.WriteString(w, "data:\n"); err != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
	})
	stream := openStream(t, host, "r1", 0, "")
	_, err := stream.Next()
	if !errors.Is(err, ErrStreamProtocol) {
		t.Fatalf("Next error = %v, want ErrStreamProtocol at the frame line bound", err)
	}
	if !strings.Contains(err.Error(), fmt.Sprintf("%d lines", maxSSEDataLines)) {
		t.Fatalf("error = %v, want the frame line bound", err)
	}
}
