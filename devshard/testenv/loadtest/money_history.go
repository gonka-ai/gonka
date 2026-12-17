package loadtest

import (
	"bytes"
	"fmt"
	"slices"

	"devshard/state"
	"devshard/types"
	"devshard/user"

	"google.golang.org/protobuf/proto"
)

func moneyTransactionInference(transaction *types.DevshardTx) uint64 {
	switch {
	case transaction.GetStartInference() != nil:
		return transaction.GetStartInference().InferenceId
	case transaction.GetUsageChallenge() != nil:
		return transaction.GetUsageChallenge().InferenceId
	case transaction.GetUsageChallengeVote() != nil:
		return transaction.GetUsageChallengeVote().InferenceId
	case transaction.GetValidation() != nil:
		return transaction.GetValidation().InferenceId
	case transaction.GetValidationVote() != nil:
		return transaction.GetValidationVote().InferenceId
	case transaction.GetErrorMiss() != nil:
		return transaction.GetErrorMiss().InferenceId
	}
	return 0
}

type moneyLocation struct {
	Diff  uint64
	Index int
}

// appliedMoneyTransactions collapses identical eligible replicas at each applied location.
func (c *invariantContext) appliedMoneyTransactions(key moneyInferenceKey, table *moneyTable) []moneyHostTransaction {
	byLocation := map[moneyLocation]moneyHostTransaction{}
	copied := map[moneyLocation]map[string]bool{}
	for _, row := range c.moneyIndex().transactions[key] {
		if !c.moneyStoreEligible(key.Escrow, row.Service) {
			continue
		}
		location := moneyLocation{row.Diff, row.Index}
		if copied[location] == nil {
			copied[location] = map[string]bool{}
		}
		prior, found := byLocation[location]
		if copied[location][row.Service] || found && (prior.Root != row.Root || !proto.Equal(prior.Tx, row.Tx)) {
			table.Failures = append(table.Failures, key.String()+" conflicting or repeated applied transaction")
			return nil
		}
		copied[location][row.Service] = true
		byLocation[location] = row
	}
	rows := make([]moneyHostTransaction, 0, len(byLocation))
	for _, row := range byLocation {
		rows = append(rows, row)
	}
	slices.SortFunc(rows, func(left, right moneyHostTransaction) int {
		if left.Diff < right.Diff {
			return -1
		}
		if left.Diff > right.Diff {
			return 1
		}
		return left.Index - right.Index
	})
	return rows
}

func (c *invariantContext) moneyOpening(key moneyInferenceKey, table *moneyTable) (moneyLocation, bool) {
	var opening moneyLocation
	found := false
	for _, row := range c.appliedMoneyTransactions(key, table) {
		if row.Tx.GetUsageChallenge() == nil {
			continue
		}
		if found {
			table.Failures = append(table.Failures, key.String()+" repeated applied dispute opening")
			return moneyLocation{}, false
		}
		opening = moneyLocation{row.Diff, row.Index}
		found = true
	}
	return opening, found
}

func (c *invariantContext) moneyHasOpening(key moneyInferenceKey, table *moneyTable) bool {
	_, found := c.moneyOpening(key, table)
	return found
}

func moneyAfter(later, earlier moneyLocation) bool {
	return later.Diff > earlier.Diff || later.Diff == earlier.Diff && later.Index > earlier.Index
}

func (c *invariantContext) moneyErrorMiss(key moneyInferenceKey, record types.InferenceRecord, table *moneyTable) bool {
	escrow := c.in.Money.Escrows[key.Escrow]
	found := false
	for _, row := range c.appliedMoneyTransactions(key, table) {
		message := row.Tx.GetErrorMiss()
		if message == nil {
			continue
		}
		if found {
			table.Failures = append(table.Failures, key.String()+" repeated ErrorMiss")
			return false
		}
		found = true
		voters := map[string]bool{}
		accepted := map[string]bool{}
		for _, vote := range message.Votes {
			if vote == nil || uint64(vote.VoterSlot) >= uint64(len(escrow.Group)) {
				table.Failures = append(table.Failures, key.String()+" malformed ErrorMiss vote")
				return false
			}
			address := escrow.Group[vote.VoterSlot].ValidatorAddress
			content := &types.ErrorMissVoteContent{EscrowId: key.Escrow, InferenceId: key.Nonce, Accept: vote.Accept, ResponseHash: record.ResponseHash}
			preimage, err := types.CanonicalSignedBytes(content)
			if err != nil || voters[address] || !moneySigner(escrow, vote.VoterSlot, preimage, vote.Signature) {
				table.Failures = append(table.Failures, key.String()+" invalid ErrorMiss vote")
				return false
			}
			voters[address] = true
			if vote.Accept {
				accepted[address] = true
			}
		}
		if moneyVoteWeight(escrow, accepted) <= escrow.Config.VoteThreshold {
			table.Failures = append(table.Failures, key.String()+" ErrorMiss did not exceed vote threshold")
			return false
		}
	}
	if !found {
		table.missingLink(key, false, "timed-out Finish has no applied ErrorMiss")
	}
	return found
}

