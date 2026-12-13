package cosmosclient

import (
	"common/chain"
	"common/logging"
	"context"
	"crypto/rand"
	"decentralized-api/apiconfig"
	"decentralized-api/cosmosclient/tx_manager"
	"decentralized-api/internal/nats/client"
	"decentralized-api/utils"
	"errors"
	"fmt"
	"log"
	"os/user"
	"path/filepath"
	"strings"
	"time"

	ctypes "github.com/cometbft/cometbft/rpc/core/types"
	sdkclient "github.com/cosmos/cosmos-sdk/client"

	upgradetypes "cosmossdk.io/x/upgrade/types"
	"github.com/cosmos/cosmos-sdk/client/grpc/cmtservice"
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	cryptocodec "github.com/cosmos/cosmos-sdk/crypto/codec"
	"github.com/cosmos/cosmos-sdk/crypto/keyring"
	cryptotypes "github.com/cosmos/cosmos-sdk/crypto/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/query"
	"github.com/cosmos/cosmos-sdk/types/tx/signing"
	"github.com/golang/protobuf/proto"
	"github.com/ignite/cli/v28/ignite/pkg/cosmosclient"
	inferenceapi "github.com/productscience/inference/api/inference/inference"
	blstypes "github.com/productscience/inference/x/bls/types"
	inferencetypes "github.com/productscience/inference/x/inference/types"
	restrictionstypes "github.com/productscience/inference/x/restrictions/types"
	"google.golang.org/grpc"
)

type InferenceCosmosClient struct {
	ctx             context.Context
	apiAccount      *apiconfig.ApiAccount
	Address         string
	manager         tx_manager.TxManager
	batchConsumer   *tx_manager.BatchConsumer
	batchingEnabled bool
	chainQuery      grpc.ClientConnInterface
}

func NewInferenceCosmosClientWithRetry(
	ctx context.Context,
	addressPrefix string,
	maxRetries int,
	delay time.Duration,
	config *apiconfig.ConfigManager) (*InferenceCosmosClient, error) {
	var client *InferenceCosmosClient
	var err error
	logging.Info("Connecting to cosmos sdk node", inferencetypes.System, "config", config, "height", config.GetHeight())
	for i := 0; i < maxRetries; i++ {
		client, err = NewInferenceCosmosClient(ctx, addressPrefix, config)
		if err == nil {
			return client, nil
		}
		log.Printf("Failed to connect to cosmos sdk node, retrying in %s. err = %s", delay, err)
		time.Sleep(delay)
	}

	return nil, errors.New("failed to connect to cosmos sdk node after multiple retries")
}

func expandPath(path string) (string, error) {
	if strings.HasPrefix(path, "~/") {
		usr, err := user.Current()
		if err != nil {
			return "", err
		}
		path = filepath.Join(usr.HomeDir, path[2:])
	}
	return filepath.Abs(path)
}

// 'file' keyring backend to automatically provide interactive prompts for signing
func updateKeyringIfNeeded(client *cosmosclient.Client, keyringDir string, config *apiconfig.ConfigManager) error {
	nodeConfig := config.GetChainNodeConfig()
	if nodeConfig.KeyringBackend == keyring.BackendFile {
		interfaceRegistry := codectypes.NewInterfaceRegistry()
		cryptocodec.RegisterInterfaces(interfaceRegistry)

		cdc := codec.NewProtoCodec(interfaceRegistry)
		kr, err := keyring.New(
			"inferenced",
			nodeConfig.KeyringBackend,
			keyringDir,
			strings.NewReader(nodeConfig.KeyringPassword),
			cdc,
		)
		if err != nil {
			log.Printf("Error creating keyring: %s", err)
			return err
		}
		client.AccountRegistry.Keyring = kr
		return nil
	}
	return nil
}

