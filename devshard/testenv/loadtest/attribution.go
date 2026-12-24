package loadtest

import (
	"bytes"
	"cmp"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"devshard/cmd/gateway/scheduler"
	"devshard/testenv/mockchain/ledgerface"
	"devshard/testenv/mockopenai"
)

const (
	quarantineOnlyInFaultWindows = "quarantine-only-in-fault-windows"
	clientErrorAnswered4xx       = "client-error-answered-4xx"
	replayFaultGivesNoVote       = "replay-fault-gives-no-vote"
)

func isPenaltyCheck(name string) bool {
	switch name {
	case quarantineOnlyInFaultWindows, clientErrorAnswered4xx, replayFaultGivesNoVote:
		return true
	default:
		return false
	}
}

type penaltyResult struct {
	Observed              int      `json:"observed"`
	Probes                int      `json:"gateway_probes,omitempty"`
	Violations            []string `json:"violations,omitempty"`
	Unavailable           []string `json:"unavailable,omitempty"`
	KnownClientViolations []string `json:"known_client_violations,omitempty"`
}

// addKnownClientViolation records an established client-refusal consequence.
// check includes it in the complete violations table after separating the verdicts.
func (result *penaltyResult) addKnownClientViolation(message string) {
	result.KnownClientViolations = append(result.KnownClientViolations, message)
}

func (result penaltyResult) check(c *invariantContext, name, expected string) ([]AssertionResult, any) {
	if result.Observed == 0 && len(result.Unavailable) == 0 {
		result.Unavailable = append(result.Unavailable, "no qualifying event was recorded")
	}
	slices.Sort(result.Violations)
	slices.Sort(result.Unavailable)
	slices.Sort(result.KnownClientViolations)
	unexpected := result.Violations
	result.Violations = append(slices.Clone(unexpected), result.KnownClientViolations...)
	slices.Sort(result.Violations)
	actual := fmt.Sprintf("observed=%d violations=%d unavailable=%d", result.Observed, len(result.Violations), len(result.Unavailable))
	details := append(append([]string(nil), result.Violations...), result.Unavailable...)
	pass := result.Observed > 0 && len(details) == 0
	caseID := c.runCase(name)
	knownCaseID := c.runCase(clientErrorAnswered4xx)
	if name != clientErrorAnswered4xx && knownCaseID != "" && len(result.KnownClientViolations) > 0 {
		// A restriction originating from a client refusal belongs to the client case.
		// The original check still judges the independently attributable restrictions.
		remaining := append(slices.Clone(firstN(unexpected, 10)), firstN(result.Unavailable, 10)...)
		pass := result.Observed > 0 && len(unexpected) == 0 && len(result.Unavailable) == 0
		if !pass {
			caseID = ""
		}
		actual := fmt.Sprintf("observed=%d violations=%d unavailable=%d", result.Observed, len(unexpected), len(result.Unavailable))
		knownActual := fmt.Sprintf("known_client_violations=%d", len(result.KnownClientViolations))
		return []AssertionResult{
			invariantCheck(name, caseID, pass, expected, actual, strings.Join(remaining, "; ")),
			invariantCheck(name+".client-refusal-consequences", knownCaseID, false, "client refusal must not penalize the executor", knownActual, strings.Join(firstN(result.KnownClientViolations, 10), "; ")),
		}, result
	}
	if name == clientErrorAnswered4xx && caseID != "" && len(result.KnownClientViolations) > 0 && (len(unexpected) > 0 || len(result.Unavailable) > 0) {
		// Report the reproduced defect while preserving independent failures and missing evidence.
		knownActual := fmt.Sprintf("known_client_violations=%d", len(result.KnownClientViolations))
		remainingActual := fmt.Sprintf("violations=%d unavailable=%d", len(unexpected), len(result.Unavailable))
		remaining := append(slices.Clone(firstN(unexpected, 10)), firstN(result.Unavailable, 10)...)
		return []AssertionResult{
			invariantCheck(name, caseID, false, expected, knownActual, strings.Join(firstN(result.KnownClientViolations, 10), "; ")),
			invariantCheck(name+".unavailable-or-unexpected", "", false, expected, remainingActual, strings.Join(remaining, "; ")),
		}, result
	}
	// Never mask missing evidence or a failure unrelated to the documented client refusal defect.
	if len(result.Unavailable) != 0 || !pass && (name != clientErrorAnswered4xx || len(unexpected) != 0) {
		caseID = ""
	}
	return []AssertionResult{invariantCheck(name, caseID, pass, expected, actual, strings.Join(firstN(details, 10), "; "))}, result
}

func (c *invariantContext) penaltySources(ml, votes bool) []string {
	evidence := c.in.Attribution
	if evidence == nil {
		return []string{"attribution evidence was not collected"}
	}
	var missing []string
	if len(evidence.Restrictions)+len(evidence.Commits)+len(evidence.Terminals)+len(evidence.Faults)+len(evidence.Negative)+len(evidence.Burns)+len(evidence.DroppedEscrows)+len(c.in.Requests) > attributionRecordLimit {
		return []string{"attribution evidence exceeds record limit"}
	}
	var recordCount int
	for _, lists := range []map[string]map[string]DebugInference{c.in.Inferences, c.in.LastLiveInferences, evidence.SealedInferences, evidence.CurrentInferences} {
		for _, inferences := range lists {
			if len(inferences) > attributionRecordLimit-recordCount {
				return []string{"inference evidence exceeds record limit"}
			}
			recordCount += len(inferences)
		}
	}
	for _, problem := range []string{evidence.LogError, evidence.GatewayError, evidence.CaptureError, evidence.MetricsError} {
		if problem != "" {
			missing = append(missing, problem)
		}
	}
	if c.in.Started.IsZero() || evidence.GatewayFirst.IsZero() || evidence.GatewayFirst.After(c.in.Started) {
		missing = append(missing, "gateway log does not cover workload start")
	}
	for _, restriction := range evidence.Restrictions {
		if restriction.At.IsZero() {
			missing = appendUnique(missing, "routing restriction timestamp unavailable")
		}
	}
	if !evidence.JournalComplete || evidence.CapturedAt.Before(c.runEnd) {
		missing = append(missing, "gateway journal has no completed collection boundary")
	}
	if evidence.BarrierRequest != "" {
		if evidence.RequestCount <= 0 || len(c.in.Requests) != evidence.RequestCount {
			missing = append(missing, "request artifact does not contain the saved request count")
		}
		requestIDs := make(map[string]bool, len(c.in.Requests))
		for _, request := range c.in.Requests {
			if request.RequestID == "" || requestIDs[request.RequestID] {
				missing = appendUnique(missing, "request artifact contains a missing or duplicate request ID")
			}
			requestIDs[request.RequestID] = true
		}
	}
	if err := c.attributionProcessError(); err != "" {
		missing = append(missing, err)
	}
	if votes {
		for _, problem := range []string{evidence.VoteError, evidence.StateError} {
			if problem != "" {
				missing = append(missing, problem)
			}
		}
		if !evidence.VotesComplete {
			missing = append(missing, "published validation vote evidence unavailable")
		}
	}
	records := map[string][]EventRecord{}
	for _, event := range c.in.Events {
		records[event.ID] = append(records[event.ID], event)
	}
	for _, planned := range c.in.PlannedEvents {
		got := records[planned.ID]
		if len(got) != 1 || got[0].Action != planned.Action || got[0].Target != planned.Target || !eventParamsEqual(got[0].Params, planned.Params) {
			missing = append(missing, planned.ID+": missing or ambiguous event record or parameters")
		}
	}
	for id, events := range records {
		if id == "" || len(events) != 1 {
			missing = append(missing, id+": missing or ambiguous event record")
		}
	}
	if ml {
		if evidence.MockError != "" {
			missing = append(missing, evidence.MockError)
		}
		if err := c.attributionBindingError(); err != "" {
			missing = append(missing, err)
		}
	}
	return missing
}

func eventParamsEqual(recorded, planned map[string]any) bool {
	left, leftErr := json.Marshal(recorded)
	right, rightErr := json.Marshal(planned)
	return leftErr == nil && rightErr == nil && bytes.Equal(left, right)
}

func (c *invariantContext) attributionProcessError() string {
	const processStartMetric = "process_start_time_seconds"
	var first, last time.Time
	var previous map[string]float64
	for _, sample := range sortedMetrics(c.in.Metrics) {
		if sample.Target != gatewayService {
			continue
		}
		identity, present := sample.Values[processStartMetric]
		if !present || identity <= 0 || math.IsNaN(identity) || math.IsInf(identity, 0) {
			if !sample.At.Before(c.in.Started) {
				return "gateway process identity unavailable"
			}
			continue
		}
		if previous != nil && processChanged(previous, sample.Values) {
			return "gateway restarted; journal counters may have reset"
		}
		previous = sample.Values
		if first.IsZero() {
			first = sample.At
		}
		last = sample.At
	}
	if first.IsZero() || first.After(c.in.Started) || last.Before(c.in.Attribution.CapturedAt) {
		return "gateway process identity does not cover the judged interval"
	}
	return ""
}