func moneyVoteWeight(escrow moneyEscrow, voters map[string]bool) uint32 {
	var weight uint32
	for _, slot := range escrow.Group {
		if voters[slot.ValidatorAddress] {
			weight++
		}
	}
	return weight
}

// moneyMLInvalidated verifies weighted invalid votes from distinct non-executor addresses in applied history.
func (c *invariantContext) moneyMLInvalidated(key moneyInferenceKey, record types.InferenceRecord, table *moneyTable) bool {
	escrow := c.in.Money.Escrows[key.Escrow]
	if uint64(record.ExecutorSlot) >= uint64(len(escrow.Group)) {
		table.missingLink(key, false, "executor slot unavailable")
		return false
	}
	executor := escrow.Group[record.ExecutorSlot].ValidatorAddress
	voters := map[string]bool{}
	invalid := map[string]bool{}
	valid := map[string]bool{}
	challenged := false
	for _, row := range c.appliedMoneyTransactions(key, table) {
		var slot uint32
		var voteValid bool
		var signature []byte
		var message proto.Message
		if vote := row.Tx.GetValidation(); vote != nil {
			if vote.EscrowId != key.Escrow {
				table.Failures = append(table.Failures, key.String()+" ML vote escrow mismatch")
				return false
			}
			slot, voteValid, signature = vote.ValidatorSlot, vote.Valid, vote.ProposerSig
			unsigned := proto.Clone(vote).(*types.MsgValidation)
			unsigned.ProposerSig = nil
			message = unsigned
		} else if vote := row.Tx.GetValidationVote(); vote != nil {
			if vote.EscrowId != key.Escrow || !challenged {
				table.Failures = append(table.Failures, key.String()+" ML challenge vote without challenge")
				return false
			}
			slot, voteValid, signature = vote.VoterSlot, vote.VoteValid, vote.ProposerSig
			unsigned := proto.Clone(vote).(*types.MsgValidationVote)
			unsigned.ProposerSig = nil
			message = unsigned
		} else {
			continue
		}
		if uint64(slot) >= uint64(len(escrow.Group)) {
			table.Failures = append(table.Failures, key.String()+" invalid ML vote slot")
			return false
		}
		address := escrow.Group[slot].ValidatorAddress
		preimage, err := types.CanonicalSignedBytes(message)
		if address == executor || err != nil || !moneySigner(escrow, slot, preimage, signature) {
			table.Failures = append(table.Failures, key.String()+" invalid ML vote signature or signer")
			return false
		}
		if voters[address] {
			continue
		}
		voters[address] = true
		if voteValid {
			valid[address] = true
		} else if !challenged {
			challenged = true
			invalid[address] = true
			continue
		} else {
			invalid[address] = true
		}
		if challenged && moneyVoteWeight(escrow, invalid) > escrow.Config.VoteThreshold {
			return true
		}
		if challenged && moneyVoteWeight(escrow, valid) > escrow.Config.VoteThreshold {
			break
		}
	}
	table.missingLink(key, false, "ML invalidation has no applied threshold of invalid votes")
	return false
}

func (c *invariantContext) moneyClosingBatches(key moneyInferenceKey, table *moneyTable) []moneyHostBatch {
	byLocation := map[moneyLocation]moneyHostBatch{}
	copied := map[moneyLocation]map[string]bool{}
	for _, batch := range c.moneyIndex().batches[key] {
		if !c.moneyStoreEligible(key.Escrow, batch.Service) {
			continue
		}
		location := moneyLocation{batch.Diff, batch.Index}
		if copied[location] == nil {
			copied[location] = map[string]bool{}
		}
		prior, found := byLocation[location]
		if copied[location][batch.Service] || found && (prior.Root != batch.Root || prior.History != batch.History || !slices.Equal(prior.ViolatingSlots, batch.ViolatingSlots) || !proto.Equal(prior.Batch, batch.Batch)) {
			table.Failures = append(table.Failures, key.String()+" conflicting closing batches on host replicas")
			return nil
		}
		copied[location][batch.Service] = true
		byLocation[location] = batch
	}
	var batches []moneyHostBatch
	for _, batch := range byLocation {
		if !batch.History {
			batches = append(batches, batch)
		}
	}
	return batches
}

