package app

import (
	"testing"

	"devshard/cmd/gateway/config"
	"devshard/cmd/gateway/limits"
)

const (
	capacityModel      = "model-a"
	capacityHost       = "host-a"
	capacityHostWeight = 10_000
)

func capacityWithAHostWindow(t *testing.T, configuration config.Config) modelCapacity {
	t.Helper()
	participants := limits.NewParticipantLimiter(limits.ParticipantConfigFromLimits(configuration.Limits), fixedClock)
	participants.ObserveWeights(map[string]map[string]float64{capacityModel: {capacityHost: capacityHostWeight}}, limits.PoCPhaseOff)
	if _, admission := participants.Acquire(capacityHost, capacityModel, limits.TokenCost{Input: 1, Output: 1}); admission != limits.AdmissionOpen {
		t.Fatalf("Acquire(%q) = %v, want the host's window open so the model has room", capacityHost, admission)
	}
	return modelCapacity{
		capacity:     limits.NewCapacity(func(string, string) bool { return true }),
		snapshots:    blockedPhaseObserverForTest(t),
		config:       config.NewHolder(&configuration),
		participants: participants,
	}
}

// Test flow:
//  1. Start a blocked phase observer and build a `modelCapacity` from the default configuration, whose plain and PoC budgets differ on both sides.
//  2. Read `ForModel` for the model.
//  3. Assert the input rate is the PoC input budget and the output rate is the PoC output budget.
func TestModelCapacityPricesTheGatewayWithThePoCBudgetWhileTheChainBlocksRequests(t *testing.T) {
	configuration := config.Defaults()
	pocBudget := configuration.Limits.Concurrency.PoCBudget

	capacity := capacityWithAHostWindow(t, configuration).ForModel(capacityModel)

	if capacity.InputTokensPer10000Weight != pocBudget.InputTokensPer10000Weight || capacity.OutputTokensPer10000Weight != pocBudget.OutputTokensPer10000Weight {
		t.Fatalf("ForModel rates = (%v, %v), want the PoC budget (%v, %v)", capacity.InputTokensPer10000Weight, capacity.OutputTokensPer10000Weight, pocBudget.InputTokensPer10000Weight, pocBudget.OutputTokensPer10000Weight)
	}
}

// Test flow:
//  1. Build a `modelCapacity` with a context of 100000 whose participant limiter holds one host of weight 10000, whose input and output windows differ in size.
//  2. Read `ForModel` for the model.
//  3. Assert the host room is the host's input window on the input side and its output window on the output side.
func TestModelCapacityCarriesTheHostsRoomOnEachSide(t *testing.T) {
	configuration := config.Defaults()
	configuration.Limits.FallbackMaxModelLen = 100_000
	budget := configuration.Limits.Concurrency.Budget

	capacity := capacityWithAHostWindow(t, configuration).ForModel(capacityModel)

	wantInput, wantOutput := int64(budget.InputTokensPer10000Weight), int64(budget.OutputTokensPer10000Weight)
	if capacity.HostRoom != (limits.TokenCost{Input: wantInput, Output: wantOutput}) {
		t.Fatalf("ForModel host room = %+v, want input %d and output %d", capacity.HostRoom, wantInput, wantOutput)
	}
}
