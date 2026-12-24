package app

import (
	"github.com/cosmos/cosmos-sdk/codec"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	authztypes "github.com/cosmos/cosmos-sdk/x/authz"
	inferencemodulekeeper "github.com/productscience/inference/x/inference/keeper"
	inferencetypes "github.com/productscience/inference/x/inference/types"
)

type PocPeriodValidationDecorator struct {
	inferenceKeeper *inferencemodulekeeper.Keeper
	cdc             codec.Codec
}

func NewPocPeriodValidationDecorator(ik *inferencemodulekeeper.Keeper, cdc codec.Codec) PocPeriodValidationDecorator {
	return PocPeriodValidationDecorator{
		inferenceKeeper: ik,
		cdc:             cdc,
	}
}

func (ppd PocPeriodValidationDecorator) checkPocMessageTooLate(ctx sdk.Context, msg sdk.Msg) error {
	if ppd.inferenceKeeper == nil {
		return nil
	}

	switch m := msg.(type) {
	case *inferencetypes.MsgSubmitPocBatch:
		params, err := ppd.inferenceKeeper.GetParams(ctx)
		if err != nil {
			return err
		}
		if !params.PocParams.PocV2Enabled {
			if err := ppd.inferenceKeeper.CheckPoCMessageTooLate(ctx, m.PocStageStartBlockHeight, inferencemodulekeeper.PoCWindowBatch); err != nil {
				ppd.inferenceKeeper.LogDebug(
					"AnteHandle: PocPeriodValidation - rejecting MsgSubmitPocBatch as too late",
					inferencetypes.PoC,
					"msg_type_url", sdk.MsgTypeURL(msg),
					"pocStageStartBlockHeight", m.PocStageStartBlockHeight,
					"currentBlockHeight", ctx.BlockHeight(),
					"error", err,
				)
				return err
			}
			return nil
		}
		ppd.inferenceKeeper.LogDebug(
			"AnteHandle: PocPeriodValidation - rejecting deprecated MsgSubmitPocBatch (V2 mode)",
			inferencetypes.PoC,
			"msg_type_url", sdk.MsgTypeURL(msg),
		)
		return inferencetypes.ErrDeprecated

	case *inferencetypes.MsgSubmitPocValidationsV2:
		params, err := ppd.inferenceKeeper.GetParams(ctx)
		if err != nil {
			return err
		}
		if !params.PocParams.PocV2Enabled {
			ppd.inferenceKeeper.LogDebug(
				"AnteHandle: PocPeriodValidation - rejecting MsgSubmitPocValidationsV2 (V1 mode)",
				inferencetypes.PoC,
				"msg_type_url", sdk.MsgTypeURL(msg),
			)
			return inferencetypes.ErrNotSupported
		}
		if err := ppd.inferenceKeeper.CheckPoCMessageTooLate(ctx, m.PocStageStartBlockHeight, inferencemodulekeeper.PoCWindowValidation); err != nil {
			ppd.inferenceKeeper.LogDebug(
				"AnteHandle: PocPeriodValidation - rejecting MsgSubmitPocValidationsV2 as too late",
				inferencetypes.PoC,
				"msg_type_url", sdk.MsgTypeURL(msg),
				"pocStageStartBlockHeight", m.PocStageStartBlockHeight,
				"currentBlockHeight", ctx.BlockHeight(),
				"error", err,
			)
			return err
		}

	case *inferencetypes.MsgPoCV2StoreCommit:
		params, err := ppd.inferenceKeeper.GetParams(ctx)
		if err != nil {
			return err
		}
		if !params.PocParams.PocV2Enabled {
			ppd.inferenceKeeper.LogDebug(
				"AnteHandle: PocPeriodValidation - rejecting MsgPoCV2StoreCommit (V1 mode)",
				inferencetypes.PoC,
				"msg_type_url", sdk.MsgTypeURL(msg),
			)
			return inferencetypes.ErrNotSupported
		}
		if err := ppd.inferenceKeeper.CheckPoCMessageTooLate(ctx, m.PocStageStartBlockHeight, inferencemodulekeeper.PoCWindowBatch); err != nil {
			ppd.inferenceKeeper.LogDebug(
				"AnteHandle: PocPeriodValidation - rejecting MsgPoCV2StoreCommit",
				inferencetypes.PoC,
				"msg_type_url", sdk.MsgTypeURL(msg),
				"pocStageStartBlockHeight", m.PocStageStartBlockHeight,
				"currentBlockHeight", ctx.BlockHeight(),
				"error", err,
			)
			return err
		}
		if err := ppd.inferenceKeeper.CheckPoCV2StoreCommitMempool(ctx, m); err != nil {
			ppd.inferenceKeeper.LogDebug(
				"AnteHandle: PocPeriodValidation - rejecting MsgPoCV2StoreCommit mempool",
				inferencetypes.PoC,
				"msg_type_url", sdk.MsgTypeURL(msg),
				"pocStageStartBlockHeight", m.PocStageStartBlockHeight,
				"currentBlockHeight", ctx.BlockHeight(),
				"error", err,
			)
			return err
		}

	case *inferencetypes.MsgMLNodeWeightDistribution:
		params, err := ppd.inferenceKeeper.GetParams(ctx)
		if err != nil {
			return err
		}
		if !params.PocParams.PocV2Enabled {
			ppd.inferenceKeeper.LogDebug(
				"AnteHandle: PocPeriodValidation - rejecting MsgMLNodeWeightDistribution (V1 mode)",
				inferencetypes.PoC,
				"msg_type_url", sdk.MsgTypeURL(msg),
			)
			return inferencetypes.ErrNotSupported
		}
		if err := ppd.inferenceKeeper.CheckPoCMessageTooLate(ctx, m.PocStageStartBlockHeight, inferencemodulekeeper.PoCWindowValidation); err != nil {
			ppd.inferenceKeeper.LogDebug(
				"AnteHandle: PocPeriodValidation - rejecting MsgMLNodeWeightDistribution",
				inferencetypes.PoC,
				"msg_type_url", sdk.MsgTypeURL(msg),
				"pocStageStartBlockHeight", m.PocStageStartBlockHeight,
				"currentBlockHeight", ctx.BlockHeight(),
				"error", err,
			)
			return err
		}
	}

	return nil
}

