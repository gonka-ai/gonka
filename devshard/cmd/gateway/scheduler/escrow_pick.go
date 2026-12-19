package scheduler

import (
	"cmp"
	"errors"
	"fmt"
	"math"

	"devshard/cmd/gateway/affinity"
	"devshard/cmd/gateway/chain"
	"devshard/cmd/gateway/internal/safemath"
	"devshard/types"
)

const (
	fallbackNonceCeiling     uint64 = 19_800
	nonceInFlightMargin      uint64 = 200
	nonceCeilingPerMaxMargin uint64 = 2
	unboundedAttemptsToFund         = 2
	noBurnCap                int64  = math.MaxInt64
	noBurns                         = 0
	unusableBurns                   = math.MaxInt
	forcedSendOff            int64  = 0
)

// avoidReason is why one round of a pick steps over an escrow; only one that could not pay opens the reserves.
type avoidReason int

const (
	avoidedNone avoidReason = iota
	avoidedOutOfFunds
	avoidedHostsBusy
	avoidedQueueFull
	avoidedRetired
	avoidedAdvanceFailed
)

type avoidedEscrows map[string]avoidReason

func (reason avoidReason) opensReserves() bool {
	return reason == avoidedOutOfFunds
}

func (reason avoidReason) secondAnswerStands(retryErr error) bool {
	switch reason {
	case avoidedRetired:
		return true
	case avoidedAdvanceFailed:
		return !errors.Is(retryErr, ErrNoEscrowCapacity)
	}
	return false
}

func (s *Scheduler) pickEscrow(profile RequestProfile, snapshot chain.PhaseSnapshot, queued *waiter, avoided avoidedEscrows) (Escrow, error) {
	candidates := s.escrows.Candidates(profile.Model)
	retirement, request := s.retirementReserve(profile.Model, snapshot), requestReserve(profile)

	if profile.Escrow != "" {
		for _, candidate := range candidates {
			if candidate.ID != profile.Escrow {
				continue
			}
			// A pinned escrow is capped too: the ceiling reserves room for the finalize and settlement. See routing.md, "Picking an escrow".
			ceiling := nonceCeilingReason(candidate, snapshot.MaxNonce)
			if ceiling == ExhaustionNonceCap {
				s.reportExhausted(candidate.ID, ceiling)
				if !escalationFits(profile, candidate, snapshot.MaxNonce) {
					return Escrow{}, noCapacity(ceiling)
				}
				ceiling = ExhaustionNone
			}
			if belowBalanceFloor(candidate, request) {
				return Escrow{}, pinnedEscrowShort()
			}
			if ceiling != ExhaustionNone {
				return Escrow{}, noCapacity(ceiling)
			}
			pinned, err := s.checkPinnedBurnCap(profile, snapshot, candidate, queued)
			if err != nil {
				return Escrow{}, err
			}
			settleTarget(queued, profile, s.pinnedTargetFound(candidate, profile, snapshot, queued))
			return pinned, nil
		}
		if retired, ok := s.retiredForEscalation(profile, snapshot.MaxNonce); ok {
			if belowBalanceFloor(retired, request) {
				return Escrow{}, pinnedEscrowShort()
			}
			return s.checkPinnedBurnCap(profile, snapshot, retired, queued)
		}
		return Escrow{}, fmt.Errorf("escrow %q for model %q: %w", profile.Escrow, profile.Model, ErrEscrowGone)
	}
	// Read here as well as at dispatch: an escrow whose whole group it refuses can never serve.
	ranking := escrowRanking{
		profile: profile, snapshot: snapshot, queued: queued, avoided: avoided,
		retirement: retirement, request: request, attempts: s.attemptsToFund(profile.Model), limits: s.burnLimits(profile.Model), maxBurns: s.affinityMaxBurns(),
		reachable: reachableByTrust(s.participants(profile.Model)),
		fleet:     s.fleetGates(profile.Model, snapshot),
		ahead:     s.queuedAhead(candidates),
		targeted:  s.targetLoads(candidates, profile),
	}
	regular := s.rankCandidates(candidates, ranking, false)
	picked, admitted, declined := regular.picked, regular.admitted, regular.declined
	moneyDeclined, pastBurnCap := regular.moneyDeclined, regular.pastBurnCap
	found := regular.target
	if picked < 0 && regular.passedOverForHosts == 0 {
		reserve := s.rankCandidates(candidates, ranking, true)
		picked, admitted = reserve.picked, admitted+reserve.admitted
		found = max(found, reserve.target)
		moneyDeclined = moneyDeclined || reserve.moneyDeclined
		pastBurnCap = pastBurnCap || reserve.pastBurnCap
		if reserve.declined != ExhaustionNone {
			declined = reserve.declined
		}
	}

	if admitted == 0 && len(candidates) > 0 {
		return Escrow{}, ErrTrustUnreachable
	}
	if picked < 0 {
		if moneyDeclined {
			s.reportMoneyShort(profile.Model, request)
		}
		if pastBurnCap {
			return Escrow{}, refuseCappedAtPick(fmt.Sprintf("model %q", profile.Model), ranking.limits.perRequest)
		}
		return Escrow{}, noCapacity(declined)
	}
	settleTarget(queued, profile, found)
	return candidates[picked], nil
}