// queryChainMinGasPrice queries the inference module params for
// FeeParams.MinGasPriceNgonka. Distinguishes three cases via its return:
//   - (N, nil)         : chain returned a non-nil FeeParams, use N
//   - (0, nil)         : chain returned nil FeeParams (pre-upgrade chain), use 0
//   - (0, non-nil err) : query failed — caller must decide how to handle
//
// A query failure is NOT silently treated as "zero fees" because that can
// produce txs that get rejected on chain. Callers should either abort
// startup or fall back to a previously-known value explicitly.
func queryChainMinGasPrice(ctx context.Context, cc *cosmosclient.Client) (int64, error) {
	queryClient := inferencetypes.NewQueryClient(cc.Context())
	resp, err := queryClient.Params(ctx, &inferencetypes.QueryParamsRequest{})
	if err != nil {
		return 0, fmt.Errorf("query chain FeeParams: %w", err)
	}
	if resp == nil || resp.Params.FeeParams == nil {
		return 0, nil
	}
	return int64(resp.Params.FeeParams.MinGasPriceNgonka), nil
}

func NewInferenceCosmosClient(ctx context.Context, addressPrefix string, config *apiconfig.ConfigManager) (*InferenceCosmosClient, error) {
	nodeConfig := config.GetChainNodeConfig()
	keyringDir, err := expandPath(nodeConfig.KeyringDir)
	if err != nil {
		return nil, err
	}

	configGasPrice := nodeConfig.GetMinGasPriceNgonka()
	if configGasPrice != 0 {
		log.Printf("Ignoring configured DAPI_CHAIN_NODE__MIN_GAS_PRICE_NGONKA=%d; group fees are attached per tx", configGasPrice)
	}
	effectiveGasPrice := int64(0)

	log.Printf("Initializing cosmos Client."+
		"NodeUrl = %s. KeyringBackend = %s. KeyringDir = %s", nodeConfig.Url, nodeConfig.KeyringBackend, keyringDir)
	cosmoclient, err := cosmosclient.New(
		ctx,
		cosmosclient.WithAddressPrefix(addressPrefix),
		cosmosclient.WithKeyringServiceName("inferenced"),
		cosmosclient.WithNodeAddress(nodeConfig.Url),
		cosmosclient.WithKeyringDir(keyringDir),
		cosmosclient.WithGasPrices(fmt.Sprintf("%dngonka", effectiveGasPrice)),
		cosmosclient.WithGas("auto"),
		cosmosclient.WithGasAdjustment(5),
	)
	if err != nil {
		log.Printf("Error creating cosmos client: %s", err)
		return nil, err
	}

	err = updateKeyringIfNeeded(&cosmoclient, keyringDir, config)
	if err != nil {
		log.Printf("Error updating keyring: %s", err)
		return nil, err
	}

	apiAccount, err := apiconfig.NewApiAccount(addressPrefix, nodeConfig, &cosmoclient)
	if err != nil {
		log.Printf("Error creating api account: %s", err)
		return nil, err
	}
	accAddress, err := apiAccount.AccountAddressBech32()
	if err != nil {
		log.Printf("Error getting account address: %s", err)
		return nil, err
	}
	log.Printf("Account address: %s", accAddress)

	natsConfig := config.GetNatsConfig()
	natsConn, err := client.ConnectToNats(natsConfig.Host, natsConfig.Port, "tx_manager")
	if err != nil {
		return nil, err
	}

	// Ensure natsConn is closed on any error to unbind consumers
	var success bool
	defer func() {
		if !success {
			natsConn.Close()
		}
	}()

	txGasMultiplier := nodeConfig.GetTxGasMultiplier()
	log.Printf("Tx gas multiplier: %g (override with DAPI_CHAIN_NODE__TX_GAS_MULTIPLIER)", txGasMultiplier)
	mn, err := tx_manager.StartTxManager(ctx, &cosmoclient, apiAccount, time.Second*60, natsConn, accAddress, int64(0), txGasMultiplier, config.GetHeight)
	if err != nil {
		return nil, err
	}

	client := &InferenceCosmosClient{
		ctx:        ctx,
		Address:    accAddress,
		apiAccount: apiAccount,
		manager:    mn,
		chainQuery: newChainQueryConn(nodeConfig),
	}

	batchingCfg := config.GetTxBatchingConfig()
	if !batchingCfg.Disabled {
		batchConfig := tx_manager.BatchConfig{
			ValidationV2FlushSize:    batchingCfg.ValidationV2FlushSize,
			ValidationV2FlushTimeout: time.Duration(batchingCfg.ValidationV2FlushTimeoutSeconds) * time.Second,
		}
		batchConsumer := tx_manager.NewBatchConsumer(
			mn.GetJetStream(),
			cosmoclient.Context().Codec,
			mn,
			batchConfig,
		)
		if err := batchConsumer.Start(); err != nil {
			return nil, fmt.Errorf("failed to start batch consumer: %w", err)
		}
		client.batchConsumer = batchConsumer
		client.batchingEnabled = true
		logging.Info("Transaction batching enabled", inferencetypes.Messages,
			"validationV2FlushSize", batchingCfg.ValidationV2FlushSize,
			"validationV2FlushTimeoutSeconds", batchingCfg.ValidationV2FlushTimeoutSeconds)
	}

	success = true
	if err := client.RefreshFeeTree(ctx); err != nil {
		log.Printf("Warning: failed to seed fee-tree cache at startup (will retry at PoC start): %s", err)
	}
	return client, nil
}

