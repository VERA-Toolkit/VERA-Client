// SPDX-License-Identifier: Apache-2.0

package client

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/VERA-Toolkit/VERA-Core/contracts"
)

// Static thinking boundary. These tests pin the Client's public surface:
// internal reasoning is not a public event, a declared field or JSON tag, and
// the browser page and other production web resources name no such surface.
// They are static/boundary evidence only; they do not change the wire and do
// not content-filter opaque upstream fields such as RunEvent.Payload, which the
// shared contract passes through untouched.

const publicThinkingSentinel = "THINKING_BOUNDARY_SENTINEL_9f3a"

// publicThinkingBoundaryTokens is intentionally broader than the specific wire
// spellings: the current Client production tree has zero occurrences of
// "reasoning" or "thinking", so no legitimate UI copy is lost by forbidding
// both substrings case-insensitively.
var publicThinkingBoundaryTokens = []string{
	"reasoning.delta",
	"reasoning_content",
	"reasoning_delta",
	"reasoning",
	"thinking",
}

type publicThinkingHit struct {
	Path  string
	Line  int
	Token string
}

type publicThinkingScan struct {
	Files []string
	Hits  []publicThinkingHit
}

func firstPublicThinkingToken(s string) string {
	lower := strings.ToLower(s)
	for _, token := range publicThinkingBoundaryTokens {
		if strings.Contains(lower, token) {
			return token
		}
	}
	return ""
}

func scanPublicThinkingText(rel string, raw []byte) []publicThinkingHit {
	var hits []publicThinkingHit
	for i, line := range strings.Split(string(raw), "\n") {
		if token := firstPublicThinkingToken(line); token != "" {
			hits = append(hits, publicThinkingHit{Path: rel, Line: i + 1, Token: token})
		}
	}
	return hits
}

func skipPublicThinkingDir(rel, base string) bool {
	switch base {
	case ".git", ".scratch", "docs", ".github", ".vscode", "testdata":
		return true
	}
	return rel == "web/test"
}

func isPublicThinkingScanFile(rel string) bool {
	if strings.HasSuffix(rel, "_test.go") || strings.HasSuffix(rel, ".md") {
		return false
	}
	if strings.HasPrefix(rel, "web/") {
		return true
	}
	return strings.HasSuffix(rel, ".go")
}

// scanPublicThinkingBoundary walks production Go sources and production web
// resources under root. Tests, testdata, docs, VCS/scratch directories and the
// web render smokes are excluded from the scan.
func scanPublicThinkingBoundary(root string) (publicThinkingScan, error) {
	var out publicThinkingScan
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if rel == "." {
				return nil
			}
			if skipPublicThinkingDir(rel, d.Name()) {
				return fs.SkipDir
			}
			return nil
		}
		if !isPublicThinkingScanFile(rel) {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		out.Files = append(out.Files, rel)
		out.Hits = append(out.Hits, scanPublicThinkingText(rel, raw)...)
		return nil
	})
	return out, err
}

func formatPublicThinkingHits(hits []publicThinkingHit, limit int) string {
	if len(hits) < limit {
		limit = len(hits)
	}
	parts := make([]string, 0, limit+1)
	for _, hit := range hits[:limit] {
		parts = append(parts, fmt.Sprintf("%s:%d token %q", hit.Path, hit.Line, hit.Token))
	}
	if len(hits) > limit {
		parts = append(parts, fmt.Sprintf("... and %d more", len(hits)-limit))
	}
	return strings.Join(parts, "; ")
}

