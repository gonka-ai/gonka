package public

import (
	"common/logging"
	"common/utils"
	"context"
	"decentralized-api/payloadstorage"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"time"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/labstack/echo/v4"
	"github.com/productscience/inference/cmd/inferenced/cmd"
	"github.com/productscience/inference/x/inference/calculations"
	"github.com/productscience/inference/x/inference/types"
)

// PayloadResponse is returned by getInferencePayloads
type PayloadResponse struct {
	InferenceId       string `json:"inference_id"`
	PromptPayload     []byte `json:"prompt_payload"`
	ResponsePayload   []byte `json:"response_payload"`
	ExecutorSignature string `json:"executor_signature"`
}

// getInferencePayloads serves payloads to validators for validation
func (s *Server) getInferencePayloads(ctx echo.Context) error {
	inferenceId := ctx.QueryParam("inference_id")
	validatorAddress := ctx.Request().Header.Get(utils.XValidatorAddressHeader)
	timestampStr := ctx.Request().Header.Get(utils.XTimestampHeader)
	epochIdStr := ctx.Request().Header.Get(utils.XEpochIdHeader)
	signature := ctx.Request().Header.Get(utils.AuthorizationHeader)

	if inferenceId == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "inference_id required")
	}

	if validatorAddress == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "X-Validator-Address header required")
	}
	if timestampStr == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "X-Timestamp header required")
	}
	if epochIdStr == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "X-Epoch-Id header required")
	}
	if signature == "" {
		return echo.NewHTTPError(http.StatusUnauthorized, "Authorization header required")
	}

	timestamp, err := strconv.ParseInt(timestampStr, 10, 64)
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid timestamp format")
	}

	epochId, err := strconv.ParseUint(epochIdStr, 10, 64)
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid epoch_id format")
	}

	if err := s.validatePayloadRequestTimestamp(timestamp); err != nil {
		logging.Warn("Payload request timestamp validation failed", types.Validation,
			"inferenceId", inferenceId, "validatorAddress", validatorAddress, "error", err)
		return err
	}

	if err := s.requireCachedEpochMembers(ctx, epochId); err != nil {
		return err
	}

	if err := s.verifyActiveParticipant(ctx, validatorAddress, epochId); err != nil {
		logging.Warn("Validator not active at requested epoch", types.Validation,
			"validatorAddress", validatorAddress, "epochId", epochId, "error", err)
		return err
	}

	validatorPubkeys, err := s.getAllowedPubKeys(ctx, validatorAddress)
	if err != nil {
		return s.signerLookupError(ctx, err, validatorAddress)
	}

	// Validator signs: inferenceId + timestamp + validatorAddress + epochId
	if err := validatePayloadRequestSignature(inferenceId, timestamp, validatorAddress, epochId, validatorPubkeys, signature); err != nil {
		logging.Warn("Invalid payload request signature", types.Validation,
			"inferenceId", inferenceId, "validatorAddress", validatorAddress, "error", err)
		return echo.NewHTTPError(http.StatusUnauthorized, "invalid signature")
	}

	// The chain is queried only for authenticated callers.
	inferenceEpochId, err := s.inferenceEpoch(ctx, inferenceId)
	if err != nil {
		return err
	}

	// The signed epoch must be the inference's own epoch.
	if inferenceEpochId != epochId {
		logging.Warn("EpochId mismatch: header epochId doesn't match inference's epoch", types.Validation,
			"inferenceId", inferenceId,
			"headerEpochId", epochId,
			"inferenceEpochId", inferenceEpochId)
		return echo.NewHTTPError(http.StatusUnauthorized, "epoch mismatch")
	}

	promptPayload, responsePayload, actualEpochId, err := s.retrievePayloadsWithAdjacentEpochs(ctx.Request().Context(), inferenceId, epochId)
	if err != nil {
		if errors.Is(err, payloadstorage.ErrNotFound) {
			logging.Info("Payload not found in storage (checked adjacent epochs)", types.Validation,
				"inferenceId", inferenceId, "epochId", epochId)
			return echo.NewHTTPError(http.StatusNotFound, "payload not found")
		}
		logging.Error("Failed to retrieve payloads from storage", types.Validation,
			"inferenceId", inferenceId, "error", err)
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to retrieve payloads")
	}
	if actualEpochId != epochId {
		logging.Warn("Payload found in adjacent epoch (epoch boundary race)", types.Validation,
			"inferenceId", inferenceId, "requestedEpochId", epochId, "actualEpochId", actualEpochId)
	}

	// Sign response with executor's warm key
	executorSignature, err := s.signPayloadResponse(inferenceId, promptPayload, responsePayload)
	if err != nil {
		logging.Error("Failed to sign payload response", types.Validation,
			"inferenceId", inferenceId, "error", err)
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to sign response")
	}

	logging.Info("Serving payloads to validator", types.Validation,
		"inferenceId", inferenceId, "validatorAddress", validatorAddress, "epochId", epochId)

	return ctx.JSON(http.StatusOK, PayloadResponse{
		InferenceId:       inferenceId,
		PromptPayload:     promptPayload,
		ResponsePayload:   responsePayload,
		ExecutorSignature: executorSignature,
	})
}

