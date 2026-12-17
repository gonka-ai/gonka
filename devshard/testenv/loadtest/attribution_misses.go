package loadtest

import (
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"devshard/testenv/mockopenai"
)

const (
	attributedMissCheck = "misses-only-in-fault-windows"
	missClientRefusal   = "client_refusal"
	missClientCutoff    = "client_refusal_routing_burn"
	missExecutionFault  = "execution_fault"
	missUnattributed    = "unattributed"
)

type attributedMiss struct {
	attributionNonce
	Participant string `json:"participant"`
	Slot        uint32 `json:"slot"`
	Cause       string `json:"cause"`
	Detail      string `json:"detail"`
	Settled     bool   `json:"settled"`
}

func (m attributedMiss) knownClient() bool {
	return m.Cause == missClientRefusal || m.Cause == missClientCutoff
}

func (m attributedMiss) description() string {
	return fmt.Sprintf("%s slot %d (%s): %s (%s)", m.attributionNonce.String(), m.Slot, m.Participant, m.Cause, m.Detail)
}

// The accounting endpoint's snapshots can lag a timeout by a sweep or an
// entire retirement. Reconcile their cumulative counters against the final
// charged nonces. The launch/fault evidence establishes cause; the first
// snapshot that happens to include a miss is not the time of its cause.
func evalAttributedMisses(c *invariantContext) ([]AssertionResult, any) {
	snapshots := usableAccounting(c.in.Accounting)
	deltas, resets := c.accountingDeltas()
	table := map[string]any{"deltas": deltas, "epoch_or_counter_resets": resets, "snapshots": len(snapshots)}
	var honest, unattributed, chain, chainUnavailable, knownGateway, knownChain []string
	problems := c.penaltySources(true, true)
	if len(problems) == 0 {
		index := newPenaltyIndex(c)
		misses, slotProblems, chainProblems := c.chargedMisses(index)
		chainUnavailable = append(chainUnavailable, chainProblems...)
		problems = append(problems, slotProblems...)
		table["miss_attributions"] = misses
		observed := map[string]uint64{}
		for _, miss := range misses {
			observed[miss.Participant]++
			if miss.knownClient() {
				knownGateway = append(knownGateway, miss.description())
				if miss.Settled {
					knownChain = append(knownChain, miss.description())
				}
				continue
			}
			if miss.Cause == missExecutionFault && !c.honest[miss.Participant] {
				continue
			}
			if c.honest[miss.Participant] {
				honest = append(honest, miss.description())
			} else {
				unattributed = append(unattributed, miss.description())
			}
			if miss.Settled {
				chain = append(chain, miss.description())
			}
		}
		problems = append(problems, c.reconcileMissAccounting(snapshots, resets, observed)...)
	} else {
		chainUnavailable = append(chainUnavailable, problems...)
	}
	table["chain_honest_misses"] = chain
	table["chain_unavailable"] = chainUnavailable
	table["accounting_unavailable"] = problems
	check := func(suffix, caseID, expected string, failures, unavailable []string) AssertionResult {
		slices.Sort(failures)
		slices.Sort(unavailable)
		details := append(append([]string(nil), failures...), unavailable...)
		return invariantCheck(attributedMissCheck+"."+suffix, caseID, len(details) == 0, expected,
			fmt.Sprintf("violations=%d unavailable=%d", len(failures), len(unavailable)), strings.Join(firstN(details, 10), "; "))
	}
	checks := []AssertionResult{
		check("honest_misses_gateway", "", "no unexplained misses on honest participants", honest, problems),
		check("misses_attributed", "", "every miss reconciles to a charged nonce with an observed cause", unattributed, problems),
		check("honest_misses_chain", "", "settlement miss rows reconcile to charged nonces with observed causes", chain, chainUnavailable),
	}
	clientCase := func(suffix string) string {
		if caseID := c.in.Settings.Cases[attributedMissCheck+"."+suffix]; caseID != "" {
			return caseID
		}
		return c.runCase(clientErrorAnswered4xx)
	}
	if len(knownGateway) > 0 || len(unattributed)+len(honest)+len(problems) == 0 {
		checks = append(checks, check("client_error_misses_gateway", clientCase("client_error_misses_gateway"), "client refusals cause no misses or charged routing burns", knownGateway, nil))
	}
	if len(knownChain) > 0 || len(chain)+len(chainUnavailable) == 0 {
		checks = append(checks, check("client_error_misses_chain", clientCase("client_error_misses_chain"), "client refusals cause no settled misses or charged routing burns", knownChain, nil))
	}
	return checks, table
}