func TestPublicThinkingBoundaryEventVocabulary(t *testing.T) {
	if got, want := reflect.TypeOf(RunEvent{}), reflect.TypeOf(contracts.EventEnvelope{}); got != want {
		t.Fatalf("RunEvent type = %v, want shared contracts.EventEnvelope %v", got, want)
	}
	if reflect.TypeOf(RunEventType("")) != reflect.TypeOf(contracts.EventType("")) {
		t.Fatal("RunEventType must alias contracts.EventType")
	}
	types := contracts.EventTypes()
	if len(types) != 13 {
		t.Fatalf("contracts.EventTypes() has %d entries, want the closed set of 13: %v", len(types), types)
	}
	clientEvents := []RunEventType{
		RunEventTurnStarted, RunEventMessageStarted, RunEventMessageDelta,
		RunEventMessageCompleted, RunEventTurnStopping, RunEventTurnCompleted,
		RunEventTurnStopped, RunEventTurnFailed, RunEventTurnUnknown,
		RunEventToolCallSettled, RunEventToolBatchSettled,
		RunEventContextCompacted, RunEventContextCompactionFailed,
	}
	if len(clientEvents) != len(types) {
		t.Fatalf("client event constants = %d, contracts = %d, want 13 each", len(clientEvents), len(types))
	}
	seen := make(map[RunEventType]bool, len(types))
	for i, typ := range types {
		if clientEvents[i] != typ {
			t.Fatalf("event %d: client=%q contracts=%q", i, clientEvents[i], typ)
		}
		if !typ.Valid() || seen[typ] {
			t.Fatalf("event %d (%q): valid=%v duplicate=%v", i, typ, typ.Valid(), seen[typ])
		}
		seen[typ] = true
		if token := firstPublicThinkingToken(string(typ)); token != "" {
			t.Fatalf("event %q exposes forbidden token %q", typ, token)
		}
	}
	if len(seen) != 13 {
		t.Fatalf("distinct event types = %d, want 13", len(seen))
	}
}

// publicThinkingBoundarySurface covers the exported payload, history, request
// and result shapes of package client. Reflection checks each field name and
// json tag recursively; the production-source scan covers the rest.
var publicThinkingBoundarySurface = []struct {
	name  string
	value any
}{
	{"RunEvent", RunEvent{}},
	{"TurnInfo", TurnInfo{}},
	{"TurnMessage", TurnMessage{}},
	{"TurnRecord", TurnRecord{}},
	{"TurnStartResult", TurnStartResult{}},
	{"StopResult", StopResult{}},
	{"RunReadResult", RunReadResult{}},
	{"TurnPage", TurnPage{}},
	{"TurnListResult", TurnListResult{}},
	{"StreamItem", StreamItem{}},
	{"StreamOpenResult", StreamOpenResult{}},
	{"M3WriteSet", M3WriteSet{}},
	{"M3OpenTaskRequest", M3OpenTaskRequest{}},
	{"M3Task", M3Task{}},
	{"M3RunGate", M3RunGate{}},
	{"M3Run", M3Run{}},
	{"M3Message", M3Message{}},
	{"M3Candidate", M3Candidate{}},
	{"M3EvidenceClass", M3EvidenceClass{}},
	{"M3Evidence", M3Evidence{}},
	{"M3TaskResult", M3TaskResult{}},
	{"M3CloseResult", M3CloseResult{}},
	{"M3CandidateResult", M3CandidateResult{}},
	{"M3EvidenceResult", M3EvidenceResult{}},
	{"M3TurnStartResult", M3TurnStartResult{}},
	{"M3RunReadResult", M3RunReadResult{}},
	{"M3StopResult", M3StopResult{}},
	{"M3StreamOpenResult", M3StreamOpenResult{}},
	{"Refusal", Refusal{}},
	{"GapInfo", GapInfo{}},
	{"AgentHealth", AgentHealth{}},
	{"AdmitRequest", AdmitRequest{}},
	{"AdmitNewRequest", AdmitNewRequest{}},
	{"AdmitResult", AdmitResult{}},
	{"LookupResult", LookupResult{}},
	{"InputListResult", InputListResult{}},
	{"SessionInfo", SessionInfo{}},
	{"CreateResult", CreateResult{}},
	{"SessionReadResult", SessionReadResult{}},
	{"SessionPage", SessionPage{}},
	{"SessionListResult", SessionListResult{}},
	{"SessionTitleInfo", SessionTitleInfo{}},
	{"RenameResult", RenameResult{}},
	{"ReviewEvidenceRef", ReviewEvidenceRef{}},
	{"ReviewCandidateKey", ReviewCandidateKey{}},
	{"ReviewRecord", ReviewRecord{}},
	{"ReviewCreateRequest", ReviewCreateRequest{}},
	{"ReviewWriteResult", ReviewWriteResult{}},
	{"ReviewReadResult", ReviewReadResult{}},
	{"ReviewDecisionSummary", ReviewDecisionSummary{}},
	{"ReviewListResult", ReviewListResult{}},
	{"Draft", Draft{}},
	{"Association", Association{}},
	{"CreationRecord", CreationRecord{}},
	{"InputRecord", InputRecord{}},
	{"SessionState", SessionState{}},
}

