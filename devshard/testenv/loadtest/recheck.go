package loadtest

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"devshard/testenv/mockchain/ledgerface"
)

const (
	runInputsFile = "run-inputs.json"
	notSaved      = "not saved by this run (no run-inputs.json)"
)

// RunInputs is what the checks read from the live stack after the workload. A run saves it to
// run-inputs.json, so EvaluateSavedRun judges the run directory again without a stack.
type RunInputs struct {
	RunError string `json:"run_error,omitempty"`
	// Started is the workload start the invariants and the ghost-rate fault windows are planned against.
	Started            time.Time          `json:"started"`
	Hosts              []InvariantHost    `json:"hosts"`
	Allocations        map[string]uint64  `json:"allocations"`
	InitialEscrowIDs   []string           `json:"initial_escrow_ids"`
	CurrentEscrowIDs   []string           `json:"current_escrow_ids"`
	CurrentEscrowError string             `json:"current_escrow_error,omitempty"`
	Orphans            *orphanPoll        `json:"orphans"`
	Burns              []gatewayBurn      `json:"burns"`
	Accounting         *AccountingReport  `json:"accounting"`
	AccountingError    string             `json:"accounting_error,omitempty"`
	Invariants         *invariantEndState `json:"invariants"`
	// ChainLedger is the run-summary spend source when Invariants did not read the chain.
	ChainLedger *chainLedger `json:"chain_ledger,omitempty"`
}

// invariantEndState is what the invariants read once after drain, from the stack and the logs.
// Nil fields were not read; the evaluators report them as unavailable.
type invariantEndState struct {
	Attribution *attributionEvidence `json:"attribution,omitempty"`
	// MetricsBytes is the prefix of metrics.jsonl the evaluation reads; the collector appends after it.
	MetricsBytes       int64                                `json:"metrics_bytes"`
	SettlementDisabled map[string]bool                      `json:"settlement_disabled"`
	ReconcileTicks     map[string][]time.Time               `json:"reconcile_ticks"`
	Devshards          []GatewayDevshard                    `json:"devshards"`
	Inferences         map[string]map[string]DebugInference `json:"inferences"`
	// PendingSettleFrom is when the pending poller turned from its schedule to settle polls after drain.
	PendingSettleFrom time.Time `json:"pending_settle_from,omitzero"`
	// LastLiveInferences is the last list the pending poller read for each escrow Inferences lacks, such as one settled and pruned before drain.
	LastLiveInferences map[string]map[string]DebugInference `json:"last_live_inferences,omitempty"`
	SettleTxs          []ledgerface.TxView                  `json:"settle_txs"`
	Escrows            []ledgerface.EscrowView              `json:"escrows"`
	ChainError         string                               `json:"chain_error,omitempty"`
	Leases             []LeaseCount                         `json:"leases"`
	LeasesError        string                               `json:"leases_error,omitempty"`
	LeaseExcluded      map[string]string                    `json:"lease_excluded"`
	EscrowMissing      []string                             `json:"escrow_missing"`
	DidNotCompress     int                                  `json:"did_not_compress"`
	PayloadFiles       map[string]PayloadFileStats          `json:"payload_files"`
}

func writeRunInputs(dir string, inputs RunInputs) error {
	body, err := json.Marshal(inputs)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, runInputsFile), append(body, '\n'), 0o644)
}

// EvaluateSavedRun judges every check of a saved run again from its directory, without a stack,
// and rewrites its assertions.json and invariants.json. A run without run-inputs.json is judged
// from what its other files hold; the notes name what could not be recomputed. history is the
// check history file; empty means check-history.json beside dir.
func EvaluateSavedRun(dir string, strictXFail bool, history string) (bool, []string, error) {
	checks, notes, err := recheckRun(dir, strictXFail, history)
	if err != nil {
		return false, notes, err
	}
	var verdict error
	if failures := failedChecks(checks); len(failures) > 0 {
		verdict = &assertionFailures{Checks: failures}
	}
	return verdict == nil, notes, writeAssertions(dir, checks, verdict)
}

