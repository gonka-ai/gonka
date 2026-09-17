package queryapi

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"time"

	cryptotypes "github.com/cometbft/cometbft/proto/tendermint/crypto"
	comettypes "github.com/cometbft/cometbft/types"
	"github.com/cosmos/cosmos-sdk/client/grpc/cmtservice"
	"github.com/golang/protobuf/proto"
	"github.com/labstack/echo/v4"
	inferencetypes "github.com/productscience/inference/x/inference/types"

	"common/chain"
	"common/logging"
	"common/observability"
	"common/queryapi/gen"
	"common/utils"
)

// See: decentralized-api/internal/server/public/get_epoch.go:28
func (h *Handlers) GetEpoch(ctx echo.Context, epoch string) error {
	if epoch != "latest" {
		return echo.NewHTTPError(http.StatusBadRequest, "Only getting info for current epoch is supported at the moment")
	}
	epochInfo, err := h.chain.InferenceQueryClient().EpochInfo(
		ctx.Request().Context(),
		&inferencetypes.QueryEpochInfoRequest{},
	)
	if err != nil {
		return grpcErrorToHTTP(err)
	}

	if epochInfo.Params.EpochParams == nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "epoch params missing")
	}
	epochContext := inferencetypes.NewEpochContext(epochInfo.LatestEpoch, *epochInfo.Params.EpochParams)
	nextEpochContext := epochContext.NextEpochContext()
	// Match legacy dapi: encode EpochParams (not full Params) via encoding/json
	// so int64 fields stay numbers. ProtoMarshalJSON would nest Params and
	// stringify int64s (epoch_length etc.).
	//
	// active_confirmation_poc_event is omitted when there is no active event.
	var activeConfirmationPoc *gen.RawProtoJson
	if epochInfo.ActiveConfirmationPocEvent != nil {
		raw, err := protoToAPIJSON(epochInfo.ActiveConfirmationPocEvent)
		if err != nil {
			logging.Error("Failed to encode confirmation PoC event", inferencetypes.Server, "error", err)
			return echo.NewHTTPError(http.StatusInternalServerError, "failed to encode confirmation PoC event")
		}
		activeConfirmationPoc = &raw
	}
	return ctx.JSON(http.StatusOK, gen.EpochResponse{
		BlockHeight: gen.Int64(epochInfo.BlockHeight),
		LatestEpoch: gen.LatestEpoch{
			Index:               gen.Uint64(epochInfo.LatestEpoch.Index),
			PocStartBlockHeight: gen.Int64(epochInfo.LatestEpoch.PocStartBlockHeight),
		},
		Phase:                      string(epochContext.GetCurrentPhase(epochInfo.BlockHeight)),
		EpochStages:                epochContext.GetEpochStages(),
		NextEpochStages:            nextEpochContext.GetEpochStages(),
		EpochParams:                *epochInfo.Params.EpochParams,
		IsConfirmationPocActive:    epochInfo.IsConfirmationPocActive,
		ActiveConfirmationPocEvent: activeConfirmationPoc,
	})
}