func (c *invariantContext) attributionBindingError() string {
	if c.in.Attribution.BindingError != "" {
		return c.in.Attribution.BindingError
	}
	bound := map[string]bool{}
	for _, host := range c.in.NodeHosts {
		if c.hostToPart[host] == "" {
			return "ML node has no participant binding"
		}
		bound[host] = true
	}
	samples := c.usableDapi()
	if len(samples) == 0 || samples[len(samples)-1].At.Before(c.in.Attribution.CapturedAt) {
		return "mock-dapi host stats unavailable at collection boundary"
	}
	for _, sample := range c.in.DapiHosts {
		if sample.At.After(samples[len(samples)-1].At) {
			return "mock-dapi final host stats unavailable"
		}
	}
	var problems []string
	previous := map[string]DapiHostRow{}
	for _, sample := range samples {
		if sample.Hosts[dapiUnmappedHost].Allocations > 0 {
			problems = append(problems, "unmapped ML allocations")
		}
		for host, row := range sample.Hosts {
			if row.Allocations < previous[host].Allocations {
				problems = append(problems, host+": ML allocation counter reset")
			}
			for node, count := range row.NodeAllocations {
				if count != 0 && c.in.NodeHosts[node] != host {
					problems = append(problems, fmt.Sprintf("%s allocated %s outside its configured binding", host, node))
				}
			}
		}
		for host, row := range previous {
			for node, count := range row.NodeAllocations {
				if sample.Hosts[host].NodeAllocations[node] < count {
					problems = append(problems, host+": ML node allocation counter reset")
				}
			}
		}
		previous = sample.Hosts
	}
	problems = append(problems, bindingProblems(nil, samples[len(samples)-1], bound)...)
	slices.Sort(problems)
	return strings.Join(slices.Compact(problems), "; ")
}

func (c *invariantContext) attributionParticipant(host string) string {
	match := ""
	for _, participant := range c.participants {
		if participant != host && (len(host) != 8 || !strings.HasSuffix(participant, host)) {
			continue
		}
		if match != "" {
			return ""
		}
		match = participant
	}
	return match
}

const (
	mlFaultAction              = "ml_fault"
	replayFaultPatch           = "replay_fault"
	emptyExecutionPatch        = "empty_execution_stream"
	burnAbsent                 = scheduler.GhostReasonAbsentFromChain
	burnEjected                = scheduler.GhostReasonEjected
	burnCutOff                 = scheduler.GhostReasonCutOff
	burnDiverged               = scheduler.GhostReasonStateDiverged
	statusPending              = "pending"
	statusStarted              = "started"
	statusFinished             = "finished"
	statusValidated            = "validated"
	statusTimedOut             = "timed_out"
	statusChallenged           = "challenged"
	statusInvalidated          = "invalidated"
	terminalWon                = "won"
	requestDropped             = "dropped_by_generator"
	requestCompleted           = "completed"
	consecutiveFailures        = "consecutive_failures"
	failureRate                = "failure_rate"
	consecutiveTransportFaults = "consecutive_transport_faults"
)

func replayEventMode(event EventRecord) string {
	if event.Action != mlFaultAction {
		return mockopenai.ReplayFaultDisabled
	}
	patch, _ := event.Params["patch"].(map[string]any)
	mode, _ := patch[replayFaultPatch].(string)
	return mode
}

func routingFault(event EventRecord) bool {
	switch event.Action {
	case "pause", "throttle", "container_restart", "container_kill", "tripfile", "chain_participant", "dapi_challenge":
		return true
	case mlFaultAction:
		patch, _ := event.Params["patch"].(map[string]any)
		for name, value := range patch {
			if name == replayFaultPatch {
				continue
			}
			switch active := value.(type) {
			case bool:
				if active {
					return true
				}
			case float64:
				if active != 0 {
					return true
				}
			case int:
				if active != 0 {
					return true
				}
			case string:
				if active != "" {
					return true
				}
			}
		}
	}
	return false
}

func restrictionEntry(kind string) bool {
	switch kind {
	case restrictionWithheld, restrictionCutOff, restrictionDeniedCrown, restrictionBlocked:
		return true
	default:
		return false
	}
}

func (c *invariantContext) restrictionRange(index penaltyIndex, restriction routingRestriction) (timeSpan, bool) {
	span := timeSpan{From: restriction.At, To: restriction.At}
	if restriction.At.IsZero() {
		return span, false
	}
	if c.in.Attribution.RenderTimeOnly {
		// An anonymous transition needs its own host/model evidence. The preceding request in the FIFO is not its identity.
		if restriction.Request == "" {
			if anonymous, known := index.anonymousRanges[restriction]; known {
				return anonymous, true
			}
			// Preserve the observed publication time even when its cause is unknown.
			return span, false
		}
		requests := index.gatewayRequests[restriction.Request]
		if len(requests) != 1 || requests[0].StartedAt.IsZero() || requests[0].StartedAt.After(restriction.At) {
			return span, false
		}
		matches := 0
		for _, attempt := range index.commits[restriction.Request] {
			if attempt.attributionNonce == restriction.attributionNonce && attempt.Host == restriction.Host {
				matches++
			}
		}
		if matches != 1 {
			return span, false
		}
		// A restriction explicitly tied to a request cannot precede that request.
		span.From = requests[0].StartedAt
	}
	return span, true
}

func (c *invariantContext) executionFaultHits(index penaltyIndex, result *penaltyResult) map[string][]time.Time {
	hits := map[string][]time.Time{}
	for _, fault := range c.in.Attribution.Faults {
		if fault.Kind != mockopenai.FaultKindEmptyExecution {
			continue
		}
		label := fault.Node + "/" + fault.Request
		var windows []faultWindow
		for _, window := range c.windows {
			patch, _ := window.Event.Params["patch"].(map[string]any)
			if window.Event.Target == fault.Node && patch[emptyExecutionPatch] == true && window.Event.Error == "" && window.Event.EndedAt != nil && window.Span.contains(fault.StartedAt) {
				windows = append(windows, window)
			}
		}
		if len(windows) != 1 || fault.Status != http.StatusOK || fault.Error != "" || fault.StartedAt.IsZero() || fault.At.Before(fault.StartedAt) || fault.At.After(c.in.Attribution.CapturedAt) || index.nodes[fault.Node] == "" {
			result.Unavailable = append(result.Unavailable, label+": missing or ambiguous empty execution fault evidence")
			continue
		}
		// Gateway-owned probes do not demonstrate traffic from the load scenario.
		if fault.GatewayProbe {
			continue
		}
		request, problem := index.requestFor(fault)
		if problem == "" {
			_, problem = c.faultAttempt(index, request, fault, false)
		}
		if problem != "" {
			result.Unavailable = append(result.Unavailable, label+": "+problem)
			continue
		}
		hits[windows[0].Event.ID] = append(hits[windows[0].Event.ID], fault.StartedAt)
	}
	return hits
}

func evalQuarantineOnlyInFaultWindows(c *invariantContext) ([]AssertionResult, any) {
	const expected = "each routing restriction starts during that participant's fault window or grace"
	result := penaltyResult{Unavailable: c.penaltySources(true, false)}
	if len(result.Unavailable) > 0 {
		return result.check(c, quarantineOnlyInFaultWindows, expected)
	}
	index := newPenaltyIndex(c)
	hits := c.executionFaultHits(index, &result)
	restrictedWindows := map[string]bool{}
	for _, event := range c.in.Events {
		if routingFault(event) && (event.Error != "" || event.StartedAt == nil || event.EndedAt == nil || event.EndedAt.Before(*event.StartedAt)) {
			result.Unavailable = append(result.Unavailable, event.ID+": incomplete routing fault window")
		}
	}
	for _, restriction := range c.in.Attribution.Restrictions {
		if !restrictionEntry(restriction.Kind) || !restriction.At.IsZero() && restriction.At.Before(c.in.Started) {
			continue
		}
		label := fmt.Sprintf("%s %s %s at %s", restriction.Host, restriction.Kind, restriction.Reason, restriction.At.Format("15:04:05.000"))
		participant := c.attributionParticipant(restriction.Host)
		span, known := c.restrictionRange(index, restriction)
		if participant == "" || restriction.Reason == "" || !known || restriction.Request == "" && restriction.Model == "" {
			result.Unavailable = append(result.Unavailable, label+": transition has no unique participant, time or reason")
			continue
		}
		if index.knownClientRestrictions[restriction] {
			result.Observed++
			result.addKnownClientViolation(label + ": client refusal left nonce open and counted as a routing fault")
			continue
		}
		covered := false
		uncertain := false
		for _, window := range c.windows {
			if window.Participant != participant || !routingFault(window.Event) || window.Event.Error != "" || window.Event.EndedAt == nil || window.Graced.To.Before(span.From) || span.To.Before(window.Graced.From) {
				continue
			}
			if !window.Graced.contains(span.From) || !window.Graced.contains(span.To) {
				uncertain = true
				continue
			}
			if window.Event.Action == mlFaultAction && !slices.ContainsFunc(hits[window.Event.ID], func(start time.Time) bool { return !start.After(span.From) }) {
				uncertain = true
				continue
			}
			if !index.classifiedRestrictions[restriction] && index.competingClientRefusal(restriction, span) {
				uncertain = true
				continue
			}
			covered = true
			if restriction.Kind != restrictionBlocked {
				restrictedWindows[window.Event.ID] = true
			}
		}
		result.Observed++
		if !covered && uncertain {
			result.Unavailable = append(result.Unavailable, label+": fault effect or restriction origin unavailable")
		} else if !covered {
			result.Violations = append(result.Violations, label+": outside participant fault windows")
		}
	}
	for _, event := range c.in.Events {
		patch, _ := event.Params["patch"].(map[string]any)
		if event.Action == mlFaultAction && patch[emptyExecutionPatch] == true && (len(hits[event.ID]) == 0 || !restrictedWindows[event.ID]) {
			result.Unavailable = append(result.Unavailable, event.ID+": no attributable empty execution and routing restriction")
		}
	}
	c.judgeRestrictionBurns(&result)
	return result.check(c, quarantineOnlyInFaultWindows, expected)
}