func (c *invariantContext) reconcileMissAccounting(snapshots []AccountingSnapshot, resets int, observed map[string]uint64) []string {
	if len(snapshots) < 2 || resets != 0 || snapshots[len(snapshots)-1].At.Before(c.runEnd) {
		return []string{"miss accounting does not cover the run in one uninterrupted epoch"}
	}
	baseline, final := accountingByParticipant(snapshots[0]), accountingByParticipant(snapshots[len(snapshots)-1])
	var problems []string
	for _, participant := range c.participants {
		before, baselinePresent := baseline[participant]
		after, finalPresent := final[participant]
		if !baselinePresent || !finalPresent || before != [2]uint64{} || after != [2]uint64{observed[participant], observed[participant]} {
			problems = append(problems, fmt.Sprintf("%s: accounting baseline=%d/%d final=%d/%d charged nonces=%d", participant, before[0], before[1], after[0], after[1], observed[participant]))
		}
	}
	for _, snapshot := range snapshots {
		totalsByParticipant := accountingByParticipant(snapshot)
		for _, participant := range c.participants {
			if _, present := totalsByParticipant[participant]; !present {
				problems = append(problems, fmt.Sprintf("%s: accounting participant %s unavailable", snapshot.Label, participant))
			}
		}
		for participant, totals := range totalsByParticipant {
			if c.attributionParticipant(participant) == "" || totals[0] != totals[1] {
				problems = append(problems, fmt.Sprintf("%s: inconsistent miss accounting for %s", snapshot.Label, participant))
			}
		}
	}
	return problems
}

