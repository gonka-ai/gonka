package loadtest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"devshard/testenv/mockopenai"
	"devshard/types"
)

func moneyEventProof(scenario Scenario, events []EventRecord) error {
	configuredIDs := map[string]bool{}
	for _, configured := range scenario.TimelineEvents() {
		if configured.Action != "ml_fault" {
			continue
		}
		configuredIDs[configured.ID] = true
		var observed []EventRecord
		for _, event := range events {
			if event.ID == configured.ID {
				observed = append(observed, event)
			}
		}
		if len(observed) != 1 || observed[0].Action != configured.Action || observed[0].Target != configured.Target || observed[0].Error != "" || observed[0].StartedAt == nil || observed[0].EndedAt == nil || observed[0].EndedAt.Before(*observed[0].StartedAt) {
			return fmt.Errorf("configured fault %s has no unique applied event", configured.ID)
		}
		expectedPatch, expectedError := json.Marshal(configured.Params["patch"])
		observedPatch, observedError := json.Marshal(observed[0].Params["patch"])
		if expectedError != nil || observedError != nil || !bytes.Equal(expectedPatch, observedPatch) {
			return fmt.Errorf("configured fault %s disagrees with applied patch", configured.ID)
		}
	}
	for _, event := range events {
		if event.Action == "ml_fault" && !configuredIDs[event.ID] {
			return fmt.Errorf("applied fault %s has no configured event", event.ID)
		}
	}
	return nil
}

const moneyByteBoundMultiplier = 2

type moneyFaultWitness struct {
	event        EventRecord
	fault        string
	groupedWidth int
	shortTokens  int
	observed     bool
	rendered     bool
}

type moneyFaultWitnesses struct {
	requirements []*moneyFaultWitness
	renders      map[string][]mockopenai.RenderRecord
	executions   map[string][]mockopenai.ExecutionRecord
}

func newMoneyFaultWitnesses(c *invariantContext) moneyFaultWitnesses {
	witnesses := moneyFaultWitnesses{renders: map[string][]mockopenai.RenderRecord{}, executions: map[string][]mockopenai.ExecutionRecord{}}
	for _, journal := range c.in.MLExecutions.Nodes {
		for _, render := range journal.RenderRecords {
			if render.PromptRequest != "" {
				witnesses.renders[render.PromptRequest] = append(witnesses.renders[render.PromptRequest], render)
			}
		}
		for _, execution := range journal.Records {
			if !execution.Replay && execution.PromptRequest != "" {
				witnesses.executions[execution.PromptRequest] = append(witnesses.executions[execution.PromptRequest], execution)
			}
		}
	}
	for _, event := range c.in.Events {
		if event.Action != "ml_fault" {
			continue
		}
		patch, _ := event.Params["patch"].(map[string]any)
		width, _ := numberParam(patch, "tokens_per_chunk")
		if width > 1 {
			witnesses.requirements = append(witnesses.requirements, &moneyFaultWitness{event: event, groupedWidth: int(width)})
		}
		for _, entry := range []struct{ knob, fault string }{
			{"overclaim_output_rate", mockopenai.FaultOutputOverclaim},
			{"overclaim_input_rate", mockopenai.FaultInputOverclaim},
			{"empty_stream_rate", mockopenai.FaultEmptyStream},
		} {
			if rate, _ := numberParam(patch, entry.knob); rate > 0 {
				short, _ := numberParam(patch, "overclaim_output_short_tokens")
				witnesses.requirements = append(witnesses.requirements, &moneyFaultWitness{event: event, fault: entry.fault, shortTokens: int(short)})
			}
		}
	}
	return witnesses
}

func moneyInEvent(event EventRecord, node string, at time.Time) bool {
	return event.Target == node && event.Error == "" && event.StartedAt != nil && event.EndedAt != nil &&
		!at.IsZero() && !at.Before(*event.StartedAt) && !at.After(*event.EndedAt)
}

func (witnesses moneyFaultWitnesses) validateTargets(c *invariantContext, table *moneyTable) {
	for node, journal := range c.in.MLExecutions.Nodes {
		for _, execution := range journal.Records {
			if execution.Replay {
				continue
			}
			faultAllowed, groupingAllowed := execution.Fault == "", execution.TokensPerChunk <= 1
			for _, requirement := range witnesses.requirements {
				if !moneyInEvent(requirement.event, node, execution.StartedAt) {
					continue
				}
				faultAllowed = faultAllowed || requirement.fault == execution.Fault
				groupingAllowed = groupingAllowed || requirement.groupedWidth >= execution.TokensPerChunk
			}
			if !faultAllowed || !groupingAllowed {
				table.Failures = append(table.Failures, fmt.Sprintf("%s %s outside configured %s window", execution.RequestID, execution.Fault, node))
			}
		}
	}
}

