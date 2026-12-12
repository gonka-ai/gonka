package app

import (
	"github.com/cosmos/cosmos-sdk/codec"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	authz "github.com/cosmos/cosmos-sdk/x/authz"

	blstypes "github.com/productscience/inference/x/bls/types"
)

// BlsDealerAttemptKeeper is the x/bls surface used by BlsDealerAttemptDecorator.
type BlsDealerAttemptKeeper interface {
	CheckAndRecordDealerPartAttempt(ctx sdk.Context, msg *blstypes.MsgSubmitDealerPart, recordAttempt bool) error
	CheckAndRecordVerificationVectorAttempt(ctx sdk.Context, msg *blstypes.MsgSubmitVerificationVector, recordAttempt bool) error
}

// BlsDealerAttemptDecorator enforces the cheap phase preconditions and the
// governed per-(epoch, participant) attempt ceiling on the two DKG messages
// whose handlers run unmetered crypto: MsgSubmitDealerPart and
// MsgSubmitVerificationVector. Each message type has its own counter.
//
// Placed after SigVerificationDecorator. For MsgExec wrappers it verifies a
// live GenericAuthorization grant in every execution mode (not only fee-exempt
// CheckTx) before touching the participant's attempt counter, so unauthorized
// wrappers can never burn an honest participant's attempts.
//
// BaseApp commits the ante store branch before running message handlers, so a
// later crypto rejection inside the handler still consumes the attempt.
type BlsDealerAttemptDecorator struct {
	blsKeeper   BlsDealerAttemptKeeper
	cdc         codec.Codec
	authzKeeper AuthzAuthorizationKeeper
}

func NewBlsDealerAttemptDecorator(
	bk BlsDealerAttemptKeeper,
	cdc codec.Codec,
	ak AuthzAuthorizationKeeper,
) BlsDealerAttemptDecorator {
	return BlsDealerAttemptDecorator{
		blsKeeper:   bk,
		cdc:         cdc,
		authzKeeper: ak,
	}
}

func (d BlsDealerAttemptDecorator) AnteHandle(ctx sdk.Context, tx sdk.Tx, simulate bool, next sdk.AnteHandler) (sdk.Context, error) {
	if d.blsKeeper == nil {
		return next(ctx, tx, simulate)
	}

	recordAttempt := shouldRecordDealerAttempt(ctx)
	if mayCarryDKGMsg(tx) {
		ctx = blstypes.WithEpochBaseCache(ctx)
	}
	for _, msg := range tx.GetMsgs() {
		if err := d.checkMessage(ctx, msg, recordAttempt); err != nil {
			return ctx, err
		}
	}
	return next(ctx, tx, simulate)
}

// mayCarryDKGMsg reports whether tx may hold a dealer part or verification vector.
func mayCarryDKGMsg(tx sdk.Tx) bool {
	for _, msg := range tx.GetMsgs() {
		switch msg.(type) {
		case *blstypes.MsgSubmitDealerPart, *blstypes.MsgSubmitVerificationVector, *authz.MsgExec:
			return true
		}
	}
	return false
}

func (d BlsDealerAttemptDecorator) checkMessage(ctx sdk.Context, msg sdk.Msg, recordAttempt bool) error {
	switch m := msg.(type) {
	case *blstypes.MsgSubmitDealerPart:
		return d.blsKeeper.CheckAndRecordDealerPartAttempt(ctx, m, recordAttempt)

	case *blstypes.MsgSubmitVerificationVector:
		return d.blsKeeper.CheckAndRecordVerificationVectorAttempt(ctx, m, recordAttempt)

	case *authz.MsgExec:
		return d.checkMsgExec(ctx, m, recordAttempt)
	}
	return nil
}

