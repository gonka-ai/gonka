package loadtest

import (
	"context"
	"fmt"
	"log"
	"slices"
	"time"

	"devshard/state"
	"devshard/types"
)

const disputeObservationEvery = 10 * time.Second

func observesDisputeClosure(scenario Scenario) bool {
	checks := scenario.Assertions.Invariants.Checks
	return scenario.Assertions.Invariants.Enabled && (slices.Contains(checks, refundsOnceCheck) || slices.Contains(checks, closedDisputesCheck))
}

// observeDisputeDrain allows the gateway's existing poller to finish outstanding disputes before the saved cut is read.
func (r *invariantRun) observeDisputeDrain(ctx context.Context) {
	observation, cancel := context.WithTimeout(ctx, r.scenario.DrainDuration())
	defer cancel()
	for observation.Err() == nil {
		open, err := countOpenMoneyDisputes(observation, r.gatewayURL, r.apiKey)
		if err == nil && open == 0 {
			return
		}
		if err != nil {
			log.Printf("loadtest: dispute observation: %v", err)
		} else {
			log.Printf("loadtest: stage=dispute_observation open=%d", open)
		}
		if !waitForArrival(observation, time.Now().Add(disputeObservationEvery)) {
			return
		}
	}
}

func countOpenMoneyDisputes(ctx context.Context, gatewayURL, apiKey string) (int, error) {
	escrows, err := fetchGatewayDevshards(ctx, gatewayURL, apiKey)
	if err != nil {
		return 0, err
	}
	if len(escrows) == 0 {
		return 0, fmt.Errorf("no escrow available for dispute observation")
	}
	open := 0
	for _, escrow := range escrows {
		view := readMoneyEscrow(ctx, scopedGatewayURL(gatewayURL, escrow.ID), apiKey, escrow.ID)
		if view.Error != "" {
			return 0, fmt.Errorf("escrow %s: %s", escrow.ID, view.Error)
		}
		for _, entry := range view.Inferences {
			if state.UsageChallengeInProgress(&entry.Record) || entry.Record.Status == types.StatusChallenged {
				open++
			}
		}
	}
	return open, nil
}