// chargedMisses requires an exact match between each slot's count and the
// timed-out records in the gateway inference list. A timed_out record by
// itself does not establish a miss (for example a drain can close a nonce).
func (c *invariantContext) chargedMisses(index penaltyIndex) (misses []attributedMiss, problems, chainProblems []string) {
	if index.settlementError != "" {
		return nil, []string{index.settlementError}, []string{index.settlementError}
	}
	if c.in.Escrows == nil {
		return nil, []string{"chain escrow identity unavailable"}, []string{"chain escrow identity unavailable"}
	}
	owners := c.slotOwners()
	clientRefusals := c.clientRefusalMisses(index)
	burns := map[attributionNonce][]gatewayBurn{}
	seenBurns := map[gatewayBurn]bool{}
	for _, burn := range append(append([]gatewayBurn(nil), c.in.Attribution.Burns...), c.in.Burns...) {
		if !seenBurns[burn] {
			key := attributionNonce{Escrow: burn.EscrowID, Nonce: burn.Nonce}
			burns[key] = append(burns[key], burn)
			seenBurns[burn] = true
		}
	}
	// Use every escrow known to the chain and the gateway, including resident
	// escrows that had no settlement. Never count the last live and sealed lists twice.
	escrows := map[string]string{}
	for _, escrow := range c.in.Escrows {
		escrows[strconv.FormatUint(escrow.ID, 10)] = escrow.ModelID
	}
	for _, escrow := range c.in.Devshards {
		escrows[escrow.ID] = escrow.Model
	}
	for escrow, model := range escrows {
		read := c.in.Attribution.InferenceReads[escrow]
		inferences, lastLive := c.escrowInferences(escrow)
		settlements := index.settlements[escrow]
		settled := len(settlements) != 0
		chainEscrow := index.escrows[escrow]
		if len(chainEscrow) != 1 || chainEscrow[0].Settled != settled {
			problem := escrow + ": missing or ambiguous chain escrow or settlement"
			problems = append(problems, problem)
			chainProblems = append(chainProblems, problem)
			continue
		}
		if inferences == nil || lastLive || settled && (len(settlements) != 1 || !read.Sealed || read.Nonce != settlements[0].Nonce) {
			problem := escrow + ": complete miss inference evidence unavailable"
			problems = append(problems, problem)
			if settled {
				chainProblems = append(chainProblems, problem)
			}
			continue
		}
		bySlot := map[uint32][]attributionNonce{}
		for id, record := range inferences {
			if record.Status == statusTimedOut {
				bySlot[record.ExecutorSlot] = append(bySlot[record.ExecutorSlot], attributionNonce{Escrow: escrow, Nonce: id})
			}
		}
		// Check nonzero settled rows even when no timed_out records were found.
		if settled {
			for _, row := range settlements[0].HostStats {
				if _, present := bySlot[row.SlotID]; !present && row.Missed != 0 {
					bySlot[row.SlotID] = nil
				}
			}
		}
		for slot, keys := range bySlot {
			owner := owners[escrow][slot]
			// A single ambiguous ownership report must not cause another
			// participant's real miss to be marked an expected defect.
			for _, sample := range c.in.HostStats {
				if sample.EscrowID != escrow || sample.Kind != "shard" {
					continue
				}
				for _, member := range sample.Group {
					if member.SlotID == slot && member.ValidatorAddress != owner {
						owner = ""
					}
				}
			}
			key := attributionNonce{Escrow: escrow, Nonce: "1"}
			row, problem := index.settlementSlot(key, slot)
			if !settled {
				row, problem = c.livePenaltySlot(index, key, slot)
			}
			if c.attributionParticipant(owner) == "" || problem != "" || row.Missed != 0 && int(row.Missed) != len(keys) {
				problem = fmt.Sprintf("%s slot %d: missed=%d timed_out=%d owner=%q %s", escrow, slot, row.Missed, len(keys), owner, problem)
				problems = append(problems, problem)
				if settled {
					chainProblems = append(chainProblems, problem)
				}
				continue
			}
			if row.Missed == 0 {
				// Finalization can drain an uncharged record to timed_out.
				// The authoritative row proves no miss was charged in this slot.
				continue
			}
			for _, key := range keys {
				miss := attributedMiss{attributionNonce: key, Participant: owner, Slot: slot, Cause: missUnattributed, Detail: "no unique causal evidence", Settled: settled}
				if !key.valid() || index.slots[penaltySlotKey{escrow, slot}].malformed {
					misses = append(misses, miss)
					continue
				}
				if attempt, proven := clientRefusals[key]; proven && c.attributionParticipant(attempt.Host) == owner && attempt.Slot == strconv.FormatUint(uint64(slot), 10) && len(burns[key]) == 0 && inferences[key.Nonce].VotesInvalid == 0 {
					miss.Cause, miss.Detail = missClientRefusal, "ML 400/422, truncated unfinished execution"
				} else if candidates := burns[key]; len(candidates) == 1 && c.attributionParticipant(candidates[0].Host) == owner && index.commitsByNonce[key] == 0 {
					miss.Cause, miss.Detail = c.burnMissCause(index, candidates[0], model, owner)
				} else if index.commitsByNonce[key] == 1 && !index.clientExecutions[key] && len(burns[key]) == 0 {
					terminals := index.terminals[key]
					for _, hit := range index.emptyExecutions[key] {
						if len(terminals) == 1 && c.attributionParticipant(terminals[0].Host) == owner && terminals[0].Terminal == "empty_stream" && !terminals[0].NonceFinished && c.observedMissWindow(owner, hit, hit) {
							miss.Cause, miss.Detail = missExecutionFault, "observed empty execution"
						}
					}
				}
				misses = append(misses, miss)
			}
		}
	}
	// A transaction for an escrow absent from the source list must not be ignored.
	for escrow := range index.settlements {
		if _, present := escrows[escrow]; !present {
			problem := escrow + ": settlement escrow identity unavailable"
			problems = append(problems, problem)
			chainProblems = append(chainProblems, problem)
		}
	}
	slices.SortFunc(misses, func(a, b attributedMiss) int {
		return strings.Compare(a.attributionNonce.String(), b.attributionNonce.String())
	})
	return misses, problems, chainProblems
}