// Ported from decentralized-api/internal/server/public/get_participants_handler.go:102
// Changes:
//   - Chain query uses CometServiceClient.ABCIQuery (gRPC) instead of the old Tendermint RPC helper.
//   - Participant addresses are returned as bech32 consensus addresses instead of hex-uppercase.
//   - The answer is shared between callers: for one block while the epoch can
//     still change, for an hour once it is past; see sharedRead.
func (h *Handlers) GetEpochParticipants(ctx echo.Context, epochString string) error {
	reqCtx := ctx.Request().Context()

	// "current" has its own read, so requests for many different epoch
	// numbers cannot take the slot it needs.
	if epochString == "current" {
		answer, err := h.currentEpochParticipants.get(reqCtx, epochString, func(loadCtx context.Context) (epochAnswer, error) {
			epoch, err := getEpochFromParam(loadCtx, epochString, h.chain.InferenceQueryClient())
			if err != nil {
				logging.Error("Failed to resolve epoch from context", inferencetypes.Server, "error", err)
				return epochAnswer{}, err
			}
			resp, complete, err := h.getEpochParticipants(loadCtx, epoch)
			if err != nil {
				return epochAnswer{}, err
			}
			return epochAnswer{resp: resp, complete: complete}, nil
		})
		if err != nil {
			return sharedReadError(ctx, err)
		}
		return ctx.JSON(http.StatusOK, answer.resp)
	}

	// A number is parsed without a chain query, and the parsed value is the
	// key, so "7" and "007" are one entry.
	epoch, err := getEpochFromParam(reqCtx, epochString, nil)
	if err != nil {
		logging.Error("Failed to resolve epoch from context", inferencetypes.Server, "error", err)
		return err
	}
	if epoch == 0 {
		return echo.NewHTTPError(http.StatusBadRequest, "Epoch enumeration starts with 1")
	}
	answer, err := h.epochParticipants.get(reqCtx, strconv.FormatUint(epoch, 10), func(loadCtx context.Context) (epochAnswer, error) {
		// The order matters. The epoch must already be past before its data
		// is read. Asked the other way round, an epoch that ends between the
		// two reads would look past with data read while it was current, and
		// an exclusion recorded in its last block would be missing for an hour.
		past := h.isPastEpoch(loadCtx, epoch)
		resp, complete, err := h.getEpochParticipants(loadCtx, epoch)
		if err != nil {
			return epochAnswer{}, err
		}
		return epochAnswer{resp: resp, complete: complete, settled: past && complete}, nil
	})
	if err != nil {
		return sharedReadError(ctx, err)
	}
	return ctx.JSON(http.StatusOK, answer.resp)
}

// epochAnswer is what is stored for an epoch.
type epochAnswer struct {
	resp *gen.ActiveParticipantWithProof
	// complete: the block, the proof and the excluded list were all loaded.
	complete bool
	// settled: an epoch that was below the current one before its data was
	// read, loaded in full. In block processing the chain writes active
	// participants once, before the epoch starts, and records exclusions under
	// the current epoch only, so this answer does not change any more.
	// Upgrade handlers have rewritten stored active participants; pastEpochKeep
	// bounds how long an answer from before such an upgrade can stay.
	settled bool
}

// epochAnswerLifetime is how long one epoch's answer is kept: an hour for a
// settled one, a second for an incomplete one so that the missing part is
// asked for again soon, the config's one block for the rest.
func epochAnswerLifetime(a epochAnswer, _ time.Duration) (fresh, usable time.Duration, ok bool) {
	switch {
	case a.settled:
		return pastEpochKeep, pastEpochKeep, true
	case !a.complete:
		return incompleteEpochKeep, incompleteEpochKeep, true
	}
	return 0, 0, false
}

// isPastEpoch reports whether epoch is below the chain's current epoch. When
// the current epoch cannot be read the answer is false, which only means the
// epoch's answer is kept for the short time.
func (h *Handlers) isPastEpoch(ctx context.Context, epoch uint64) bool {
	current, err := h.currentEpochNumber.get(ctx, "number", func(loadCtx context.Context) (uint64, error) {
		resp, err := h.chain.InferenceQueryClient().GetCurrentEpoch(loadCtx, &inferencetypes.QueryGetCurrentEpochRequest{})
		if err != nil {
			return 0, err
		}
		return resp.Epoch, nil
	})
	return err == nil && epoch < current
}

const (
	// pastEpochKeep is how long a settled epoch's answer is kept. The answer
	// would stay correct for longer; an hour bounds how long a wrong one
	// could stay.
	pastEpochKeep = time.Hour
	// incompleteEpochKeep is how long an answer with a missing part is kept.
	// It is still shared by callers that arrive together.
	incompleteEpochKeep = time.Second
)