func (s *Scheduler) pinnedTargetFound(candidate Escrow, profile RequestProfile, snapshot chain.PhaseSnapshot, queued *waiter) targetFound {
	if profile.Target == NoTarget || profile.Escalation {
		return targetAbsent
	}
	gates := s.escrowGates(candidate, s.fleetGates(profile.Model, snapshot))
	pinned := []Escrow{candidate}
	ranking := escrowRanking{
		profile: profile, queued: queued, ahead: s.queuedAhead(pinned), targeted: s.targetLoads(pinned, profile),
		maxBurns: s.affinityMaxBurns(), limits: s.burnLimits(profile.Model),
	}
	_, found := stepsToTarget(candidate, gates, ranking, 0)
	return found
}

func settleTarget(queued *waiter, profile RequestProfile, found targetFound) {
	if queued == nil || profile.Target == NoTarget || profile.Escalation {
		return
	}
	switch found {
	case targetReached:
		queued.homeTo(profile.Target)
	case targetBlocked:
		queued.unhome(affinity.ExceptionGateBlocked)
	case targetOverBurnCap:
		queued.unhome(affinity.ExceptionMaxBurns)
	default:
		queued.unhome(affinity.ExceptionNotInGroup)
	}
}

// escrowRanking is what one pick reads for every candidate it ranks.
type escrowRanking struct {
	profile    RequestProfile
	snapshot   chain.PhaseSnapshot
	queued     *waiter
	avoided    avoidedEscrows
	retirement uint64
	request    uint64
	attempts   int
	maxBurns   int64
	limits     burnLimits
	reachable  func(Escrow) bool
	fleet      availability
	ahead      []uint64
	targeted   []targetLoad
}

type rankedPick struct {
	picked             int
	admitted           int
	declined           ExhaustionReason
	passedOverForHosts int
	moneyDeclined      bool
	target             targetFound
	pastBurnCap        bool
}

type pickRank struct {
	burns int
	load  float64
}

func (rank pickRank) compare(other pickRank) int {
	return cmp.Or(cmp.Compare(rank.burns, other.burns), cmp.Compare(rank.load, other.load))
}

type scoreTier struct {
	best pickRank
	tied []int
}

func newScoreTier() scoreTier {
	return scoreTier{best: pickRank{burns: math.MaxInt, load: math.Inf(1)}}
}