// validatePayloadRequestTimestamp checks if request timestamp is within acceptable window
func (s *Server) validatePayloadRequestTimestamp(timestamp int64) error {
	now := time.Now().UnixNano()
	requestAge := now - timestamp

	// Reject requests older than 60 seconds
	maxAge := int64(60 * time.Second)
	if requestAge > maxAge {
		return echo.NewHTTPError(http.StatusBadRequest, "request timestamp too old")
	}

	// Reject requests more than 10 seconds in the future
	maxFuture := int64(10 * time.Second)
	if requestAge < -maxFuture {
		return echo.NewHTTPError(http.StatusBadRequest, "request timestamp in the future")
	}

	return nil
}

// inferenceEpoch reads the inference's epoch; a hung query keeps its slot, the caller does not wait.
func (s *Server) inferenceEpoch(ctx echo.Context, inferenceId string) (uint64, error) {
	hold := s.inferenceReads.acquire(ctx.Request().Context().Done())
	if hold == nil {
		return 0, chainBusy(ctx)
	}
	type result struct {
		epochId uint64
		err     error
	}
	done := make(chan result, 1)
	go func() {
		defer hold.release()
		queryClient := s.recorder.NewInferenceQueryClient()
		resp, err := queryClient.Inference(context.Background(), &types.QueryGetInferenceRequest{Index: inferenceId})
		if err != nil {
			done <- result{err: err}
			return
		}
		done <- result{epochId: resp.Inference.EpochId}
	}()

	timeout := time.NewTimer(chainReadTimeout)
	defer timeout.Stop()
	select {
	case res := <-done:
		if res.err != nil {
			logging.Error("Failed to query inference for epochId verification", types.Validation,
				"inferenceId", inferenceId, "error", res.err)
			return 0, echo.NewHTTPError(http.StatusInternalServerError, "failed to verify inference")
		}
		return res.epochId, nil
	case <-timeout.C:
		return 0, chainBusy(ctx)
	case <-ctx.Request().Context().Done():
		return 0, echo.NewHTTPError(http.StatusServiceUnavailable, "request cancelled")
	}
}

// requireCachedEpochMembers keeps requests from triggering epoch lookups on the chain.
func (s *Server) requireCachedEpochMembers(ctx echo.Context, epochId uint64) error {
	if s.epochGroupDataCache.HasEpochMembers(epochId) {
		return nil
	}
	if recent := s.recentEpochs(); recent != nil && !slices.Contains(recent, epochId) {
		return echo.NewHTTPError(http.StatusBadRequest, "epoch not available")
	}
	s.warmEpochMembers()
	ctx.Response().Header().Set(echo.HeaderRetryAfter, "1")
	return echo.NewHTTPError(http.StatusServiceUnavailable, "epoch members not loaded")
}