type CosmosMessageClient interface {
	SignBytes(seed []byte) ([]byte, error)
	DecryptBytes(ciphertext []byte) ([]byte, error)
	EncryptBytes(plaintext []byte) ([]byte, error)
	SubmitNewUnfundedParticipant(transaction *inferenceapi.MsgSubmitNewUnfundedParticipant) error
	SubmitPocValidationsV2(transaction *inferencetypes.MsgSubmitPocValidationsV2) error
	SubmitPoCChallengeValidations(transaction *inferencetypes.MsgSubmitPoCChallengeValidations) error
	SubmitPoCV2StoreCommit(transaction *inferencetypes.MsgPoCV2StoreCommit) error
	SubmitPoCChallengeStoreCommitWithTimeout(transaction *inferencetypes.MsgPoCChallengeStoreCommit, timeoutHeight uint64) error
	SubmitMLNodeWeightDistribution(transaction *inferencetypes.MsgMLNodeWeightDistribution) error
	SubmitSeed(transaction *inferenceapi.MsgSubmitSeed) error
	ClaimRewards(transaction *inferenceapi.MsgClaimRewards) error
	SubmitUnitOfComputePriceProposal(transaction *inferenceapi.MsgSubmitUnitOfComputePriceProposal) error
	BridgeExchange(transaction *inferencetypes.MsgBridgeExchange) error
	GetBridgeAddresses(ctx context.Context, chainId string) ([]inferencetypes.BridgeContractAddress, error)
	BridgeTransactionsByReceipt(ctx context.Context, originChain, blockNumber, receiptIndex string) ([]inferencetypes.BridgeTransaction, error)
	NewInferenceQueryClient() inferencetypes.QueryClient
	NewCometQueryClient() cmtservice.ServiceClient
	BankBalances(ctx context.Context, address string) ([]sdk.Coin, error)
	SendTransactionAsyncWithRetry(rawTx sdk.Msg, opts ...tx_manager.TxSendOptions) (*sdk.TxResponse, error)
	SendTransactionAsyncNoRetry(rawTx sdk.Msg, opts ...tx_manager.TxSendOptions) (*sdk.TxResponse, error)
	SendTransactionSyncNoRetry(transaction proto.Message, dstMsg proto.Message) error
	Status(ctx context.Context) (*ctypes.ResultStatus, error)
	GetContext() context.Context
	GetKeyring() *keyring.Keyring
	GetClientContext() sdkclient.Context
	GetAccountAddress() string
	GetAccountPubKey() cryptotypes.PubKey
	GetSignerPubKey() cryptotypes.PubKey
	GetSignerAddress() string
	SubmitDealerPart(transaction *blstypes.MsgSubmitDealerPart) error
	RespondDealerComplaints(transaction *blstypes.MsgRespondDealerComplaints) error
	SubmitVerificationVector(transaction *blstypes.MsgSubmitVerificationVector) (*sdk.TxResponse, error)
	SubmitGroupKeyValidationSignature(transaction *blstypes.MsgSubmitGroupKeyValidationSignature) error
	SubmitPartialSignature(requestId []byte, slotIndices []uint32, partialSignature []byte) error
	NewBLSQueryClient() blstypes.QueryClient
	NewRestrictionsQueryClient() restrictionstypes.QueryClient
	GetAddress() string
	GetApiAccount() apiconfig.ApiAccount
}

func (icc *InferenceCosmosClient) GetApiAccount() apiconfig.ApiAccount {
	return icc.manager.GetApiAccount()
}

func (icc *InferenceCosmosClient) GetClientContext() sdkclient.Context {
	return icc.manager.GetClientContext()
}

