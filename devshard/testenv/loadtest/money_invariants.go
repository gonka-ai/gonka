package loadtest

import (
	"bytes"
	"fmt"
	"maps"
	"math/bits"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"common/validation"
	"devshard/signing"
	"devshard/state"
	"devshard/testenv/mockopenai"
	"devshard/types"

	"google.golang.org/protobuf/proto"
)

const (
	moneyHostSuffixLength = 8
	moneyHashLength       = 32
)

type moneyExecution struct {
	Node   string
	Record mockopenai.ExecutionRecord
}

type moneyExecutionKey struct {
	Request string
	Nonce   uint64
	Host    string
}

type moneyIndex struct {
	records         map[moneyInferenceKey]types.InferenceRecord
	finishes        map[moneyInferenceKey][]moneyHostFinish
	executions      map[moneyExecutionKey][]moneyExecution
	probes          map[moneyExecutionKey][]moneyExecution
	probeOwners     map[moneyExecutionKey]int
	executionOwners map[moneyExecutionKey]int
	gatewayRequests map[string][]RequestResult
	transactions    map[moneyInferenceKey][]moneyHostTransaction
	batches         map[moneyInferenceKey][]moneyHostBatch
	requests        map[string][]RequestResult
	hostSuffixes    map[string]map[string]bool
}

func (c *invariantContext) moneyIndex() *moneyIndex {
	if c.money != nil {
		return c.money
	}
	index := &moneyIndex{
		records: map[moneyInferenceKey]types.InferenceRecord{}, finishes: map[moneyInferenceKey][]moneyHostFinish{},
		executions: map[moneyExecutionKey][]moneyExecution{}, probes: map[moneyExecutionKey][]moneyExecution{}, probeOwners: map[moneyExecutionKey]int{}, executionOwners: map[moneyExecutionKey]int{}, gatewayRequests: map[string][]RequestResult{}, transactions: map[moneyInferenceKey][]moneyHostTransaction{}, batches: map[moneyInferenceKey][]moneyHostBatch{}, requests: map[string][]RequestResult{}, hostSuffixes: map[string]map[string]bool{},
	}
	for id, escrow := range c.in.Money.Escrows {
		for _, record := range escrow.Inferences {
			index.records[moneyInferenceKey{id, record.Nonce}] = record.Record
		}
	}
	for _, finish := range c.in.Money.Finishes {
		if finish.Finish != nil {
			key := moneyInferenceKey{finish.Escrow, finish.Finish.InferenceId}
			index.finishes[key] = append(index.finishes[key], finish)
		}
	}
	for node, snapshot := range c.in.MLExecutions.Nodes {
		host := c.in.NodeHosts[node]
		for _, record := range snapshot.Records {
			if record.Replay || record.Seed == nil || *record.Seed < 0 || uint64(*record.Seed) > uint64(^uint32(0)) || host == "" {
				continue
			}
			key := moneyExecutionKey{record.RequestID, uint64(*record.Seed), host}
			execution := moneyExecution{Node: node, Record: record}
			index.executions[key] = append(index.executions[key], execution)
			if record.PromptRequest == "" {
				key.Request = ""
				index.probes[key] = append(index.probes[key], execution)
			}
		}
	}
	for _, request := range c.in.Requests {
		index.requests[request.RequestID] = append(index.requests[request.RequestID], request)
		index.gatewayRequests[request.GatewayRequestID] = append(index.gatewayRequests[request.GatewayRequestID], request)
	}
	for _, host := range c.in.Hosts {
		if host.Participant != "" {
			short := shortMoneyHost(host.Participant)
			if index.hostSuffixes[short] == nil {
				index.hostSuffixes[short] = map[string]bool{}
			}
			index.hostSuffixes[short][host.Participant] = true
		}
	}
	for key, record := range index.records {
		if len(record.ResponseHash) == 0 {
			continue
		}
		escrow := c.in.Money.Escrows[key.Escrow]
		if uint64(record.ExecutorSlot) >= uint64(len(escrow.Group)) {
			continue
		}
		for _, host := range c.in.Hosts {
			if host.Participant == escrow.Group[record.ExecutorSlot].ValidatorAddress {
				attempts := c.in.MoneyLog.Attempts[key]
				if len(attempts) == 0 {
					index.probeOwners[moneyExecutionKey{"", key.Nonce, host.ID}]++
				} else {
					for _, attempt := range attempts {
						index.executionOwners[moneyExecutionKey{attempt.Request, key.Nonce, host.ID}]++
					}
				}
			}
		}
	}
	for _, row := range c.in.Money.Transactions {
		if row.Tx != nil {
			key := moneyInferenceKey{row.Escrow, moneyTransactionInference(row.Tx)}
			index.transactions[key] = append(index.transactions[key], row)
		}
	}
	for _, batch := range c.in.Money.Batches {
		key := moneyInferenceKey{batch.Escrow, batch.Nonce}
		index.batches[key] = append(index.batches[key], batch)
	}
	// A markerless execution that appears in a committed attempt cannot also identify a warm-up.
	for lookup, executions := range index.probes {
		index.probes[lookup] = slices.DeleteFunc(executions, func(execution moneyExecution) bool {
			return index.executionOwners[moneyExecutionKey{execution.Record.RequestID, lookup.Nonce, lookup.Host}] != 0
		})
	}
	c.money = index
	return index
}

func shortMoneyHost(address string) string {
	return address[max(0, len(address)-moneyHostSuffixLength):]
}