// moneyRendered uses only a request ID or a marker and nonce that identify one execution; repeated CPU verifier renders are legitimate.
func (witnesses moneyFaultWitnesses) moneyRendered(execution mockopenai.ExecutionRecord) bool {
	for _, render := range witnesses.renders[execution.PromptRequest] {
		if render.InvalidIdentity || render.AssistantTurn || render.Model != execution.Model || render.StartedAt.Before(execution.StartedAt) {
			continue
		}
		if render.RequestID != "" && render.RequestID != execution.RequestID {
			continue
		}
		candidates := 0
		for _, other := range witnesses.executions[execution.PromptRequest] {
			if other.Model != render.Model || render.RequestID != "" && other.RequestID != render.RequestID {
				continue
			}
			if render.Seed != nil && (other.Seed == nil || *render.Seed != *other.Seed) {
				continue
			}
			candidates++
		}
		if candidates == 1 && (render.Seed == nil || execution.Seed != nil && *execution.Seed == *render.Seed) {
			return true
		}
	}
	return false
}

func (witnesses moneyFaultWitnesses) observe(c *invariantContext, key moneyInferenceKey, attempt moneyAttempt, execution mockopenai.ExecutionRecord, table *moneyTable) {
	record := c.moneyIndex().records[key]
	for _, requirement := range witnesses.requirements {
		if !moneyInEvent(requirement.event, attempt.Node, execution.StartedAt) {
			continue
		}
		if requirement.fault != execution.Fault {
			continue
		}
		allowance, known := types.UsageAllowanceFor(execution.Model)
		if execution.ProducedBytes > moneyEvidenceByteLimit || execution.ContentEvents > moneyEvidenceByteLimit || execution.ContentEvents < 0 {
			continue
		}
		if requirement.groupedWidth > 1 {
			if !known || execution.TokensPerChunk != requirement.groupedWidth || execution.ContentEvents <= 0 || execution.MaxTokens <= 0 || uint64(execution.MaxTokens) != record.MaxTokens {
				continue
			}
			eventBound := min(uint64(execution.MaxTokens), moneyByteBoundMultiplier*(uint64(execution.ContentEvents)+allowance.ServiceTokens))
			actualBound := min(uint64(execution.MaxTokens), moneyByteBoundMultiplier*(execution.ProducedBytes+allowance.ServiceTokens))
			if execution.OutputUsage <= eventBound || execution.OutputUsage > actualBound {
				continue
			}
		}
		if requirement.fault == mockopenai.FaultOutputOverclaim && requirement.shortTokens > 0 {
			if !known || execution.MaxTokens <= 0 || uint64(execution.MaxTokens) != record.MaxTokens || execution.Produced == 0 || execution.Produced > uint64(requirement.shortTokens) ||
				execution.OutputUsage > uint64(execution.MaxTokens) || execution.OutputUsage <= moneyByteBoundMultiplier*(execution.ProducedBytes+allowance.ServiceTokens) ||
				!slices.Contains(c.in.MoneyLog.Openings[key], "output_above_bytes") || !slices.ContainsFunc(c.appliedMoneyTransactions(key, table), func(row moneyHostTransaction) bool {
				return row.Tx.GetUsageChallenge() != nil && row.Tx.GetUsageChallenge().Reason == types.UsageChallengeReason_USAGE_CHALLENGE_REASON_OUTPUT_ABOVE_BYTES
			}) {
				continue
			}
		}
		requirement.observed = true
		if requirement.fault == mockopenai.FaultInputOverclaim && witnesses.moneyRendered(execution) {
			requirement.rendered = true
		}
	}
}

func (witnesses moneyFaultWitnesses) require(table *moneyTable) {
	for _, requirement := range witnesses.requirements {
		if !requirement.observed {
			label := requirement.fault
			if requirement.groupedWidth > 1 {
				label = "grouped honest execution"
			}
			table.Missing = append(table.Missing, fmt.Sprintf("%s %s %s produced no matched Finish", requirement.event.ID, requirement.event.Target, label))
		}
		if requirement.fault == mockopenai.FaultInputOverclaim && !requirement.rendered {
			table.Missing = append(table.Missing, requirement.event.ID+" input overclaim wave produced no CPU render linked to a matched Finish")
		}
	}
}