func collectPublicThinkingFields(typ reflect.Type, path string, seen map[reflect.Type]bool, findings *[]string) {
	if typ == nil {
		return
	}
	for typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	switch typ.Kind() {
	case reflect.Struct:
		if seen[typ] {
			return
		}
		seen[typ] = true
		for i := 0; i < typ.NumField(); i++ {
			field := typ.Field(i)
			if !field.IsExported() {
				continue
			}
			fieldPath := path + "." + field.Name
			jsonTag := field.Tag.Get("json")
			for _, text := range []string{field.Name, jsonTag} {
				if token := firstPublicThinkingToken(text); token != "" {
					*findings = append(*findings, fmt.Sprintf("%s (json tag %q) matched %q", fieldPath, jsonTag, token))
					break
				}
			}
			collectPublicThinkingFields(field.Type, fieldPath, seen, findings)
		}
	case reflect.Slice, reflect.Array:
		collectPublicThinkingFields(typ.Elem(), path+"[]", seen, findings)
	case reflect.Map:
		collectPublicThinkingFields(typ.Key(), path+"[key]", seen, findings)
		collectPublicThinkingFields(typ.Elem(), path+"[]", seen, findings)
	}
}

func TestPublicThinkingBoundaryPublicTypes(t *testing.T) {
	if len(publicThinkingBoundarySurface) == 0 {
		t.Fatal("public type surface is empty")
	}
	for _, tc := range publicThinkingBoundarySurface {
		t.Run(tc.name, func(t *testing.T) {
			typ := reflect.TypeOf(tc.value)
			if typ == nil || typ.Kind() != reflect.Struct {
				t.Fatalf("%s is not a struct type: %v", tc.name, typ)
			}
			var findings []string
			collectPublicThinkingFields(typ, tc.name, make(map[reflect.Type]bool), &findings)
			if len(findings) > 0 {
				t.Fatalf("%s declares reasoning/thinking surface: %s", tc.name, strings.Join(findings, "; "))
			}
		})
	}
}

func publicThinkingInjectionFields(sentinel string) string {
	return fmt.Sprintf(`"reasoning_content":%q,"reasoning":%q,"reasoning_delta":%q,"thinking":%q,"thinking_content":%q`,
		sentinel, sentinel, sentinel, sentinel, sentinel)
}

func publicThinkingInjectedTurn(sentinel string) string {
	return fmt.Sprintf(`{"turn_id":"t1","run_id":"r1","session_id":"s1","input_operation_id":"in1","state":"turn-started","message_id":"m1","created_at":"2026-01-01T00:00:00Z","started_at":"2026-01-01T00:00:01Z","ended_at":"","summary":"",%s}`,
		publicThinkingInjectionFields(sentinel))
}

func publicThinkingInjectedMessage(sentinel string) string {
	return fmt.Sprintf(`{"run_id":"r1","message_id":"m1","role":"assistant","state":"completed","text":"hello","digest":"sha256:aa","length":5,"created_at":"2026-01-01T00:00:02Z","completed_at":"2026-01-01T00:00:03Z",%s}`,
		publicThinkingInjectionFields(sentinel))
}

func publicThinkingExpectedHistory() (TurnInfo, TurnMessage) {
	turn := TurnInfo{
		TurnID: "t1", RunID: "r1", SessionID: "s1", InputOperationID: "in1",
		State: RunStateTurnStarted, MessageID: "m1",
		CreatedAt: "2026-01-01T00:00:00Z", StartedAt: "2026-01-01T00:00:01Z",
	}
	message := TurnMessage{
		RunID: "r1", MessageID: "m1", Role: "assistant", State: "completed",
		Text: "hello", Digest: "sha256:aa", Length: 5,
		CreatedAt: "2026-01-01T00:00:02Z", CompletedAt: "2026-01-01T00:00:03Z",
	}
	return turn, message
}