// judgeRestrictionBurns matches a skipped assignment against restriction entries still active at that time.
func (c *invariantContext) judgeRestrictionBurns(result *penaltyResult) {
	burns := c.in.Attribution.Burns
	burns = append(append([]gatewayBurn(nil), burns...), c.in.Burns...)
	seenBurns := map[gatewayBurn]bool{}
	type timelineEvent struct {
		at          time.Time
		restriction *routingRestriction
		burn        *gatewayBurn
	}
	var timeline []timelineEvent
	for position := range c.in.Attribution.Restrictions {
		restriction := &c.in.Attribution.Restrictions[position]
		if restriction.At.IsZero() {
			result.Unavailable = appendUnique(result.Unavailable, "restriction history lacks a timestamp")
			continue
		}
		timeline = append(timeline, timelineEvent{at: restriction.At, restriction: restriction})
	}
	for position := range burns {
		burn := &burns[position]
		if seenBurns[*burn] {
			continue
		}
		seenBurns[*burn] = true
		if burn.Reason != burnAbsent && burn.Reason != burnEjected && burn.Reason != burnCutOff && burn.Reason != burnDiverged {
			continue
		}
		if burn.At.IsZero() {
			result.Unavailable = appendUnique(result.Unavailable, burn.Host+": burn lacks a timestamp")
			continue
		}
		if !burn.At.Before(c.in.Started) {
			timeline = append(timeline, timelineEvent{at: burn.At, burn: burn})
		}
	}
	slices.SortStableFunc(timeline, func(left, right timelineEvent) int { return left.at.Compare(right.at) })
	models := map[string]string{}
	for _, escrow := range c.in.Escrows {
		models[strconv.FormatUint(escrow.ID, 10)] = escrow.ModelID
	}
	for _, escrow := range c.in.Devshards {
		if escrow.Model != "" {
			models[escrow.ID] = escrow.Model
		}
	}
	type restrictionKey struct{ kind, model, escrow string }
	active := map[string]map[restrictionKey]time.Time{}
	for _, event := range timeline {
		if restriction := event.restriction; restriction != nil {
			if restriction.Kind == restrictionReset {
				for _, keys := range active {
					for key := range keys {
						if key.kind == restrictionWithheld || key.kind == restrictionCutOff {
							delete(keys, key)
						}
					}
				}
				continue
			}
			participant := c.attributionParticipant(restriction.Host)
			if participant == "" {
				continue
			}
			if active[participant] == nil {
				active[participant] = map[restrictionKey]time.Time{}
			}
			keys := active[participant]
			if restrictionEntry(restriction.Kind) {
				keys[restrictionKey{restriction.Kind, restriction.Model, restriction.Escrow}] = event.at
				continue
			}
			kind := ""
			switch restriction.Kind {
			case restrictionReturned:
				kind = restrictionWithheld
			case restrictionCutOffLifted:
				kind = restrictionCutOff
			case restrictionCrownedAgain:
				kind = restrictionDeniedCrown
			}
			delete(keys, restrictionKey{kind, restriction.Model, restriction.Escrow})
			continue
		}
		burn := event.burn
		kind := ""
		switch burn.Reason {
		case burnAbsent:
			result.Unavailable = appendUnique(result.Unavailable, burn.Host+": chain absence has no recorded start")
			continue
		case burnEjected:
			kind = restrictionWithheld
		case burnCutOff:
			kind = restrictionCutOff
		case burnDiverged:
			kind = restrictionBlocked
		}
		participant := c.attributionParticipant(burn.Host)
		key := restrictionKey{kind: kind, model: models[burn.EscrowID]}
		if kind == restrictionBlocked {
			key.model, key.escrow = "", burn.EscrowID
		}
		started, activeRestriction := active[participant][key]
		if !activeRestriction || !started.Before(burn.At) || kind != restrictionBlocked && key.model == "" {
			result.Unavailable = appendUnique(result.Unavailable, burn.Host+": skipped work has no unique active "+kind+" transition")
		}
	}
}

type penaltyIndex struct {
	requests                map[string][]RequestResult
	gateway                 map[string]int
	gatewayRequests         map[string][]RequestResult
	commitsByNonce          map[attributionNonce]int
	restrictionsByHost      map[string][]routingRestriction
	consequenceRanges       map[penaltyHostModel][]timeSpan
	anonymousRanges         map[routingRestriction]timeSpan
	knownClientRestrictions map[routingRestriction]bool
	classifiedRestrictions  map[routingRestriction]bool
	clientExecutions        map[attributionNonce]bool
	emptyExecutions         map[attributionNonce][]time.Time
	commitsByHost           map[string][]attributionAttempt
	liveSamples             map[string][]HostStatsSample
	liveSlots               map[penaltySlotKey]liveSlotEvidence
	restrictionsByRequest   map[string][]routingRestriction
	successes               map[penaltyHostModel][]timeSpan
	clientRefusalSpans      map[penaltyHostModel][]timeSpan
	clientByGateway         map[string]bool
	escrows                 map[string][]ledgerface.EscrowView
	settlements             map[string][]*ledgerface.SettleTxView
	settlementError         string
	slots                   map[penaltySlotKey]penaltySlotTotals
	settledSlots            map[penaltySlotKey][]ledgerface.SettleHostStatView
	commits                 map[string][]attributionAttempt
	terminals               map[attributionNonce][]attributionAttempt
	negative                map[attributionNonce]bool
	nodes                   map[string]string
}

type penaltyHostModel struct{ host, model string }

type penaltySlotKey struct {
	escrow string
	slot   uint32
}

type liveSlotEvidence struct {
	row     ledgerface.SettleHostStatView
	problem string
}

type penaltySlotTotals struct {
	cost, reserved            uint64
	missed, invalid           uint32
	malformed, overflow, open bool
}