func (c *invariantContext) moneySources(needLog, needML, needHosts bool) string {
	if c.in.Money == nil {
		return "end-of-drain evidence unavailable"
	}
	if needLog {
		if c.in.MoneyLog.ProgressDropped != 0 {
			return "gateway dropped progress lines"
		}
		for _, problem := range []string{c.in.Money.LogError, c.in.MoneyLogError} {
			if problem != "" {
				return problem
			}
		}
	}
	if needHosts && c.in.ChainError != "" {
		return c.in.ChainError
	}
	if needHosts && c.in.Money.EnumerationError != "" {
		return c.in.Money.EnumerationError
	}
	if needHosts && len(c.in.Money.HostErrors) != 0 {
		problems := slices.Clone(c.in.Money.HostErrors)
		slices.Sort(problems)
		return strings.Join(problems, "; ")
	}
	if !needML {
		return ""
	}
	if c.in.Money.JournalError != "" {
		return c.in.Money.JournalError
	}
	if c.in.MLExecutionError != "" {
		return c.in.MLExecutionError
	}
	if len(c.in.NodeHosts) == 0 {
		return "no mock node bindings"
	}
	var journalProblems []string
	for _, node := range slices.Sorted(maps.Keys(c.in.NodeHosts)) {
		journal, ok := c.in.MLExecutions.Nodes[node]
		if !ok || journal.Records == nil {
			journalProblems = append(journalProblems, fmt.Sprintf("%s journal unavailable: %s", node, c.in.MLExecutions.Errors[node]))
			continue
		}
		for _, execution := range journal.Records {
			if execution.InvalidIdentity {
				journalProblems = append(journalProblems, fmt.Sprintf("%s journal contains malformed execution identity", node))
				break
			}
		}
		if uint64(len(journal.RenderRecords)) != journal.Renders {
			journalProblems = append(journalProblems, fmt.Sprintf("%s render journal count mismatch", node))
		}
		if journal.Dropped != 0 || journal.Active != 0 {
			journalProblems = append(journalProblems, fmt.Sprintf("%s journal dropped=%d active=%d", node, journal.Dropped, journal.Active))
		}
	}
	return strings.Join(journalProblems, "; ")
}

type moneyTable struct {
	Judged    int            `json:"judged"`
	Unmatched []string       `json:"unmatched,omitempty"`
	Missing   []string       `json:"missing,omitempty"`
	Failures  []string       `json:"failures,omitempty"`
	Rows      []moneyRow     `json:"rows,omitempty"`
	Counts    map[string]int `json:"counts,omitempty"`
}

type moneyRow struct {
	Key     string  `json:"escrow_nonce,omitempty"`
	Request string  `json:"request,omitempty"`
	Fault   string  `json:"fault,omitempty"`
	Reason  string  `json:"reason,omitempty"`
	Outcome string  `json:"outcome"`
	Amount  *uint64 `json:"amount,omitempty"`
	Refund  *uint64 `json:"expected_refund,omitempty"`
	Paid    *uint64 `json:"paid,omitempty"`
	Fees    *uint64 `json:"fees,omitempty"`
	Balance *uint64 `json:"balance,omitempty"`
}

func measuredMoney(value uint64) *uint64 { return &value }

func moneyResult(c *invariantContext, name, rule string, table moneyTable) ([]AssertionResult, any) {
	slices.Sort(table.Missing)
	slices.Sort(table.Unmatched)
	slices.Sort(table.Failures)
	slices.SortFunc(table.Rows, func(left, right moneyRow) int {
		return strings.Compare(left.Key+" "+left.Request, right.Key+" "+right.Request)
	})
	ambiguous := len(table.Unmatched)
	total := table.Judged + ambiguous
	overLimit := total != 0 && float64(ambiguous)/float64(total) > c.in.MoneyUnmatched
	passed := table.Judged > 0 && len(table.Failures) == 0 && len(table.Missing) == 0 && ambiguous == 0
	details := append(slices.Clone(table.Failures), table.Missing...)
	details = append(details, table.Unmatched...)
	result := invariantCheck(name+".evidence", c.runCase(name), passed, rule,
		fmt.Sprintf("judged=%d violations=%d missing=%d ambiguous=%d (limit %.2f%%)", table.Judged, len(table.Failures), len(table.Missing), ambiguous, 100*c.in.MoneyUnmatched),
		strings.Join(details, "; "))
	if len(table.Failures) == 0 && !overLimit && (table.Judged == 0 || len(table.Missing) != 0 || ambiguous != 0) {
		result.Status = statusNotJudged
	}
	return []AssertionResult{result}, table
}

// moneySealed reports a compacted record, whose served hash and dispute fields are only in applied history.
func moneySealed(record types.InferenceRecord) bool {
	return len(record.ResponseHash) != 0 && len(record.ServedHash) == 0
}

func moneyFinishExpected(record types.InferenceRecord) bool {
	if len(record.ResponseHash) != 0 || record.ActualCost != 0 || record.UsageChallenged {
		return true
	}
	switch record.Status {
	case types.StatusFinished, types.StatusChallenged, types.StatusValidated, types.StatusInvalidated:
		return true
	default:
		return false
	}
}