func (tier *scoreTier) offer(index int, rank pickRank) {
	switch order := rank.compare(tier.best); {
	case order < 0:
		tier.best, tier.tied = rank, append(tier.tied[:0], index)
	case order == 0:
		tier.tied = append(tier.tied, index)
	}
}

// rankCandidates scores one tier, regulars or reserves, and counts the ones it passed over for their hosts. See routing.md, "A reserve escrow".
func (s *Scheduler) rankCandidates(candidates []Escrow, ranking escrowRanking, reserveTier bool) rankedPick {
	residue, funded, thin, unopened := newScoreTier(), newScoreTier(), newScoreTier(), newScoreTier()
	reaching, reachingThin, reachingUnopened, reachingUnopenedThin := newReachTier(), newReachTier(), newReachTier(), newReachTier()
	result := rankedPick{picked: -1}
	var closedFound targetFound
	// A closed escrow's result is merged into the pick's only when the pick falls to the closed tiers. See routing.md, "Picking an escrow".
	recordFound := func(found targetFound, floorOpen bool) {
		if floorOpen {
			result.target = max(result.target, found)
		} else {
			closedFound = max(closedFound, found)
		}
	}
	for index, candidate := range candidates {
		if candidate.IsReserve != reserveTier {
			continue
		}
		if !ranking.reachable(candidate) {
			result.passedOverForHosts++
			continue
		}
		result.admitted++
		if reason, avoided := ranking.avoided[candidate.ID]; avoided {
			if reason.opensReserves() {
				result.moneyDeclined = true
			} else {
				result.passedOverForHosts++
			}
			continue
		}
		if reason := exhaustionReason(candidate, ranking.snapshot.MaxNonce); reason != ExhaustionNone {
			result.declined = reason
			// Routing only declines; the rotation lifecycle is what replaces an exhausted escrow.
			s.reportExhausted(candidate.ID, reason)
			continue
		}
		if belowBalanceFloor(candidate, ranking.request) {
			result.declined = ExhaustionBalanceFloor
			result.moneyDeclined = true
			continue
		}
		weight := s.capacity.EscrowWeight(candidate.ID, ranking.profile.Model)
		if unusableWeight(weight) {
			result.passedOverForHosts++
			continue
		}
		floorOpen := chatFloorOpen(candidate)
		gates := s.escrowGates(candidate, ranking.fleet)
		forecast := expectedBurns(candidate, gates, ranking.queued, ranking.ahead[index], ranking.limits.consecutive)
		if ranking.limits.refuses(ranking.profile.Burns, forecast) {
			result.passedOverForHosts++
			result.pastBurnCap = true
			if ranking.targeted != nil {
				_, found := stepsToTarget(candidate, gates, ranking, index)
				recordFound(min(found, targetOverBurnCap), floorOpen)
			}
			continue
		}
		rank := pickRank{burns: forecast.burns, load: (float64(candidate.ActiveUsers) + float64(ranking.ahead[index])) / weight}
		if !forecast.usable {
			rank.burns = unusableBurns
		}
		if ranking.targeted != nil {
			steps, found := stepsToTarget(candidate, gates, ranking, index)
			recordFound(found, floorOpen)
			switch {
			case found != targetReached:
			case !floorOpen && !reserveTier && !affordsAttempts(candidate, ranking.request, ranking.attempts):
				reachingUnopenedThin.offer(index, steps, rank)
			case !floorOpen:
				reachingUnopened.offer(index, steps, rank)
			case !reserveTier && !affordsAttempts(candidate, ranking.request, ranking.attempts):
				reachingThin.offer(index, steps, rank)
			default:
				reaching.offer(index, steps, rank)
			}
		}
		switch {
		case !floorOpen:
			unopened.offer(index, rank)
		case !reserveTier && !affordsAttempts(candidate, ranking.request, ranking.attempts):
			thin.offer(index, rank)
		case !reserveTier && !affordsAttempts(candidate, ranking.retirement, ranking.attempts):
			residue.offer(index, rank)
		default:
			funded.offer(index, rank)
		}
	}

	tied := residue.tied
	if len(tied) == 0 {
		tied = funded.tied
	}
	if len(tied) == 0 {
		tied = thin.tied
	}
	if len(reaching.tied) > 0 {
		tied = reaching.tied
	} else if len(reachingThin.tied) > 0 {
		tied = reachingThin.tied
	}
	if len(tied) == 0 {
		if tied = reachingUnopened.tied; len(tied) == 0 {
			tied = reachingUnopenedThin.tied
		}
		if len(tied) > 0 {
			result.target = targetReached
		}
	}
	if len(tied) == 0 {
		tied = unopened.tied
		if len(tied) > 0 {
			result.target = max(result.target, closedFound)
		}
	}
	switch len(tied) {
	case 0:
	case 1:
		result.picked = tied[0]
	default:
		result.picked = tied[int(uint64(s.tieBreak.Add(1)-1)%uint64(len(tied)))]
	}
	return result
}

