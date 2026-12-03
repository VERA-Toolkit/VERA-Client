// SPDX-License-Identifier: Apache-2.0

package client

import (
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"
)

// TestDraftJournalCreateAndReplay checks that a draft is durable and that a
// replay returns the same record without renaming it.
func TestDraftJournalCreateAndReplay(t *testing.T) {
	kv := newMemKV()
	j := NewDraftJournal(kv)

	draft, err := j.CreateDraft("draft-1", "Idea")
	if err != nil {
		t.Fatalf("CreateDraft = %v", err)
	}
	if draft.DraftID != "draft-1" || draft.Title != "Idea" || draft.Binding != DraftBindingUnbound || draft.Bound() || draft.CreatedAt == "" {
		t.Fatalf("draft = %+v", draft)
	}
	if _, err := j.CreateDraft("draft-1", "Renamed"); err != nil {
		t.Fatalf("replay = %v", err)
	}
	again, found, err := j.LoadDraft("draft-1")
	if err != nil || !found {
		t.Fatalf("LoadDraft = %+v, %v, %v", again, found, err)
	}
	if again.Title != "Idea" || again.CreatedAt != draft.CreatedAt {
		t.Fatalf("replay changed the draft: %+v vs %+v", again, draft)
	}
	if _, found, err := j.LoadDraft("missing"); err != nil || found {
		t.Fatalf("missing draft = %v, %v, %v", again, found, err)
	}
}

// TestDraftJournalBindingIsImmutable checks that the first binding wins and
// that a bound draft leaves the unbound index.
func TestDraftJournalBindingIsImmutable(t *testing.T) {
	kv := newMemKV()
	j := NewDraftJournal(kv)
	if _, err := j.CreateDraft("draft-1", ""); err != nil {
		t.Fatalf("CreateDraft = %v", err)
	}
	opID, err := j.EnsureFirstInputOperation("draft-1", "op-1")
	if err != nil || opID != "op-1" {
		t.Fatalf("EnsureFirstInputOperation = %q, %v", opID, err)
	}
	if opID, err := j.EnsureFirstInputOperation("draft-1", "op-2"); err != nil || opID != "op-1" {
		t.Fatalf("second EnsureFirstInputOperation = %q, %v; the stored identity must win", opID, err)
	}
	// A definite refusal releases the identity and records why it failed.
	if err := j.ClearFirstInputOperation("draft-1", "invalid/invalid_content"); err != nil {
		t.Fatalf("ClearFirstInputOperation = %v", err)
	}
	cleared, _, err := j.LoadDraft("draft-1")
	if err != nil {
		t.Fatalf("LoadDraft: %v", err)
	}
	if cleared.FirstInputOperationID != "" || cleared.LastRefusal != "invalid/invalid_content" {
		t.Fatalf("cleared draft = %+v", cleared)
	}
	if opID, err := j.EnsureFirstInputOperation("draft-1", "op-2"); err != nil || opID != "op-2" {
		t.Fatalf("EnsureFirstInputOperation after a refusal = %q, %v; a fresh identity is allowed", opID, err)
	}
	if err := j.BindDraft("draft-1", "s-1"); err != nil {
		t.Fatalf("BindDraft = %v", err)
	}
	if drafts, err := j.UnboundDrafts(); err != nil || len(drafts) != 0 {
		t.Fatalf("UnboundDrafts after binding = %+v, %v", drafts, err)
	}
	if err := j.BindDraft("draft-1", "s-1"); err != nil {
		t.Fatalf("rebinding the same session = %v", err)
	}
	if err := j.BindDraft("draft-1", "s-2"); !errors.Is(err, ErrDraftBindingConflict) {
		t.Fatalf("rebinding another session = %v, want ErrDraftBindingConflict", err)
	}
	draft, _, err := j.LoadDraft("draft-1")
	if err != nil {
		t.Fatalf("LoadDraft = %v", err)
	}
	if !draft.Bound() || draft.BoundSessionID() != "s-1" || draft.FirstInputOperationID != "op-2" {
		t.Fatalf("bound draft = %+v", draft)
	}
}

// TestDraftJournalIndexIsBounded checks that a full index refuses a new draft
// and that binding frees a slot without evicting another draft.
func TestDraftJournalIndexIsBounded(t *testing.T) {
	kv := newMemKV()
	j := NewDraftJournal(kv)
	for i := 0; i < maxDrafts; i++ {
		if _, err := j.CreateDraft(draftIDFor(i), ""); err != nil {
			t.Fatalf("CreateDraft %d = %v", i, err)
		}
	}
	if _, err := j.CreateDraft("draft-overflow", ""); !errors.Is(err, ErrDraftIndexFull) {
		t.Fatalf("overflow = %v, want ErrDraftIndexFull", err)
	}
	if drafts, err := j.UnboundDrafts(); err != nil || len(drafts) != maxDrafts {
		t.Fatalf("UnboundDrafts = %d, %v", len(drafts), err)
	}
	if err := j.BindDraft(draftIDFor(0), "s-1"); err != nil {
		t.Fatalf("BindDraft = %v", err)
	}
	if _, err := j.CreateDraft("draft-overflow", ""); err != nil {
		t.Fatalf("CreateDraft after a binding = %v", err)
	}
	if drafts, err := j.UnboundDrafts(); err != nil || len(drafts) != maxDrafts {
		t.Fatalf("UnboundDrafts after reuse = %d, %v", len(drafts), err)
	}
}