func (c *invariantContext) finishFor(key moneyInferenceKey, record types.InferenceRecord) (moneyHostFinish, bool, string) {
	first := moneyHostFinish{}
	seen := map[string]bool{}
	for _, copy := range c.moneyIndex().finishes[key] {
		if !c.moneyStoreEligible(key.Escrow, copy.Service) {
			continue
		}
		finish := copy.Finish
		if seen[copy.Service] || first.Finish != nil && (first.Diff != copy.Diff || first.Index != copy.Index || first.Root != copy.Root || !proto.Equal(first.Finish, finish)) {
			return moneyHostFinish{}, true, "conflicting or repeated host Finish"
		}
		if finish.EscrowId != key.Escrow || finish.ExecutorSlot != record.ExecutorSlot ||
			!bytes.Equal(finish.ResponseHash, record.ResponseHash) || !moneySealed(record) && !bytes.Equal(finish.ServedHash, record.ServedHash) ||
			finish.InputTokens != record.InputTokens || finish.OutputTokens != record.OutputTokens {
			return moneyHostFinish{}, true, "host Finish disagrees with escrow record"
		}
		if len(finish.ProposerSig) == 0 || len(finish.ResponseHash) != moneyHashLength || len(finish.ServedHash) != moneyHashLength {
			return moneyHostFinish{}, false, "host Finish has no signature or hashes"
		}
		unsigned := proto.Clone(finish).(*types.MsgFinishInference)
		unsigned.ProposerSig = nil
		preimage, err := types.CanonicalSignedBytes(unsigned)
		if err != nil || !moneySigner(c.in.Money.Escrows[key.Escrow], finish.ExecutorSlot, preimage, finish.ProposerSig) {
			return moneyHostFinish{}, true, "invalid Finish signature or signer"
		}
		seen[copy.Service] = true
		first = copy
	}
	if first.Finish == nil {
		return first, false, "signed host Finish missing"
	}
	return first, false, ""
}

func (c *invariantContext) executionFor(key moneyInferenceKey, record types.InferenceRecord) (moneyAttempt, mockopenai.ExecutionRecord, bool, string) {
	index := c.moneyIndex()
	attempts := c.in.MoneyLog.Attempts[key]
	if len(attempts) > 1 {
		return moneyAttempt{}, mockopenai.ExecutionRecord{}, true, "gateway attempt missing or duplicated"
	}
	warmup := len(attempts) == 0
	attempt := moneyAttempt{Key: key}
	if !warmup {
		attempt = attempts[0]
	}
	group := c.in.Money.Escrows[key.Escrow].Group
	if uint64(record.ExecutorSlot) >= uint64(len(group)) || group[record.ExecutorSlot].SlotID != record.ExecutorSlot || key.Nonce > uint64(^uint32(0)) {
		return attempt, mockopenai.ExecutionRecord{}, false, "executor slot or nonce unavailable"
	}
	participant := group[record.ExecutorSlot].ValidatorAddress
	if warmup {
		if !slices.Equal(c.in.MoneyLog.Warmups[key], []string{record.Model}) {
			return attempt, mockopenai.ExecutionRecord{}, false, "gateway attempt missing and no matching warm-up witness"
		}
		attempt.Host = shortMoneyHost(participant)
	}
	if attempt.Host != shortMoneyHost(participant) || len(index.hostSuffixes[attempt.Host]) != 1 || !index.hostSuffixes[attempt.Host][participant] {
		return attempt, mockopenai.ExecutionRecord{}, true, "ambiguous executor identity"
	}
	var candidates []moneyExecution
	for _, host := range c.in.Hosts {
		if host.Participant != participant {
			continue
		}
		lookup := moneyExecutionKey{attempt.Request, key.Nonce, host.ID}
		if warmup {
			if index.probeOwners[lookup] != 1 {
				return attempt, mockopenai.ExecutionRecord{}, true, "ambiguous warm-up ownership"
			}
			candidates = append(candidates, index.probes[lookup]...)
		} else {
			if index.executionOwners[lookup] != 1 {
				return attempt, mockopenai.ExecutionRecord{}, true, "ambiguous committed execution ownership"
			}
			candidates = append(candidates, index.executions[lookup]...)
		}
	}
	if len(candidates) != 1 {
		return attempt, mockopenai.ExecutionRecord{}, len(candidates) > 1, "ML execution missing or duplicated"
	}
	attempt.Node = candidates[0].Node
	execution := candidates[0].Record
	if execution.InvalidIdentity {
		return attempt, execution, true, "ML execution identity disagrees with inference: invalid_identity=true"
	}
	if warmup {
		// The warm-up body omits the model. The lease records the selected model.
		if problem := c.warmupLeaseProblem(key.Escrow, attempt.Node, execution.RequestID, record.Model); problem != "" {
			return attempt, execution, true, "ML execution identity disagrees with warm-up lease: " + problem
		}
	} else {
		if execution.Model != record.Model {
			return attempt, execution, true, "ML execution identity disagrees with attempt"
		}
		clients := index.gatewayRequests[attempt.Request]
		if len(clients) != 1 {
			return attempt, execution, len(clients) > 1, "client request missing or duplicated"
		}
		if execution.PromptRequest != "" && execution.PromptRequest != clients[0].RequestID {
			return attempt, execution, true, "ML execution identity disagrees with attempt"
		}
	}
	if !execution.HasUsage {
		return attempt, execution, false, "ML usage missing or disagrees with Finish"
	}
	if execution.PromptUsage != record.InputTokens || execution.OutputUsage != record.OutputTokens {
		return attempt, execution, true, "ML usage disagrees with Finish"
	}
	return attempt, execution, false, ""
}