func (c *invariantContext) clientRefusalMisses(index penaltyIndex) map[attributionNonce]attributionAttempt {
	refusals := map[attributionNonce]attributionAttempt{}
	for _, fault := range c.in.Attribution.Faults {
		if fault.Kind != mockopenai.FaultKindClient || fault.Status != http.StatusBadRequest && fault.Status != http.StatusUnprocessableEntity {
			continue
		}
		request, problem := index.requestFor(fault)
		if problem != "" || request.ClientRefusalStatus != fault.Status || fault.GatewayProbe {
			continue
		}
		attempt, problem := c.faultAttempt(index, request, fault, false)
		if problem != "" {
			continue
		}
		key := attempt.attributionNonce
		terminals := index.terminals[key]
		if len(terminals) == 1 && terminals[0].Host == attempt.Host && terminals[0].Request == attempt.Request && index.truncatedClientTerminal(terminals[0]) && !terminals[0].At.Before(attempt.At) && len(index.emptyExecutions[key]) == 0 && !index.negative[key] {
			refusals[key] = attempt
		}
	}
	return refusals
}

func (c *invariantContext) observedMissWindow(owner string, from, to time.Time) bool {
	for _, window := range c.windows {
		if window.Participant == owner && executionFaultWindow(window.Event) && window.Event.Error == "" && window.Event.EndedAt != nil && !waivesMisses(window.Event) && window.Span.contains(from) && window.Graced.contains(to) {
			return true
		}
	}
	return false
}

// Match a no-send miss to the active restriction that caused the gateway to
// burn its nonce. Do not assign the concurrent client's request to a burn:
// the gateway explicitly says it sent this nonce to nobody.
func (c *invariantContext) burnMissCause(index penaltyIndex, burn gatewayBurn, model, owner string) (string, string) {
	kind, lift := "", ""
	switch burn.Reason {
	case burnCutOff:
		kind, lift = restrictionCutOff, restrictionCutOffLifted
	case burnEjected:
		kind, lift = restrictionWithheld, restrictionReturned
	default:
		return missUnattributed, burn.Reason
	}
	var edge routingRestriction
	var latest time.Time
	for _, restriction := range c.in.Attribution.Restrictions {
		if restriction.At.IsZero() || !restriction.At.Before(burn.At) || restriction.At.Before(latest) {
			continue
		}
		if restriction.Kind == restrictionReset {
			edge, latest = routingRestriction{}, restriction.At
			continue
		}
		if restriction.Host != burn.Host || restriction.Model != model || (restriction.Kind != kind && restriction.Kind != lift) {
			continue
		}
		latest = restriction.At
		if restriction.Kind == lift {
			edge = routingRestriction{}
		} else {
			edge = restriction
		}
	}
	if edge.Kind == "" {
		return missUnattributed, burn.Reason + ": no active restriction"
	}
	if index.knownClientRestrictions[edge] {
		return missClientCutoff, fmt.Sprintf("%s from %s at %s", burn.Reason, edge.Kind, edge.At.Format(time.RFC3339Nano))
	}
	if span, known := c.restrictionRange(index, edge); known && !index.competingClientRefusal(edge, span) && c.observedMissWindow(owner, span.From, span.To) {
		return missExecutionFault, burn.Reason + ": active execution-fault restriction"
	}
	return missUnattributed, burn.Reason + ": restriction origin unavailable"
}