// recheckRun is the one evaluation both the live run and EvaluateSavedRun use: it reads the
// scenario, the inputs and the artifacts back from dir.
func recheckRun(dir string, strictXFail bool, history string) ([]AssertionResult, []string, error) {
	scenario, err := LoadScenario(filepath.Join(dir, "run.yaml"))
	if err != nil {
		return nil, nil, err
	}
	var summary Summary
	if err := readReportArtifact(dir, "summary.json", true, &summary); err != nil {
		return nil, nil, err
	}
	var events []EventRecord
	if err := readReportArtifact(dir, "events.json", false, &events); err != nil {
		return nil, nil, err
	}
	var inputs RunInputs
	var notes []string
	if _, err := os.Stat(filepath.Join(dir, runInputsFile)); errors.Is(err, os.ErrNotExist) {
		inputs, notes = legacyRunInputs(dir, scenario, summary)
	} else if err := readReportArtifact(dir, runInputsFile, true, &inputs); err != nil {
		return nil, nil, err
	}
	checks, err := evaluateRun(dir, scenario, summary, events, inputs, strictXFail)
	if err != nil || inputs.Started.IsZero() {
		return checks, notes, err
	}
	if history == "" {
		history = defaultCheckHistory(dir)
	}
	key := historyKey{Scenario: scenario.Scenario}
	if marked, err := recordCheckHistory(history, key, dir, inputs.Started, checks); err != nil {
		notes = append(notes, fmt.Sprintf("check history %s: %v", history, err))
	} else {
		checks = marked
	}
	return checks, notes, nil
}

func evaluateRun(dir string, scenario Scenario, summary Summary, events []EventRecord, inputs RunInputs, strictXFail bool) ([]AssertionResult, error) {
	checks := assertRun(scenario, summary, inputs, events)
	if inputs.RunError != "" {
		checks = append(checks, AssertionResult{Name: "run.completed", Expected: "workload and final collection completed without interruption", Actual: inputs.RunError, Passed: false})
	}
	checks = append(checks, eventAssertions(events)...)
	if accountingEnabled(scenario.Assertions.Accounting) {
		if inputs.Accounting == nil {
			checks = append(checks, AssertionResult{Name: "accounting.snapshot", Expected: "final accounting snapshot and target participant available", Actual: "unavailable", Details: inputs.AccountingError})
		} else {
			checks = append(checks, accountingAssertions(scenario.Assertions.Accounting, *inputs.Accounting)...)
		}
	}
	if scenario.Assertions.Invariants.Enabled {
		invariantChecks, err := evaluateRunInvariants(dir, scenario, events, inputs)
		if err != nil {
			return nil, err
		}
		checks = append(checks, invariantChecks...)
	}
	if len(scenario.Cases) > 0 {
		checks = markKnownBugs(checks, scenario.Cases, strictXFail)
	}
	return checks, nil
}