func (c *invariantContext) warmupLeaseProblem(escrow, node, request, model string) string {
	var acquire moneyLease
	acquires := 0
	for _, event := range c.in.MoneyLog.Leases {
		if event.Acquired && event.Escrow == escrow && event.Node == node && event.Request == request {
			acquire = event
			acquires++
		}
	}
	if acquires != 1 {
		return fmt.Sprintf("expected one successful acquire for escrow %s, node %s, request %q, found %d", escrow, node, request, acquires)
	}
	if request == "" || acquire.ID == "" {
		return "acquire has no request or lock ID"
	}
	if acquire.Model != model {
		return fmt.Sprintf("acquire model %q does not match inference model %q", acquire.Model, model)
	}
	releases := 0
	for _, event := range c.in.MoneyLog.Leases {
		if event.Released && event.ID == acquire.ID && event.Node == node && event.Request == request && event.Outcome == "SUCCESS" {
			releases++
		}
	}
	if releases != 1 {
		return fmt.Sprintf("expected one successful release for lock %q on %s/%s, found %d", acquire.ID, node, request, releases)
	}
	return ""
}

func (c *invariantContext) moneyStoreEligible(escrow, service string) bool {
	store := c.in.Money.Stores[service]
	return slices.ContainsFunc(c.in.Money.Escrows[escrow].Group, func(slot types.SlotAssignment) bool {
		return slices.Contains(store.Participants, slot.ValidatorAddress)
	})
}

func moneySigner(escrow moneyEscrow, slot uint32, preimage, signature []byte) bool {
	if uint64(slot) >= uint64(len(escrow.Group)) || escrow.Group[slot].SlotID != slot {
		return false
	}
	address, err := signing.NewSecp256k1Verifier().RecoverAddress(preimage, signature)
	return err == nil && address == escrow.Group[slot].ValidatorAddress
}

func (t *moneyTable) finishLink(key moneyInferenceKey, contradiction bool, problem string) {
	if contradiction {
		t.Failures = append(t.Failures, key.String()+" "+problem)
		return
	}
	t.missingLink(key, false, problem)
}

func (t *moneyTable) missingLink(key moneyInferenceKey, ambiguous bool, problem string) {
	detail := fmt.Sprintf("%s %s", key, problem)
	if ambiguous {
		t.Unmatched = append(t.Unmatched, detail)
	} else {
		t.Missing = append(t.Missing, detail)
	}
}

func (c *invariantContext) moneyRecords(table *moneyTable) map[moneyInferenceKey]types.InferenceRecord {
	if len(c.in.Money.Escrows) == 0 {
		table.Missing = append(table.Missing, "escrow list unavailable")
	}
	for id, escrow := range c.in.Money.Escrows {
		if escrow.Error != "" || escrow.Inferences == nil || escrow.ReadAt.IsZero() {
			table.Missing = append(table.Missing, fmt.Sprintf("escrow %s state unavailable: %s", id, escrow.Error))
			continue
		}
		seen := map[uint64]bool{}
		for _, record := range escrow.Inferences {
			if record.Nonce == 0 || seen[record.Nonce] {
				table.Missing = append(table.Missing, fmt.Sprintf("escrow %s has missing or repeated inference keys", id))
				break
			}
			seen[record.Nonce] = true
		}
	}
	records := c.moneyIndex().records
	for key := range c.moneyIndex().finishes {
		if _, exists := records[key]; !exists {
			table.missingLink(key, false, "host Finish has no final escrow record")
		}
	}
	for key := range c.in.MoneyLog.Attempts {
		if _, exists := records[key]; !exists {
			table.missingLink(key, false, "committed gateway attempt has no final escrow record")
		}
	}
	for key := range c.moneyIndex().transactions {
		if _, exists := records[key]; !exists {
			table.missingLink(key, false, "applied transaction has no final escrow record")
		}
	}
	for key := range c.moneyIndex().batches {
		if _, exists := records[key]; !exists {
			table.missingLink(key, false, "applied batch has no final escrow record")
		}
	}
	c.moneyHistoryLocationConflicts(table)
	for _, escrow := range c.in.Escrows {
		if _, exists := c.in.Money.Escrows[strconv.FormatUint(escrow.ID, 10)]; !exists {
			table.Missing = append(table.Missing, fmt.Sprintf("ledger escrow %d missing from monetary evidence", escrow.ID))
		}
	}
	return records
}