func draftIDFor(i int) string {
	return fmt.Sprintf("draft-%02d", i)
}

// TestDraftJournalDropsStaleIndexEntries checks that an index id whose record
// is missing is dropped instead of failing the whole list.
func TestDraftJournalDropsStaleIndexEntries(t *testing.T) {
	kv := newMemKV()
	j := NewDraftJournal(kv)
	if err := kv.Put(draftIndexKey, []byte(`{"draft_ids":["missing-1"]}`)); err != nil {
		t.Fatalf("seed index: %v", err)
	}
	drafts, err := j.UnboundDrafts()
	if err != nil || len(drafts) != 0 {
		t.Fatalf("UnboundDrafts = %+v, %v", drafts, err)
	}
	raw, err := kv.Get(draftIndexKey)
	if err != nil {
		t.Fatalf("read index: %v", err)
	}
	if strings.Contains(string(raw), "missing-1") {
		t.Fatalf("stale index entry was kept: %s", raw)
	}
}

// TestDraftJournalRejectsCorruptRecord checks that a stored draft that no
// longer names its own key or binding is an error, never a silent success.
func TestDraftJournalRejectsCorruptRecord(t *testing.T) {
	cases := map[string]string{
		"wrong id":      `{"draft_id":"other","created_at":"t","binding":"unbound"}`,
		"bad binding":   `{"draft_id":"draft-1","created_at":"t","binding":"elsewhere"}`,
		"no created_at": `{"draft_id":"draft-1","binding":"unbound"}`,
		"not json":      `{`,
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			kv := newMemKV()
			if err := kv.Put(draftKey("draft-1"), []byte(raw)); err != nil {
				t.Fatalf("seed: %v", err)
			}
			if _, _, err := NewDraftJournal(kv).LoadDraft("draft-1"); !errors.Is(err, ErrCorrupt) {
				t.Fatalf("LoadDraft = %v, want ErrCorrupt", err)
			}
		})
	}
}

// TestDraftRecordHoldsNoBody checks the non-secret shape of a stored draft.
func TestDraftRecordHoldsNoBody(t *testing.T) {
	kv := newMemKV()
	j := NewDraftJournal(kv)
	if _, err := j.CreateDraft("draft-1", "Idea"); err != nil {
		t.Fatalf("CreateDraft = %v", err)
	}
	if _, err := j.EnsureFirstInputOperation("draft-1", "op-1"); err != nil {
		t.Fatalf("EnsureFirstInputOperation = %v", err)
	}
	raw, err := kv.Get(draftKey("draft-1"))
	if err != nil {
		t.Fatalf("read draft: %v", err)
	}
	var stored map[string]any
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatalf("decode draft: %v", err)
	}
	for _, forbidden := range []string{"content_text", "receipt", "secret", "token"} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("stored draft carries %q: %s", forbidden, raw)
		}
	}
}

// TestDraftJournalSurvivesRealStoreReopen checks that a draft lands in the
// existing SQLite entries table and is readable after the store is closed and
// reopened from the same directory. The store's location gate is Windows-only,
// so the real reopen path is exercised there and skipped elsewhere.
func TestDraftJournalSurvivesRealStoreReopen(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skipf("client store location validation is Windows-only; real reopen is not exercised on %s", runtime.GOOS)
	}
	dir := testStoreDir(t)
	store, _, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	journal := NewDraftJournal(store)
	if _, err := journal.CreateDraft("draft-sqlite", "Persisted"); err != nil {
		t.Fatalf("CreateDraft: %v", err)
	}
	if _, err := journal.EnsureFirstInputOperation("draft-sqlite", "op-sqlite"); err != nil {
		t.Fatalf("EnsureFirstInputOperation: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened, _, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() {
		if err := reopened.Close(); err != nil {
			t.Errorf("Close after reopen: %v", err)
		}
	}()

	draft, found, err := NewDraftJournal(reopened).LoadDraft("draft-sqlite")
	if err != nil || !found {
		t.Fatalf("LoadDraft after reopen = %+v, %v, %v", draft, found, err)
	}
	if draft.Title != "Persisted" || draft.Binding != DraftBindingUnbound || draft.FirstInputOperationID != "op-sqlite" {
		t.Fatalf("draft after reopen = %+v", draft)
	}
	drafts, err := NewDraftJournal(reopened).UnboundDrafts()
	if err != nil || len(drafts) != 1 || drafts[0].DraftID != "draft-sqlite" {
		t.Fatalf("UnboundDrafts after reopen = %+v, %v", drafts, err)
	}
}
