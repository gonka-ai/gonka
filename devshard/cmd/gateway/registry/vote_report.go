package registry

import "devshard/types"

// VoteStage is how far a scheduled timeout vote has come: see README.md, "The timeout lane".
type VoteStage int

const (
	VoteStarted VoteStage = iota + 1
	VoteGaveUp
	VoteSkipped
)

// VoteProgress is one stage of a scheduled timeout vote, reported to the ledger: see README.md, "The timeout lane".
type VoteProgress struct {
	EscrowID    string
	Nonce       uint64
	Kind        types.TimeoutReason
	Stage       VoteStage
	Rounds      int
	Exhausted   bool
	Outcome     string
	Participant string
	Model       string
}

// SetVoteReport binds where the scheduled votes report their stages; call it before the first vote is registered.
func (r *Registry) SetVoteReport(report func(VoteProgress)) {
	r.voteReport = report
}

func (r *Registry) voteReporter(session EscrowSession, escrowID string, nonce uint64, kind types.TimeoutReason) func(stage VoteStage, rounds int, outcome string) {
	return func(stage VoteStage, rounds int, outcome string) {
		if r.voteReport == nil {
			return
		}
		progress := VoteProgress{
			EscrowID:  escrowID,
			Nonce:     nonce,
			Kind:      kind,
			Stage:     stage,
			Rounds:    rounds,
			Exhausted: stage == VoteGaveUp && rounds >= voteRoundLimit,
			Outcome:   outcome,
		}
		if record, tracked := session.Inference(nonce); tracked {
			progress.Model = record.Model
			if group := session.SnapshotStateNoInferences().Group; int(record.ExecutorSlot) < len(group) {
				progress.Participant = group[record.ExecutorSlot].ValidatorAddress
			}
		}
		r.voteReport(progress)
	}
}