func evalPaidOutputWithinProduced(c *invariantContext) ([]AssertionResult, any) {
	const rule = "paid Finish output is within the protocol tolerance of produced tokens"
	table := moneyTable{Counts: map[string]int{}}
	if problem := c.moneySources(true, true, true); problem != "" {
		table.Missing = append(table.Missing, problem)
		return moneyResult(c, paidOutputCheck, rule, table)
	}
	if c.in.MoneyLog.ProgressDropped != 0 {
		table.Missing = append(table.Missing, "gateway dropped progress lines")
		return moneyResult(c, paidOutputCheck, rule, table)
	}
	paid := 0
	for key, record := range c.moneyRecords(&table) {
		if !moneyFinishExpected(record) && len(c.moneyIndex().finishes[key]) == 0 {
			table.Counts["uncharged_without_finish"]++
			continue
		}
		if _, ambiguous, problem := c.finishFor(key, record); problem != "" {
			table.finishLink(key, ambiguous, problem)
			continue
		}
		attempt, execution, ambiguous, problem := c.executionFor(key, record)
		if problem != "" {
			if strings.Contains(problem, "disagrees") {
				table.finishLink(key, true, problem)
			} else {
				table.missingLink(key, ambiguous && record.Status != types.StatusInvalidated && record.Status != types.StatusTimedOut, problem)
			}
			continue
		}
		if (state.UsageChallengeInProgress(&record) || record.Status == types.StatusChallenged) && c.in.MoneyLog.Polls[key] == "" {
			table.missingLink(key, false, "dispute still open at evidence collection")
			continue
		}
		inflated := validation.TokenCountInflated(record.OutputTokens, execution.Produced)
		if record.Status == types.StatusTimedOut {
			c.moneyErrorMiss(key, record, &table)
			continue
		}
		if record.Status == types.StatusInvalidated {
			if record.UsageChallenged || len(c.in.MoneyLog.Openings[key]) != 0 || c.moneyHasOpening(key, &table) {
				c.moneyClosure(key, record, &table)
			} else {
				c.moneyMLInvalidated(key, record, &table)
			}
			if inflated {
				table.Rows = append(table.Rows, moneyRow{Key: key.String(), Request: attempt.Request, Fault: execution.Fault, Outcome: "overclaim invalidated", Amount: measuredMoney(record.ActualCost)})
			}
			continue
		}
		reserved, haveReservation := c.moneyReservation(key, record, &table)
		if !haveReservation {
			continue
		}
		charge, err := state.ReservedCost(record.InputTokens, record.OutputTokens, c.in.Money.Escrows[key.Escrow].Config.TokenPrice)
		if err != nil || min(charge, reserved) != record.ActualCost {
			table.Failures = append(table.Failures, key.String()+" paid Finish cost does not match the reserved charge")
		}
		if record.ActualCost == 0 {
			continue
		}
		table.Judged++
		paid++
		if inflated {
			table.Failures = append(table.Failures, fmt.Sprintf("%s paid %d, claimed %d output tokens, produced %d", key, record.ActualCost, record.OutputTokens, execution.Produced))
		}
	}
	if paid == 0 {
		table.Missing = append(table.Missing, "no paid Finish matched an execution")
	}
	return moneyResult(c, paidOutputCheck, rule, table)
}

func evalDisputesChargeOnlyTheGuilty(c *invariantContext) ([]AssertionResult, any) {
	const rule = "only injected dishonest executions can be disputed or invalidated"
	table := moneyTable{Counts: map[string]int{}}
	if problem := c.moneySources(true, true, true); problem != "" {
		table.Missing = append(table.Missing, problem)
		return moneyResult(c, guiltyDisputesCheck, rule, table)
	}
	if c.in.MoneyLog.ProgressDropped != 0 {
		table.Missing = append(table.Missing, "gateway dropped progress lines")
		return moneyResult(c, guiltyDisputesCheck, rule, table)
	}
	records := c.moneyRecords(&table)
	for key := range c.in.MoneyLog.Openings {
		if _, ok := records[key]; !ok {
			table.missingLink(key, false, "applied opening has no final escrow record")
		}
	}
	honest := 0
	witnesses := newMoneyFaultWitnesses(c)
	witnesses.validateTargets(c, &table)
	for key, record := range records {
		openings := c.in.MoneyLog.Openings[key]
		disputed := record.UsageChallenged || len(openings) != 0 || c.moneyHasOpening(key, &table)
		invalid := record.Status == types.StatusInvalidated
		if !moneyFinishExpected(record) && len(c.moneyIndex().finishes[key]) == 0 && !disputed && !invalid {
			table.Counts["uncharged_without_finish"]++
			continue
		}
		if _, ambiguous, problem := c.finishFor(key, record); problem != "" {
			table.finishLink(key, ambiguous, problem)
			continue
		}
		attempt, execution, ambiguous, problem := c.executionFor(key, record)
		if problem != "" {
			if strings.Contains(problem, "disagrees") {
				table.finishLink(key, true, problem)
			} else {
				table.missingLink(key, ambiguous, problem)
			}
			continue
		}
		witnesses.observe(c, key, attempt, execution, &table)
		if record.Status == types.StatusTimedOut && c.moneyErrorMiss(key, record, &table) {
			table.Judged++
			table.Counts["refunded_by_error_miss"]++
			continue
		}
		if execution.Fault == "" {
			table.Judged++
			honest++
			if execution.TokensPerChunk > 1 {
				table.Counts["honest_grouped"]++
			}
			if disputed || invalid {
				reason := strings.Join(openings, ", ")
				if reason == "" && record.UsageChallenged {
					reason = record.UsageChallengeReason.String()
				}
				outcome := record.UsageChallengeClosure.String()
				if invalid {
					outcome = "invalidated"
				} else if c.in.MoneyLog.Polls[key] != "" {
					outcome = c.in.MoneyLog.Polls[key] + " / " + outcome
				}
				table.Rows = append(table.Rows, moneyRow{Key: key.String(), Request: attempt.Request, Reason: reason, Outcome: outcome})
				table.Failures = append(table.Failures, key.String()+" honest execution was disputed or invalidated")
			}
			continue
		}
		table.Counts[execution.Fault]++
		switch {
		case (state.UsageChallengeInProgress(&record) || record.Status == types.StatusChallenged) && c.in.MoneyLog.Polls[key] == "":
			table.missingLink(key, false, "dispute still open at evidence collection")
		case !invalid:
			table.Judged++
			table.Failures = append(table.Failures, fmt.Sprintf("%s %s was not refunded", key, execution.Fault))
		default:
			table.Judged++
			if disputed {
				c.moneyClosure(key, record, &table)
			} else if c.moneyMLInvalidated(key, record, &table) {
				table.Counts["refunded_by_ml_replay"]++
			}
		}
	}
	if honest == 0 {
		table.Missing = append(table.Missing, "no honest Finish matched an execution")
	}
	for _, journal := range c.in.MLExecutions.Nodes {
		table.Counts["cpu_renders"] += int(journal.Renders)
	}
	witnesses.require(&table)
	return moneyResult(c, guiltyDisputesCheck, rule, table)
}

