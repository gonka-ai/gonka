package types

import (
	"bytes"
	"testing"

	"google.golang.org/protobuf/proto"
)

func TestChallengeVoteContent_DomainAndFields(t *testing.T) {
	content := &ChallengeVoteContent{
		EscrowId:     "escrow-1",
		InferenceId:  7,
		Kind:         ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK,
		Fault:        ChallengeFault_CHALLENGE_FAULT_STRIKE,
		ResponseHash: []byte{1, 2, 3},
	}
	if got := SignedPreimageDomain(content); got != DomainChallengeVote {
		t.Fatalf("domain %q, want %q", got, DomainChallengeVote)
	}
	preimage, err := CanonicalSignedBytes(content)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(preimage, []byte(DomainChallengeVote)) {
		t.Fatalf("preimage missing domain prefix: %q", preimage[:min(32, len(preimage))])
	}
}

func TestStructuralChallengeKind(t *testing.T) {
	accepted := []ChallengeKind{
		ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK,
		ChallengeKind_CHALLENGE_KIND_SIGNED_COUNT_MISMATCH,
		ChallengeKind_CHALLENGE_KIND_TOKEN_COUNT,
		ChallengeKind_CHALLENGE_KIND_CONTEXT_LIMIT,
	}
	for _, kind := range accepted {
		if !StructuralChallengeKind(kind) {
			t.Fatalf("%s should be a structural kind", kind)
		}
	}
	refused := []ChallengeKind{
		ChallengeKind_CHALLENGE_KIND_UNSPECIFIED,
		ChallengeKind_CHALLENGE_KIND_VALIDATION,
		ChallengeKind(99),
	}
	for _, kind := range refused {
		if StructuralChallengeKind(kind) {
			t.Fatalf("%s should be refused", kind)
		}
	}
}

func TestChallengeKind_WireRoundTrip(t *testing.T) {
	msg := &MsgChallenge{
		InferenceId: 9,
		Kind:        ChallengeKind_CHALLENGE_KIND_TOKEN_COUNT,
		Votes: []*ChallengeVote{{
			VoterSlot: 2,
			Fault:     ChallengeFault_CHALLENGE_FAULT_STRIKE,
			Signature: []byte{9, 9},
		}},
	}
	raw, err := proto.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	var got MsgChallenge
	if err := proto.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.Kind != msg.Kind || got.InferenceId != msg.InferenceId || len(got.Votes) != 1 {
		t.Fatalf("round-trip mismatch: %+v", &got)
	}
	ev := &VerifyChallengeEvidence{
		Evidence: &VerifyChallengeEvidence_Request{
			Request: &RequestEvidence{Request: []byte("body"), Model: "m", Epoch: 3},
		},
	}
	raw, err = proto.Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}
	var evGot VerifyChallengeEvidence
	if err := proto.Unmarshal(raw, &evGot); err != nil {
		t.Fatal(err)
	}
	if evGot.GetRequest().GetModel() != "m" || evGot.GetRequest().GetEpoch() != 3 {
		t.Fatalf("evidence oneof round-trip failed: %+v", &evGot)
	}
}

func TestSpanEvidence_WireRoundTrip(t *testing.T) {
	span := &ChatFrameSpanEvidence{
		Prev: &ChatFrameEvidence{
			EscrowId: "e", InferenceId: 1, ContentHash: []byte{1}, TokenCount: 2, Sig: []byte{3},
		},
		PrevMidstate: []byte{4, 5, 6},
		SpanBytes:    []byte("data: x\n\n"),
		Cur: &ChatFrameEvidence{
			EscrowId: "e", InferenceId: 1, ContentHash: []byte{7}, TokenCount: 3, Sig: []byte{8},
		},
	}
	raw, err := proto.Marshal(span)
	if err != nil {
		t.Fatal(err)
	}
	var got ChatFrameSpanEvidence
	if err := proto.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.PrevMidstate, span.PrevMidstate) || !bytes.Equal(got.SpanBytes, span.SpanBytes) {
		t.Fatalf("midstate/span lost: %+v", &got)
	}
	if got.Cur.TokenCount != 3 || !bytes.Equal(got.Prev.ContentHash, []byte{1}) {
		t.Fatalf("frame fields lost: %+v", &got)
	}
}

func TestCanonicalSignedBytesRejectsChallengeErrorMissReplay(t *testing.T) {
	challenge := &ChallengeVoteContent{
		EscrowId:    "escrow-1",
		InferenceId: 1,
		Kind:        ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK,
		Fault:       ChallengeFault_CHALLENGE_FAULT_STRIKE,
	}
	miss := &ErrorMissVoteContent{
		EscrowId:    "escrow-1",
		InferenceId: 1,
		Accept:      true,
	}
	a, err := CanonicalSignedBytes(challenge)
	if err != nil {
		t.Fatal(err)
	}
	b, err := CanonicalSignedBytes(miss)
	if err != nil {
		t.Fatal(err)
	}
	if string(a) == string(b) {
		t.Fatal("challenge and error-miss preimages must not match")
	}
}