func (icc *InferenceCosmosClient) Status(ctx context.Context) (*ctypes.ResultStatus, error) {
	return icc.manager.Status(ctx)
}

func (icc *InferenceCosmosClient) GetContext() context.Context {
	return icc.ctx
}

func (icc *InferenceCosmosClient) GetAddress() string {
	return icc.Address
}

func (icc *InferenceCosmosClient) GetKeyring() *keyring.Keyring {
	return icc.manager.GetKeyring()
}

func (icc *InferenceCosmosClient) GetAccountAddress() string {
	address, err := icc.apiAccount.AccountAddressBech32()
	if err != nil {
		logging.Error("Failed to get account address", inferencetypes.Messages, "error", err)
		return ""
	}
	return address
}

func (icc *InferenceCosmosClient) GetAccountPubKey() cryptotypes.PubKey {
	return icc.apiAccount.AccountKey
}

func (icc *InferenceCosmosClient) GetSignerPubKey() cryptotypes.PubKey {
	if icc.apiAccount == nil || icc.apiAccount.SignerAccount == nil || icc.apiAccount.SignerAccount.Record == nil {
		logging.Error("Signer account is not configured", inferencetypes.Messages)
		return nil
	}

	pubKey, err := icc.apiAccount.SignerAccount.Record.GetPubKey()
	if err != nil {
		logging.Error("Failed to get signer public key", inferencetypes.Messages, "error", err)
		return nil
	}
	return pubKey
}

func (icc *InferenceCosmosClient) GetSignerAddress() string {
	address, err := icc.apiAccount.SignerAddressBech32()
	if err != nil {
		logging.Error("Failed to get signer address", inferencetypes.Messages, "error", err)
		return ""
	}
	return address
}

func (icc *InferenceCosmosClient) SignBytes(seed []byte) ([]byte, error) {
	accName := icc.apiAccount.SignerAccount.Name
	kr := *icc.GetKeyring()
	bytes, _, err := kr.Sign(accName, seed, signing.SignMode_SIGN_MODE_DIRECT)
	if err != nil {
		return nil, err
	}
	return bytes, nil
}

func (icc *InferenceCosmosClient) DecryptBytes(ciphertext []byte) ([]byte, error) {
	name := icc.apiAccount.SignerAccount.Name
	kr := *icc.GetKeyring()
	return decryptKeyring(kr, name, ciphertext)
}

func decryptKeyring(kr keyring.Keyring, name string, ciphertext []byte) (plaintext []byte, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("ecies decrypt panic: %v", r)
		}
	}()
	return kr.Decrypt(name, ciphertext, nil, nil)
}

func (icc *InferenceCosmosClient) EncryptBytes(plaintext []byte) ([]byte, error) {
	name := icc.apiAccount.SignerAccount.Name
	// Use the new keyring Encrypt method with rand.Reader
	kr := *icc.GetKeyring()
	bytes, err := kr.Encrypt(rand.Reader, name, plaintext, nil, nil)
	if err != nil {
		return nil, err
	}
	return bytes, nil
}

func (icc *InferenceCosmosClient) SubmitNewUnfundedParticipant(transaction *inferenceapi.MsgSubmitNewUnfundedParticipant) error {
	transaction.Creator = icc.Address
	_, err := icc.manager.SendTransactionAsyncNoRetry(transaction)
	return err
}

func (icc *InferenceCosmosClient) ClaimRewards(transaction *inferenceapi.MsgClaimRewards) error {
	transaction.Creator = icc.Address
	resp, err := icc.manager.SendTransactionAsyncWithRetry(transaction)
	logging.Info("Claimed rewards", inferencetypes.Validation, "TX", resp, "type")
	return err
}

func (icc *InferenceCosmosClient) BankBalances(ctx context.Context, address string) ([]sdk.Coin, error) {
	return icc.manager.BankBalances(ctx, address)
}

func (icc *InferenceCosmosClient) SubmitPocValidationsV2(transaction *inferencetypes.MsgSubmitPocValidationsV2) error {
	transaction.Creator = icc.Address
	if icc.batchingEnabled {
		return icc.batchConsumer.PublishPocValidationV2(transaction)
	}
	_, err := icc.manager.SendTransactionAsyncWithRetry(transaction)
	return err
}