func evalServedRequestHasFinish(c *invariantContext) ([]AssertionResult, any) {
	const rule = "each host-served HTTP 200 has a signed Finish on an escrow host"
	table := moneyTable{Counts: map[string]int{}}
	if problem := c.moneySources(true, false, true); problem != "" {
		table.Missing = append(table.Missing, problem)
		return moneyResult(c, servedFinishCheck, rule, table)
	}
	if c.in.MoneyLog.ProgressDropped != 0 {
		table.Missing = append(table.Missing, "gateway dropped progress lines")
		return moneyResult(c, servedFinishCheck, rule, table)
	}
	records := c.moneyRecords(&table)
	claimed := map[moneyInferenceKey]bool{}
	for _, request := range c.in.Requests {
		if request.Status != http.StatusOK {
			continue
		}
		if len(c.moneyIndex().requests[request.RequestID]) != 1 || len(c.moneyIndex().gatewayRequests[request.GatewayRequestID]) != 1 {
			table.Failures = append(table.Failures, request.RequestID+" repeated client or gateway identity")
			continue
		}
		outcomes := c.in.MoneyLog.Requests[request.GatewayRequestID]
		winners := c.in.MoneyLog.Winners[request.GatewayRequestID]
		switch {
		case len(outcomes) == 0:
			table.Missing = append(table.Missing, request.RequestID+" request completion unavailable")
			continue
		case len(outcomes) != 1 || len(winners) > 1:
			table.Unmatched = append(table.Unmatched, request.RequestID+" ambiguous request completion or winner")
			continue
		case outcomes[0] == "cache_hit" && len(winners) == 0:
			table.Counts["cache_or_adopted"]++
			continue
		case len(winners) != 1 || outcomes[0] == "cache_hit":
			table.Unmatched = append(table.Unmatched, request.RequestID+" no unique host winner")
			continue
		}
		winner := winners[0]
		if claimed[winner.Key] || winner.Request != request.GatewayRequestID {
			table.Failures = append(table.Failures, request.RequestID+" reused or mismatched winner")
			continue
		}
		claimed[winner.Key] = true
		escrow := c.in.Money.Escrows[winner.Key.Escrow]
		record, found := records[winner.Key]
		if !found && escrow.ReadAt.IsZero() {
			table.missingLink(winner.Key, false, "escrow unavailable")
			continue
		}
		if !found {
			table.Judged++
			table.Failures = append(table.Failures, fmt.Sprintf("%s %s no inference on escrow", request.RequestID, winner.Key))
			continue
		}
		if uint64(record.ExecutorSlot) >= uint64(len(escrow.Group)) || shortMoneyHost(escrow.Group[record.ExecutorSlot].ValidatorAddress) != winner.Host || len(c.moneyIndex().hostSuffixes[winner.Host]) != 1 {
			table.finishLink(winner.Key, true, "winner disagrees with escrow executor")
			continue
		}
		attempts := c.in.MoneyLog.Attempts[winner.Key]
		if len(attempts) != 1 {
			table.missingLink(winner.Key, len(attempts) > 1, "winner has no unique committed attempt")
			continue
		}
		if attempts[0].Request != winner.Request || attempts[0].Host != winner.Host {
			table.finishLink(winner.Key, true, "winner disagrees with committed attempt")
			continue
		}
		finish, ambiguous, problem := c.finishFor(winner.Key, record)
		if ambiguous {
			table.finishLink(winner.Key, true, problem)
			continue
		}
		if problem != "" {
			table.Judged++
			table.Failures = append(table.Failures, fmt.Sprintf("%s %s %s", request.RequestID, winner.Key, problem))
			continue
		}
		if !c.servedFinishReplica(winner.Key, escrow.Group[record.ExecutorSlot].ValidatorAddress, finish, &table) {
			continue
		}
		table.Judged++
		table.Counts["host_served"]++
		if len(c.moneyIndex().finishes[winner.Key]) == 1 {
			table.Counts["single_replica_finish"]++
		}
		if request.ErrorCategory == "client_left" {
			table.Counts["departed_client"]++
		}
	}
	if c.in.MoneyClientLeave && table.Counts["departed_client"] == 0 {
		table.Missing = append(table.Missing, "no host-served client left the stream")
	}
	return moneyResult(c, servedFinishCheck, rule, table)
}