func (c *invariantContext) moneyCPUVote(key moneyInferenceKey, record types.InferenceRecord, vote *types.UsageChallengeVote, table *moneyTable) (string, bool) {
	escrow := c.in.Money.Escrows[key.Escrow]
	if vote == nil || uint64(vote.VoterSlot) >= uint64(len(escrow.Group)) || uint64(record.ExecutorSlot) >= uint64(len(escrow.Group)) {
		table.Failures = append(table.Failures, key.String()+" malformed CPU vote")
		return "", false
	}
	address := escrow.Group[vote.VoterSlot].ValidatorAddress
	preimage, err := types.UsageChallengeVotePreimage(key.Escrow, key.Nonce, record.ResponseHash, vote)
	if address == escrow.Group[record.ExecutorSlot].ValidatorAddress || vote.Method != types.UsageChallengeMethod_USAGE_CHALLENGE_METHOD_CPU || err != nil || !moneySigner(escrow, vote.VoterSlot, preimage, vote.Signature) {
		table.Failures = append(table.Failures, key.String()+" invalid CPU vote identity, method or signature")
		return "", false
	}
	if vote.Outcome == types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION && vote.Fault == types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_UNSPECIFIED {
		table.Failures = append(table.Failures, key.String()+" CPU violation without fault")
		return "", false
	}
	if !state.UsageChallengeAnswerCloses(vote.Outcome) && !state.UsageChallengeAnswerOpensGroup(vote.Outcome) && !state.UsageChallengeAnswerInconclusive(vote.Outcome) {
		table.Failures = append(table.Failures, key.String()+" malformed CPU vote outcome")
		return "", false
	}
	return address, true
}

func (c *invariantContext) moneyCPUClosed(key moneyInferenceKey, record types.InferenceRecord, opening moneyLocation, batches []moneyHostBatch, table *moneyTable) bool {
	if len(batches) > 1 {
		table.Failures = append(table.Failures, fmt.Sprintf("%s has %d applied CPU closing batches", key, len(batches)))
		return false
	}
	if len(batches) == 0 {
		if record.Status != types.StatusInvalidated {
			for _, row := range c.appliedMoneyTransactions(key, table) {
				if vote := row.Tx.GetUsageChallengeVote(); vote != nil && vote.Vote != nil && state.UsageChallengeAnswerCloses(vote.Vote.Outcome) && moneyAfter(moneyLocation{row.Diff, row.Index}, opening) {
					_, valid := c.moneyCPUVote(key, record, vote.Vote, table)
					return valid
				}
			}
		}
		table.missingLink(key, false, "CPU invalidation has no closing batch in host diffs")
		return false
	}
	batch := batches[0]
	if batch.Batch == nil {
		table.missingLink(key, false, "CPU closing batch has no signed vote evidence")
		return false
	}
	if batch.Batch.InferenceId != key.Nonce || batch.Batch.ClosedByMl || !moneyAfter(moneyLocation{batch.Diff, batch.Index}, opening) {
		table.Failures = append(table.Failures, key.String()+" CPU closing batch disagrees with applied opening")
		return false
	}
	escrow := c.in.Money.Escrows[key.Escrow]
	voters := map[string]bool{}
	violations := map[string]bool{}
	var violatingSlots []uint32
	for _, vote := range batch.Batch.Votes {
		address, valid := c.moneyCPUVote(key, record, vote, table)
		if !valid {
			return false
		}
		if voters[address] {
			table.Failures = append(table.Failures, key.String()+" repeated CPU voter address")
			return false
		}
		voters[address] = true
		if vote.Outcome == types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION {
			violations[address] = true
			violatingSlots = append(violatingSlots, vote.VoterSlot)
		}
	}
	if !slices.Equal(violatingSlots, batch.ViolatingSlots) || len(voters) == 0 || (moneyVoteWeight(escrow, violations) > escrow.Config.VoteThreshold) != (record.Status == types.StatusInvalidated) {
		table.Failures = append(table.Failures, key.String()+" CPU invalidation did not exceed the vote threshold or result disagrees with votes")
		return false
	}
	return true
}