func (icc *InferenceCosmosClient) SubmitPoCChallengeValidations(transaction *inferencetypes.MsgSubmitPoCChallengeValidations) error {
	transaction.Creator = icc.Address
	_, err := icc.manager.SendTransactionAsyncWithRetry(transaction)
	return err
}

func (icc *InferenceCosmosClient) SubmitPoCV2StoreCommit(transaction *inferencetypes.MsgPoCV2StoreCommit) error {
	return icc.SubmitPoCV2StoreCommitWithTimeout(transaction, 0)
}

func (icc *InferenceCosmosClient) SubmitPoCV2StoreCommitWithTimeout(transaction *inferencetypes.MsgPoCV2StoreCommit, timeoutHeight uint64) error {
	transaction.Creator = icc.Address
	_, err := icc.manager.SendTransactionAsyncNoRetry(transaction, tx_manager.TxSendOptions{TimeoutHeight: timeoutHeight})
	return err
}

func (icc *InferenceCosmosClient) SubmitPoCChallengeStoreCommitWithTimeout(transaction *inferencetypes.MsgPoCChallengeStoreCommit, timeoutHeight uint64) error {
	transaction.Creator = icc.Address
	_, err := icc.manager.SendTransactionAsyncNoRetry(transaction, tx_manager.TxSendOptions{TimeoutHeight: timeoutHeight})
	return err
}

func (icc *InferenceCosmosClient) RefreshFeeTree(ctx context.Context) error {
	qc := icc.NewInferenceQueryClient()
	resp, err := qc.Params(ctx, &inferencetypes.QueryParamsRequest{})
	if err != nil {
		return fmt.Errorf("refresh fee tree: %w", err)
	}
	var fp *inferencetypes.FeeParams
	if resp != nil {
		fp = resp.Params.FeeParams
	}
	icc.ApplyFeeTree(fp)
	return nil
}

func (icc *InferenceCosmosClient) ApplyFeeTree(fp *inferencetypes.FeeParams) {
	if icc == nil || icc.manager == nil {
		return
	}
	icc.manager.RefreshFeeTree(fp)
}

func (icc *InferenceCosmosClient) SetStoreCommitPrev(prev map[string]uint32) {
	icc.manager.SetStoreCommitPrev(prev)
}

func (icc *InferenceCosmosClient) SimulatePoCV2StoreCommit(msg *inferencetypes.MsgPoCV2StoreCommit) (uint64, error) {
	if icc == nil || icc.manager == nil {
		return 0, fmt.Errorf("cosmos client is not initialized")
	}
	if msg != nil {
		msg.Creator = icc.Address
	}
	return icc.manager.SimulateMsgs([]sdk.Msg{msg})
}

func (icc *InferenceCosmosClient) SetStoreCommitIntrinsic(gas uint64, calibratedEntries uint) {
	if icc == nil || icc.manager == nil {
		return
	}
	icc.manager.SetStoreCommitIntrinsic(gas, calibratedEntries)
}

func (icc *InferenceCosmosClient) ClearStoreCommitIntrinsic() {
	if icc == nil || icc.manager == nil {
		return
	}
	icc.manager.ClearStoreCommitIntrinsic()
}

func (icc *InferenceCosmosClient) StoreCommitRawLeaf() (rate, base, gasPerNew uint64, loaded bool) {
	if icc == nil || icc.manager == nil {
		return 0, 0, 0, false
	}
	return icc.manager.StoreCommitRawLeaf()
}

func (icc *InferenceCosmosClient) SetHardwarePrev(nodes []*inferencetypes.HardwareNode) {
	if icc == nil || icc.manager == nil {
		return
	}
	icc.manager.SetHardwarePrev(nodes)
}

func (icc *InferenceCosmosClient) SubmitMLNodeWeightDistribution(transaction *inferencetypes.MsgMLNodeWeightDistribution) error {
	transaction.Creator = icc.Address
	_, err := icc.manager.SendTransactionAsyncWithRetry(transaction)
	return err
}

func (icc *InferenceCosmosClient) SubmitSeed(transaction *inferenceapi.MsgSubmitSeed) error {
	transaction.Creator = icc.Address
	_, err := icc.manager.SendTransactionAsyncWithRetry(transaction)
	return err
}