func evaluateRunInvariants(dir string, scenario Scenario, events []EventRecord, inputs RunInputs) ([]AssertionResult, error) {
	end := inputs.Invariants
	if end == nil {
		end = &invariantEndState{DidNotCompress: -1, ChainError: notSaved, LeasesError: notSaved}
	}
	in := InvariantInputs{
		Attribution: end.Attribution, PlannedEvents: scenario.TimelineEvents(), ClientErrorsEnabled: scenario.Topology.MockML.ClientErrors,
		Started: inputs.Started, Workload: scenario.Duration(), Settings: resolveInvariantSettings(scenario), Hosts: inputs.Hosts,
		NodeHosts: map[string]string{}, Events: events, Burns: inputs.Burns, ChainMaxNonce: scenario.Topology.Chain.MaxNonce,
		PendingSettleFrom: end.PendingSettleFrom, SettlementDisabled: end.SettlementDisabled, ReconcileTicks: end.ReconcileTicks, Devshards: end.Devshards, Inferences: end.Inferences,
		SettleTxs: end.SettleTxs, Escrows: end.Escrows, ChainError: end.ChainError, Leases: end.Leases, LeasesError: end.LeasesError,
		LeaseExcluded: end.LeaseExcluded, EscrowMissing: end.EscrowMissing, DidNotCompress: end.DidNotCompress, PayloadFiles: end.PayloadFiles,
		LastLiveInferences: end.LastLiveInferences,
	}
	for _, node := range scenario.Topology.MockML.Nodes {
		in.NodeHosts[node.Name] = node.Host
	}
	var err error
	if in.Requests, err = readLadderRequests(filepath.Join(dir, "requests.jsonl")); err != nil {
		return nil, fmt.Errorf("read requests.jsonl: %w", err)
	}
	if in.ClientErrorsEnabled {
		reconstructClientRefusals(scenario, in.Requests)
		in.ExpectedClientRefusalStatuses = expectedClientRefusalStatuses(scenario)
	}
	in.Accounting = readSamples[AccountingSnapshot](dir, "accounting-snapshots.jsonl")
	in.Pending = readSamples[PendingSample](dir, "pending.jsonl")
	in.HostStats = readSamples[HostStatsSample](dir, "host-stats.jsonl")
	if in.Attribution != nil && collectPenaltyEvidence(in.Settings.Checks) {
		// Evaluation is repeatable and never mutates the saved input evidence.
		evidence := *in.Attribution
		in.Attribution = &evidence
		if err := evidence.restoreWithholdingEvidence(filepath.Join(dir, "compose.log"), in.NodeHosts); err != nil {
			evidence.LogError = strings.TrimSpace(evidence.LogError + " " + err.Error())
		}
		if inputs.RunError != "" {
			evidence.CaptureError = strings.TrimSpace(evidence.CaptureError + " workload or collection failed: " + inputs.RunError)
		}
		in.DapiHosts, err = readSamplesStrict[DapiHostSample](dir, "dapi-host-stats.jsonl")
		if err == nil {
			path := filepath.Join(dir, "dapi-host-stats.jsonl")
			if info, statErr := os.Stat(path); statErr != nil {
				err = statErr
			} else if size, sizeErr := completeLinesSize(path); sizeErr != nil {
				err = sizeErr
			} else if size == 0 || size != info.Size() {
				err = fmt.Errorf("DAPI artifact has no complete final record or is truncated")
			}
		}
		if err != nil {
			evidence.BindingError = err.Error()
		}
	} else {
		in.DapiHosts = readSamples[DapiHostSample](dir, "dapi-host-stats.jsonl")
	}
	if in.Metrics, err = readMetricsSamplesUpTo(dir, end.MetricsBytes); err != nil {
		log.Printf("loadtest: invariants read metrics.jsonl: %v", err)
		if in.Attribution != nil {
			in.Attribution.MetricsError = err.Error()
		}
	}
	if evidence := in.Attribution; evidence != nil {
		if end.MetricsBytes <= 0 {
			evidence.MetricsError = "no saved metrics prefix boundary"
		}
		if evidence.FinalMetrics != nil {
			in.Metrics = append(in.Metrics, *evidence.FinalMetrics)
		}
		in.Metrics = append(in.Metrics, evidence.FinalHostMetrics...)
		if evidence.BarrierRequest != "" && evidence.VotesComplete {
			if err := publicationProcessError(in); err != "" {
				evidence.VoteError = err
				evidence.VotesComplete = false
			}
		}
		if evidence.FinalDapi != nil {
			in.DapiHosts = append(in.DapiHosts, *evidence.FinalDapi)
		}
	}
	checks, report := evaluateInvariants(in)
	log.Printf("loadtest: stage=harness_health stalls=%d invalid_fraction=%s invalid_checks=%d", len(report.Health.Stalls), formatInvalidFraction(report.Health.InvalidFraction), len(report.Health.InvalidChecks))
	for _, stall := range report.Health.Stalls {
		log.Printf("loadtest: harness stall %s %s..%s gap=%s period=%s", stall.Source, stall.From.Format(time.RFC3339), stall.To.Format(time.RFC3339), stall.Gap, stall.Period)
	}
	if err := writeInvariantReport(dir, report); err != nil {
		log.Printf("loadtest: write invariants.json: %v", err)
	}
	return checks, nil
}

// Host publication counters are meaningful only in a single observed process lifetime through the judged cutoff.
func publicationProcessError(in InvariantInputs) string {
	const identity = "process_start_time_seconds"
	samples := sortedMetrics(in.Metrics)
	for _, host := range in.Hosts {
		var first, last time.Time
		var previous map[string]float64
		for _, sample := range samples {
			if sample.Target != host.ID+"/devshardd" {
				continue
			}
			if start, ok := sample.Values[identity]; !ok || start <= 0 {
				if !sample.At.Before(in.Started) {
					return host.ID + ": host process identity unavailable"
				}
				continue
			}
			if previous != nil && processChanged(previous, sample.Values) {
				return host.ID + ": host process restarted"
			}
			previous = sample.Values
			if first.IsZero() {
				first = sample.At
			}
			last = sample.At
		}
		if first.IsZero() || first.After(in.Started) || last.Before(in.Attribution.CapturedAt) {
			return host.ID + ": host process coverage unavailable"
		}
	}
	return ""
}