func assertNoPublicThinkingJSON(t *testing.T, label string, value any) {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal %s: %v", label, err)
	}
	lower := strings.ToLower(string(raw))
	for _, token := range publicThinkingBoundaryTokens {
		if strings.Contains(lower, token) {
			t.Fatalf("%s exposes forbidden token %q in JSON: %s", label, token, raw)
		}
	}
	if strings.Contains(lower, strings.ToLower(publicThinkingSentinel)) {
		t.Fatalf("%s leaked an injected sentinel value into the public value: %s", label, raw)
	}
}

func TestPublicThinkingBoundaryHistoryIgnoresInjectedFields(t *testing.T) {
	sentinel := publicThinkingSentinel
	extra := publicThinkingInjectionFields(sentinel)
	turn := publicThinkingInjectedTurn(sentinel)
	message := publicThinkingInjectedMessage(sentinel)
	wantTurn, wantMessage := publicThinkingExpectedHistory()

	host := newM1Host(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		switch r.URL.Path {
		case "/runs/r1":
			writeM1JSON(w, http.StatusOK, fmt.Sprintf(`{"outcome":"found",%s,"turn":%s,"messages":[%s]}`, extra, turn, message))
		case "/sessions/s1/turns":
			writeM1JSON(w, http.StatusOK, fmt.Sprintf(`{"outcome":"listed",%s,"turns":[{"turn":%s,"messages":[%s],%s}],"has_more":false,"next_cursor":""}`, extra, turn, message, extra))
		default:
			t.Errorf("unexpected route %s %s", r.Method, r.URL.Path)
			writeM1JSON(w, http.StatusNotFound, `{}`)
		}
	})
	client := host.client(t)

	t.Run("GetRun", func(t *testing.T) {
		result, err := client.GetRun(t.Context(), "r1")
		if err != nil {
			t.Fatalf("GetRun: %v", err)
		}
		if result.Kind != RunReadFound || result.Turn != wantTurn ||
			len(result.Messages) != 1 || result.Messages[0] != wantMessage {
			t.Fatalf("GetRun result = %+v", result)
		}
		assertNoPublicThinkingJSON(t, "GetRun result", result)
	})
	t.Run("ListTurns", func(t *testing.T) {
		result, err := client.ListTurns(t.Context(), "s1", 1, "")
		if err != nil {
			t.Fatalf("ListTurns: %v", err)
		}
		if result.Kind != TurnListOK || len(result.Page.Turns) != 1 ||
			result.Page.Turns[0].Turn != wantTurn ||
			len(result.Page.Turns[0].Messages) != 1 ||
			result.Page.Turns[0].Messages[0] != wantMessage ||
			result.Page.HasMore || result.Page.NextCursor != "" {
			t.Fatalf("ListTurns result = %+v", result)
		}
		assertNoPublicThinkingJSON(t, "ListTurns result", result)
	})
}

func TestPublicThinkingBoundaryErrorsIgnoreInjectedFields(t *testing.T) {
	sentinel := publicThinkingSentinel
	extra := publicThinkingInjectionFields(sentinel)
	tests := []struct {
		name       string
		status     int
		body       string
		wantKind   RunReadKind
		wantDetail string
	}{
		{
			name:     "refused",
			status:   http.StatusForbidden,
			body:     fmt.Sprintf(`{"outcome":"refused",%s,"refusal":{"code":"denied","reason":"denied",%s}}`, extra, extra),
			wantKind: RunReadRefused,
		},
		{
			name:       "indeterminate",
			status:     http.StatusOK,
			body:       fmt.Sprintf(`{"outcome":"found",%s}`, extra),
			wantKind:   RunReadIndeterminate,
			wantDetail: "found_without_turn",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			host := newM1Host(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
				writeM1JSON(w, tt.status, tt.body)
			})
			result, err := host.client(t).GetRun(t.Context(), "r1")
			if err != nil {
				t.Fatalf("GetRun: %v", err)
			}
			if result.Kind != tt.wantKind || result.Detail != tt.wantDetail {
				t.Fatalf("result = %+v, want kind %v detail %q", result, tt.wantKind, tt.wantDetail)
			}
			if tt.wantKind == RunReadRefused &&
				(result.Refusal == nil || result.Refusal.Code != "denied" || result.Refusal.Reason != "denied") {
				t.Fatalf("refusal = %+v", result.Refusal)
			}
			assertNoPublicThinkingJSON(t, "GetRun error result", result)
		})
	}
}

