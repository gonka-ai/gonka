package state

import (
	"fmt"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"devshard/chainoracle/blocks/headertime"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/types"
)

// Test flow:
//  1. Change only the second vote to cross the strict threshold with the same nonce count.
//  2. Check fees, balance, payout, invalidation and execution counts.
func TestUsageChallengeRefundPreservesExecutionCountersInSignedSettlement(t *testing.T) {
	d := usageVoteDriver(t, true)
	id, rec := openUsageVote(t, d)
	raiseUsageVoteFloor(d, usageChallengeFloorHeight+1, []byte{0xab}, usageChallengeFloorTimeMs+540_000)
	snapshot := usageChallengeSnapshot(t, d.sm)
	group := d.sm.ExportState().Group

	settle := func(second types.UsageChallengeOutcome) (*SettlementPayload, *types.EscrowState) {
		t.Helper()
		store := testutil.MustMemoryStore(t, "escrow-1", d.user.Address(), d.sm.Config(), group, 1_000_000)
		branch := *d
		branch.sm = newUsageChallengeReplica(t, d, store)
		restoreUsageChallengeSnapshot(t, branch.sm, snapshot)
		batch := usageVotesTx(id, false,
			signedUsageVote(t, &branch, id, rec, 0, cpuViolation),
			signedUsageVote(t, &branch, id, rec, 2, second))
		branch.applyStore(batch)
		resolved := branch.sm.ExportState()
		branch.applyStore(txFinalize())
		for range len(group) {
			branch.applyStore()
		}
		settled := branch.sm.ExportState()
		require.Equal(t, types.PhaseSettlement, settled.Phase)
		root, err := branch.sm.ComputeStateRoot()
		require.NoError(t, err)
		signed, err := proto.Marshal(&types.StateSignatureContent{
			EscrowId: settled.EscrowID, Nonce: settled.LatestNonce, StateRoot: root,
		})
		require.NoError(t, err)
		sigs := make(map[uint32][]byte)
		for slot, key := range branch.hosts {
			sig, err := key.Sign(signed)
			require.NoError(t, err)
			sigs[uint32(slot)] = sig
		}
		payload, err := BuildSettlement(settled.EscrowID, *settled, sigs, settled.LatestNonce)
		require.NoError(t, err)
		gotRoot, err := VerifySettlement(*payload, group, signing.NewSecp256k1Verifier(), settled.WarmKeys)
		require.NoError(t, err)
		require.Equal(t, root, gotRoot)
		return payload, resolved
	}

	paid, paidState := settle(cpuValid)
	refunded, refundedState := settle(cpuViolation)
	require.Positive(t, rec.ActualCost)
	require.Equal(t, types.StatusFinished, paidState.Inferences[id].Status)
	require.Equal(t, types.StatusInvalidated, refundedState.Inferences[id].Status)
	require.Equal(t, paidState.Balance+rec.ActualCost, refundedState.Balance)
	require.Equal(t, paid.Fees, refunded.Fees)
	require.Equal(t, paid.Nonce, refunded.Nonce)
	want := *paid.HostStats[rec.ExecutorSlot]
	want.Cost -= rec.ActualCost
	want.Invalid++
	require.Equal(t, want, *refunded.HostStats[rec.ExecutorSlot])
	for slot, stats := range paid.HostStats {
		if slot != rec.ExecutorSlot {
			require.Equal(t, stats, refunded.HostStats[slot])
		}
	}
}