func expectedClientRefusalStatuses(scenario Scenario) []int {
	request := scenario.Workload.Request
	choices := clientPromptChoices(request.Messages, request.Mix)
	if request.Mix != nil && len(request.Mix.Models) > 0 {
		var modelChoices [][]Message
		for _, model := range request.Mix.Models {
			if model.Weight <= 0 {
				continue
			}
			if model.Mix != nil && len(model.Mix.Prompts) > 0 || model.Messages != nil {
				modelChoices = append(modelChoices, clientPromptChoices(model.Messages, model.Mix)...)
			} else {
				modelChoices = append(modelChoices, choices...)
			}
		}
		choices = modelChoices
	}
	statuses := map[int]bool{}
	for _, messages := range choices {
		if status := clientRefusalStatus(messages); status != 0 {
			statuses[status] = true
		}
	}
	var out []int
	for status := range statuses {
		out = append(out, status)
	}
	sort.Ints(out)
	return out
}

func clientPromptChoices(messages []Message, mix *RequestMix) [][]Message {
	if mix == nil || len(mix.Prompts) == 0 {
		return [][]Message{messages}
	}
	var choices [][]Message
	for _, prompt := range mix.Prompts {
		if prompt.Weight > 0 {
			choices = append(choices, prompt.Value)
		}
	}
	return choices
}

// Synthetic request IDs carry the deterministic prompt sequence; older saved runs did not persist the marker status.
func reconstructClientRefusals(scenario Scenario, requests []RequestResult) {
	prefix := fmt.Sprintf("%s-%d-", scenario.Scenario, scenario.Seed)
	for index := range requests {
		request := &requests[index]
		if request.ClientRefusalStatus != 0 || request.SampleIndex != nil || request.Outcome == "dropped_by_generator" || !strings.HasPrefix(request.RequestID, prefix) {
			continue
		}
		sequence, err := strconv.ParseUint(strings.TrimPrefix(request.RequestID, prefix), 10, 64)
		if err == nil {
			request.ClientRefusalStatus = clientRefusalStatus(sampleRequest(scenario, sequence).Messages)
		}
	}
}

// readSamples reads a poller's JSONL artifact; a missing or unreadable file yields what it holds.
func readSamples[T any](dir, name string) []T {
	samples, err := readSamplesStrict[T](dir, name)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("loadtest: invariants read %s: %v", name, err)
	}
	return samples
}

func readSamplesStrict[T any](dir, name string) ([]T, error) {
	file, err := os.Open(filepath.Join(dir, name))
	if err != nil {
		return nil, err
	}
	defer file.Close()
	var samples []T
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 1<<20), 64<<20)
	for scanner.Scan() {
		var sample T
		if err := json.Unmarshal(scanner.Bytes(), &sample); err != nil {
			return samples, err
		}
		samples = append(samples, sample)
	}
	return samples, scanner.Err()
}

// readMetricsSamplesUpTo reads the first limit bytes of metrics.jsonl, or all of it when limit is 0.
func readMetricsSamplesUpTo(dir string, limit int64) ([]MetricsSample, error) {
	file, err := os.Open(filepath.Join(dir, "metrics.jsonl"))
	if err != nil {
		return nil, err
	}
	defer file.Close()
	var reader io.Reader = file
	var limited *io.LimitedReader
	if limit > 0 {
		info, err := file.Stat()
		if err != nil {
			return nil, err
		}
		if info.Size() < limit {
			return nil, fmt.Errorf("metrics.jsonl ends at %d bytes before saved boundary %d", info.Size(), limit)
		}
		var boundary [1]byte
		if _, err := file.ReadAt(boundary[:], limit-1); err != nil || boundary[0] != '\n' {
			return nil, fmt.Errorf("metrics prefix does not end at a complete record")
		}
		limited = &io.LimitedReader{R: file, N: limit}
		reader = limited
	}
	var samples []MetricsSample
	decoder := json.NewDecoder(reader)
	for {
		var sample MetricsSample
		if err := decoder.Decode(&sample); err == io.EOF {
			if limited != nil && limited.N != 0 {
				return samples, fmt.Errorf("metrics.jsonl ends before saved boundary")
			}
			return samples, nil
		} else if err != nil {
			return samples, err
		}
		samples = append(samples, sample)
	}
}