func TestPublicThinkingBoundaryEventEnvelopeIgnoresInjectedFields(t *testing.T) {
	extra := publicThinkingInjectionFields(publicThinkingSentinel)
	envelope := fmt.Sprintf(`{"event_id":"r1:1","run_id":"r1","turn_id":"t1","seq":1,"type":"turn.completed","payload":{"outcome":"completed"},%s}`, extra)
	frame := "id: 1\nevent: turn.completed\ndata: " + envelope + "\n\n"
	host := newM1Host(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		serveSSE(w, frame)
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
		if item.Kind != StreamItemEvent {
			t.Fatalf("item = %+v", item)
		}
		got = append(got, item.Event)
	}
	if len(got) != 1 || got[0].EventID != "r1:1" || got[0].Type != RunEventTurnCompleted ||
		string(got[0].Payload) != `{"outcome":"completed"}` {
		t.Fatalf("events = %+v", got)
	}
	assertNoPublicThinkingJSON(t, "RunEvent", got[0])
}

func TestPublicThinkingBoundaryProductionSourceScan(t *testing.T) {
	root, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("test must run at the Client module root: %v", err)
	}
	scan, err := scanPublicThinkingBoundary(root)
	if err != nil {
		t.Fatalf("scanPublicThinkingBoundary: %v", err)
	}
	if len(scan.Files) == 0 {
		t.Fatal("static boundary scan covered zero files")
	}
	required := []string{
		"runwire.go",
		"runstream.go",
		"internal/hostapi/server.go",
		"cmd/vera-client-host/main.go",
		"web/index.html",
	}
	scanned := make(map[string]bool, len(scan.Files))
	for _, file := range scan.Files {
		if strings.HasSuffix(file, "_test.go") {
			t.Errorf("a test file entered the production scan: %s", file)
		}
		scanned[file] = true
	}
	for _, file := range required {
		if !scanned[file] {
			t.Errorf("production scan omitted required file %s", file)
		}
	}
	if len(scan.Hits) != 0 {
		t.Fatalf("Client production surface exposes reasoning/thinking tokens: %d hits across %d scanned files: %s",
			len(scan.Hits), len(scan.Files), formatPublicThinkingHits(scan.Hits, 20))
	}
	t.Logf("thinking boundary static scan: %d production files, 0 hits for %v", len(scan.Files), publicThinkingBoundaryTokens)
}

func writePublicThinkingFixture(t *testing.T, root, rel, content string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir for %s: %v", rel, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", rel, err)
	}
}

func TestPublicThinkingBoundaryScannerDetectsForbiddenSurface(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{
		"prod.go":                   "package client\n// reasoning_content\n",
		"web/index.html":            "<script>var thinking = 1;</script>\n",
		"run_test.go":               "// reasoning_content\n",
		"web/test/render-smoke.mjs": "// thinking\n",
		"web/README.md":             "reasoning_content\n",
		"README.md":                 "thinking\n",
		"docs/note.md":              "reasoning\n",
		"testdata/fixture.json":     `{"reasoning_content":"x"}`,
		"web/testdata/fixture.json": `{"thinking":"x"}`,
	}
	for rel, content := range files {
		writePublicThinkingFixture(t, root, rel, content)
	}
	scan, err := scanPublicThinkingBoundary(root)
	if err != nil {
		t.Fatalf("scanPublicThinkingBoundary: %v", err)
	}
	wantFiles := []string{"prod.go", "web/index.html"}
	if !reflect.DeepEqual(scan.Files, wantFiles) {
		t.Fatalf("scanned files = %v, want %v", scan.Files, wantFiles)
	}
	if len(scan.Hits) != 2 {
		t.Fatalf("hits = %+v, want 2 (prod.go and web/index.html)", scan.Hits)
	}
	for _, hit := range scan.Hits {
		switch hit.Path {
		case "prod.go":
			if hit.Line != 2 || hit.Token != "reasoning_content" {
				t.Errorf("prod.go hit = %+v", hit)
			}
		case "web/index.html":
			if hit.Line != 1 || hit.Token != "thinking" {
				t.Errorf("web/index.html hit = %+v", hit)
			}
		default:
			t.Errorf("unexpected hit %+v", hit)
		}
	}
}