func (c *invariantContext) servedFinishReplica(key moneyInferenceKey, participant string, chosen moneyHostFinish, table *moneyTable) bool {
	headFound := false
	for service, store := range c.in.Money.Stores {
		if !slices.Contains(store.Participants, participant) {
			continue
		}
		head, found := store.Heads[key.Escrow]
		headFound = headFound || found
		if slices.ContainsFunc(c.moneyIndex().finishes[key], func(finish moneyHostFinish) bool { return finish.Service == service }) {
			return true
		}
		if found && head.Nonce < chosen.Diff && slices.ContainsFunc(c.moneyIndex().finishes[key], func(finish moneyHostFinish) bool {
			return c.moneyStoreEligible(key.Escrow, finish.Service) && finish.Diff == chosen.Diff && finish.Root == chosen.Root && proto.Equal(finish.Finish, chosen.Finish) && head.Peers[finish.Service]
		}) {
			table.Counts["lagging_executor_agrees"]++
			return true
		}
	}
	if headFound {
		table.missingLink(key, true, "executor has no Finish and replica agreement could not be established")
	} else {
		table.missingLink(key, false, "executor history unavailable")
	}
	return false
}

func evalMLNodeLeasesReturned(c *invariantContext) ([]AssertionResult, any) {
	const rule = "each mock DAPI allocation has one successful release at drain"
	table := moneyTable{Counts: map[string]int{}}
	if problem := c.moneySources(true, false, false); problem != "" {
		table.Missing = append(table.Missing, problem)
		return moneyResult(c, returnedLeasesCheck, rule, table)
	}
	acquired := map[string]string{}
	released := map[string][]string{}
	perNode := map[string]uint64{}
	for _, event := range c.in.MoneyLog.Leases {
		if event.Node == "" || event.ID == "" {
			table.Missing = append(table.Missing, "lease event without node or lock id")
			continue
		}
		if event.Acquired {
			if _, duplicate := acquired[event.ID]; duplicate {
				table.Failures = append(table.Failures, event.ID+" acquired twice")
			}
			acquired[event.ID] = event.Node
			perNode[event.Node]++
		}
		if event.Released {
			released[event.ID] = append(released[event.ID], event.Node)
		}
	}
	complete := c.in.Money.Allocations != nil
	for node, count := range c.in.Money.Allocations {
		if perNode[node] != count {
			complete = false
		}
		delete(perNode, node)
	}
	if !complete || len(perNode) != 0 {
		table.Missing = append(table.Missing, "acquire log count disagrees with mock DAPI allocations")
	}
	for id, node := range acquired {
		releases := released[id]
		delete(released, id)
		if len(releases) == 0 && !complete {
			continue
		}
		table.Judged++
		if len(releases) != 1 || releases[0] != node {
			table.Failures = append(table.Failures, fmt.Sprintf("%s/%s has releases %v", node, id, releases))
		}
	}
	for id := range released {
		table.Missing = append(table.Missing, id+" release has no acquired event")
	}
	return moneyResult(c, returnedLeasesCheck, rule, table)
}

func evalDisputesClosedInTime(c *invariantContext) ([]AssertionResult, any) {
	const rule = "every observed open dispute has an applied closure by the evidence cut"
	table := moneyTable{}
	if problem := c.moneySources(true, false, true); problem != "" {
		table.Missing = append(table.Missing, problem)
		return moneyResult(c, closedDisputesCheck, rule, table)
	}
	records := c.moneyRecords(&table)
	for key := range c.in.MoneyLog.Openings {
		if _, ok := records[key]; !ok {
			table.missingLink(key, false, "applied opening has no final escrow state")
		}
	}
	for key, record := range records {
		if !record.UsageChallenged && len(c.in.MoneyLog.Openings[key]) == 0 && !c.moneyHasOpening(key, &table) {
			continue
		}
		if c.moneyClosure(key, record, &table) {
			table.Judged++
		}
	}
	return moneyResult(c, closedDisputesCheck, rule, table)
}

func evalDisputeRefundsOnce(c *invariantContext) ([]AssertionResult, any) {
	const rule = "one refund per invalidated Finish, with every escrow balance, fees and host payout reconciled"
	table := moneyTable{Counts: map[string]int{}}
	if problem := c.moneySources(true, false, true); problem != "" {
		table.Missing = append(table.Missing, problem)
		return moneyResult(c, refundsOnceCheck, rule, table)
	}
	records := c.moneyRecords(&table)
	matchedFinishes := 0
	for key, record := range records {
		escrow := c.in.Money.Escrows[key.Escrow]
		reserved, haveStart := c.moneyReservation(key, record, &table)
		if !haveStart {
			continue
		}
		if !moneyFinishExpected(record) && len(c.moneyIndex().finishes[key]) == 0 {
			table.Counts["uncharged_without_finish"]++
			continue
		}
		finish, contradiction, problem := c.finishFor(key, record)
		if problem != "" {
			table.finishLink(key, contradiction, problem)
			continue
		}
		charge, err := state.ReservedCost(finish.Finish.InputTokens, finish.Finish.OutputTokens, escrow.Config.TokenPrice)
		if err != nil || min(charge, reserved) != record.ActualCost {
			table.Failures = append(table.Failures, key.String()+" Finish cost does not match the reserved charge")
		}
		matchedFinishes++
		disputed := record.UsageChallenged || len(c.in.MoneyLog.Openings[key]) != 0 || c.moneyHasOpening(key, &table)
		if disputed {
			if record.Status != types.StatusInvalidated && record.Status != types.StatusTimedOut && !state.UsageChallengeInProgress(&record) && record.Status != types.StatusChallenged {
				table.Failures = append(table.Failures, key.String()+" dispute kept its Finish charge")
				continue
			}
			if !c.moneyClosure(key, record, &table) {
				continue
			}
		} else if record.Status == types.StatusInvalidated {
			if !c.moneyMLInvalidated(key, record, &table) {
				continue
			}
		}
		if record.Status == types.StatusTimedOut && !c.moneyErrorMiss(key, record, &table) {
			continue
		}
		if record.Status == types.StatusInvalidated || record.Status == types.StatusTimedOut {
			outcome := "invalidated Finish"
			if record.Status == types.StatusTimedOut {
				outcome = "error-miss refunded Finish"
			}
			table.Rows = append(table.Rows, moneyRow{Key: key.String(), Outcome: outcome, Amount: measuredMoney(record.ActualCost), Refund: measuredMoney(record.ActualCost)})
		}
	}
	deposits := map[string]uint64{}
	for _, escrow := range c.in.Escrows {
		deposits[strconv.FormatUint(escrow.ID, 10)] = escrow.Amount
	}
	for key := range c.in.MoneyLog.Openings {
		if _, ok := records[key]; !ok {
			table.missingLink(key, false, "applied opening has no final escrow state")
		}
	}
	for id, escrow := range c.in.Money.Escrows {
		deposit, ok := deposits[id]
		if !ok || c.in.ChainError != "" {
			table.Missing = append(table.Missing, id+" deposit unavailable")
			continue
		}
		checkMoneyBalance(id, escrow, deposit, &table)
		table.Judged++
	}
	if matchedFinishes == 0 {
		table.Missing = append(table.Missing, "no Finish charge to reconcile")
	}
	return moneyResult(c, refundsOnceCheck, rule, table)
}

