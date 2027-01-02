package app_test

import (
	"bytes"
	"testing"
	"time"

	abci "github.com/cometbft/cometbft/abci/types"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authz "github.com/cosmos/cosmos-sdk/x/authz"
	"github.com/stretchr/testify/require"

	blstypes "github.com/productscience/inference/x/bls/types"
)

const (
	blsMemberEpoch   = uint64(43) // granter is the only DKG participant
	blsOtherEpoch    = uint64(60) // DKG without the granter
	blsFallbackEpoch = uint64(80) // granter is a member, epoch 79 has no BLS data
)

var (
	blsMemberRequest = bytes.Repeat([]byte{7}, 32)
	blsOtherRequest  = bytes.Repeat([]byte{8}, 32)
)

// setupBlsMembership seeds the DKG epochs and signing requests above. The
// granter and the grantee are both registered participants.
func setupBlsMembership(t *testing.T) msgExecCheckTxFixture {
	t.Helper()
	f := setupMsgExecCheckTx(t, true)
	ctx := f.testApp.NewUncachedContext(false, cmtproto.Header{
		Height:  f.testApp.LastBlockHeight(),
		ChainID: TallyTestChainID,
		Time:    time.Now().UTC(),
	})
	bk := f.testApp.BlsKeeper
	for epochID, member := range map[uint64]sdk.AccAddress{
		blsMemberEpoch:   f.granter,
		blsOtherEpoch:    sdk.AccAddress("another_participant_"),
		blsFallbackEpoch: f.granter,
	} {
		require.NoError(t, bk.SetEpochBLSData(ctx, blstypes.EpochBLSData{
			EpochId:      epochID,
			DkgPhase:     blstypes.DKGPhase_DKG_PHASE_COMPLETED,
			Participants: []blstypes.BLSParticipantInfo{{Address: member.String()}},
		}))
	}
	for epochID, requestID := range map[uint64][]byte{
		blsMemberEpoch: blsMemberRequest,
		blsOtherEpoch:  blsOtherRequest,
	} {
		require.NoError(t, bk.StoreThresholdSigningRequest(ctx, &blstypes.ThresholdSigningRequest{
			RequestId:           requestID,
			CurrentEpochId:      epochID,
			Status:              blstypes.ThresholdSigningStatus_THRESHOLD_SIGNING_STATUS_COLLECTING_SIGNATURES,
			DeadlineBlockHeight: 1_000_000,
		}))
	}
	for _, msg := range []sdk.Msg{
		&blstypes.MsgRespondDealerComplaints{},
		&blstypes.MsgSubmitGroupKeyValidationSignature{},
		&blstypes.MsgSubmitPartialSignature{},
	} {
		require.NoError(t, f.testApp.AuthzKeeper.SaveGrant(ctx, f.grantee, f.granter,
			authz.NewGenericAuthorization(sdk.MsgTypeURL(msg)), nil))
	}
	_, err := f.testApp.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height: f.testApp.LastBlockHeight() + 1,
		Time:   time.Now().UTC(),
	})
	require.NoError(t, err)
	_, err = f.testApp.Commit()
	require.NoError(t, err)
	return f
}

func TestBlsDutyMembership_CheckTx(t *testing.T) {
	f := setupBlsMembership(t)
	creator := f.granter.String()

	complaints := func(epochID uint64) sdk.Msg {
		return &blstypes.MsgRespondDealerComplaints{
			Creator: creator,
			EpochId: epochID,
			Responses: []blstypes.DealerComplaintResponse{{
				ResponseShareBytes:      bytes.Repeat([]byte{1}, 32),
				ResponseOpeningMaterial: bytes.Repeat([]byte{1}, 32),
			}},
		}
	}
	groupKey := func(newEpochID uint64) sdk.Msg {
		return &blstypes.MsgSubmitGroupKeyValidationSignature{
			Creator:          creator,
			NewEpochId:       newEpochID,
			SlotIndices:      []uint32{0},
			PartialSignature: bytes.Repeat([]byte{1}, 48),
		}
	}
	partial := func(requestID []byte) sdk.Msg {
		return &blstypes.MsgSubmitPartialSignature{
			Creator:          creator,
			RequestId:        requestID,
			SlotIndices:      []uint32{0},
			PartialSignature: bytes.Repeat([]byte{1}, 48),
		}
	}

	const notMember = "is not a participant in epoch"
	tests := []struct {
		name    string
		msg     sdk.Msg
		wantLog string // empty: admitted
	}{
		{"dealer complaints, member", complaints(blsMemberEpoch), ""},
		{"dealer complaints, non-member", complaints(blsOtherEpoch), notMember},
		{"dealer complaints, no BLS data", complaints(500), "epoch BLS data not found"},
		{"group key, member of the previous epoch", groupKey(blsMemberEpoch + 1), ""},
		{"group key, non-member of the previous epoch", groupKey(blsOtherEpoch + 1), notMember},
		{"group key, fallback to the new epoch", groupKey(blsFallbackEpoch), ""},
		{"group key, fallback, non-member", groupKey(blsOtherEpoch), notMember},
		{"group key, epoch 1", groupKey(1), "does not require group key validation"},
		{"partial signature, member", partial(blsMemberRequest), ""},
		{"partial signature, non-member", partial(blsOtherRequest), notMember},
		{"partial signature, unknown request", partial(bytes.Repeat([]byte{9}, 32)), "threshold signing request"},
	}
	for _, tc := range tests {
		exec := authz.NewMsgExec(f.grantee, []sdk.Msg{tc.msg})
		check := func(t *testing.T, resp *abci.ResponseCheckTx) {
			t.Helper()
			if tc.wantLog == "" {
				require.Equal(t, uint32(0), resp.Code, "CheckTx log=%q", resp.Log)
				return
			}
			require.NotEqual(t, uint32(0), resp.Code)
			require.Contains(t, resp.Log, tc.wantLog)
		}
		t.Run(tc.name+"/direct", func(t *testing.T) {
			_, resp := signCheckTx(t, f, []sdk.Msg{tc.msg}, f.granter, f.granterKey)
			check(t, resp)
			resetCheckState(t, f)
		})
		// The DAPI path: a warm key signs MsgExec for the DKG member.
		t.Run(tc.name+"/warm key", func(t *testing.T) {
			_, resp := signCheckTx(t, f, []sdk.Msg{&exec}, f.grantee, f.granteeKey)
			check(t, resp)
			resetCheckState(t, f)
		})
	}
}

// resetCheckState commits an empty block so an admitted tx does not advance
// the sequence seen by the next case.
func resetCheckState(t *testing.T, f msgExecCheckTxFixture) {
	t.Helper()
	_, err := f.testApp.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height: f.testApp.LastBlockHeight() + 1,
		Time:   time.Now().UTC(),
	})
	require.NoError(t, err)
	_, err = f.testApp.Commit()
	require.NoError(t, err)
}