// completeLinesSize is the size of path up to its last newline: the records the collector has
// finished writing.
func completeLinesSize(path string) (int64, error) {
	file, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return 0, err
	}
	buf := make([]byte, 64<<10)
	for end := info.Size(); end > 0; {
		start := max(0, end-int64(len(buf)))
		n, err := file.ReadAt(buf[:end-start], start)
		if err != nil && err != io.EOF {
			return 0, err
		}
		for i := n - 1; i >= 0; i-- {
			if buf[i] == '\n' {
				return start + int64(i) + 1, nil
			}
		}
		end = start
	}
	return 0, nil
}

// legacyRunInputs rebuilds what it can of the inputs of a run saved before run-inputs.json, and
// names the rest.
func legacyRunInputs(dir string, scenario Scenario, summary Summary) (RunInputs, []string) {
	inputs := RunInputs{Started: summary.StartedAt}
	notes := []string{"invariants are judged from summary.json started_at, a moment after the invariant pollers started"}
	seen := map[string]bool{}
	for _, s := range readSamples[HostStatsSample](dir, "host-stats.jsonl") {
		if s.Host != "" && s.Participant != "" && !seen[s.Host] {
			seen[s.Host] = true
			inputs.Hosts = append(inputs.Hosts, InvariantHost{ID: s.Host, Participant: s.Participant})
		}
	}
	sort.Slice(inputs.Hosts, func(i, j int) bool { return inputs.Hosts[i].ID < inputs.Hosts[j].ID })
	notes = append(notes, fmt.Sprintf("host-to-participant map rebuilt from host-stats.jsonl: %d hosts", len(inputs.Hosts)))
	var mlStats map[string]struct {
		Allocations uint64 `json:"allocations"`
	}
	if err := readReportArtifact(dir, "ml-stats.json", false, &mlStats); err == nil && mlStats != nil {
		inputs.Allocations = map[string]uint64{}
		for node, stats := range mlStats {
			inputs.Allocations[node] = stats.Allocations
		}
		notes = append(notes, "mock_ml.node_used reads the allocations in ml-stats.json, taken after the drain")
	}
	if scenario.Assertions.EscrowRotation.RequireNewEscrow {
		inputs.CurrentEscrowError = notSaved
		notes = append(notes, "gateway.escrow_rotation.new_escrow: escrow IDs "+notSaved)
	}
	if scenario.Assertions.Devshard.NoOrphanedWork {
		notes = append(notes, "devshard.no_orphaned_work: the drain check's last read "+notSaved)
	}
	var report AccountingReport
	if err := readReportArtifact(dir, "accounting.json", false, &report); err == nil && report.TargetParticipant != "" {
		inputs.Accounting = &report
	} else {
		inputs.AccountingError = notSaved
	}
	end := &invariantEndState{DidNotCompress: -1, ChainError: notSaved, LeasesError: notSaved, SettlementDisabled: settlementDisabledModels(scenario, scenario.RequestModels())}
	notes = append(notes, "gateway devshards and inferences, chain ledger and Postgres leases "+notSaved)
	logPath := filepath.Join(dir, "compose-pre-drain.log")
	if burns, err := readGatewayBurns(logPath); err == nil {
		inputs.Burns = burns
		end.DidNotCompress, _ = countLogLines(logPath, "did not compress")
		end.ReconcileTicks, _ = readReconcileTicks(logPath)
		end.EscrowMissing, _ = readEscrowMissing(logPath)
	} else {
		notes = append(notes, "compose-pre-drain.log not readable (decompress compose-pre-drain.log.gz first): no burns, reconcile ticks, escrow-missing or did-not-compress lines")
	}
	end.LeaseExcluded = leaseExcludedHosts(scenario)
	for _, host := range zstdPayloadHosts(scenario) {
		if end.PayloadFiles == nil {
			end.PayloadFiles = map[string]PayloadFileStats{}
		}
		end.PayloadFiles[host] = scanPayloadDir(filepath.Join(dir, "payload-sample", host))
	}
	inputs.Invariants = end
	return inputs, notes
}