// The epoch participants answer costs the node five or six queries, one with a proof.
// It is kept for about one block, which bounds how stale the excluded list can
// be, and callers that miss together wait for one load. A load takes well
// under a second on a healthy node; a caller waits 10 seconds for it.
var (
	currentEpochParticipantsRead = sharedReadConfig{
		fresh:      6 * time.Second,
		usable:     6 * time.Second,
		retry:      time.Second,
		loadLimit:  30 * time.Second,
		callerWait: 10 * time.Second,
		slots:      1,
		slotWait:   2 * time.Second,
		maxWaiting: 1,
		maxKeys:    1,
	}
	// Numbered epochs share eight loads at a time and a short waiting line, so
	// a run over many epoch numbers is refused instead of queued on the node.
	// One answer is about 1 MB, so 32 of them are held at most.
	epochParticipantsRead = sharedReadConfig{
		fresh:      6 * time.Second,
		usable:     6 * time.Second,
		retry:      time.Second,
		loadLimit:  30 * time.Second,
		callerWait: 10 * time.Second,
		slots:      8,
		slotWait:   2 * time.Second,
		maxWaiting: 16,
		maxKeys:    32,
	}
	// The current epoch's number, read to tell a past epoch from the current
	// one. A stale number is the lower one, so it can only make an epoch look
	// current for a few seconds longer, never past too early.
	currentEpochNumberRead = sharedReadConfig{
		fresh:      6 * time.Second,
		usable:     6 * time.Second,
		retry:      time.Second,
		loadLimit:  10 * time.Second,
		callerWait: 5 * time.Second,
		slots:      1,
		slotWait:   2 * time.Second,
		maxWaiting: 1,
		maxKeys:    1,
	}
)

func getEpochFromParam(ctx context.Context, e string, qc chain.InferenceClient) (uint64, error) {
	if e == "" {
		return 0, echo.NewHTTPError(http.StatusBadRequest, "Invalid epoch id")
	}
	if e != "current" {
		epochToProcess, err := strconv.ParseUint(e, 10, 64)
		if err != nil {
			return 0, echo.NewHTTPError(http.StatusBadRequest, "Invalid epoch id")
		}
		return epochToProcess, nil
	}
	currEpoch, err := qc.GetCurrentEpoch(ctx, &inferencetypes.QueryGetCurrentEpochRequest{})
	if err != nil {
		logging.Error("Failed to get current epoch", inferencetypes.Participants, "error", err)
		return 0, grpcErrorToHTTP(err)
	}
	logging.Info("Current epoch resolved.", inferencetypes.Participants, "epoch", currEpoch.Epoch)
	return currEpoch.Epoch, nil
}