// Test flow:
//  1. Submit a negative ML vote while a challenge is open.
//  2. Check the resulting vote and payment state.
func TestUsageChallengeLeavesTheFirstNegativeMLVoteOnTheV7Path(t *testing.T) {
	for _, positives := range []int{1, 3} {
		t.Run(fmt.Sprintf("%d prior positive votes", positives), func(t *testing.T) {
			d := usageVoteDriver(t, false)
			id := startUsageChallengeInference(t, d, d.applyStore)
			d.applyStore(usageChallengeFinish(t, d, id))
			rec, live := d.sm.Inference(id)
			require.True(t, live)
			require.EqualValues(t, 2, d.sm.VoteThreshold())

			plainStore := testutil.MustMemoryStore(t, "escrow-1", d.user.Address(), d.sm.Config(), d.sm.ExportState().Group, 1_000_000)
			plain := *d
			plain.sm = newUsageChallengeReplica(t, d, plainStore)
			applied, err := d.sm.inferenceStore.GetDiffs("escrow-1", 1, d.sm.LatestNonce())
			require.NoError(t, err)
			for _, record := range applied {
				_, err := plain.sm.ApplyDiff(record.Diff)
				require.NoError(t, err)
				require.NoError(t, plainStore.AppendDiff("escrow-1", record))
			}
			plain.applyStore()
			d.applyStore(usageChallengeTx(id, streamUnbound))

			var verifiers []uint32
			for slot := range d.hosts {
				if uint32(slot) != rec.ExecutorSlot {
					verifiers = append(verifiers, uint32(slot))
				}
			}
			for i, slot := range verifiers[:positives+1] {
				tx := validationTx(t, d.hosts, "escrow-1", id, slot, i < positives)
				plain.applyStore(tx)
				d.applyStore(tx)
			}

			want := plain.sm.ExportState()
			got := d.sm.ExportState()
			dispute := got.Inferences[id]
			require.Equal(t, types.StatusChallenged, dispute.Status)
			require.EqualValues(t, positives, dispute.VotesValid)
			require.EqualValues(t, 1, dispute.VotesInvalid)
			require.Equal(t, closedML, dispute.UsageChallengeClosure)
			dispute.UsageChallenged = false
			dispute.UsageChallengeReason = 0
			dispute.UsageChallengeOpenedAtMs = 0
			dispute.UsageChallengeOpenedAtNonce = 0
			dispute.UsageChallengeQueue = nil
			dispute.UsageChallengeClosure = 0
			require.Equal(t, want, got)
		})
	}
}

// Test flow:
//  1. Prepare a signed violation batch and inject each inconsistent accounting boundary.
//  2. Check the specific refund error and require the entire state, commitment and nonce to be preserved.
//  3. Repeat with both ML transitions that share the same invalidation path.
func TestUsageChallengeRejectsInvalidRefundArithmetic(t *testing.T) {
	for _, boundary := range []struct {
		name   string
		reason string
		mutate func(*types.EscrowState, *types.HostStats, uint64)
	}{
		{"insufficient cost", "insufficient executor cost", func(_ *types.EscrowState, stats *types.HostStats, cost uint64) { stats.Cost = cost - 1 }},
		{"balance overflow", types.ErrCostOverflow.Error(), func(state *types.EscrowState, _ *types.HostStats, _ uint64) { state.Balance = math.MaxUint64 }},
		{"counter overflow", "invalid inference count overflow", func(_ *types.EscrowState, stats *types.HostStats, _ uint64) { stats.Invalid = math.MaxUint32 }},
	} {
		t.Run(boundary.name, func(t *testing.T) {
			driver := usageVoteDriver(t, false)
			id, record := openUsageVote(t, driver)
			require.Positive(t, record.ActualCost)
			var votes []*types.UsageChallengeVote
			for _, address := range record.UsageChallengeQueue {
				slot := usageVoteSlot(t, driver, address)
				votes = append(votes, signedUsageVote(t, driver, id, record, slot, cpuViolation))
			}
			driver.applyStore(usageVoteTx(id, votes[0]))
			boundary.mutate(driver.sm.state, driver.sm.state.HostStats[record.ExecutorSlot], record.ActualCost)
			checkRollback := func(transaction *types.DevshardTx) {
				t.Helper()
				before := driver.sm.ExportState()
				entries := driver.sm.ExportCommittedEntries()
				root, err := driver.sm.ComputeStateRoot()
				require.NoError(t, err)
				err = driver.apply(transaction)
				require.Error(t, err)
				require.ErrorContains(t, err, boundary.reason)
				require.Equal(t, before, driver.sm.ExportState())
				require.Equal(t, entries, driver.sm.ExportCommittedEntries())
				after, err := driver.sm.ComputeStateRoot()
				require.NoError(t, err)
				require.Equal(t, root, after)
			}
			checkRollback(usageVotesTx(id, false, votes...))
			threshold := driver.sm.VoteThreshold()
			for _, vote := range votes[:threshold] {
				driver.applyStore(validationTx(t, driver.hosts, "escrow-1", id, vote.VoterSlot, false))
			}
			deciding := votes[threshold].VoterSlot
			checkRollback(validationTx(t, driver.hosts, "escrow-1", id, deciding, false))
			checkRollback(voteTx(t, driver.hosts, "escrow-1", id, deciding, false))
		})
	}
}

