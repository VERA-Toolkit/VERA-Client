// SPDX-License-Identifier: Apache-2.0

package client

import (
	"net/http"
	"testing"
)

// TestClassifyInputList pins the fail-closed boundaries of the input-content
// read: only one array-valued inputs field is a page; everything else stays
// unknown instead of becoming an empty list.
func TestClassifyInputList(t *testing.T) {
	listed := classifyInputList(http.StatusOK, []byte(`{"outcome":"listed","inputs":[]}`))
	if listed.Kind != InputListOK || string(listed.Inputs) != "[]" {
		t.Fatalf("empty listed page = %+v", listed)
	}
	entries := classifyInputList(http.StatusOK, []byte(`{"outcome":"listed","inputs":[{"operation_id":"input-1","content":{"kind":"body","text":"hi","truncated":true}}]}`))
	if entries.Kind != InputListOK || string(entries.Inputs) != `[{"operation_id":"input-1","content":{"kind":"body","text":"hi","truncated":true}}]` {
		t.Fatalf("listed page did not pass through verbatim: %+v", entries)
	}
	for name, raw := range map[string]string{
		"no inputs":     `{"outcome":"listed"}`,
		"null inputs":   `{"outcome":"listed","inputs":null}`,
		"object inputs": `{"outcome":"listed","inputs":{}}`,
	} {
		if got := classifyInputList(http.StatusOK, []byte(raw)); got.Kind != InputListIndeterminate {
			t.Fatalf("%s = %+v, want indeterminate", name, got)
		}
	}
	gap := classifyInputList(http.StatusOK, []byte(`{"outcome":"gap","gap":{"reason":"unknown","scope":"session"}}`))
	if gap.Kind != InputListGap || gap.Gap == nil || gap.Gap.Scope != "session" {
		t.Fatalf("gap = %+v", gap)
	}
	refused := classifyInputList(http.StatusForbidden, []byte(`{"outcome":"refused","refusal":{"code":"denied","reason":"access_expired"}}`))
	if refused.Kind != InputListRefused || refused.Refusal == nil || refused.Refusal.Code != "denied" {
		t.Fatalf("refused = %+v", refused)
	}
	if got := classifyInputList(http.StatusServiceUnavailable, []byte(`{"outcome":"unknown","stage":"storage"}`)); got.Kind != InputListIndeterminate || got.UnknownStage != "storage" {
		t.Fatalf("storage unknown = %+v", got)
	}
}
