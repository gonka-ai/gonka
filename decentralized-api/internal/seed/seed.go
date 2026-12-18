package seed

import (
	"encoding/binary"
	"encoding/hex"

	"common/logging"
	"decentralized-api/apiconfig"
	"decentralized-api/cosmosclient"

	"github.com/productscience/inference/api/inference/inference"
	"github.com/productscience/inference/x/inference/types"
)

// RandomSeedManager manages PoC seeds.
type RandomSeedManager interface {
	GenerateSeedInfo(epochIndex uint64)
	CreateNewSeed(epochIndex uint64) (*apiconfig.SeedInfo, error)
	ChangeCurrentSeed()
}

// RandomSeedManagerImpl is the implementation of RandomSeedManager.
type RandomSeedManagerImpl struct {
	transactionRecorder cosmosclient.CosmosMessageClient
	configManager       *apiconfig.ConfigManager
}

// NewRandomSeedManager creates a new random seed manager.
func NewRandomSeedManager(
	transactionRecorder cosmosclient.CosmosMessageClient,
	configManager *apiconfig.ConfigManager,
) *RandomSeedManagerImpl {
	return &RandomSeedManagerImpl{
		transactionRecorder: transactionRecorder,
		configManager:       configManager,
	}
}

func (rsm *RandomSeedManagerImpl) GenerateSeedInfo(epochIndex uint64) {
	logging.Debug("Old Seed Signature", types.Claims, rsm.configManager.GetCurrentSeed())
	newSeed, err := rsm.CreateNewSeed(epochIndex)
	if err != nil {
		logging.Error("Failed to get next seed signature", types.Claims, "error", err)
		return
	}
	err = rsm.configManager.SetUpcomingSeed(*newSeed)
	if err != nil {
		logging.Error("Failed to set upcoming seed", types.Claims, "error", err)
		return
	}
	logging.Debug("New Seed Signature", types.Claims, "seed", rsm.configManager.GetUpcomingSeed())

	err = rsm.transactionRecorder.SubmitSeed(&inference.MsgSubmitSeed{
		EpochIndex: rsm.configManager.GetUpcomingSeed().EpochIndex,
		Signature:  rsm.configManager.GetUpcomingSeed().Signature,
	})
	if err != nil {
		logging.Error("Failed to send SubmitSeed transaction", types.Claims, "error", err)
	}
}

func (rsm *RandomSeedManagerImpl) ChangeCurrentSeed() {
	rsm.configManager.AdvanceCurrentSeed()
}

func (rsm *RandomSeedManagerImpl) CreateNewSeed(epochIndex uint64) (*apiconfig.SeedInfo, error) {
	newSeed, err := rsm.createSeedForEpoch(epochIndex)
	if err != nil {
		logging.Error("Failed to get seedBytes", types.Claims, "error", err)
		return nil, err
	}

	// Encode seed for signing
	seedBytes := make([]byte, 8)
	binary.BigEndian.PutUint64(seedBytes, uint64(newSeed))

	signature, err := rsm.transactionRecorder.SignBytes(seedBytes)
	if err != nil {
		logging.Error("Failed to sign bytes", types.Claims, "error", err)
		return nil, err
	}

	return &apiconfig.SeedInfo{
		Seed:       newSeed,
		EpochIndex: epochIndex,
		Signature:  hex.EncodeToString(signature),
	}, nil
}

// CreateSeedForEpoch generates a deterministic seed for a given epoch.
func CreateSeedForEpoch(signer cosmosclient.CosmosMessageClient, epoch uint64) (int64, error) {
	initialSeedBytes := make([]byte, 8)
	binary.BigEndian.PutUint64(initialSeedBytes, epoch)

	signed, err := signer.SignBytes(initialSeedBytes)
	if err != nil {
		logging.Error("Failed to sign bytes", types.Claims, "error", err)
		return 0, err
	}

	signed8bytes := signed[:8]
	newSeed := int64(binary.BigEndian.Uint64(signed8bytes[:]) & ((1 << 63) - 1))
	if newSeed == 0 {
		newSeed = 1
	}

	return newSeed, nil
}

func (rsm *RandomSeedManagerImpl) createSeedForEpoch(epoch uint64) (int64, error) {
	return CreateSeedForEpoch(rsm.transactionRecorder, epoch)
}