// getEpochParticipants loads one epoch's answer. complete is false when a part
// the handler treats as optional is missing: the block, the proof, or the
// excluded list. Such an answer is returned to the caller as before, but it
// must not be kept as settled.
func (h *Handlers) getEpochParticipants(ctx context.Context, epoch uint64) (*gen.ActiveParticipantWithProof, bool, error) {
	if epoch == 0 {
		return nil, false, echo.NewHTTPError(http.StatusBadRequest, "Epoch enumeration starts with 1")
	}

	// First query without proof to read CreatedAtBlockHeight from the value.
	// A second query anchors the proof at that specific height so it verifies
	// against the block+1 header rather than the latest state root.
	valueCtx, valueOp := observability.Chain.StartStoreQuery(ctx, "inference", false, 0)
	var valueErr error
	defer valueOp.FinishErr(&valueErr)

	valueResult, err := h.chain.CometServiceClient().ABCIQuery(valueCtx, &cmtservice.ABCIQueryRequest{
		Path: "store/inference/key",
		Data: inferencetypes.ActiveParticipantsFullKey(epoch),
	})
	if err != nil {
		valueErr = err
		logging.Error("Failed to query active participants", inferencetypes.Participants, "error", err)
		return nil, false, err
	}
	if valueResult.Code != 0 {
		logging.Error("ABCI query failed", inferencetypes.Participants, "code", valueResult.Code, "log", valueResult.Log)
		return nil, false, echo.NewHTTPError(http.StatusNotFound, "active participants not found for epoch")
	}
	if len(valueResult.Value) == 0 {
		return nil, false, echo.NewHTTPError(http.StatusNotFound, "active participants not found for epoch")
	}

	var activeParticipants inferencetypes.ActiveParticipants
	if err := proto.Unmarshal(valueResult.Value, &activeParticipants); err != nil {
		logging.Error("Failed to unmarshal active participants", inferencetypes.Participants, "error", err)
		return nil, false, err
	}
	logging.Debug("Active participants retrieved", inferencetypes.Participants,
		"epoch", epoch,
		"count", len(activeParticipants.Participants))

	// Re-query at CreatedAtBlockHeight with proof so the proof is anchored to the
	// correct historical state root. Block+1 commits the app hash for that height.
	//
	// Both steps need a known creation height. At height <= 0 ABCIQuery serves
	// the latest state, so the proof would be anchored to the latest root while
	// block+1 below resolves to block 1 — a pair that can never verify. Skip
	// both and return the value without a proof bundle rather than with an
	// inconsistent one.
	var (
		result      *cmtservice.ABCIQueryResponse
		blockP1Resp *cmtservice.GetBlockByHeightResponse
	)
	if proofHeight := activeParticipants.CreatedAtBlockHeight; proofHeight > 0 {
		proofCtx, proofOp := observability.Chain.StartStoreQuery(ctx, "inference", true, proofHeight)
		var proofErr error
		defer proofOp.FinishErr(&proofErr)

		result, err = h.chain.CometServiceClient().ABCIQuery(proofCtx, &cmtservice.ABCIQueryRequest{
			Path:   "store/inference/key",
			Data:   inferencetypes.ActiveParticipantsFullKey(epoch),
			Height: proofHeight,
			Prove:  true,
		})
		if err != nil {
			proofErr = err
			logging.Error("Failed to query active participants with proof", inferencetypes.Participants, "error", err)
			return nil, false, err
		}
		if result.Code != 0 {
			logging.Error("ABCI proof query failed", inferencetypes.Participants, "code", result.Code, "log", result.Log)
			return nil, false, echo.NewHTTPError(http.StatusNotFound, "active participants not found for epoch")
		}

		blockP1Resp, err = h.chain.CometServiceClient().GetBlockByHeight(ctx, &cmtservice.GetBlockByHeightRequest{
			Height: proofHeight + 1,
		})
		if err != nil {
			// Non-fatal: block+1 may not exist yet for the current epoch.
			logging.Error("Failed to get block+1", inferencetypes.Participants, "error", err)
		}
	} else {
		logging.Warn("Skipping proof re-query and block+1 lookup for zero/negative creation height",
			inferencetypes.Participants, "height", activeParticipants.CreatedAtBlockHeight)
	}

	// Convert gRPC proof ops to the comet crypto type once: it is both what
	// proof verification needs and the exact type legacy dapi returned in the
	// response (encoding/json shape).
	var cryptoProofOps *cryptotypes.ProofOps
	if result != nil && result.ProofOps != nil {
		if bz, err := json.Marshal(result.ProofOps); err == nil {
			var converted cryptotypes.ProofOps
			if err := json.Unmarshal(bz, &converted); err == nil {
				cryptoProofOps = &converted
			}
		}
	}

	// Non-fatal server-side proof verification: confirms the returned value is
	// anchored to the committed app hash at CreatedAtBlockHeight+1.
	if cryptoProofOps != nil && blockP1Resp != nil {
		dataKey := inferencetypes.ActiveParticipantsFullKey(epoch)
		verKey := "/inference/" + url.PathEscape(string(dataKey))
		appHash := blockP1Resp.SdkBlock.Header.AppHash
		if err := utils.VerifyUsingProofRt(cryptoProofOps, appHash, verKey, result.Value); err != nil {
			logging.Error("VerifyUsingProofRt failed", inferencetypes.Participants, "error", err)
		}
		if err := utils.VerifyUsingMerkleProof(cryptoProofOps, appHash, "inference", string(dataKey), result.Value); err != nil {
			logging.Error("VerifyUsingMerkleProof failed", inferencetypes.Participants, "error", err)
		}
	}

	// Validators at the creation height.
	valsResp, err := h.chain.CometServiceClient().GetValidatorSetByHeight(ctx, &cmtservice.GetValidatorSetByHeightRequest{
		Height: activeParticipants.CreatedAtBlockHeight,
	})
	if err != nil {
		logging.Error("Failed to get validators", inferencetypes.Participants, "error", err)
		return nil, false, err
	}

	// Derive participant addresses from validator keys.
	addresses := make([]string, len(activeParticipants.Participants))
	for i, participant := range activeParticipants.Participants {
		addr, err := validatorKeyToAddress(participant.ValidatorKey)
		if err != nil {
			logging.Error("Failed to derive address from validator key", inferencetypes.Participants,
				"key", participant.ValidatorKey, "error", err)
		}
		addresses[i] = addr
	}

	// Legacy dapi used encoding/json on ActiveParticipants (numeric int64s).
	// ProtoMarshalJSON would stringify key int64 fields.
	activeParticipantsJSON := activeParticipants

	validators, err := validatorsToRawJSON(valsResp.Validators)
	if err != nil {
		logging.Error("Failed to encode validators", inferencetypes.Participants, "error", err)
		return nil, false, err
	}

	// Legacy dapi returned the native comet types.Block via encoding/json
	// (numeric heights, hex-string hashes). ProtoMarshalJSON on SdkBlock would
	// stringify int64s and change the header shape.
	var block *gen.RawProtoJson
	if blockP1Resp != nil && blockP1Resp.Block != nil {
		// ValidateBasic errors (e.g. missing LastCommit) are ignored on purpose:
		// legacy dapi returned the RPC block without validating it.
		cometBlock, convErr := comettypes.BlockFromProto(blockP1Resp.Block)
		if cometBlock != nil {
			var raw gen.RawProtoJson = cometBlock
			block = &raw
		} else {
			logging.Error("Failed to convert block to comet type", inferencetypes.Participants, "error", convErr)
		}
	}

	var proofOps *gen.RawProtoJson
	if cryptoProofOps != nil {
		var raw gen.RawProtoJson = cryptoProofOps
		proofOps = &raw
	}

	// The proof query returns the same value as the first query; fall back to the
	// first one when the proof re-query was skipped for an unknown creation height.
	participantsBytes := valueResult.Value
	if result != nil {
		participantsBytes = result.Value
	}

	excluded, excludedLoaded := h.getExcludedParticipants(ctx, epoch)

	return &gen.ActiveParticipantWithProof{
		ActiveParticipants:      activeParticipantsJSON,
		Addresses:               addresses,
		ActiveParticipantsBytes: hex.EncodeToString(participantsBytes),
		ProofOps:                proofOps,
		Validators:              validators,
		Block:                   block,
		ExcludedParticipants:    excluded,
	}, block != nil && proofOps != nil && excludedLoaded, nil
}

// getExcludedParticipants returns the excluded list. A failed query is not an
// error for the caller: the list is empty and loaded is false.
func (h *Handlers) getExcludedParticipants(ctx context.Context, epoch uint64) (list []gen.ExcludedParticipant, loaded bool) {
	excluded, err := h.chain.InferenceQueryClient().ExcludedParticipants(ctx,
		&inferencetypes.QueryExcludedParticipantsRequest{EpochIndex: epoch},
	)
	if err != nil {
		logging.Error("Failed to get excluded participants", inferencetypes.Participants, "error", err)
		return []gen.ExcludedParticipant{}, false
	}

	result := make([]gen.ExcludedParticipant, len(excluded.Items))
	for i, p := range excluded.Items {
		result[i] = gen.ExcludedParticipant{
			Address:              p.Address,
			Reason:               p.Reason,
			ExclusionBlockHeight: int(p.ExclusionBlockHeight),
		}
	}
	logging.Debug("Retrieved excluded participants", inferencetypes.Participants, "count", len(result))
	return result, true
}

func validatorKeyToAddress(validatorKey string) (string, error) {
	return utils.ValidatorKeyToHexAddress(validatorKey)
}