func (icc *InferenceCosmosClient) SubmitUnitOfComputePriceProposal(transaction *inferenceapi.MsgSubmitUnitOfComputePriceProposal) error {
	transaction.Creator = icc.Address
	_, err := icc.manager.SendTransactionAsyncNoRetry(transaction)
	return err
}

func (icc *InferenceCosmosClient) BridgeExchange(transaction *inferencetypes.MsgBridgeExchange) error {
	transaction.Validator = icc.Address
	resp, err := icc.manager.SendTransactionAsyncNoRetry(transaction)
	if err != nil {
		return err
	}
	// BroadcastTxSync returns nil error even when CheckTx/DeliverTx fails
	// (Code != 0). Surface RawLog so bridge drain can skip permanent rejects
	// (out-of-epoch-group) instead of waiting on confirm timeout.
	if resp != nil && resp.Code != 0 {
		return fmt.Errorf("bridge exchange failed: code=%d rawLog=%s", resp.Code, resp.RawLog)
	}
	return nil
}

// GetBridgeAddresses retrieves all bridge addresses for a specific chain
func (icc *InferenceCosmosClient) GetBridgeAddresses(ctx context.Context, chainId string) ([]inferencetypes.BridgeContractAddress, error) {
	queryClient := icc.NewInferenceQueryClient()

	resp, err := queryClient.BridgeAddressesByChain(ctx, &inferencetypes.QueryBridgeAddressesByChainRequest{
		ChainId: chainId,
	})
	if err != nil {
		return nil, err
	}

	return resp.Addresses, nil
}

func (icc *InferenceCosmosClient) BridgeTransactionsByReceipt(ctx context.Context, originChain, blockNumber, receiptIndex string) ([]inferencetypes.BridgeTransaction, error) {
	resp, err := icc.NewInferenceQueryClient().BridgeTransaction(ctx, &inferencetypes.QueryGetBridgeTransactionRequest{
		OriginChain:  originChain,
		BlockNumber:  blockNumber,
		ReceiptIndex: receiptIndex,
	})
	if err != nil {
		return nil, err
	}
	return resp.BridgeTransactions, nil
}

func (icc *InferenceCosmosClient) SendTransactionAsyncWithRetry(msg sdk.Msg, opts ...tx_manager.TxSendOptions) (*sdk.TxResponse, error) {
	return icc.manager.SendTransactionAsyncWithRetry(msg, opts...)
}

func (icc *InferenceCosmosClient) SendTransactionAsyncNoRetry(msg sdk.Msg, opts ...tx_manager.TxSendOptions) (*sdk.TxResponse, error) {
	return icc.manager.SendTransactionAsyncNoRetry(msg, opts...)
}

// IsPermanentBroadcastError is true when CheckTx rejected the tx with a
// non-retryable code. StoreCommit should not resend the same count.
func IsPermanentBroadcastError(err error) bool {
	return tx_manager.IsPermanentCheckTxError(err)
}

// IsInsufficientFeeBroadcastError is true when CheckTx rejected the tx
// because attached fees were too low. The same payload should be retried
// after a fee-tree refresh.
func IsInsufficientFeeBroadcastError(err error) bool {
	return tx_manager.IsInsufficientFeeCheckTxError(err)
}

func (icc *InferenceCosmosClient) GetUpgradePlan() (*upgradetypes.QueryCurrentPlanResponse, error) {
	return icc.NewUpgradeQueryClient().CurrentPlan(icc.ctx, &upgradetypes.QueryCurrentPlanRequest{})
}

func (icc *InferenceCosmosClient) GetPartialUpgrades() (*inferencetypes.QueryAllPartialUpgradeResponse, error) {
	// Recommended: ensure icc.ctx is already pinned to a single height via metadata
	// (caller can wrap icc.ctx with metadata.Pairs(grpctypes.GRPCBlockHeightHeader, strconv.FormatInt(height, 10))).

	allUpgrades, err := utils.GetAllWithPagination(func(pageReq *query.PageRequest) ([]inferencetypes.PartialUpgrade, *query.PageResponse, error) {
		resp, err := icc.NewInferenceQueryClient().PartialUpgradeAll(icc.ctx, &inferencetypes.QueryAllPartialUpgradeRequest{Pagination: pageReq})
		if err != nil {
			return nil, nil, err
		}
		return resp.PartialUpgrade, resp.Pagination, nil
	})
	if err != nil {
		return nil, err
	}

	return &inferencetypes.QueryAllPartialUpgradeResponse{
		PartialUpgrade: allUpgrades,
		Pagination:     &query.PageResponse{Total: uint64(len(allUpgrades))},
	}, nil
}