func newPenaltyIndex(c *invariantContext) penaltyIndex {
	index := penaltyIndex{
		requests: map[string][]RequestResult{}, gateway: map[string]int{}, gatewayRequests: map[string][]RequestResult{},
		commits: map[string][]attributionAttempt{}, terminals: map[attributionNonce][]attributionAttempt{},
		negative: map[attributionNonce]bool{}, nodes: map[string]string{}, commitsByNonce: map[attributionNonce]int{},
		restrictionsByHost: map[string][]routingRestriction{}, consequenceRanges: map[penaltyHostModel][]timeSpan{}, liveSamples: map[string][]HostStatsSample{}, liveSlots: map[penaltySlotKey]liveSlotEvidence{}, restrictionsByRequest: map[string][]routingRestriction{}, successes: map[penaltyHostModel][]timeSpan{}, clientRefusalSpans: map[penaltyHostModel][]timeSpan{}, clientByGateway: map[string]bool{},
		anonymousRanges:         map[routingRestriction]timeSpan{},
		knownClientRestrictions: map[routingRestriction]bool{}, classifiedRestrictions: map[routingRestriction]bool{},
		clientExecutions: map[attributionNonce]bool{}, emptyExecutions: map[attributionNonce][]time.Time{}, commitsByHost: map[string][]attributionAttempt{},
		escrows: map[string][]ledgerface.EscrowView{}, settlements: map[string][]*ledgerface.SettleTxView{},
		slots: map[penaltySlotKey]penaltySlotTotals{}, settledSlots: map[penaltySlotKey][]ledgerface.SettleHostStatView{},
	}
	samples := c.usableDapi()
	if len(samples) > 0 {
		for host, row := range samples[len(samples)-1].Hosts {
			for node, count := range row.NodeAllocations {
				if count > 0 {
					index.nodes[node] = host
				}
			}
		}
	}
	for _, request := range c.in.Requests {
		index.requests[request.RequestID] = append(index.requests[request.RequestID], request)
		index.gateway[request.GatewayRequestID]++
		index.gatewayRequests[request.GatewayRequestID] = append(index.gatewayRequests[request.GatewayRequestID], request)
	}
	for _, commit := range c.in.Attribution.Commits {
		index.commits[commit.Request] = append(index.commits[commit.Request], commit)
		index.commitsByNonce[commit.attributionNonce]++
		index.commitsByHost[commit.Host] = append(index.commitsByHost[commit.Host], commit)
	}
	for _, terminal := range c.in.Attribution.Terminals {
		index.terminals[terminal.attributionNonce] = append(index.terminals[terminal.attributionNonce], terminal)
		requests := index.gatewayRequests[terminal.Request]
		if terminal.Terminal == terminalWon && terminal.NonceFinished && len(requests) == 1 && requests[0].Outcome == requestCompleted && requests[0].Model != "" && !requests[0].StartedAt.IsZero() && !terminal.At.Before(requests[0].StartedAt) {
			key := penaltyHostModel{terminal.Host, requests[0].Model}
			index.successes[key] = append(index.successes[key], timeSpan{From: requests[0].StartedAt, To: terminal.At})
		}
	}
	for _, fault := range c.in.Attribution.Faults {
		if fault.Kind != mockopenai.FaultKindClient && fault.Kind != mockopenai.FaultKindEmptyExecution {
			continue
		}
		request, problem := index.requestFor(fault)
		if problem != "" {
			continue
		}
		attempt, problem := c.faultAttempt(index, request, fault, false)
		if problem != "" {
			continue
		}
		if fault.Kind == mockopenai.FaultKindEmptyExecution {
			if fault.Status == http.StatusOK && !fault.GatewayProbe {
				index.emptyExecutions[attempt.attributionNonce] = append(index.emptyExecutions[attempt.attributionNonce], fault.StartedAt)
			}
			continue
		}
		if fault.Status == http.StatusBadRequest || fault.Status == http.StatusUnprocessableEntity {
			index.clientExecutions[attempt.attributionNonce] = true
		}
		index.clientByGateway[request.GatewayRequestID] = true
		key := penaltyHostModel{attempt.Host, request.Model}
		end := fault.At
		if terminals := index.terminals[attempt.attributionNonce]; len(terminals) == 1 && terminals[0].At.After(end) {
			end = terminals[0].At
		}
		index.clientRefusalSpans[key] = append(index.clientRefusalSpans[key], timeSpan{From: fault.StartedAt, To: end})
	}
	for _, spans := range index.clientRefusalSpans {
		slices.SortFunc(spans, func(left, right timeSpan) int { return left.From.Compare(right.From) })
		for position := 1; position < len(spans); position++ {
			if spans[position-1].To.After(spans[position].To) {
				spans[position].To = spans[position-1].To
			}
		}
	}
	for _, restriction := range c.in.Attribution.Restrictions {
		if !restrictionEntry(restriction.Kind) {
			continue
		}
		if restriction.Request == "" {
			index.restrictionsByHost[restriction.Host] = append(index.restrictionsByHost[restriction.Host], restriction)
		} else {
			index.restrictionsByRequest[restriction.Request] = append(index.restrictionsByRequest[restriction.Request], restriction)
		}
	}
	for host, restrictions := range index.restrictionsByHost {
		slices.SortFunc(restrictions, func(left, right routingRestriction) int { return left.At.Compare(right.At) })
		for _, restriction := range restrictions {
			if c.in.Attribution.RenderTimeOnly {
				span, ok, knownClient := c.emptyRestrictionRange(index, restriction)
				classified := ok
				if restriction.Kind == restrictionCutOff {
					span, ok, knownClient = c.transportRestrictionRange(index, restriction)
					classified = knownClient
				}
				if ok {
					index.anonymousRanges[restriction] = span
					if knownClient {
						index.knownClientRestrictions[restriction] = true
					}
					if classified {
						index.classifiedRestrictions[restriction] = true
					}
				}
			}
			if index.classifiedRestrictions[restriction] {
				// These edges have a fully classified set of possible contributors.
				// Their causes are judged once by the routing check.
				continue
			}
			span, known := c.restrictionRange(index, restriction)
			consecutive := restriction.Kind == restrictionDeniedCrown || restriction.Reason == consecutiveFailures || restriction.Reason == consecutiveTransportFaults
			if !known || !consecutive {
				span.From = time.Time{}
			}
			key := penaltyHostModel{host, restriction.Model}
			index.consequenceRanges[key] = append(index.consequenceRanges[key], span)
		}
	}
	// Suffix minimum publication bounds allow a later consequence query without scanning the journal again.
	for _, spans := range index.consequenceRanges {
		for position := len(spans) - 2; position >= 0; position-- {
			if spans[position+1].From.Before(spans[position].From) {
				spans[position].From = spans[position+1].From
			}
		}
	}
	for _, sample := range c.in.HostStats {
		read, present := c.in.Attribution.InferenceReads[sample.EscrowID]
		if present && !read.Sealed && sample.Nonce == read.Nonce && sample.Error == "" && sample.HostStats != nil {
			index.liveSamples[sample.EscrowID] = append(index.liveSamples[sample.EscrowID], sample)
		}
	}
	for _, successes := range index.successes {
		slices.SortFunc(successes, func(left, right timeSpan) int { return left.From.Compare(right.From) })
		// Earliest terminal upper bound among successful requests launched after a given refusal.
		for position := len(successes) - 2; position >= 0; position-- {
			if successes[position+1].To.Before(successes[position].To) {
				successes[position].To = successes[position+1].To
			}
		}
	}
	for _, nonce := range c.in.Attribution.Negative {
		index.negative[nonce] = true
	}
	for _, escrow := range c.in.Escrows {
		key := strconv.FormatUint(escrow.ID, 10)
		index.escrows[key] = append(index.escrows[key], escrow)
	}
	if c.in.ChainError != "" || c.in.SettleTxs == nil {
		index.settlementError = "chain settlement unavailable"
	}
	for _, transaction := range c.in.SettleTxs {
		if transaction.Error != "" || transaction.Settle == nil {
			index.settlementError = "undecodable chain transaction"
			continue
		}
		key := strconv.FormatUint(transaction.Settle.EscrowID, 10)
		index.settlements[key] = append(index.settlements[key], transaction.Settle)
		for _, row := range transaction.Settle.HostStats {
			slot := penaltySlotKey{key, row.SlotID}
			index.settledSlots[slot] = append(index.settledSlots[slot], row)
		}
	}
	seen := map[string]bool{}
	for _, lists := range []map[string]map[string]DebugInference{c.in.Attribution.SealedInferences, c.in.Attribution.CurrentInferences, c.in.Inferences, c.in.LastLiveInferences} {
		for escrow, inferences := range lists {
			if seen[escrow] {
				continue
			}
			seen[escrow] = true
			inferences, _ = c.escrowInferences(escrow)
			for id, inference := range inferences {
				key := penaltySlotKey{escrow, inference.ExecutorSlot}
				totals := index.slots[key]
				nonce, err := strconv.ParseUint(id, 10, 64)
				settlements := index.settlements[escrow]
				if err != nil || nonce == 0 || strconv.FormatUint(nonce, 10) != id || len(settlements) == 1 && nonce > settlements[0].Nonce {
					totals.malformed = true
				}
				switch inference.Status {
				case statusFinished, statusValidated, statusChallenged:
					if math.MaxUint64-totals.cost < inference.ActualCost {
						totals.overflow = true
					} else {
						totals.cost += inference.ActualCost
					}
				case statusPending, statusStarted:
					totals.open = true
					if math.MaxUint64-totals.reserved < inference.ReservedCost {
						totals.overflow = true
					} else {
						totals.reserved += inference.ReservedCost
					}
				case statusTimedOut:
					totals.missed++
				case statusInvalidated:
					totals.invalid++
				default:
					totals.malformed = true
				}
				index.slots[key] = totals
			}
		}
	}
	return index
}

// failureRateCohortStart finds the inclusive journal boundary of the current decayed counters.
func (c *invariantContext) failureRateCohortStart(restriction routingRestriction) (time.Time, bool) {
	evidence := c.in.Attribution
	start := c.in.Started
	if !evidence.JournalComplete || start.IsZero() || evidence.GatewayFirst.IsZero() || evidence.GatewayFirst.After(start) {
		return time.Time{}, false
	}
	var previous routingRestriction
	var returned time.Time
	ambiguousReturn := false
	for _, edge := range evidence.Restrictions {
		if !edge.At.Before(restriction.At) {
			continue
		}
		if edge.Kind == restrictionReset {
			start = maxTime(start, edge.At)
			previous, returned, ambiguousReturn = routingRestriction{}, time.Time{}, false
			continue
		}
		if edge.Host != restriction.Host || edge.Model != restriction.Model {
			continue
		}
		switch edge.Kind {
		case restrictionWithheld:
			previous, returned, ambiguousReturn = edge, time.Time{}, false
		case restrictionReturned:
			ambiguousReturn = !returned.IsZero()
			returned = edge.At
		}
	}
	if previous.At.IsZero() {
		return start, returned.IsZero()
	}
	if previous.WithheldForMS <= 0 || previous.WithheldForMS > math.MaxInt64/int64(time.Millisecond) || returned.IsZero() || ambiguousReturn {
		return time.Time{}, false
	}
	expires := previous.At.Add(time.Duration(previous.WithheldForMS) * time.Millisecond)
	if returned.Before(expires) {
		return time.Time{}, false
	}
	// The first surviving sample can be published before the return it triggers.
	return maxTime(start, expires), true
}

// raceEndedBefore reports whether the observed race and its sample can be placed before the cohort boundary.
func (index penaltyIndex) raceEndedBefore(boundary time.Time, request RequestResult, terminal attributionAttempt) bool {
	if !terminal.At.Before(boundary) || request.Duration <= 0 || !request.StartedAt.Add(request.Duration).Before(boundary) {
		return false
	}
	// A won/lost sample can still await Finish after the race reports.
	if (terminal.Terminal == terminalWon || terminal.Terminal == "lost") && !terminal.NonceFinished {
		return false
	}
	for _, sibling := range index.commits[terminal.Request] {
		ends := index.terminals[sibling.attributionNonce]
		if sibling.At.IsZero() || index.commitsByNonce[sibling.attributionNonce] != 1 || len(ends) != 1 ||
			ends[0].Request != sibling.Request || ends[0].Host != sibling.Host || ends[0].At.Before(sibling.At) || !ends[0].At.Before(boundary) {
			return false
		}
	}
	return true
}