// verifyActiveParticipant checks if address is active participant at given epoch.
// Uses cached EpochGroupData.ValidationWeights for efficiency.
func (s *Server) verifyActiveParticipant(ctx echo.Context, address string, epochId uint64) error {
	// Cached-only: if the warmer pruned the epoch since requireCachedEpochMembers,
	// retry rather than query the chain before the signature is verified.
	active, cached := s.epochGroupDataCache.LookupActiveParticipant(epochId, address)
	if !cached {
		ctx.Response().Header().Set(echo.HeaderRetryAfter, "1")
		return echo.NewHTTPError(http.StatusServiceUnavailable, "epoch members not loaded")
	}
	if !active {
		return echo.NewHTTPError(http.StatusUnauthorized, "not an active participant")
	}
	return nil
}

// validatePayloadRequestSignature verifies validator's signature on the request.
// Validator signs: inferenceId + timestamp + validatorAddress + epochId
// EpochId binding prevents replay attacks within epoch windows
func validatePayloadRequestSignature(inferenceId string, timestamp int64, validatorAddress string, epochId uint64, pubkeys []string, signature string) error {
	components := calculations.SignatureComponents{
		Payload:         inferenceId,
		EpochId:         epochId,
		Timestamp:       timestamp,
		TransferAddress: validatorAddress,
		ExecutorAddress: "",
	}
	return calculations.ValidateSignatureWithGrantees(components, calculations.Developer, pubkeys, signature)
}

// retrievePayloadsWithAdjacentEpochs tries to retrieve payloads from storage,
// checking adjacent epochs if not found under the primary epochId.
// This handles the rare epoch boundary race condition where storage uses
// phaseTracker's epoch but retrieval uses inference's EpochId from chain.
// Returns the payloads and the actual epochId where they were found.
func (s *Server) retrievePayloadsWithAdjacentEpochs(ctx context.Context, inferenceId string, epochId uint64) ([]byte, []byte, uint64, error) {
	// Try primary epochId first
	prompt, response, err := s.payloadStorage.Retrieve(ctx, inferenceId, epochId)
	if err == nil {
		return prompt, response, epochId, nil
	}
	if !errors.Is(err, payloadstorage.ErrNotFound) {
		return nil, nil, 0, err
	}

	// Try adjacent epochs (epoch boundary race condition)
	adjacentEpochs := []uint64{}
	if epochId > 0 {
		adjacentEpochs = append(adjacentEpochs, epochId-1)
	}
	adjacentEpochs = append(adjacentEpochs, epochId+1)

	for _, adjEpoch := range adjacentEpochs {
		prompt, response, err := s.payloadStorage.Retrieve(ctx, inferenceId, adjEpoch)
		if err == nil {
			return prompt, response, adjEpoch, nil
		}
		if err != payloadstorage.ErrNotFound {
			return nil, nil, 0, err
		}
	}

	return nil, nil, 0, payloadstorage.ErrNotFound
}

// signPayloadResponse signs the payload response with executor's key
// Uses timestamp=0 since the signature is for non-repudiation, not replay protection
// (replay protection is handled at request level with validator's timestamp)
func (s *Server) signPayloadResponse(inferenceId string, promptPayload, responsePayload []byte) (string, error) {
	// Sign inferenceId + prompt hash + response hash
	promptHash := utils.GenerateSHA256HashBytes(promptPayload)
	responseHash := utils.GenerateSHA256HashBytes(responsePayload)
	payload := inferenceId + promptHash + responseHash

	components := calculations.SignatureComponents{
		Payload:         payload,
		Timestamp:       0, // No timestamp - signature is for non-repudiation only
		TransferAddress: s.recorder.GetAccountAddress(),
		ExecutorAddress: "",
	}

	signerAddressStr := s.recorder.GetSignerAddress()
	signerAddress, err := sdk.AccAddressFromBech32(signerAddressStr)
	if err != nil {
		return "", err
	}
	accountSigner := &cmd.AccountSigner{
		Addr:    signerAddress,
		Keyring: s.recorder.GetKeyring(),
	}

	return calculations.Sign(accountSigner, components, calculations.Developer)
}
