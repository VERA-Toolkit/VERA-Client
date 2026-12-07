// SPDX-License-Identifier: Apache-2.0

package client

import "testing"

// TestReviewPacketBoundsContract pins the review packet bounds to the
// cross-repo contract fixture docs/contracts/review-packet/bounds.json in the
// main repo (ticket #312). Changing a value here requires the same change in
// the fixture, the Agent mirror (m3review/devhttp) and
// scripts/contracts/check-review-packet-bounds.py.
func TestReviewPacketBoundsContract(t *testing.T) {
	const (
		wantManifestBytes = 1 << 20
		wantClassBytes    = 64 << 10
		wantTotalBytes    = 256 << 10
		wantBodyBytes     = 4 << 20
		wantReference     = 512
		wantIdentifier    = 256
	)
	if MaxReviewManifestBytes != wantManifestBytes {
		t.Fatalf("MaxReviewManifestBytes = %d; want contract value %d", MaxReviewManifestBytes, wantManifestBytes)
	}
	if MaxReviewEvidenceContentBytes != wantClassBytes {
		t.Fatalf("MaxReviewEvidenceContentBytes = %d; want contract value %d", MaxReviewEvidenceContentBytes, wantClassBytes)
	}
	if MaxReviewEvidenceContentTotalBytes != wantTotalBytes {
		t.Fatalf("MaxReviewEvidenceContentTotalBytes = %d; want contract value %d", MaxReviewEvidenceContentTotalBytes, wantTotalBytes)
	}
	if MaxReviewRequestBytes != wantBodyBytes {
		t.Fatalf("MaxReviewRequestBytes = %d; want contract value %d", MaxReviewRequestBytes, wantBodyBytes)
	}
	if MaxReviewResponseBytes != wantBodyBytes {
		t.Fatalf("MaxReviewResponseBytes = %d; want contract value %d", MaxReviewResponseBytes, wantBodyBytes)
	}
	if MaxReviewReferenceBytes != wantReference {
		t.Fatalf("MaxReviewReferenceBytes = %d; want contract value %d", MaxReviewReferenceBytes, wantReference)
	}
	if MaxReviewIdentifierBytes != wantIdentifier {
		t.Fatalf("MaxReviewIdentifierBytes = %d; want contract value %d", MaxReviewIdentifierBytes, wantIdentifier)
	}
}

// TestReviewPacketEscapedWorstCaseFitsBodyBound proves the request bound covers
// the JSON-escaping worst case of the evidence content bound (ticket #312).
func TestReviewPacketEscapedWorstCaseFitsBodyBound(t *testing.T) {
	const (
		envelopeBytes   = 64 << 10
		escapeWorstCase = 6
	)
	worstCase := MaxReviewManifestBytes +
		escapeWorstCase*MaxReviewEvidenceContentTotalBytes +
		envelopeBytes
	if worstCase > MaxReviewRequestBytes {
		t.Fatalf("worst-case escaped review packet = %d bytes; request bound = %d bytes", worstCase, MaxReviewRequestBytes)
	}
	t.Logf("worst-case escaped review packet = %d bytes; request bound = %d bytes", worstCase, MaxReviewRequestBytes)
}