// Test flow:
//  1. Run paid and refunded disputes with each combination of zero and positive prices and fees.
//  2. Count the payable transactions independently and reject a duplicate vote before settlement.
//  3. Check every slot, fees, balance, returned charge and total funds after the settlement drain.
func TestUsageChallengeSettlementConservesEscrow(t *testing.T) {
	const (
		escrow          = "escrow-1"
		initialBalance  = uint64(1_000_000)
		positivePrice   = uint64(3)
		positiveFee     = uint64(7)
		creationFee     = uint64(13)
		floorNonces     = 2
		inferenceNonces = 3
		challengeNonces = 3
		payableNonces   = floorNonces + inferenceNonces + challengeNonces
	)
	for _, price := range []uint64{0, positivePrice} {
		for _, fee := range []uint64{0, positiveFee} {
			for _, invalidate := range []bool{false, true} {
				t.Run(fmt.Sprintf("price_%d_fee_%d_invalidate_%t", price, fee, invalidate), func(t *testing.T) {
					driver := newProtocolFloorDriver(t, types.DevshardStateRootAndProtocolVersion)
					group := testutil.MakeGroup(driver.hosts)
					config := testutil.DefaultConfig(len(group))
					config.TokenPrice = price
					config.FeePerNonce = fee
					config.CreateDevshardFee = creationFee
					store := testutil.MustMemoryStore(t, escrow, driver.user.Address(), config, group, initialBalance)
					machine, err := NewStateMachine(escrow, config, group, initialBalance, driver.user.Address(),
						signing.NewSecp256k1Verifier(), store, WithVersion(types.DevshardStateRootAndProtocolVersion), WithHeaderTimes(headertime.New()))
					require.NoError(t, err)
					driver.sm = machine
					driver.raiseStored(usageChallengeFloorHeight, usageChallengeFloorHash, usageChallengeFloorTimeMs)
					id := startUsageChallengeInference(t, driver, driver.applyStore)
					finish := usageChallengeFinish(t, driver, id)
					usage := finish.GetFinishInference()
					charge := price * (usage.InputTokens + usage.OutputTokens)
					driver.applyStore(finish)
					driver.applyStore(usageChallengeTx(id, streamUnbound))
					record, found := machine.Inference(id)
					require.True(t, found)
					require.Equal(t, charge, record.ActualCost)
					var votes []*types.UsageChallengeVote
					for _, address := range record.UsageChallengeQueue {
						slot := usageVoteSlot(t, driver, address)
						votes = append(votes, signedUsageVote(t, driver, id, record, slot, cpuViolation))
					}
					driver.applyStore(usageVoteTx(id, votes[0]))
					before := machine.ExportState()
					require.ErrorIs(t, driver.apply(usageVotesTx(id, false, votes[0], votes[0])), types.ErrDuplicateVote)
					require.Equal(t, before, machine.ExportState())
					var refund uint64
					var invalid uint32
					if invalidate {
						refund = charge
						invalid = 1
					} else {
						votes = votes[:1]
					}
					driver.applyStore(usageVotesTx(id, false, votes...))
					require.EqualValues(t, payableNonces, machine.LatestNonce())
					require.Equal(t, before.Balance-fee+refund, machine.ExportState().Balance)
					driver.applyStore(txFinalize())
					for range group {
						driver.applyStore()
					}
					settled := machine.ExportState()
					require.Equal(t, types.PhaseSettlement, settled.Phase)
					payload, err := BuildSettlement(escrow, *settled, nil, settled.LatestNonce)
					require.NoError(t, err)
					require.Len(t, payload.HostStats, len(group))
					var payouts uint64
					for _, assignment := range group {
						stats := payload.HostStats[assignment.SlotID]
						require.NotNil(t, stats)
						if assignment.SlotID == usage.ExecutorSlot {
							require.Equal(t, charge-refund, stats.Cost)
							require.Equal(t, invalid, stats.Invalid)
						} else {
							require.Zero(t, stats.Cost)
							require.Zero(t, stats.Invalid)
						}
						payouts += stats.Cost
					}
					expectedFees := creationFee + payableNonces*fee
					require.Equal(t, expectedFees, payload.Fees)
					require.Equal(t, initialBalance-expectedFees-charge+refund, settled.Balance)
					require.Equal(t, initialBalance, payouts+payload.Fees+settled.Balance)
				})
			}
		}
	}
}