func (ppd PocPeriodValidationDecorator) checkPocMessageSender(ctx sdk.Context, msg sdk.Msg) error {
	if ppd.inferenceKeeper == nil {
		return nil
	}

	cdc, err := ppd.msgCodec()
	if err != nil {
		return err
	}

	signers, _, err := cdc.GetMsgV1Signers(msg)
	if err != nil {
		return err
	}
	if len(signers) != 1 {
		return authztypes.ErrAuthorizationNumOfSigners
	}

	granter := sdk.AccAddress(signers[0])
	found, err := ppd.inferenceKeeper.Participants.Has(ctx, granter)
	if err != nil {
		return err
	}
	if !found {
		return inferencetypes.ErrParticipantNotFound
	}
	return nil
}

func (ppd PocPeriodValidationDecorator) checkMessage(ctx sdk.Context, msg sdk.Msg) error {
	switch m := msg.(type) {
	case *inferencetypes.MsgSubmitPocBatch, *inferencetypes.MsgPoCV2StoreCommit:
		if err := ppd.checkPocMessageSender(ctx, msg); err != nil {
			return err
		}
		return ppd.checkPocMessageTooLate(ctx, msg)

	case *inferencetypes.MsgSubmitPocValidationsV2:
		if err := ppd.checkPocMessageSender(ctx, msg); err != nil {
			return err
		}
		if err := ppd.checkPocMessageTooLate(ctx, msg); err != nil {
			return err
		}
		return ppd.checkPocValidationShape(ctx, m)

	case *inferencetypes.MsgMLNodeWeightDistribution:
		// Raw bounds run before permission, window, and store lookups, including
		// a distribution unpacked from MsgExec. A non-participant still receives
		// this error when the message is over the fixed ceiling.
		if err := m.ValidateRawBounds(); err != nil {
			return err
		}
		if err := ppd.checkPocMessageSender(ctx, msg); err != nil {
			return err
		}
		if err := ppd.checkPocMessageTooLate(ctx, msg); err != nil {
			return err
		}
		return ppd.checkMLNodeWeightDistribution(ctx, m)

	case *inferencetypes.MsgPoCChallengeStoreCommit:
		if ppd.inferenceKeeper == nil {
			return nil
		}
		return ppd.inferenceKeeper.CheckPoCChallengeStoreCommitMempool(ctx, m)

	case *authztypes.MsgExec:
		// Recursively validate messages inside MsgExec. Fail closed on
		// unpack errors and nested wrappers — this is a mempool admission filter.
		if ppd.cdc == nil {
			return sdkerrors.ErrInvalidRequest.Wrap("codec is required to unpack MsgExec")
		}
		for _, innerMsg := range m.Msgs {
			var unwrapped sdk.Msg
			if err := ppd.cdc.UnpackAny(innerMsg, &unwrapped); err != nil {
				if ppd.inferenceKeeper != nil {
					ppd.inferenceKeeper.LogDebug(
						"AnteHandle: PocPeriodValidation - failed to unpack authz MsgExec inner msg",
						inferencetypes.PoC,
						"error", err,
					)
				}
				return err
			}
			if _, nested := unwrapped.(*authztypes.MsgExec); nested {
				return errNestedMsgExec
			}
			if err := ppd.checkMessage(ctx, unwrapped); err != nil {
				return err
			}
		}
	}

	return nil
}