// AttemptsToFund is how many attempts of one request an escrow is priced for: the configured cap, else two. See capacity.md, "The balance floor".
func AttemptsToFund(configured int64) int {
	if configured > 0 {
		return int(configured)
	}
	return unboundedAttemptsToFund
}

func (s *Scheduler) attemptsToFund(model string) int {
	if s.settings == nil {
		return unboundedAttemptsToFund
	}
	return AttemptsToFund(s.settings.Load().For(model).Engine.MaxAttemptsPerRequest)
}

func (s *Scheduler) reportReserveTaken(escrowID string) {
	if s.onReserveTaken != nil {
		s.onReserveTaken(escrowID)
	}
}

func (s *Scheduler) reportMoneyShort(model string, reserveTokens uint64) {
	if s.onMoneyShort != nil {
		s.onMoneyShort(model, reserveTokens)
	}
}

// reportExhausted passes over the fallback ceiling: it is not the hosts' cap, and a reported nonce cap retires the escrow. See routing.md, "Picking an escrow".
func (s *Scheduler) reportExhausted(escrowID string, reason ExhaustionReason) {
	if reason = retirable(reason); s.onEscrowExhausted == nil || reason == ExhaustionNone {
		return
	}
	s.onEscrowExhausted(escrowID, reason)
}

// Exhaustion is the reason routing would retire the escrow on, read without a request: the hosts' nonce cap or nothing. See routing.md, "Picking an escrow".
func (s *Scheduler) Exhaustion(candidate Escrow) ExhaustionReason {
	return retirable(exhaustionReason(candidate, s.snapshots.Snapshot().MaxNonce))
}

func retirable(reason ExhaustionReason) ExhaustionReason {
	if reason == exhaustionFallbackNonceCeiling {
		return ExhaustionNone
	}
	return reason
}

// noCapacity carries why the last candidate was declined, so running dry is not read as a model nobody serves.
func noCapacity(reason ExhaustionReason) error {
	if reason == ExhaustionBalanceFloor {
		return fmt.Errorf("%w: %w", ErrNoEscrowCapacity, types.ErrInsufficientBalance)
	}
	return ErrNoEscrowCapacity
}

// pinnedEscrowShort keeps every reader that classifies a pick by ErrNoEscrowCapacity or ErrInsufficientBalance answering as before.
func pinnedEscrowShort() error {
	return fmt.Errorf("%w: %w: %w", ErrPinnedEscrowShort, ErrNoEscrowCapacity, types.ErrInsufficientBalance)
}

// unusableWeight holds for a weight no ratio can be taken against. See routing.md, "Picking an escrow".
func unusableWeight(weight float64) bool {
	return weight <= 0 || math.IsNaN(weight)
}

