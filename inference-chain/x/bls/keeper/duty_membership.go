package keeper

import (
	"errors"

	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/productscience/inference/x/bls/types"
)

// CheckDutyMembership rejects BLS duties whose creator is not in the DKG
// participant list the handler reads. MsgSubmitDealerPart and
// MsgSubmitVerificationVector are covered by the attempt checks instead.
func (k Keeper) CheckDutyMembership(ctx sdk.Context, msgs []sdk.Msg) error {
	// One epoch read per call, however many messages name that epoch.
	epochs := epochMembers{}
	for _, msg := range msgs {
		if err := k.checkDutyMembership(ctx, msg, epochs); err != nil {
			return err
		}
	}
	return nil
}

func (k Keeper) checkDutyMembership(ctx sdk.Context, msg sdk.Msg, epochs epochMembers) error {
	switch m := msg.(type) {
	case *types.MsgRespondDealerComplaints:
		return k.requireEpochParticipant(ctx, m.EpochId, m.Creator, epochs)

	case *types.MsgSubmitGroupKeyValidationSignature:
		if m.NewEpochId <= 1 {
			return sdkerrors.ErrInvalidRequest.Wrapf("epoch %d does not require group key validation", m.NewEpochId)
		}
		err := k.requireEpochParticipant(ctx, m.NewEpochId-1, m.Creator, epochs)
		if errors.Is(err, types.ErrEpochBLSDataNotFound) {
			// Same fallback as the handler.
			return k.requireEpochParticipant(ctx, m.NewEpochId, m.Creator, epochs)
		}
		return err

	case *types.MsgSubmitPartialSignature:
		epochID, err := k.signingRequestEpoch(ctx, m.RequestId)
		if err != nil {
			return err
		}
		return k.requireEpochParticipant(ctx, epochID, m.Creator, epochs)
	}
	return nil
}

// epochMembers caches the participant addresses of the epochs already read.
type epochMembers map[uint64]map[string]struct{}

func (k Keeper) requireEpochParticipant(ctx sdk.Context, epochID uint64, addr string, epochs epochMembers) error {
	members, ok := epochs[epochID]
	if !ok {
		data, err := k.GetEpochBLSDataBase(ctx, epochID)
		if err != nil {
			return err
		}
		members = make(map[string]struct{}, len(data.Participants))
		for _, p := range data.Participants {
			members[p.Address] = struct{}{}
		}
		epochs[epochID] = members
	}
	if _, ok := members[addr]; !ok {
		return sdkerrors.ErrUnauthorized.Wrapf("creator %s is not a participant in epoch %d", addr, epochID)
	}
	return nil
}

// signingRequestEpoch reads only the base request, unlike GetSigningStatus,
// which also iterates its partial signatures.
func (k Keeper) signingRequestEpoch(ctx sdk.Context, requestID []byte) (uint64, error) {
	bz, err := k.storeService.OpenKVStore(ctx).Get(types.ThresholdSigningRequestKey(requestID))
	if err != nil {
		return 0, err
	}
	if bz == nil {
		return 0, sdkerrors.ErrNotFound.Wrapf("threshold signing request %x", requestID)
	}
	var request types.ThresholdSigningRequest
	if err := k.cdc.Unmarshal(bz, &request); err != nil {
		return 0, err
	}
	return request.CurrentEpochId, nil
}
