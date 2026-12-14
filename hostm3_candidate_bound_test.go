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
// fail-closed: it is indeterminate with its own detail, never a silently
// truncated diff and never missing_candidate. The fixture is a COMPLETE, valid
// candidate, so if the read bound were removed or raised past the answer it
// would decode as OK and this test would fail: the indeterminate below is
// caused by the bound, not by a malformed fixture.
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
	if result.Detail != "answer_too_large" {
		t.Fatalf("detail = %q; want answer_too_large (the bound truncated the answer)", result.Detail)
	}
	if len(result.Candidate.Diff) != 0 {
		t.Fatalf("diff bytes = %d; want none from a truncated answer", len(result.Candidate.Diff))
	}
}

// TestM3CandidateWithoutObjectKeepsMissingDetail checks that a complete 2xx
// answer that genuinely has no candidate object still reports missing_candidate,
// distinct from the over-bound detail.
func TestM3CandidateWithoutObjectKeepsMissingDetail(t *testing.T) {
	const body = `{"outcome":"found"}`
	fake := newM3FakeAgent(t)
	fake.setAnswer(func(_, _ string, _ []byte) (int, string) {
		return http.StatusOK, body
	})
	host := newM3TestHost(t, fake.srv)
	result, err := host.GetM3Candidate(context.Background(), "t-1")
	if err != nil {
		t.Fatalf("GetM3Candidate(%s): %v", body, err)
	}
	if result.Kind != M3Indeterminate || result.Detail != "missing_candidate" {
		t.Fatalf("answer %s = kind %v detail %q; want indeterminate/missing_candidate", body, result.Kind, result.Detail)
	}
	if len(result.Candidate.Diff) != 0 {
		t.Fatalf("diff bytes = %d; want none for a missing candidate", len(result.Candidate.Diff))
	}
}

// TestM3CandidateCompleteButMalformedKeepsItsDetail pins the two existing
// classifications for a complete answer whose candidate is present but unusable.
func TestM3CandidateCompleteButMalformedKeepsItsDetail(t *testing.T) {
	cases := []struct {
		name      string
		candidate string
		detail    string
	}{
		{
			name:      "candidate is not an object",
			candidate: `"not-an-object"`,
			detail:    "unreadable_candidate",
		},
		{
			name:      "candidate has no diff digest",
			candidate: `{"key":{},"manifest":{},"diff":"x","diff_bytes":1,"files":[]}`,
			detail:    "candidate_without_diff_digest",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := newM3FakeAgent(t)
			fake.setAnswer(func(_, _ string, _ []byte) (int, string) {
				return http.StatusOK, `{"outcome":"found","candidate":` + tc.candidate + `}`
			})
			host := newM3TestHost(t, fake.srv)
			result, err := host.GetM3Candidate(context.Background(), "t-1")
			if err != nil {
				t.Fatalf("GetM3Candidate: %v", err)
			}
			if result.Kind != M3Indeterminate || result.Detail != tc.detail {
				t.Fatalf("kind/detail = %v/%q; want indeterminate/%s", result.Kind, result.Detail, tc.detail)
			}
			if len(result.Candidate.Diff) != 0 {
				t.Fatalf("diff bytes = %d; want none for a malformed candidate", len(result.Candidate.Diff))
			}
		})
	}
}

// TestReadBoundedReportsTruncation checks the transport primitive: it returns
// at most limit bytes and a truncation flag that is true only when the body
// exceeded the bound.
func TestReadBoundedReportsTruncation(t *testing.T) {
	cases := []struct {
		name      string
		input     string
		limit     int64
		want      string
		truncated bool
	}{
		{name: "below", input: "abc", limit: 4, want: "abc"},
		{name: "exact", input: "abcd", limit: 4, want: "abcd"},
		{name: "over", input: "abcde", limit: 4, want: "abcd", truncated: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, truncated, err := readBounded(strings.NewReader(tc.input), tc.limit)
			if err != nil {
				t.Fatalf("readBounded: %v", err)
			}
			if string(raw) != tc.want || truncated != tc.truncated {
				t.Fatalf("readBounded = %q/%v; want %q/%v", raw, truncated, tc.want, tc.truncated)
			}
		})
	}
	if got := responseReadLimit("/m3/tasks/t-1/candidate"); got != maxCandidateResponseBytes {
		t.Fatalf("candidate limit = %d; want %d", got, maxCandidateResponseBytes)
	}
	if got := responseReadLimit("/m3/tasks/t-1"); got != maxResponseBytes {
		t.Fatalf("non-candidate limit = %d; want %d", got, maxResponseBytes)
	}
}

// TestClassifyM3CandidateUsesTransportTruncationFlag proves the classifier
// takes the truncation fact from the transport instead of inferring it from the
// bytes. Even a body that would otherwise decode as OK is answer_too_large when
// the transport reports the bound was hit.
func TestClassifyM3CandidateUsesTransportTruncationFlag(t *testing.T) {
	raw := []byte(`{"outcome":"found","candidate":{"diff":"x","diff_sha256":"d"}}`)
	result := classifyM3Candidate(http.StatusOK, raw, true)
	if result.Kind != M3Indeterminate || result.Detail != "answer_too_large" {
		t.Fatalf("kind/detail = %v/%q; want indeterminate/answer_too_large", result.Kind, result.Detail)
	}
	if len(result.Candidate.Diff) != 0 {
		t.Fatalf("diff bytes = %d; want none when the transport reports truncation", len(result.Candidate.Diff))
	}
}
