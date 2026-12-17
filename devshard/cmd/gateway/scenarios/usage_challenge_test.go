package scenarios

import (
	"fmt"
	"io"
	"sync"
	"time"
)

type usageCheckMode uint8

const usageScenarioMaxTokens = 64

const (
	usageCheckSilent usageCheckMode = iota
	usageCheckViolation
)

type usageScenario struct {
	mu          sync.Mutex
	mode        usageCheckMode
	responder   string
	streamNonce uint64
}

func (u *usageScenario) answerChecks(mode usageCheckMode, responder string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.mode = mode
	u.responder = responder
}

func (u *usageScenario) recordStreamNonce(id uint64) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.streamNonce = id
}

func (u *usageScenario) streamedNonce() uint64 {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.streamNonce
}

func writeDisputedScenarioStream(stream io.Writer) {
	fmt.Fprint(stream, "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\n")
	fmt.Fprint(stream, "data: {\"choices\":[{\"delta\":{\"content\":\"other\"},\"finish_reason\":\"stop\"}]}\n\n")
	fmt.Fprint(stream, "data: [DONE]\n\n")
}

func usageChallengeSpec(usage *usageScenario) testSpec {
	spec := plannerSpec()
	spec.model.fullContextSlots = 1
	spec.armedFloor = true
	spec.usageChallenge = usage
	spec.environment = map[string]string{
		"DEVSHARD_POC_REQUEST_MODE": "off",
		settlementEnabledEnv:        "false",
	}
	spec.steps = []harnessStep{
		sendRequests{promptBytes: 200, maxTokens: usageScenarioMaxTokens, count: 1, sequential: true},
		advance{by: time.Minute},
	}
	return spec
}