// checkPocValidationShape drops a fee-exempt validation batch whose rows do
// not match live validation shape. The handler still skips those rows when a
// proposer includes the transaction anyway.
func (ppd PocPeriodValidationDecorator) checkPocValidationShape(ctx sdk.Context, msg *inferencetypes.MsgSubmitPocValidationsV2) error {
	if ppd.inferenceKeeper == nil || msg == nil {
		return nil
	}
	params, err := ppd.inferenceKeeper.GetParams(ctx)
	if err != nil {
		return err
	}
	if len(msg.Validations) == 0 {
		return inferencetypes.ErrIllegalState.Wrap("validations must not be empty")
	}
	if len(msg.Validations) > params.GetEpochValidationParams().ValidationsPerMessageLimit() {
		return inferencetypes.ErrIllegalState.Wrap("too many validations in one message")
	}
	if _, err := inferencetypes.CanonicalAccAddress(msg.Creator); err != nil {
		return err
	}
	governanceModels := make(map[string]struct{})
	for _, validation := range msg.Validations {
		if validation == nil || validation.ModelId == "" {
			return inferencetypes.ErrInvalidModel
		}
		if _, seen := governanceModels[validation.ModelId]; !seen {
			if !ppd.inferenceKeeper.IsValidGovernanceModel(ctx, validation.ModelId) {
				return inferencetypes.ErrInvalidModel
			}
			governanceModels[validation.ModelId] = struct{}{}
		}
		target, err := inferencetypes.CanonicalAccAddress(validation.ParticipantAddress)
		if err != nil {
			return sdkerrors.ErrInvalidAddress.Wrap("validation target is not canonical")
		}
		if found, err := ppd.inferenceKeeper.Participants.Has(ctx, target); err != nil || !found {
			return inferencetypes.ErrParticipantNotFound
		}
		hasCommit, err := ppd.inferenceKeeper.HasPoCV2StoreCommit(ctx, msg.PocStageStartBlockHeight, target.String(), validation.ModelId)
		if err != nil {
			return err
		}
		if !hasCommit {
			return inferencetypes.ErrIllegalState
		}
	}
	return nil
}

type pocVoterEligibilityKey struct {
	stage  int64
	signer string
}