func (c *invariantContext) moneyClosure(key moneyInferenceKey, record types.InferenceRecord, table *moneyTable) bool {
	opening, hasOpening := c.moneyOpening(key, table)
	if !hasOpening {
		table.missingLink(key, false, "gateway dispute has no applied opening in host diffs")
		return false
	}
	poll := c.in.MoneyLog.Polls[key]
	if state.UsageChallengeInProgress(&record) {
		if poll != "" {
			table.Failures = append(table.Failures, key.String()+" open dispute after terminal poll "+poll)
		} else {
			table.missingLink(key, false, "open dispute has no applied closure or comparable floor")
		}
		return false
	}
	if record.Status == types.StatusChallenged {
		table.missingLink(key, false, "ML challenge still unresolved at evidence collection")
		return false
	}
	batches := c.moneyClosingBatches(key, table)
	if poll == string(user.UsageChallengeDetailMLClosed) && len(batches) != 0 {
		table.Failures = append(table.Failures, fmt.Sprintf("%s has %d applied CPU closing batches with ML closure", key, len(batches)))
		return false
	}
	cpu := record.UsageChallengeClosure == types.UsageChallengeClosure_USAGE_CHALLENGE_CLOSURE_CPU || poll == string(user.UsageChallengeDetailCPUClosed) || len(batches) != 0
	if cpu {
		return c.moneyCPUClosed(key, record, opening, batches, table)
	}
	if record.Status == types.StatusInvalidated {
		return c.moneyMLInvalidated(key, record, table)
	}
	if record.Status == types.StatusTimedOut {
		return c.moneyErrorMiss(key, record, table)
	}
	if moneySealed(record) && poll != string(user.UsageChallengeDetailMLClosed) {
		table.Failures = append(table.Failures, key.String()+" sealed before its dispute finished")
		return false
	}
	// A retained charge can be closed by a signed ML vote in the opening diff or a subsequent diff.
	escrow := c.in.Money.Escrows[key.Escrow]
	for _, row := range c.appliedMoneyTransactions(key, table) {
		vote := row.Tx.GetValidation()
		if vote == nil || !moneyAfter(moneyLocation{row.Diff, row.Index}, opening) || uint64(vote.ValidatorSlot) >= uint64(len(escrow.Group)) || uint64(record.ExecutorSlot) >= uint64(len(escrow.Group)) {
			continue
		}
		unsigned := proto.Clone(vote).(*types.MsgValidation)
		unsigned.ProposerSig = nil
		preimage, err := types.CanonicalSignedBytes(unsigned)
		if vote.EscrowId == key.Escrow && err == nil && vote.Valid && escrow.Group[vote.ValidatorSlot].ValidatorAddress != escrow.Group[record.ExecutorSlot].ValidatorAddress && moneySigner(escrow, vote.ValidatorSlot, preimage, vote.ProposerSig) {
			return true
		}
	}
	table.missingLink(key, false, "no applied closure")
	return false
}

func (c *invariantContext) moneyReservation(key moneyInferenceKey, record types.InferenceRecord, table *moneyTable) (uint64, bool) {
	escrow := c.in.Money.Escrows[key.Escrow]
	var start *types.MsgStartInference
	for _, row := range c.appliedMoneyTransactions(key, table) {
		if message := row.Tx.GetStartInference(); message != nil {
			if start != nil {
				table.Failures = append(table.Failures, key.String()+" repeated StartInference")
				return 0, false
			}
			start = message
		}
	}
	if start == nil {
		table.missingLink(key, false, "applied StartInference unavailable")
		return 0, false
	}
	reserved, err := state.ReservedCost(start.InputLength, start.MaxTokens, escrow.Config.TokenPrice)
	if err != nil || reserved != record.ReservedCost || record.Model != start.Model || !bytes.Equal(start.PromptHash, record.PromptHash) || record.InputLength != start.InputLength || record.MaxTokens != start.MaxTokens {
		table.Failures = append(table.Failures, key.String()+" reservation disagrees with applied StartInference")
		return 0, false
	}
	return reserved, true
}

// moneyHistoryLocationConflicts rejects different inference identities occupying one stored transaction position.
func (c *invariantContext) moneyHistoryLocationConflicts(table *moneyTable) {
	type location struct {
		Escrow   string
		Position moneyLocation
	}
	type identity struct {
		Inference uint64
		Kind      string
	}
	positions := map[location]identity{}
	record := func(escrow string, position moneyLocation, service string, inference uint64, kind string) {
		if !c.moneyStoreEligible(escrow, service) {
			return
		}
		key := location{escrow, position}
		value := identity{inference, kind}
		if prior, exists := positions[key]; exists && prior != value {
			table.Failures = append(table.Failures, fmt.Sprintf("escrow %s diff %d index %d contains conflicting transaction identities", escrow, position.Diff, position.Index))
		}
		positions[key] = value
	}
	for _, finish := range c.in.Money.Finishes {
		if finish.Finish != nil {
			record(finish.Escrow, moneyLocation{finish.Diff, finish.Index}, finish.Service, finish.Finish.InferenceId, "Finish")
		}
	}
	for _, batch := range c.in.Money.Batches {
		record(batch.Escrow, moneyLocation{batch.Diff, batch.Index}, batch.Service, batch.Nonce, "CPU batch")
	}
	for _, row := range c.in.Money.Transactions {
		if row.Tx != nil {
			record(row.Escrow, moneyLocation{row.Diff, row.Index}, row.Service, moneyTransactionInference(row.Tx), fmt.Sprintf("%T", row.Tx.Tx))
		}
	}
}
