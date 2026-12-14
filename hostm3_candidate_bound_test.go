// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

// TestM3CandidateAcceptsAnAnswerAboveTheSharedReviewBound proves the candidate
// route is not bounded by the shared review cap. The Agent caps one candidate
// diff at 4 MiB and the same answer also carries the manifest, the file list and
// the key, so a valid candidate can exceed that cap.
func TestM3CandidateAcceptsAnAnswerAboveTheSharedReviewBound(t *testing.T) {
	fake := newM3FakeAgent(t)
	diff := strings.Repeat("a", 5<<20)
	fake.setAnswer(func(_, path string, _ []byte) (int, string) {
		if path != "/m3/tasks/t-1/candidate" {
			return http.StatusNotFound, `{"outcome":"gap","gap":{"reason":"unknown_task"}}`
		}
		return http.StatusOK, `{"outcome":"found","candidate":{"key":{"task_id":"t-1","baseline_commit":"b","repo_ref":"r","write_set_digest":"w","diff_sha256":"d","manifest_sha256":"m"},"manifest":{"task_id":"t-1"},"diff":"` + diff + `","diff_sha256":"d","diff_bytes":5242880,"files":[]}}`
	})
	host := newM3TestHost(t, fake.srv)
	result, err := host.GetM3Candidate(context.Background(), "t-1")
	if err != nil {
		t.Fatalf("GetM3Candidate: %v", err)
	}
	if result.Kind != M3OK {
		t.Fatalf("candidate kind = %v; want OK for a 5 MiB valid answer", result.Kind)
	}
	if len(result.Candidate.Diff) != len(diff) {
		t.Fatalf("diff bytes = %d; want %d", len(result.Candidate.Diff), len(diff))
	}
}

// TestM3CandidateAboveItsOwnBoundStaysIndeterminate keeps the larger answer
// fail-closed: it is indeterminate, never a silently truncated diff. The fixture
// is a COMPLETE, valid candidate, so if the read bound were removed or raised
// past the answer it would decode as OK and this test would fail: the
// indeterminate below is caused by the bound, not by a malformed fixture.
func TestM3CandidateAboveItsOwnBoundStaysIndeterminate(t *testing.T) {
	fake := newM3FakeAgent(t)
	diff := strings.Repeat("a", 9<<20)
	fake.setAnswer(func(_, _ string, _ []byte) (int, string) {
		return http.StatusOK, `{"outcome":"found","candidate":{"key":{"task_id":"t-1","baseline_commit":"b","repo_ref":"r","write_set_digest":"w","diff_sha256":"d","manifest_sha256":"m"},"manifest":{"task_id":"t-1"},"diff":"` + diff + `","diff_sha256":"d","diff_bytes":9437184,"files":[]}}`
	})
	host := newM3TestHost(t, fake.srv)
	result, err := host.GetM3Candidate(context.Background(), "t-1")
	if err != nil {
		t.Fatalf("GetM3Candidate: %v", err)
	}
	if result.Kind != M3Indeterminate {
		t.Fatalf("candidate kind = %v; want indeterminate above the candidate bound", result.Kind)
	}
	if result.Detail != "missing_candidate" {
		t.Fatalf("detail = %q; want missing_candidate (the bound truncated the answer)", result.Detail)
	}
	if len(result.Candidate.Diff) != 0 {
		t.Fatalf("diff bytes = %d; want none from a truncated answer", len(result.Candidate.Diff))
	}
}