// emptyRestrictionRange bounds an anonymous crown/withholding edge by the
// observed failure class and actual ML execution times. The sampled terminal
// class is evidence: an error_stream with a matching client refusal is exempt
// from perf and crown judgement; an unrelated or unclassified failure is not.
// A FIFO neighbour, by itself, says nothing about the origin of the edge.
func (c *invariantContext) emptyRestrictionRange(index penaltyIndex, restriction routingRestriction) (timeSpan, bool, bool) {
	span := timeSpan{From: restriction.At, To: restriction.At}
	rateBased := restriction.Kind == restrictionWithheld && restriction.Reason == failureRate
	if restriction.Model == "" || restriction.At.IsZero() ||
		(restriction.Kind != restrictionDeniedCrown && (restriction.Kind != restrictionWithheld || (restriction.Reason != consecutiveFailures && !rateBased))) {
		return span, false, false
	}
	var cohortStart time.Time
	if rateBased {
		var known bool
		cohortStart, known = c.failureRateCohortStart(restriction)
		if !known {
			return span, false, false
		}
		if !(restriction.FailureRate > 0 && restriction.FailureRate <= 1 && restriction.FailureVolume >= 1 && !math.IsInf(restriction.FailureVolume, 0)) {
			return span, false, false
		}
	} else if restriction.FailureCount == 0 {
		return span, false, false
	}
	participant := c.attributionParticipant(restriction.Host)
	if participant == "" {
		return span, false, false
	}
	// The tracker can also receive an unsigned served-stream sample independent
	// of attempt terminal classification. Its cause must remain unresolved.
	if restriction.Kind == restrictionWithheld {
		for _, other := range c.in.Attribution.Restrictions {
			if other.Kind == servedMismatchMessage && other.Host == restriction.Host && other.Model == restriction.Model && !other.At.Before(cohortStart) && !other.At.After(restriction.At) {
				return span, false, false
			}
		}
	}
	var count, clientCount, successCount uint64
	var latestHit time.Time
	for _, commit := range index.commitsByHost[restriction.Host] {
		if commit.At.After(restriction.At) {
			continue
		}
		requests := index.gatewayRequests[commit.Request]
		if len(requests) != 1 || requests[0].Model == "" || requests[0].StartedAt.IsZero() || commit.At.IsZero() || requests[0].StartedAt.After(commit.At) ||
			index.commitsByNonce[commit.attributionNonce] != 1 {
			return span, false, false
		}
		if requests[0].Model != restriction.Model {
			continue
		}
		terminals := index.terminals[commit.attributionNonce]
		if len(terminals) != 1 || terminals[0].Request != commit.Request || terminals[0].Host != commit.Host || terminals[0].At.Before(commit.At) {
			return span, false, false
		}
		terminal := terminals[0]
		// Crown and performance samples are decided after the race terminal
		// was queued. The FIFO excludes terminals rendered after this edge.
		if terminal.At.After(restriction.At) {
			continue
		}
		if rateBased && (terminal.ExemptFault || index.raceEndedBefore(cohortStart, requests[0], terminal)) {
			continue
		}
		if (terminal.Terminal == terminalWon || terminal.Terminal == "lost") && terminal.NonceFinished {
			successCount++
			continue
		}
		if index.neutralClientTerminal(terminal) {
			continue
		}
		if restriction.Kind == restrictionDeniedCrown && terminal.Terminal != "" && terminal.Terminal != "empty_stream" {
			continue
		}
		// The unpatched host leaves a client-error nonce open; the
		// gateway records sse_truncated as a failed performance sample.
		if index.truncatedClientTerminal(terminal) {
			clientCount++
			count++
			continue
		}
		hits := index.emptyExecutions[commit.attributionNonce]
		if terminal.Terminal != "empty_stream" || requests[0].Outcome != requestCompleted || len(hits) != 1 || hits[0].After(terminal.At) {
			return span, false, false
		}
		count++
		latestHit = maxTime(latestHit, hits[0])
		if hits[0].Before(span.From) {
			span.From = hits[0]
		}
	}
	if rateBased {
		// Each decayed sample contributes at most one; the published masses bound the minimum observed population.
		failedVolume := restriction.FailureRate * restriction.FailureVolume
		successfulVolume := math.Nextafter(restriction.FailureVolume, 0) - math.Nextafter(failedVolume, math.Inf(1))
		if count == 0 || float64(count) < math.Nextafter(failedVolume, 0) || float64(successCount) < successfulVolume ||
			float64(count+successCount) < math.Nextafter(restriction.FailureVolume, 0) {
			return span, false, false
		}
	} else if count < restriction.FailureCount {
		return span, false, false
	}
	if count == clientCount {
		return span, true, true
	}
	// All possible observed failure samples must fit one actual execution
	// fault window. Multiple candidate nonces are allowed; they establish a
	// common interval, not an invented request ID for the transition.
	for _, window := range c.windows {
		patch, _ := window.Event.Params["patch"].(map[string]any)
		if window.Participant == participant && window.Event.Action == mlFaultAction && patch[emptyExecutionPatch] == true &&
			window.Event.Error == "" && window.Event.EndedAt != nil && window.Span.contains(span.From) && window.Span.contains(latestHit) && window.Graced.contains(span.To) {
			return span, true, false
		}
	}
	return span, false, false
}

// A cut-off can be queued before its attempt terminal (CountRefusal or an
// in-flight deadline). Bound it by all possible launched attempts, including
// terminals rendered later. A client refusal can therefore remain a competing
// cause even if the cut-off has a matching empty-execution window.
func (c *invariantContext) transportRestrictionRange(index penaltyIndex, restriction routingRestriction) (timeSpan, bool, bool) {
	span := timeSpan{From: restriction.At, To: restriction.At}
	if restriction.Model == "" || restriction.At.IsZero() || (restriction.Reason != consecutiveTransportFaults && restriction.Reason != "half_open_probe_failed") {
		return span, false, false
	}
	found := false
	allClient := true
	var clientCount int
	var afterPreviousCutoff bool
	var previousCutoff time.Time
	for _, edge := range c.in.Attribution.Restrictions {
		if edge.Kind == restrictionCutOff && edge.Host == restriction.Host && edge.Model == restriction.Model && edge.At.Before(restriction.At) {
			previousCutoff = maxTime(previousCutoff, edge.At)
		}
	}
	for _, commit := range index.commitsByHost[restriction.Host] {
		requests := index.gatewayRequests[commit.Request]
		if len(requests) != 1 || requests[0].StartedAt.IsZero() || requests[0].Model == "" || index.commitsByNonce[commit.attributionNonce] != 1 {
			return span, false, false
		}
		request := requests[0]
		if request.StartedAt.After(restriction.At) || request.Model != restriction.Model {
			continue
		}
		terminals := index.terminals[commit.attributionNonce]
		if commit.At.IsZero() || len(terminals) != 1 || terminals[0].Request != commit.Request || terminals[0].Host != commit.Host || terminals[0].At.Before(commit.At) {
			return span, false, false
		}
		terminal := terminals[0]
		if terminal.Terminal == "" {
			return span, false, false
		}
		if !terminal.MissedDeadline && terminal.NonceFinished && (terminal.Terminal == terminalWon || terminal.Terminal == "lost" || terminal.Terminal == "empty_stream" || index.neutralClientTerminal(terminal)) {
			continue
		}
		// OnResult handles a truncated stream after the terminal was
		// queued. It is not a CountRefusal (429/503) event.
		if index.truncatedClientTerminal(terminal) && terminal.At.After(restriction.At) {
			continue
		}
		found = true
		if index.truncatedClientTerminal(terminal) {
			clientCount++
			afterPreviousCutoff = afterPreviousCutoff || request.StartedAt.After(previousCutoff)
		} else {
			allClient = false
		}
		if request.StartedAt.Before(span.From) {
			span.From = request.StartedAt
		}
	}
	// A consecutive trip needs at least one potential fault; the actual
	// transition itself establishes that its configured threshold was met.
	// For a renewed half-open trip, an eligible later client is required.
	knownClient := allClient && clientCount > 0 && (restriction.Reason != "half_open_probe_failed" || afterPreviousCutoff)
	return span, found, knownClient
}

func (index penaltyIndex) truncatedClientTerminal(terminal attributionAttempt) bool {
	return index.clientExecutions[terminal.attributionNonce] && terminal.Terminal == "sse_truncated" && !terminal.NonceFinished && !terminal.MissedDeadline && !terminal.ExemptFault && len(index.emptyExecutions[terminal.attributionNonce]) == 0
}

func (index penaltyIndex) neutralClientTerminal(terminal attributionAttempt) bool {
	return index.clientExecutions[terminal.attributionNonce] && terminal.Terminal == "error_stream" && terminal.NonceFinished && !terminal.MissedDeadline
}