func (d BlsDealerAttemptDecorator) checkMsgExec(ctx sdk.Context, execMsg *authz.MsgExec, recordAttempt bool) error {
	if execMsg == nil || len(execMsg.Msgs) == 0 {
		return nil
	}
	if !msgExecTouchesAttemptCappedMsg(d.cdc, execMsg) {
		return nil
	}
	if d.cdc == nil || d.authzKeeper == nil {
		return sdkerrors.ErrInvalidRequest.Wrap("bls attempt check: codec and authz keeper are required")
	}

	grantee, err := sdk.AccAddressFromBech32(execMsg.Grantee)
	if err != nil {
		return err
	}

	for _, innerAny := range execMsg.Msgs {
		var inner sdk.Msg
		if err := d.cdc.UnpackAny(innerAny, &inner); err != nil {
			return err
		}
		switch m := inner.(type) {
		case *authz.MsgExec:
			if msgExecTouchesAttemptCappedMsg(d.cdc, m) {
				return errNestedMsgExec
			}

		case *blstypes.MsgSubmitDealerPart:
			if err := m.ValidateBasic(); err != nil {
				return err
			}
			if err := d.checkGrant(ctx, grantee, m.Creator, sdk.MsgTypeURL(m)); err != nil {
				return err
			}
			if err := d.blsKeeper.CheckAndRecordDealerPartAttempt(ctx, m, recordAttempt); err != nil {
				return err
			}

		case *blstypes.MsgSubmitVerificationVector:
			if err := m.ValidateBasic(); err != nil {
				return err
			}
			if err := d.checkGrant(ctx, grantee, m.Creator, sdk.MsgTypeURL(m)); err != nil {
				return err
			}
			if err := d.blsKeeper.CheckAndRecordVerificationVectorAttempt(ctx, m, recordAttempt); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkGrant requires that grantee is the message creator or holds a live
// GenericAuthorization from the creator for msgTypeURL.
func (d BlsDealerAttemptDecorator) checkGrant(
	ctx sdk.Context,
	grantee sdk.AccAddress,
	creator string,
	msgTypeURL string,
) error {
	granter, err := sdk.AccAddressFromBech32(creator)
	if err != nil {
		return err
	}
	if granter.Equals(grantee) {
		return nil
	}
	authorization, _ := d.authzKeeper.GetAuthorization(
		ctx,
		grantee,
		granter,
		msgTypeURL,
	)
	if authorization == nil {
		return authz.ErrNoAuthorizationFound
	}
	if _, ok := authorization.(*authz.GenericAuthorization); !ok {
		return authz.ErrNoAuthorizationFound
	}
	return nil
}

// msgExecTouchesAttemptCappedMsg reports whether execMsg (at any nesting depth
// up to maxFeeExecDepth+1) carries a MsgSubmitDealerPart or a
// MsgSubmitVerificationVector. Unrelated MsgExec payloads are left untouched by
// this decorator.
func msgExecTouchesAttemptCappedMsg(cdc codec.Codec, execMsg *authz.MsgExec) bool {
	return msgExecTouchesAttemptCappedMsgAt(cdc, execMsg, 0)
}

func msgExecTouchesAttemptCappedMsgAt(cdc codec.Codec, execMsg *authz.MsgExec, depth int) bool {
	if execMsg == nil || depth > maxFeeExecDepth+1 {
		return false
	}
	dealerTypeURL := sdk.MsgTypeURL((*blstypes.MsgSubmitDealerPart)(nil))
	verificationTypeURL := sdk.MsgTypeURL((*blstypes.MsgSubmitVerificationVector)(nil))
	execTypeURL := sdk.MsgTypeURL((*authz.MsgExec)(nil))
	for _, innerAny := range execMsg.Msgs {
		if innerAny == nil {
			continue
		}
		if innerAny.TypeUrl == dealerTypeURL || innerAny.TypeUrl == verificationTypeURL {
			return true
		}
		if innerAny.TypeUrl == execTypeURL && cdc != nil {
			var nested sdk.Msg
			if err := cdc.UnpackAny(innerAny, &nested); err != nil {
				// Fail closed on unparseable nested MsgExec so it cannot hide a capped message.
				return true
			}
			if nestedExec, ok := nested.(*authz.MsgExec); ok && msgExecTouchesAttemptCappedMsgAt(cdc, nestedExec, depth+1) {
				return true
			}
		}
	}
	return false
}

func shouldRecordDealerAttempt(ctx sdk.Context) bool {
	switch ctx.ExecMode() {
	case sdk.ExecModePrepareProposal,
		sdk.ExecModeProcessProposal,
		sdk.ExecModeVoteExtension,
		sdk.ExecModeVerifyVoteExtension:
		return false
	default:
		return true
	}
}