// PocVoterEligibilityDecorator rejects MsgSubmitPocValidationsV2 in CheckTx
// when the signer lacks positive voting power for a submitted model in the
// stage's PoCValidationSnapshot (unless the signer is an enabled genesis
// guardian).
//
// Placed after SigVerificationDecorator and MsgExecAuthorizationDecorator so
// unauthenticated or unauthorized transactions cannot trigger a snapshot read.
type PocVoterEligibilityDecorator struct {
	inferenceKeeper *inferencemodulekeeper.Keeper
	cdc             codec.Codec
}

func NewPocVoterEligibilityDecorator(ik *inferencemodulekeeper.Keeper, cdc codec.Codec) PocVoterEligibilityDecorator {
	return PocVoterEligibilityDecorator{
		inferenceKeeper: ik,
		cdc:             cdc,
	}
}

func (d PocVoterEligibilityDecorator) AnteHandle(ctx sdk.Context, tx sdk.Tx, simulate bool, next sdk.AnteHandler) (sdk.Context, error) {
	if simulate {
		return next(ctx, tx, simulate)
	}
	if !ctx.IsCheckTx() {
		return next(ctx, tx, simulate)
	}
	if d.inferenceKeeper == nil {
		return next(ctx, tx, simulate)
	}

	var cache map[pocVoterEligibilityKey]inferencemodulekeeper.PocStageVoterEligibility
	for _, msg := range tx.GetMsgs() {
		if err := d.checkMessage(ctx, msg, &cache); err != nil {
			return ctx, err
		}
	}
	return next(ctx, tx, simulate)
}

func (d PocVoterEligibilityDecorator) checkMessage(
	ctx sdk.Context,
	msg sdk.Msg,
	cache *map[pocVoterEligibilityKey]inferencemodulekeeper.PocStageVoterEligibility,
) error {
	switch m := msg.(type) {
	case *inferencetypes.MsgSubmitPocValidationsV2:
		return d.checkVoterEligibility(ctx, m, cache)

	case *authztypes.MsgExec:
		if d.cdc == nil {
			return sdkerrors.ErrInvalidRequest.Wrap("codec is required to unpack MsgExec")
		}
		for _, innerMsg := range m.Msgs {
			var unwrapped sdk.Msg
			if err := d.cdc.UnpackAny(innerMsg, &unwrapped); err != nil {
				return err
			}
			if _, nested := unwrapped.(*authztypes.MsgExec); nested {
				return errNestedMsgExec
			}
			if err := d.checkMessage(ctx, unwrapped, cache); err != nil {
				return err
			}
		}
	}
	return nil
}

func (d PocVoterEligibilityDecorator) checkVoterEligibility(
	ctx sdk.Context,
	msg *inferencetypes.MsgSubmitPocValidationsV2,
	cache *map[pocVoterEligibilityKey]inferencemodulekeeper.PocStageVoterEligibility,
) error {
	if d.inferenceKeeper == nil || msg == nil {
		return nil
	}
	signer, err := inferencetypes.CanonicalAccAddress(msg.Creator)
	if err != nil {
		return err
	}
	key := pocVoterEligibilityKey{
		stage:  msg.PocStageStartBlockHeight,
		signer: signer.String(),
	}
	var eligibility inferencemodulekeeper.PocStageVoterEligibility
	var cached bool
	if *cache != nil {
		eligibility, cached = (*cache)[key]
	}
	if !cached {
		var found bool
		eligibility, found, err = d.inferenceKeeper.BuildPocStageVoterEligibility(ctx, msg.PocStageStartBlockHeight, signer.String())
		if err != nil {
			return err
		}
		if !found {
			return inferencetypes.ErrIllegalState.Wrap("validation snapshot not found for stage")
		}
		if *cache == nil {
			*cache = make(map[pocVoterEligibilityKey]inferencemodulekeeper.PocStageVoterEligibility, 1)
		}
		(*cache)[key] = eligibility
	}
	hasEligibleRow := false
	for _, validation := range msg.Validations {
		if validation == nil {
			return inferencetypes.ErrInvalidModel
		}
		if !hasEligibleRow && eligibility.CanValidateModel(validation.ModelId) {
			hasEligibleRow = true
		}
	}
	if !hasEligibleRow {
		return inferencetypes.ErrIllegalState.Wrap("signer has no voting power for any submitted model in stage snapshot")
	}
	return nil
}