// competingClientRefusal reports whether a restriction during a configured fault may instead follow a malformed client request.
func (index penaltyIndex) competingClientRefusal(restriction routingRestriction, span timeSpan) bool {
	if restriction.Request != "" {
		return index.clientByGateway[restriction.Request]
	}
	key := penaltyHostModel{restriction.Host, restriction.Model}
	refusals := index.clientRefusalSpans[key]
	position := sort.Search(len(refusals), func(position int) bool { return refusals[position].From.After(span.To) })
	if position == 0 {
		return false
	}
	consecutive := restriction.Kind == restrictionDeniedCrown || restriction.Reason == consecutiveFailures || restriction.Reason == consecutiveTransportFaults
	if !consecutive {
		return true
	}
	successes := index.successes[key]
	lastRefusal := refusals[position-1].To
	success := sort.Search(len(successes), func(position int) bool { return successes[position].From.After(lastRefusal) })
	return success == len(successes) || !successes[success].To.Before(span.From)
}

// anonymousConsequence reports whether a same-host restriction could still be caused by this client request.
func (index penaltyIndex) anonymousConsequence(host, model string, started time.Time, success time.Time) bool {
	if model == "" {
		restrictions := index.restrictionsByHost[host]
		position, _ := slices.BinarySearchFunc(restrictions, started, func(edge routingRestriction, at time.Time) int { return edge.At.Compare(at) })
		return position < len(restrictions)
	}
	for _, affectedModel := range []string{model, ""} {
		spans := index.consequenceRanges[penaltyHostModel{host, affectedModel}]
		position, _ := slices.BinarySearchFunc(spans, started, func(span timeSpan, at time.Time) int { return span.To.Compare(at) })
		if position < len(spans) && (affectedModel == "" || success.IsZero() || !success.Before(spans[position].From)) {
			return true
		}
	}
	return false
}

func (index penaltyIndex) requestFor(fault observedMLFault) (RequestResult, string) {
	requests := index.requests[fault.Request]
	if fault.Request == "" || len(requests) != 1 {
		return RequestResult{}, "missing or ambiguous client request"
	}
	request := requests[0]
	if request.GatewayRequestID == "" || index.gateway[request.GatewayRequestID] != 1 {
		return request, "missing or ambiguous gateway request ID"
	}
	return request, ""
}

func (c *invariantContext) faultAttempt(index penaltyIndex, request RequestResult, fault observedMLFault, validating bool) (attributionAttempt, string) {
	if fault.Seed == nil || *fault.Seed <= 0 || fault.StartedAt.IsZero() || fault.At.Before(fault.StartedAt) || fault.At.After(c.in.Attribution.CapturedAt) ||
		request.StartedAt.IsZero() || fault.StartedAt.Before(request.StartedAt) || fault.Error != "" {
		return attributionAttempt{}, "incomplete ML fault record"
	}
	participant := c.hostToPart[index.nodes[fault.Node]]
	if participant == "" {
		return attributionAttempt{}, "ML node has no participant binding"
	}
	seed := strconv.Itoa(*fault.Seed)
	var matches []attributionAttempt
	for _, attempt := range index.commits[request.GatewayRequestID] {
		if attempt.Nonce == seed {
			matches = append(matches, attempt)
		}
	}
	if len(matches) != 1 || !matches[0].attributionNonce.valid() || index.commitsByNonce[matches[0].attributionNonce] != 1 {
		return attributionAttempt{}, "missing or ambiguous escrow/nonce for the ML seed"
	}
	attempt := matches[0]
	executor := c.attributionParticipant(attempt.Host)
	if executor == "" || attempt.At.IsZero() || (!validating && fault.Upstream != request.GatewayRequestID) ||
		(validating && executor == participant) || (!validating && executor != participant) {
		return attributionAttempt{}, "ML node, executor or dispatch time does not match the attempt"
	}
	return attempt, ""
}

// escrowInferences returns the current or final inference list, falling back to the last live read.
func (c *invariantContext) escrowInferences(escrow string) (map[string]DebugInference, bool) {
	if inferences, ok := c.in.Attribution.SealedInferences[escrow]; ok && c.in.Attribution.InferenceReads[escrow].Sealed {
		return inferences, false
	}
	if inferences, ok := c.in.Attribution.CurrentInferences[escrow]; ok {
		return inferences, false
	}
	if inferences, ok := c.in.Inferences[escrow]; ok {
		return inferences, false
	}
	return c.in.LastLiveInferences[escrow], true
}

func (index penaltyIndex) settlementSlot(key attributionNonce, slot uint32) (ledgerface.SettleHostStatView, string) {
	if index.settlementError != "" {
		return ledgerface.SettleHostStatView{}, index.settlementError
	}
	settlements := index.settlements[key.Escrow]
	nonce, err := strconv.ParseUint(key.Nonce, 10, 64)
	if err != nil || len(settlements) != 1 || settlements[0].Nonce < nonce {
		return ledgerface.SettleHostStatView{}, "no unique settlement covering the nonce"
	}
	escrows := index.escrows[key.Escrow]
	if len(escrows) != 1 || !escrows[0].Settled {
		return ledgerface.SettleHostStatView{}, "escrow settlement state unavailable"
	}
	rows := index.settledSlots[penaltySlotKey{key.Escrow, slot}]
	if len(rows) != 1 {
		return ledgerface.SettleHostStatView{}, "missing or duplicate executor settlement rows"
	}
	return rows[0], ""
}

const currentPenaltyQuorumUnavailable = "current state not signed by a quorum at the inference nonce"

func (c *invariantContext) livePenaltySlot(index penaltyIndex, key attributionNonce, slot uint32) (row ledgerface.SettleHostStatView, problem string) {
	read, present := c.in.Attribution.InferenceReads[key.Escrow]
	if present && read.Error == currentPenaltyQuorumUnavailable && !read.Sealed && !read.At.IsZero() && !read.At.Before(c.in.Attribution.CapturedAt) {
		return c.observedLivePenaltySlot(index, key, slot)
	}
	if !present || read.Error != "" || read.At.IsZero() {
		return ledgerface.SettleHostStatView{}, "current inference read unavailable"
	}
	if read.Current != nil {
		if read.At.Before(c.in.Attribution.CapturedAt) {
			return ledgerface.SettleHostStatView{}, "signed state read precedes attribution cutoff"
		}
		return read.Current.slot(read.Nonce, slot)
	}
	slotKey := penaltySlotKey{key.Escrow, slot}
	if evidence, present := index.liveSlots[slotKey]; present {
		return evidence.row, evidence.problem
	}
	defer func() { index.liveSlots[slotKey] = liveSlotEvidence{row: row, problem: problem} }()
	var matching []HostSlotStats
	participants := map[string]HostSlotStats{}
	var group []HostSlot
	var stateRoot string
	for _, sample := range index.liveSamples[key.Escrow] {
		if sample.EscrowID != key.Escrow || sample.Nonce != read.Nonce || sample.Error != "" || sample.HostStats == nil {
			continue
		}
		row, ok := sample.HostStats[strconv.FormatUint(uint64(slot), 10)]
		root, rootErr := hex.DecodeString(sample.StateRoot)
		if !ok || sample.Participant == "" || rootErr != nil || len(root) != 32 {
			continue
		}
		if stateRoot == "" {
			stateRoot = sample.StateRoot
		} else if sample.StateRoot != stateRoot {
			return ledgerface.SettleHostStatView{}, "current slot state roots disagree"
		}
		if previous, present := participants[sample.Participant]; present {
			if previous != row {
				return ledgerface.SettleHostStatView{}, "current slot stats disagree"
			}
			continue
		}
		if c.hostToPart[sample.Host] != sample.Participant || len(sample.Group) == 0 {
			continue
		}
		if group == nil {
			group = append([]HostSlot(nil), sample.Group...)
			slices.SortFunc(group, func(left, right HostSlot) int { return cmp.Compare(left.SlotID, right.SlotID) })
		}
		candidate := append([]HostSlot(nil), sample.Group...)
		slices.SortFunc(candidate, func(left, right HostSlot) int { return cmp.Compare(left.SlotID, right.SlotID) })
		if !slices.Equal(group, candidate) {
			return ledgerface.SettleHostStatView{}, "current slot group assignments disagree"
		}
		participants[sample.Participant] = row
		matching = append(matching, row)
	}
	// Match every slot against the same committed nonce; one host's divergent view cannot prove absence of penalties.
	observedSlots := 0
	for position, member := range group {
		if position > 0 && member.SlotID == group[position-1].SlotID {
			return ledgerface.SettleHostStatView{}, "duplicate slot in current group"
		}
		if _, present := participants[member.ValidatorAddress]; present {
			observedSlots++
		}
	}
	if len(group) == 0 || observedSlots < len(group)*2/3+1 {
		return ledgerface.SettleHostStatView{}, "current slot stats unavailable from a quorum"
	}
	for _, row := range matching {
		if row != matching[0] {
			return ledgerface.SettleHostStatView{}, "current slot stats disagree"
		}
	}
	return ledgerface.SettleHostStatView{SlotID: slot, Cost: matching[0].Cost, Missed: matching[0].Missed, Invalid: matching[0].Invalid}, ""
}