// newChainQueryConn returns a gRPC query connection with CometBFT RPC fallback,
// or nil (queries stay on RPC abci_query) when no gRPC URL is configured.
func newChainQueryConn(nodeConfig apiconfig.ChainNodeConfig) grpc.ClientConnInterface {
	if strings.TrimSpace(nodeConfig.GrpcUrl) == "" {
		return nil
	}
	c, err := chain.NewWithQueryFallback(nodeConfig.GrpcUrl, nodeConfig.Url)
	if err != nil {
		log.Printf("Chain gRPC %s unavailable, queries stay on RPC: %s", nodeConfig.GrpcUrl, err)
		return nil
	}
	return c.QueryConn()
}

func (icc *InferenceCosmosClient) queryConn() observedQueryClientConn {
	if icc.chainQuery != nil {
		return newObservedQueryClientConn(grpcQueryConn{grpc: icc.chainQuery, rpc: icc.manager.GetClientContext()})
	}
	return newObservedQueryClientConn(icc.manager.GetClientContext())
}

func (icc *InferenceCosmosClient) NewUpgradeQueryClient() upgradetypes.QueryClient {
	return upgradetypes.NewQueryClient(icc.queryConn())
}

func (icc *InferenceCosmosClient) NewInferenceQueryClient() inferencetypes.QueryClient {
	return inferencetypes.NewQueryClient(icc.queryConn())
}

func (icc *InferenceCosmosClient) NewCometQueryClient() cmtservice.ServiceClient {
	return cmtservice.NewServiceClient(icc.queryConn())
}

func (icc *InferenceCosmosClient) SendTransactionSyncNoRetry(transaction proto.Message, dstMsg proto.Message) error {
	result, err := icc.manager.SendTransactionSyncNoRetry(transaction)
	if err != nil {
		logging.Error("Failed to send transaction", inferencetypes.Messages, "error", err, "result", result)
		return err
	}

	err = tx_manager.ParseMsgResponse(result.TxResult.Data, 0, dstMsg)
	if err != nil {
		logging.Error("Failed to parse message response", inferencetypes.Messages, "error", err)
		return err
	}
	return nil
}

func (icc *InferenceCosmosClient) SubmitDealerPart(transaction *blstypes.MsgSubmitDealerPart) error {
	transaction.Creator = icc.Address
	_, err := icc.manager.SendTransactionAsyncWithRetry(transaction)
	return err
}

func (icc *InferenceCosmosClient) RespondDealerComplaints(transaction *blstypes.MsgRespondDealerComplaints) error {
	transaction.Creator = icc.Address
	_, err := icc.manager.SendTransactionAsyncWithRetry(transaction)
	return err
}

func (icc *InferenceCosmosClient) SubmitVerificationVector(transaction *blstypes.MsgSubmitVerificationVector) (*sdk.TxResponse, error) {
	transaction.Creator = icc.Address
	resp, err := icc.manager.SendTransactionAsyncWithRetry(transaction)
	if err != nil {
		return nil, err
	}
	return resp, err
}

func (icc *InferenceCosmosClient) SubmitGroupKeyValidationSignature(transaction *blstypes.MsgSubmitGroupKeyValidationSignature) error {
	transaction.Creator = icc.Address
	_, err := icc.manager.SendTransactionAsyncWithRetry(transaction)
	return err
}

func (icc *InferenceCosmosClient) SubmitPartialSignature(requestId []byte, slotIndices []uint32, partialSignature []byte) error {
	transaction := &blstypes.MsgSubmitPartialSignature{
		Creator:          icc.Address,
		RequestId:        requestId,
		SlotIndices:      slotIndices,
		PartialSignature: partialSignature,
	}
	_, err := icc.manager.SendTransactionAsyncWithRetry(transaction)
	return err
}

func (icc *InferenceCosmosClient) NewBLSQueryClient() blstypes.QueryClient {
	return blstypes.NewQueryClient(icc.queryConn())
}

func (icc *InferenceCosmosClient) NewRestrictionsQueryClient() restrictionstypes.QueryClient {
	return restrictionstypes.NewQueryClient(icc.queryConn())
}