// nonceCeilingReason names the ceiling an escrow has reached, and is ExhaustionNone below it.
func nonceCeilingReason(candidate Escrow, maxNonce uint64) ExhaustionReason {
	if candidate.Session == nil {
		return ExhaustionNone
	}
	cutoff, reason := fallbackNonceCeiling, exhaustionFallbackNonceCeiling
	if maxNonce > 0 {
		// Clamp, never wrap: a cap wrapping to 0 makes MaxActiveNonce return ^uint64(0), disabling the gate.
		if maxNonce > math.MaxUint32 {
			maxNonce = math.MaxUint32
		}
		cutoff = types.MaxActiveNonce(uint32(maxNonce), candidate.Session.GroupSize())
		cutoff -= min(nonceInFlightMargin, cutoff/nonceCeilingPerMaxMargin)
		reason = ExhaustionNonceCap
	}
	if candidate.Session.LatestNonce() < cutoff {
		return ExhaustionNone
	}
	return reason
}

// escalationNonceBound is the hosts' cap less half the in-flight margin, zero without a max_nonce read from the chain:
// escalations past the cutoff spend at most that half, and the races in flight keep the other for their timeout and validation diffs.
func escalationNonceBound(maxNonce uint64, groupSize int) uint64 {
	if maxNonce == 0 {
		return 0
	}
	hostsCap := types.MaxActiveNonce(uint32(min(maxNonce, math.MaxUint32)), groupSize)
	return hostsCap - min(nonceInFlightMargin, hostsCap/nonceCeilingPerMaxMargin)/2
}

// escalationFits lets a race's escalation past the cutoff on the escrow it already holds. See routing.md, "Picking an escrow".
func escalationFits(profile RequestProfile, candidate Escrow, maxNonce uint64) bool {
	return profile.Escalation && candidate.Session != nil &&
		candidate.Session.LatestNonce() < escalationNonceBound(maxNonce, candidate.Session.GroupSize())
}

func (s *Scheduler) retiredForEscalation(profile RequestProfile, maxNonce uint64) (Escrow, bool) {
	if !profile.Escalation {
		return Escrow{}, false
	}
	retired, ok := s.escrows.RetiredAtNonceCap(profile.Escrow)
	if !ok || retired.Model != profile.Model || !escalationFits(profile, retired, maxNonce) {
		return Escrow{}, false
	}
	return retired, true
}

// exhaustionReason is ExhaustionNone while the escrow may still be picked; a balance never retires an escrow. See routing.md, "Picking an escrow".
func exhaustionReason(candidate Escrow, maxNonce uint64) ExhaustionReason {
	return nonceCeilingReason(candidate, maxNonce)
}

// belowBalanceFloor prices each request the way the chain does, (input_length_bytes + max_tokens_cap) * token_price + fee_per_nonce.
func belowBalanceFloor(candidate Escrow, reserveTokens uint64) bool {
	return !affordsAttempts(candidate, reserveTokens, 1)
}

func affordsAttempts(candidate Escrow, reserveTokens uint64, attempts int) bool {
	if candidate.Session == nil || reserveTokens == 0 {
		return true
	}
	cost, ok := requestCost(candidate.Session, reserveTokens)
	if !ok {
		return false
	}
	floor, ok := safemath.MulCheckedUint64(cost, uint64(attempts))
	if !ok {
		return false
	}
	return candidate.Session.Balance() >= floor
}

func requestCost(escrowSession session, reserveTokens uint64) (uint64, bool) {
	return RequestCost(reserveTokens, escrowSession.TokenPrice(), escrowSession.FeePerNonce())
}

// RequestCost is what the chain takes for one request: its reserve and the fee for the nonce it draws; unpriced when that overflows. See capacity.md, "The balance floor".
func RequestCost(reserveTokens, tokenPrice, feePerNonce uint64) (uint64, bool) {
	reserve, ok := safemath.MulCheckedUint64(reserveTokens, tokenPrice)
	if !ok {
		return 0, false
	}
	return safemath.AddCheckedUint64(reserve, feePerNonce)
}