// A resident gateway can advance its heartbeat nonce ahead of signatures. The
// diagnostic list is still usable for penalty attribution when independent host
// observations cover every inference in it and agree on the executor counters.
// This evidence establishes the penalty accounting, not an exact signed state root.
func (c *invariantContext) observedLivePenaltySlot(index penaltyIndex, key attributionNonce, slot uint32) (row ledgerface.SettleHostStatView, problem string) {
	slotKey := penaltySlotKey{key.Escrow, slot}
	if evidence, present := index.liveSlots[slotKey]; present {
		return evidence.row, evidence.problem
	}
	defer func() { index.liveSlots[slotKey] = liveSlotEvidence{row: row, problem: problem} }()
	inferences, lastLive := c.escrowInferences(key.Escrow)
	if lastLive || len(inferences) == 0 {
		return row, "current inference evidence unavailable"
	}
	var maxNonce uint64
	for id := range inferences {
		nonce, err := strconv.ParseUint(id, 10, 64)
		if err != nil || nonce == 0 {
			return row, "invalid current inference nonce"
		}
		maxNonce = max(maxNonce, nonce)
	}
	for nonce, count := range index.commitsByNonce {
		if nonce.Escrow == key.Escrow {
			if _, present := inferences[nonce.Nonce]; !present || count != 1 {
				return row, "current inference list does not cover committed attempts"
			}
		}
	}
	// Use only each participant's latest successful shard observation that
	// covers the complete inference list. Different heartbeat nonces are fine;
	// differences in actual slot counters or group membership are not.
	latest := map[string]HostStatsSample{}
	for _, sample := range c.in.HostStats {
		if sample.Kind != "shard" || sample.At.IsZero() || sample.EscrowID != key.Escrow || sample.Nonce < maxNonce || sample.Error != "" || sample.HostStats == nil || sample.Participant == "" || c.hostToPart[sample.Host] != sample.Participant || len(sample.Group) == 0 {
			continue
		}
		if previous, present := latest[sample.Participant]; !present || sample.At.After(previous.At) {
			latest[sample.Participant] = sample
		}
	}
	var group []HostSlot
	var agreed HostSlotStats
	matching := map[string]bool{}
	for participant, sample := range latest {
		stats, present := sample.HostStats[strconv.FormatUint(uint64(slot), 10)]
		if !present {
			return row, "missing current executor slot stats"
		}
		candidate := append([]HostSlot(nil), sample.Group...)
		slices.SortFunc(candidate, func(left, right HostSlot) int { return cmp.Compare(left.SlotID, right.SlotID) })
		if group == nil {
			group, agreed = candidate, stats
		} else if !slices.Equal(group, candidate) || agreed != stats {
			return row, "current host slot observations disagree"
		}
		matching[participant] = true
	}
	var observedSlots int
	var executorPresent bool
	for position, member := range group {
		if member.ValidatorAddress == "" || position > 0 && group[position-1].SlotID == member.SlotID {
			return row, "invalid current slot group"
		}
		if matching[member.ValidatorAddress] {
			observedSlots++
		}
		executorPresent = executorPresent || member.SlotID == slot
	}
	if len(group) == 0 || !executorPresent || observedSlots < len(group)*2/3+1 {
		return row, "current slot stats unavailable from a quorum"
	}
	totals := index.slots[slotKey]
	if totals.malformed || totals.overflow || totals.open || totals.cost != agreed.Cost || totals.missed != agreed.Missed || totals.invalid != agreed.Invalid {
		return row, "current host slot observations do not reconcile with the inference list"
	}
	return ledgerface.SettleHostStatView{SlotID: slot, Cost: agreed.Cost, Missed: agreed.Missed, Invalid: agreed.Invalid}, ""
}

func (c *invariantContext) judgePenaltyNonce(index penaltyIndex, result *penaltyResult, attempt attributionAttempt, replay, executionRefusal bool) bool {
	key := attempt.attributionNonce
	if index.negative[key] {
		result.Violations = append(result.Violations, key.String()+": negative validation published")
	}
	inferences, lastLive := c.escrowInferences(key.Escrow)
	record, present := inferences[key.Nonce]
	slot, err := strconv.ParseUint(attempt.Slot, 10, 32)
	if !present || !key.valid() || err != nil || record.ExecutorSlot != uint32(slot) || index.commitsByNonce[key] != 1 {
		result.Unavailable = append(result.Unavailable, key.String()+": missing inference or mismatched executor slot")
		return false
	}
	if record.VotesInvalid != 0 {
		result.Violations = append(result.Violations, key.String()+": applied negative validation")
	}
	if record.Status == statusChallenged || record.Status == statusInvalidated {
		result.Violations = append(result.Violations, key.String()+": "+record.Status)
		return false
	}
	read := c.in.Attribution.InferenceReads[key.Escrow]
	sealed := !lastLive && read.Sealed
	observedResident := !replay && !lastLive && !sealed && len(index.settlements[key.Escrow]) == 0 && (read.Error == currentPenaltyQuorumUnavailable || read.Error == "" && read.Current != nil)
	if read.Error != "" && !observedResident || !lastLive && read.At.IsZero() {
		result.Unavailable = append(result.Unavailable, key.String()+": current inference evidence unavailable")
		return false
	}
	var row ledgerface.SettleHostStatView
	var problem string
	if replay || lastLive || sealed || len(index.settlements[key.Escrow]) > 0 {
		row, problem = index.settlementSlot(key, record.ExecutorSlot)
	} else {
		row, problem = c.livePenaltySlot(index, key, record.ExecutorSlot)
	}
	if problem != "" {
		result.Unavailable = append(result.Unavailable, key.String()+": "+problem)
		return false
	}
	if sealed && read.Nonce != index.settlements[key.Escrow][0].Nonce {
		result.Unavailable = append(result.Unavailable, key.String()+": sealed inference nonce does not match settlement")
		return false
	}
	totals := index.slots[penaltySlotKey{key.Escrow, record.ExecutorSlot}]
	if totals.malformed {
		result.Unavailable = append(result.Unavailable, key.String()+": invalid slot inference evidence")
		return false
	}
	if totals.overflow {
		result.Unavailable = append(result.Unavailable, key.String()+": slot cost arithmetic overflow")
		return false
	}
	if row.Missed > totals.missed || row.Invalid != totals.invalid || observedResident && row.Missed != totals.missed {
		result.Unavailable = append(result.Unavailable, key.String()+": settlement penalties disagree with observed inferences")
		return false
	}
	if !sealed && !observedResident && (row.Missed != 0 || row.Invalid != 0) {
		result.Unavailable = append(result.Unavailable, key.String()+": nonfinal inference status with aggregate penalties")
		return false
	}
	switch record.Status {
	case statusTimedOut:
		if row.Missed != 0 {
			if row.Missed == totals.missed && (sealed || observedResident && !totals.open) {
				message := key.String() + ": timed_out with a miss"
				terminals := index.terminals[key]
				if executionRefusal && !replay && len(terminals) == 1 && index.truncatedClientTerminal(terminals[0]) {
					result.addKnownClientViolation(message)
				} else {
					result.Violations = append(result.Violations, message)
				}
			} else {
				result.Unavailable = append(result.Unavailable, key.String()+": timed_out with ambiguous miss attribution")
			}
			return false
		}
		if replay {
			result.Violations = append(result.Violations, key.String()+": no executor credit after timeout")
			return false
		}
	case statusPending, statusStarted:
		if replay || sealed || !lastLive {
			result.Unavailable = append(result.Unavailable, key.String()+": inference status "+record.Status)
			return false
		}
	case statusFinished, statusValidated:
	default:
		result.Unavailable = append(result.Unavailable, key.String()+": inference status "+record.Status)
		return false
	}
	if !replay {
		return true
	}
	if record.ActualCost == 0 {
		result.Violations = append(result.Violations, key.String()+": no executor credit")
		return false
	}
	if row.Cost < totals.cost && (sealed || row.Missed == 0 && row.Invalid == 0) {
		result.Violations = append(result.Violations, fmt.Sprintf("%s: executor slot %d settled cost %d, want %d", key, record.ExecutorSlot, row.Cost, totals.cost))
		return false
	}
	if sealed && !totals.open && row.Cost != totals.cost {
		result.Violations = append(result.Violations, fmt.Sprintf("%s: executor slot %d settled cost %d, want %d", key, record.ExecutorSlot, row.Cost, totals.cost))
		return false
	}
	if !sealed || totals.open || row.Cost != totals.cost {
		result.Unavailable = append(result.Unavailable, key.String()+": settlement credit cannot be attributed from the incomplete inference list")
		return false
	}
	return true
}