// checkMLNodeWeightDistribution runs the same canonical admission the handler
// uses, so an honest mempool accepts every distribution that would be stored.
func (ppd PocPeriodValidationDecorator) checkMLNodeWeightDistribution(ctx sdk.Context, msg *inferencetypes.MsgMLNodeWeightDistribution) error {
	if ppd.inferenceKeeper == nil || msg == nil {
		return nil
	}
	addr, err := sdk.AccAddressFromBech32(msg.Creator)
	if err != nil {
		return sdkerrors.ErrInvalidAddress.Wrapf("invalid creator address: %s", err)
	}
	_, err = ppd.inferenceKeeper.CanonicalMLNodeWeightDistribution(ctx, msg.PocStageStartBlockHeight, addr, msg.Entries)
	return err
}

func (ppd PocPeriodValidationDecorator) AnteHandle(ctx sdk.Context, tx sdk.Tx, simulate bool, next sdk.AnteHandler) (sdk.Context, error) {
	if simulate {
		return next(ctx, tx, simulate)
	}

	// Only perform validation during CheckTx (including ReCheckTx)
	if !ctx.IsCheckTx() {
		return next(ctx, tx, simulate)
	}

	msgs := tx.GetMsgs()
	if n := countPocMessages(msgs); n > MaxPocMessagesPerTx {
		return ctx, sdkerrors.ErrInvalidRequest.Wrapf("too many PoC messages in one tx: %d > %d", n, MaxPocMessagesPerTx)
	}
	for _, msg := range msgs {
		if err := ppd.checkMessage(ctx, msg); err != nil {
			return ctx, err
		}
	}

	return next(ctx, tx, simulate)
}

// MaxPocMessagesPerTx bounds the PoC messages one tx may carry, counting those
// inside MsgExec. dapi sends one per tx, or one per stage height for batched
// validations, so the bound only stops a tx that multiplies CheckTx work.
const MaxPocMessagesPerTx = 8

var pocMessageTypeURLs = map[string]struct{}{
	sdk.MsgTypeURL(&inferencetypes.MsgSubmitPocBatch{}):                {},
	sdk.MsgTypeURL(&inferencetypes.MsgPoCV2StoreCommit{}):              {},
	sdk.MsgTypeURL(&inferencetypes.MsgSubmitPocValidationsV2{}):        {},
	sdk.MsgTypeURL(&inferencetypes.MsgMLNodeWeightDistribution{}):      {},
	sdk.MsgTypeURL(&inferencetypes.MsgPoCChallengeStoreCommit{}):       {},
	sdk.MsgTypeURL(&inferencetypes.MsgSubmitPoCChallengeValidations{}): {},
}

// countPocMessages counts by type URL, so it needs no unpacking and no store.
func countPocMessages(msgs []sdk.Msg) int {
	n := 0
	for _, msg := range msgs {
		if exec, ok := msg.(*authztypes.MsgExec); ok {
			for _, inner := range exec.Msgs {
				if inner == nil {
					continue
				}
				if _, ok := pocMessageTypeURLs[inner.TypeUrl]; ok {
					n++
				}
			}
			continue
		}
		if _, ok := pocMessageTypeURLs[sdk.MsgTypeURL(msg)]; ok {
			n++
		}
	}
	return n
}

func (ppd PocPeriodValidationDecorator) msgCodec() (codec.Codec, error) {
	if ppd.cdc != nil {
		return ppd.cdc, nil
	}
	return nil, sdkerrors.ErrInvalidRequest.Wrap("codec is required for PoC sender check")
}