func checkMoneyBalance(id string, escrow moneyEscrow, deposit uint64, table *moneyTable) {
	cost := map[uint32]uint64{}
	invalid := map[uint32]uint32{}
	var reserved uint64
	if err := types.ValidateGroup(escrow.Group); err != nil {
		table.Failures = append(table.Failures, id+" invalid escrow group")
		return
	}
	for _, entry := range escrow.Inferences {
		record := entry.Record
		if uint64(record.ExecutorSlot) >= uint64(len(escrow.Group)) {
			table.Failures = append(table.Failures, id+" inference slot outside group")
			return
		}
		switch record.Status {
		case types.StatusPending, types.StatusStarted:
			sum, carry := bits.Add64(reserved, record.ReservedCost, 0)
			if carry != 0 {
				table.Failures = append(table.Failures, id+" reservations overflow")
				return
			}
			reserved = sum
		case types.StatusFinished, types.StatusChallenged, types.StatusValidated:
			sum, carry := bits.Add64(cost[record.ExecutorSlot], record.ActualCost, 0)
			if carry != 0 {
				table.Failures = append(table.Failures, id+" slot payouts overflow")
				return
			}
			cost[record.ExecutorSlot] = sum
		case types.StatusInvalidated:
			if invalid[record.ExecutorSlot] == ^uint32(0) {
				table.Failures = append(table.Failures, id+" invalid count overflow")
				return
			}
			invalid[record.ExecutorSlot]++
		}
	}
	var paid uint64
	seen := map[uint32]bool{}
	for _, host := range escrow.HostStats {
		if seen[host.Slot] || uint64(host.Slot) >= uint64(len(escrow.Group)) {
			table.Failures = append(table.Failures, id+" repeated or invalid host statistic slot")
			return
		}
		seen[host.Slot] = true
		sum, carry := bits.Add64(paid, host.Cost, 0)
		if carry != 0 {
			table.Failures = append(table.Failures, id+" payouts overflow")
			return
		}
		paid = sum
		if host.Cost != cost[host.Slot] || host.Invalid != invalid[host.Slot] {
			table.Failures = append(table.Failures, fmt.Sprintf("%s slot %d payout=%d want=%d invalid=%d want=%d", id, host.Slot, host.Cost, cost[host.Slot], host.Invalid, invalid[host.Slot]))
		}
		delete(cost, host.Slot)
		delete(invalid, host.Slot)
	}
	table.Rows = append(table.Rows, moneyRow{Key: id, Outcome: "escrow totals", Amount: measuredMoney(deposit), Paid: measuredMoney(paid), Fees: measuredMoney(escrow.Fees), Balance: measuredMoney(escrow.Balance)})
	if len(cost) != 0 || len(invalid) != 0 || len(seen) != len(escrow.Group) {
		table.Missing = append(table.Missing, id+" slot payouts or invalidation counters unavailable")
	}
	feeNonces := escrow.Nonce
	if escrow.FinalizeNonce != 0 {
		feeNonces = escrow.FinalizeNonce - 1
	}
	high, fees := bits.Mul64(feeNonces, escrow.Config.FeePerNonce)
	fees, carry := bits.Add64(fees, escrow.Config.CreateDevshardFee, 0)
	if high != 0 || carry != 0 || fees != escrow.Fees {
		table.Failures = append(table.Failures, fmt.Sprintf("%s fees=%d want=%d", id, escrow.Fees, fees))
	}
	total := deposit
	for _, amount := range []uint64{paid, reserved, escrow.Fees, escrow.Balance} {
		if amount > total {
			table.Failures = append(table.Failures, id+" escrow debits exceed deposit")
			return
		}
		total -= amount
	}
	if total != 0 {
		table.Failures = append(table.Failures, fmt.Sprintf("%s escrow has %d unaccounted", id, total))
	}
}