func evalClientErrorAnswered4xx(c *invariantContext) ([]AssertionResult, any) {
	const expected = "ML 400/422 returns the corresponding HTTP status without penalizing any attempt of the request"
	result := penaltyResult{Unavailable: c.penaltySources(true, true)}
	if len(result.Unavailable) > 0 {
		return result.check(c, clientErrorAnswered4xx, expected)
	}
	index := newPenaltyIndex(c)
	if !slices.Contains(c.in.Settings.Checks, quarantineOnlyInFaultWindows) {
		for restriction := range index.knownClientRestrictions {
			result.addKnownClientViolation(fmt.Sprintf("%s %s at %s: client refusal left nonce open and counted as a routing fault", restriction.Host, restriction.Kind, restriction.At.Format("15:04:05.000")))
		}
	}
	statuses := map[string]int{}
	refusals := map[string]map[attributionNonce]bool{}
	validations := map[string][]attributionNonce{}
	for _, fault := range c.in.Attribution.Faults {
		if fault.Kind != mockopenai.FaultKindClient {
			continue
		}
		label := fault.Node + "/" + fault.Request
		if fault.Status != http.StatusBadRequest && fault.Status != http.StatusUnprocessableEntity {
			result.Unavailable = append(result.Unavailable, label+": missing ML 400/422")
			continue
		}
		if previous := statuses[fault.Request]; previous != 0 && previous != fault.Status {
			result.Violations = append(result.Violations, label+": retries received different ML refusals")
		}
		statuses[fault.Request] = fault.Status
		request, problem := index.requestFor(fault)
		if problem != "" {
			result.Unavailable = append(result.Unavailable, label+": "+problem)
			continue
		}
		if c.in.ClientErrorsEnabled && request.ClientRefusalStatus != fault.Status {
			result.Unavailable = append(result.Unavailable, label+": observed refusal does not match the selected client prompt")
		}
		validating := mockopenai.IsValidationRequestID(fault.Upstream, fault.Seed)
		attempt, problem := c.faultAttempt(index, request, fault, validating)
		if problem != "" && !validating {
			// An empty-sentinel retry has no enforced tokens or hot-path validation ID.
			validationAttempt, retryProblem := c.faultAttempt(index, request, fault, true)
			terminals := index.terminals[validationAttempt.attributionNonce]
			if retryProblem == "" && fault.Upstream == "" && len(terminals) == 1 && terminals[0].At.Before(fault.StartedAt) {
				attempt, problem, validating = validationAttempt, "", true
			}
		}
		if problem != "" {
			result.Unavailable = append(result.Unavailable, label+": "+problem)
			continue
		}
		if validating {
			validations[fault.Request] = append(validations[fault.Request], attempt.attributionNonce)
			continue
		}
		if refusals[fault.Request] == nil {
			refusals[fault.Request] = map[attributionNonce]bool{}
		}
		refusals[fault.Request][attempt.attributionNonce] = true
	}
	independentFaults := map[attributionNonce]bool{}
	for _, fault := range c.in.Attribution.Faults {
		if fault.Kind != mockopenai.FaultKindEmptyExecution || len(refusals[fault.Request]) == 0 {
			continue
		}
		request, problem := index.requestFor(fault)
		if problem != "" {
			continue
		}
		attempt, problem := c.faultAttempt(index, request, fault, false)
		if problem == "" {
			independentFaults[attempt.attributionNonce] = true
		}
	}
	for requestID, keys := range validations {
		for _, key := range keys {
			if !refusals[requestID][key] {
				result.Unavailable = append(result.Unavailable, key.String()+": sentinel validation lacks matching execution refusal")
			}
		}
	}
	cohorts := map[int]bool{}
	for _, request := range c.in.Requests {
		if request.ClientRefusalStatus == mockopenai.NoClientFaultStatus || request.Outcome == requestDropped {
			continue
		}
		if len(refusals[request.RequestID]) == 0 || statuses[request.RequestID] != request.ClientRefusalStatus {
			result.Unavailable = append(result.Unavailable, request.RequestID+": selected client refusal has no matching ML execution evidence")
		}
	}
	for requestID, status := range statuses {
		if len(refusals[requestID]) == 0 {
			result.Unavailable = append(result.Unavailable, requestID+": no matching execution refusal")
			continue
		}
		request := index.requests[requestID][0]
		cohorts[status] = true
		result.Observed++
		if request.Status != status {
			message := fmt.Sprintf("%s: client HTTP %d after ML HTTP %d", requestID, request.Status, status)
			if status == http.StatusUnprocessableEntity && request.Status == http.StatusServiceUnavailable && len(refusals[requestID]) == len(index.commits[request.GatewayRequestID]) {
				result.addKnownClientViolation(message)
			} else {
				result.Violations = append(result.Violations, message)
			}
		}
		for _, restriction := range index.restrictionsByRequest[request.GatewayRequestID] {
			if !slices.ContainsFunc(index.commits[request.GatewayRequestID], func(attempt attributionAttempt) bool {
				return attempt.attributionNonce == restriction.attributionNonce && attempt.Host == restriction.Host
			}) {
				result.Unavailable = append(result.Unavailable, requestID+": restriction lacks unique committed attempt")
			}
		}
		for _, attempt := range index.commits[request.GatewayRequestID] {
			terminal := index.terminals[attempt.attributionNonce]
			if len(terminal) != 1 || terminal[0].Request != attempt.Request || terminal[0].Host != attempt.Host || attempt.At.IsZero() || terminal[0].At.IsZero() || terminal[0].At.Before(attempt.At) {
				result.Unavailable = append(result.Unavailable, attempt.attributionNonce.String()+": missing or ambiguous attempt terminal")
				continue
			}
			executionRefusal := refusals[requestID][attempt.attributionNonce]
			independent := independentFaults[attempt.attributionNonce]
			if independent {
				result.Unavailable = append(result.Unavailable, attempt.attributionNonce.String()+": execution fault and malformed prompt have competing causes")
			}
			for _, restriction := range index.restrictionsByRequest[request.GatewayRequestID] {
				if restriction.attributionNonce != attempt.attributionNonce || restriction.Host != attempt.Host {
					continue
				}
				if independent || !executionRefusal && restriction.Kind == restrictionBlocked {
					independent = true
					result.Unavailable = append(result.Unavailable, attempt.attributionNonce.String()+": independently divergent attempt cannot attribute client penalties")
					continue
				}
				result.Violations = append(result.Violations, attempt.attributionNonce.String()+": "+restriction.Kind)
			}
			if !independent {
				c.judgePenaltyNonce(index, &result, attempt, false, executionRefusal)
			}
			// Consequences without a request ID can appear after the terminal; an intervening success bounds consecutive strike causality.
			successes := index.successes[penaltyHostModel{attempt.Host, request.Model}]
			firstSuccess := sort.Search(len(successes), func(position int) bool { return successes[position].From.After(terminal[0].At) })
			var success time.Time
			if firstSuccess < len(successes) {
				success = successes[firstSuccess].To
			}
			if index.anonymousConsequence(attempt.Host, request.Model, request.StartedAt, success) {
				result.Unavailable = append(result.Unavailable, attempt.attributionNonce.String()+": concurrent restriction has no request ID")
			}
		}
	}
	for _, status := range c.in.ExpectedClientRefusalStatuses {
		if !cohorts[status] {
			result.Unavailable = append(result.Unavailable, fmt.Sprintf("no attributable client HTTP %d refusal cohort", status))
		}
	}
	return result.check(c, clientErrorAnswered4xx, expected)
}

func evalReplayFaultGivesNoVote(c *invariantContext) ([]AssertionResult, any) {
	const expected = "replay fault produces no negative vote or adverse state and the executor is credited in settlement"
	result := penaltyResult{Unavailable: c.penaltySources(true, true)}
	if len(result.Unavailable) > 0 {
		return result.check(c, replayFaultGivesNoVote, expected)
	}
	index := newPenaltyIndex(c)
	hits := map[string]bool{}
	seen := map[attributionNonce]bool{}
	for _, fault := range c.in.Attribution.Faults {
		if fault.Kind != mockopenai.FaultKindReplay {
			continue
		}
		label := fault.Node + "/" + fault.Request
		if !observedReplayFault(fault) || fault.Error != "" || fault.Seed == nil || *fault.Seed <= 0 || fault.StartedAt.IsZero() || fault.At.Before(fault.StartedAt) || fault.At.After(c.in.Attribution.CapturedAt) || index.nodes[fault.Node] == "" {
			result.Unavailable = append(result.Unavailable, label+": no observed replay fault outcome")
			continue
		}
		var windows []EventRecord
		for _, window := range c.windows {
			if window.Event.Target == fault.Node && replayEventMode(window.Event) == fault.Mode &&
				window.Event.Error == "" && window.Event.EndedAt != nil && window.Span.contains(fault.StartedAt) {
				windows = append(windows, window.Event)
			}
		}
		if len(windows) != 1 {
			result.Unavailable = append(result.Unavailable, label+": missing or ambiguous replay fault window")
			continue
		}
		if fault.GatewayProbe {
			if fault.Request != "" {
				result.Unavailable = append(result.Unavailable, label+": probe carries a client request marker")
				continue
			}
			result.Probes++
			continue
		}
		request, problem := index.requestFor(fault)
		if problem != "" {
			result.Unavailable = append(result.Unavailable, label+": "+problem)
			continue
		}
		attempt, problem := c.faultAttempt(index, request, fault, true)
		if problem != "" {
			result.Unavailable = append(result.Unavailable, label+": "+problem)
			continue
		}
		hits[windows[0].ID] = true
		if seen[attempt.attributionNonce] {
			continue
		}
		seen[attempt.attributionNonce] = true
		result.Observed++
		c.judgePenaltyNonce(index, &result, attempt, true, false)
	}
	for _, event := range c.in.Events {
		if replayEventMode(event) != mockopenai.ReplayFaultDisabled && !hits[event.ID] {
			result.Unavailable = append(result.Unavailable, event.ID+": no attributable replay fault")
		}
	}
	return result.check(c, replayFaultGivesNoVote, expected)
}

func observedReplayFault(fault observedMLFault) bool {
	switch fault.Mode {
	case mockopenai.ReplayFaultDelay:
		return fault.Status == http.StatusGatewayTimeout
	case mockopenai.ReplayFaultDisconnect:
		return fault.Status == mockopenai.NoClientFaultStatus
	case mockopenai.ReplayFaultHTTP503:
		return fault.Status == http.StatusServiceUnavailable
	default:
		return false
	}
}
