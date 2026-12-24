package loadtest

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"devshard/testenv/config"
	"devshard/testenv/mockopenai"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
)

const (
	restrictionWithheld        = "host withheld from routing"
	restrictionCutOff          = "host cut off after transport faults"
	restrictionDeniedCrown     = "host denied the crown"
	restrictionBlocked         = "host blocked for state divergence"
	restrictionReturned        = "host back in routing"
	restrictionCutOffLifted    = "host back after its cut-off"
	restrictionCrownedAgain    = "host crowned again"
	restrictionReset           = "host stats reset at epoch"
	nonceCommittedMessage      = "nonce committed"
	attemptFinishedMessage     = "attempt finished"
	attemptNoOutcomeMessage    = "attempt finished with no outcome"
	requestFinishedMessage     = "request finished"
	attributionBarrierMessage  = "request refused"
	attributionBarrierReason   = "unsupported_model"
	validationPublishedMessage = "validation tx published"
	validationRetryMessage     = "devshardd: validation retry: validation submitted"
	hostStartedMessage         = "devshardd starting"
	validationCounter          = "devshard_validation_total"
	attributionRecordLimit     = 500_000
	attributionResponseLimit   = 16 << 20
	attributionBarrierTimeout  = 20 * time.Second
	attributionBarrierPoll     = 250 * time.Millisecond
	attributionBarrierTail     = "200"

	servedMismatchMessage       = "served stream does not match its finish"
	settledRecordDroppedMessage = "settled escrow record dropped"
)

type attributionNonce struct {
	Escrow string `json:"escrow"`
	Nonce  string `json:"nonce"`
}

type attributionAttempt struct {
	attributionNonce
	Request       string    `json:"request"`
	Host          string    `json:"host"`
	Slot          string    `json:"slot,omitempty"`
	At            time.Time `json:"at"`
	Terminal      string    `json:"terminal,omitempty"`
	NonceFinished bool      `json:"nonce_finished,omitempty"`

	MissedDeadline bool `json:"missed_deadline,omitempty"`
	ExemptFault    bool `json:"exempt_fault,omitempty"`
}

type routingRestriction struct {
	attributionAttempt
	Kind             string  `json:"kind"`
	Reason           string  `json:"reason,omitempty"`
	Model            string  `json:"model,omitempty"`
	PrecedingRequest string  `json:"preceding_request,omitempty"`
	FailureCount     uint64  `json:"failure_count,omitempty"`
	FailureRate      float64 `json:"failure_rate,omitempty"`
	FailureVolume    float64 `json:"failure_volume,omitempty"`
	WithheldForMS    int64   `json:"withheld_for_ms,omitempty"`
}

type observedMLFault struct {
	mockopenai.FaultRecord
	Node string `json:"node"`
}

type attributionInferenceRead struct {
	At     time.Time `json:"at"`
	Nonce  uint64    `json:"nonce"`
	Sealed bool      `json:"sealed"`
	Error  string    `json:"error,omitempty"`

	Source  string                   `json:"source,omitempty"`
	Current *attributionCurrentProof `json:"current,omitempty"`
}

type attributionEvidence struct {
	RequestCount int `json:"request_count"`

	CapturedAt       time.Time                            `json:"captured_at"`
	BarrierRequest   string                               `json:"barrier_request,omitempty"`
	JournalComplete  bool                                 `json:"journal_complete"`
	VotesComplete    bool                                 `json:"votes_complete"`
	RenderTimeOnly   bool                                 `json:"render_time_only"`
	CaptureError     string                               `json:"capture_error,omitempty"`
	VoteError        string                               `json:"vote_error,omitempty"`
	StateError       string                               `json:"state_error,omitempty"`
	MetricsError     string                               `json:"metrics_error,omitempty"`
	BindingError     string                               `json:"binding_error,omitempty"`
	GatewayLast      time.Time                            `json:"gateway_last"`
	HostFirst        map[string]time.Time                 `json:"host_first,omitempty"`
	HostLast         map[string]time.Time                 `json:"host_last,omitempty"`
	HostPublications map[string]uint64                    `json:"host_publications,omitempty"`
	HostStarts       map[string]uint64                    `json:"host_starts,omitempty"`
	Burns            []gatewayBurn                        `json:"burns"`
	FinalMetrics     *MetricsSample                       `json:"final_metrics,omitempty"`
	FinalHostMetrics []MetricsSample                      `json:"final_host_metrics,omitempty"`
	FinalDapi        *DapiHostSample                      `json:"final_dapi,omitempty"`
	InferenceReads   map[string]attributionInferenceRead  `json:"inference_reads,omitempty"`
	SealedInferences map[string]map[string]DebugInference `json:"sealed_inferences,omitempty"`
	precedingRequest string

	CurrentInferences map[string]map[string]DebugInference `json:"current_inferences,omitempty"`
	DroppedEscrows    map[string]time.Time                 `json:"dropped_escrows,omitempty"`

	LogError     string               `json:"log_error,omitempty"`
	GatewayError string               `json:"gateway_error,omitempty"`
	MockError    string               `json:"mock_error,omitempty"`
	GatewayFirst time.Time            `json:"gateway_first"`
	Restrictions []routingRestriction `json:"restrictions,omitempty"`
	Commits      []attributionAttempt `json:"commits,omitempty"`
	Terminals    []attributionAttempt `json:"terminals,omitempty"`
	Faults       []observedMLFault    `json:"faults,omitempty"`
	Negative     []attributionNonce   `json:"negative_votes,omitempty"`
}

func collectPenaltyEvidence(checks []string) bool {
	for _, name := range checks {
		if isPenaltyCheck(name) {
			return true
		}
	}
	return false
}

// An unsupported model is refused before inference assignment. The gateway generates its own
// request ID and does not return it on this path, but includes the model in the refusal journal line.
func requestAttributionBarrier(ctx context.Context, client *http.Client, gatewayURL, apiKey string) (time.Time, string, error) {
	started := time.Now().UTC()
	model := "loadtest-attribution-barrier-" + rand.Text()
	body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hi"}]}`, model)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, gatewayURL+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		return started, "", err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+apiKey)
	response, err := client.Do(request)
	if err != nil {
		return started, "", err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusBadRequest {
		return started, "", fmt.Errorf("journal barrier: unexpected HTTP status %d", response.StatusCode)
	}
	var refusal struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := decodeBoundedJSON(response.Body, &refusal, attributionResponseLimit); err != nil {
		return started, "", fmt.Errorf("journal barrier response: %w", err)
	}
	if !strings.HasPrefix(refusal.Error.Message, fmt.Sprintf("unsupported model %q; supported models: ", model)) {
		return started, "", fmt.Errorf("journal barrier: response does not identify the unsupported model")
	}
	return started, model, nil
}

func (r *invariantRun) waitAttributionBarrier(ctx context.Context, model string, cutoff time.Time) (string, error) {
	deadline, cancel := context.WithTimeout(ctx, attributionBarrierTimeout)
	defer cancel()
	ticker := time.NewTicker(attributionBarrierPoll)
	defer ticker.Stop()
	services := []string{gatewayService}
	for _, host := range r.cfg.Hosts {
		services = append(services, host.ID)
	}
	args := append([]string{"compose", "-p", r.project, "-f", r.compose, "logs", "--no-color", "--tail", attributionBarrierTail}, services...)
	var requestID string
	for {
		command := exec.CommandContext(deadline, "docker", args...)
		command.Dir = r.opts.TestenvDir
		command.WaitDelay = time.Second
		output, err := command.Output()
		if err != nil {
			return requestID, fmt.Errorf("journal barrier log: %w", err)
		}
		if requestID == "" {
			requestID = findAttributionBarrier(string(output), model, cutoff)
		}
		if requestID != "" && hostTailCoversCutoff(string(output), services[1:], cutoff) {
			return requestID, nil
		}
		select {
		case <-deadline.Done():
			return requestID, fmt.Errorf("journal barrier or validator log coverage unavailable: %w", deadline.Err())
		case <-ticker.C:
		}
	}
}

// findAttributionBarrier recovers the gateway-generated ID from the delivered FIFO marker.
// Only the new, uniquely named unsupported-model refusal can delimit the capture.
func findAttributionBarrier(output, model string, cutoff time.Time) string {
	for _, line := range strings.Split(output, "\n") {
		service, body, ok := strings.Cut(line, "|")
		if !ok || (strings.TrimSpace(service) != gatewayService && strings.TrimSpace(service) != gatewayService+"-1") {
			continue
		}
		fields, err := strictAttributionFields(strings.TrimSpace(body))
		if err != nil || fields["msg"] != attributionBarrierMessage || fields["model"] != model || fields["reason"] != attributionBarrierReason || fields["status"] != strconv.Itoa(http.StatusBadRequest) || fields["request"] == "" {
			continue
		}
		if at, err := time.Parse(time.RFC3339Nano, fields["time"]); err == nil && !at.Before(cutoff) {
			return fields["request"]
		}
	}
	return ""
}

func hostTailCoversCutoff(output string, hosts []string, cutoff time.Time) bool {
	covered := map[string]bool{}
	for _, line := range strings.Split(output, "\n") {
		service, body, ok := strings.Cut(line, "|")
		if !ok {
			continue
		}
		host := strings.TrimSuffix(strings.TrimSpace(service), "-1")
		_, at, reconcile := parseReconcileTick(line)
		if !reconcile {
			fields, err := strictAttributionFields(strings.TrimSpace(body))
			if err != nil {
				continue
			}
			at, _ = time.Parse(time.RFC3339Nano, fields["time"])
		}
		if !at.Before(cutoff) {
			covered[host] = true
		}
	}
	for _, host := range hosts {
		if !covered[host] {
			return false
		}
	}
	return true
}

func (r *invariantRun) collectAttribution(ctx context.Context) *attributionEvidence {
	end := &attributionEvidence{}
	nodes := newHTTPMockControl(r.cfg).mlURLs
	var model string
	var err error
	end.CapturedAt, model, err = requestAttributionBarrier(ctx, &http.Client{Timeout: attributionBarrierTimeout}, r.gatewayURL, r.apiKey)
	if err == nil {
		end.BarrierRequest, err = r.waitAttributionBarrier(ctx, model, end.CapturedAt)
	}
	if err != nil {
		end.CaptureError = err.Error()
	}
	if err := writeComposeLogs(ctx, r.opts.OutputDir, r.opts.TestenvDir, r.project, r.compose, r.scenario.Diagnostics.LogTail()); err != nil {
		end.LogError = err.Error()
		return end
	}
	if r.scenario.Diagnostics.LogTail() != "all" {
		end.LogError = "attribution requires diagnostics.logs.tail: all"
		return end
	}
	if err := end.readCompose(filepath.Join(r.opts.OutputDir, "compose.log"), nodes); err != nil {
		end.LogError = err.Error()
		return end
	}
	if !end.JournalComplete || end.CaptureError != "" {
		end.JournalComplete = false
		end.CaptureError = "journal delivery through the requested cutoff could not be established: " + end.CaptureError
	}
	metrics, err := getMetricsHTTP(ctx, r.gatewayURL+"/metrics", r.apiKey)
	if err != nil {
		end.GatewayError = err.Error()
	} else {
		end.GatewayError = attributionJournalError(parseDomainMetrics(metrics))
		end.FinalMetrics = &MetricsSample{At: time.Now().UTC(), Target: gatewayService}
		end.FinalMetrics.Values, _, err = parseRuntimeMetrics(metrics)
		if err != nil {
			end.MetricsError = err.Error()
		}
	}
	// Host publication counters are sampled after the capture; a mismatch leaves the evidence unavailable.
	var voteProblems []string
	for _, host := range r.cfg.Hosts {
		if end.HostStarts[host.ID] != 1 || end.HostFirst[host.ID].After(r.started) || end.HostLast[host.ID].Before(end.CapturedAt) {
			voteProblems = append(voteProblems, host.ID+": host log does not cover the attribution cutoff or has multiple process starts")
			continue
		}
		body, err := dockerProbe(ctx, r.opts.TestenvDir, r.project, r.compose, host.ID, "devshardd", fmt.Sprintf("http://127.0.0.1:%d/%s/metrics", config.DefaultHostPort, r.cfg.Versiond.VersionName))
		if err != nil {
			voteProblems = append(voteProblems, host.ID+": "+err.Error())
			continue
		}
		values, _, err := parseRuntimeMetrics(body)
		if err != nil {
			voteProblems = append(voteProblems, host.ID+": "+err.Error())
			continue
		}
		end.FinalHostMetrics = append(end.FinalHostMetrics, MetricsSample{At: time.Now().UTC(), Target: host.ID + "/devshardd", Values: values})
		if err := checkPublicationCount(body, end.HostPublications[host.ID]); err != nil {
			voteProblems = append(voteProblems, host.ID+": "+err.Error())
		}
	}
	end.VoteError = strings.Join(voteProblems, "; ")
	end.VotesComplete = len(r.cfg.Hosts) != 0 && end.VoteError == ""
	counts := map[string][3]uint64{}
	for _, fault := range end.Faults {
		count := counts[fault.Node]
		switch fault.Kind {
		case mockopenai.FaultKindClient:
			count[0]++
		case mockopenai.FaultKindReplay:
			count[1]++
		case mockopenai.FaultKindEmptyExecution:
			count[2]++
		}
		counts[fault.Node] = count
	}
	var problems []string
	for _, node := range r.scenario.Topology.MockML.Nodes {
		var stats mockopenai.Stats
		if err := getJSON(ctx, nodes[node.Name]+"/testenv/stats", "", &stats, attributionResponseLimit); err != nil {
			problems = append(problems, fmt.Sprintf("%s stats: %v", node.Name, err))
			continue
		}
		if counts[node.Name] != [3]uint64{stats.ClientFaults, stats.ReplayFaults, stats.EmptyExecutionFaults} {
			problems = append(problems, fmt.Sprintf("%s: logs have %v client/replay/empty execution faults, stats have [%d %d %d]", node.Name, counts[node.Name], stats.ClientFaults, stats.ReplayFaults, stats.EmptyExecutionFaults))
		}
	}
	end.MockError = strings.Join(problems, "; ")
	finalDapi := collectDapiHosts(fmt.Sprintf("http://127.0.0.1:%d", r.cfg.MockDapi.HTTPPort))(ctx, "attribution-final")
	end.FinalDapi = &finalDapi[0]
	end.BindingError = end.FinalDapi.Error
	return end
}

func checkPublicationCount(body string, published uint64) error {
	parser := expfmt.NewTextParser(model.LegacyValidation)
	families, err := parser.TextToMetricFamilies(strings.NewReader(body))
	if err != nil {
		return err
	}
	family := families[validationCounter]
	if family == nil {
		return fmt.Errorf("validation publication metric unavailable")
	}
	var actual float64
	var present bool
	for _, metric := range family.Metric {
		labels := make(map[string]string, len(metric.Label))
		for _, label := range metric.Label {
			labels[label.GetName()] = label.GetValue()
		}
		if labels["stage"] == "vote_published" && labels["status"] == "ok" {
			if metric.Counter == nil {
				return fmt.Errorf("vote publication metric is not a counter")
			}
			if present {
				return fmt.Errorf("ambiguous vote publication metric")
			}
			present = true
			actual = metric.Counter.GetValue()
		}
	}
	if !present {
		return fmt.Errorf("successful vote publication metric unavailable")
	}
	if math.IsNaN(actual) || math.IsInf(actual, 0) || actual != float64(published) {
		return fmt.Errorf("vote publication counter=%g but log entries=%d", actual, published)
	}
	return nil
}

func attributionJournalError(metrics map[string]float64) string {
	for _, name := range []string{
		"devshard_gateway_journal_money_refused_total",
		"devshard_gateway_journal_progress_dropped_total",
		"devshard_gateway_journal_late_events_total",
	} {
		if value, ok := metrics[name+"{}"]; !ok || value != 0 {
			return fmt.Sprintf("%s: value=%g present=%t", name, value, ok)
		}
	}
	return ""
}

// restoreWithholdingEvidence recovers rate aggregates and withholding durations through the original journal cutoff.
func (e *attributionEvidence) restoreWithholdingEvidence(path string, nodes map[string]string) error {
	var hasRate, missing bool
	for _, restriction := range e.Restrictions {
		if restriction.Kind != restrictionWithheld {
			continue
		}
		missing = missing || restriction.WithheldForMS == 0
		if restriction.Reason == failureRate {
			hasRate = true
			missing = missing || restriction.FailureRate == 0 || restriction.FailureVolume == 0
		}
	}
	if !hasRate || !missing {
		return nil
	}
	if e.BarrierRequest == "" || !e.JournalComplete || e.CapturedAt.IsZero() {
		return fmt.Errorf("saved withholding evidence has no journal cutoff")
	}
	fresh := &attributionEvidence{BarrierRequest: e.BarrierRequest, CapturedAt: e.CapturedAt}
	if err := fresh.readCompose(path, nodes); err != nil {
		return fmt.Errorf("recover saved withholding evidence: %w", err)
	}
	if !fresh.JournalComplete || len(fresh.Restrictions) != len(e.Restrictions) {
		return fmt.Errorf("raw journal does not reproduce saved restrictions through the cutoff")
	}
	for position, saved := range e.Restrictions {
		original := fresh.Restrictions[position]
		if saved.FailureRate == 0 {
			original.FailureRate = 0
		}
		if saved.FailureVolume == 0 {
			original.FailureVolume = 0
		}
		if saved.WithheldForMS == 0 {
			original.WithheldForMS = 0
		}
		if original != saved {
			return fmt.Errorf("raw journal restriction differs from saved restriction at %s", saved.At)
		}
	}
	e.Restrictions = fresh.Restrictions
	return nil
}

func (e *attributionEvidence) readCompose(path string, nodes map[string]string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	e.RenderTimeOnly = true
	e.Burns = []gatewayBurn{}
	e.HostFirst = map[string]time.Time{}
	e.HostLast = map[string]time.Time{}
	e.HostStarts = map[string]uint64{}
	e.HostPublications = map[string]uint64{}
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 1<<20), 16<<20)
	for scanner.Scan() {
		line := scanner.Text()
		service, body, ok := strings.Cut(line, "|")
		if !ok {
			if attributionCandidate(line) {
				return fmt.Errorf("attribution log line has no Compose service")
			}
			continue
		}
		service, body = strings.TrimSpace(service), strings.TrimSpace(body)
		if service == gatewayService || service == gatewayService+"-1" {
			if e.JournalComplete {
				continue
			}
			if !strings.HasPrefix(body, "{") && !attributionCandidate(body) {
				continue
			}
			fields, err := strictAttributionFields(body)
			if err != nil {
				return fmt.Errorf("%s: %w", service, err)
			}
			if err := e.readGatewayLine(fields); err != nil {
				return fmt.Errorf("%s: %w", service, err)
			}
			if e.BarrierRequest != "" && fields["msg"] == attributionBarrierMessage && fields["request"] == e.BarrierRequest && fields["status"] == strconv.Itoa(http.StatusBadRequest) {
				at, err := time.Parse(time.RFC3339Nano, fields["time"])
				if err != nil || at.Before(e.CapturedAt) {
					return fmt.Errorf("journal barrier has invalid timestamp")
				}
				e.JournalComplete = true
			}
			continue
		}
		if strings.Contains(body, mockopenai.FaultLogMessage) {
			var fault mockopenai.FaultRecord
			if err := json.Unmarshal([]byte(body), &fault); err != nil {
				return fmt.Errorf("%s fault log: %w", service, err)
			}
			if fault.Message != mockopenai.FaultLogMessage {
				continue
			}
			node, err := attributionService(service, nodes)
			if err != nil {
				return err
			}
			switch fault.Kind {
			case mockopenai.FaultKindClient, mockopenai.FaultKindReplay, mockopenai.FaultKindEmptyExecution:
			default:
				return fmt.Errorf("%s fault log has unknown kind %q", service, fault.Kind)
			}
			if fault.At.IsZero() || fault.StartedAt.IsZero() || fault.At.Before(fault.StartedAt) {
				return fmt.Errorf("%s fault log has invalid timestamp", service)
			}
			if err := e.checkRecordBudget(); err != nil {
				return err
			}
			e.Faults = append(e.Faults, observedMLFault{FaultRecord: fault, Node: node})
			continue
		}
		if strings.HasPrefix(service, "versiond-") && service != "versiond-router" && service != "versiond-router-1" {
			host := strings.TrimSuffix(service, "-1")
			if _, at, ok := parseReconcileTick(line); ok {
				e.HostLast[host] = maxTime(e.HostLast[host], at)
			}
			if !strings.HasPrefix(body, "{") && !attributionCandidate(body) {
				continue
			}
			fields, err := strictAttributionFields(body)
			if err != nil {
				return fmt.Errorf("%s: %w", service, err)
			}
			at, _ := time.Parse(time.RFC3339Nano, fields["time"])
			e.HostLast[host] = maxTime(e.HostLast[host], at)
			if fields["msg"] == hostStartedMessage {
				if at.IsZero() {
					return fmt.Errorf("%s host startup has no timestamp", service)
				}
				e.HostStarts[host]++
				e.HostFirst[host] = at
			}
			if fields["msg"] == validationPublishedMessage {
				e.HostPublications[host]++
			}
			if err := e.readValidationLine(fields); err != nil {
				return fmt.Errorf("%s: %w", service, err)
			}
		}
	}
	return scanner.Err()
}

func maxTime(first, second time.Time) time.Time {
	if first.Before(second) {
		return second
	}
	return first
}

func attributionCandidate(line string) bool {
	for _, message := range []string{restrictionWithheld, restrictionCutOff, restrictionDeniedCrown, restrictionBlocked, restrictionReturned, restrictionCutOffLifted, restrictionCrownedAgain, restrictionReset, servedMismatchMessage, settledRecordDroppedMessage, nonceCommittedMessage, attemptFinishedMessage, requestFinishedMessage, attributionBarrierMessage, validationPublishedMessage, validationRetryMessage, gatewayBurnMessage, mockopenai.FaultLogMessage} {
		if strings.Contains(line, message) {
			return true
		}
	}
	return false
}

func attributionService(service string, nodes map[string]string) (string, error) {
	base := strings.TrimSuffix(service, "-1")
	_, exact := nodes[service]
	_, instance := nodes[base]
	if exact && instance && base != service {
		return "", fmt.Errorf("ambiguous ML service %q", service)
	}
	if exact {
		return service, nil
	}
	if instance {
		return base, nil
	}
	return "", fmt.Errorf("fault log from unknown ML service %q", service)
}

// Unlike the inherited text parser, this path never recovers from malformed JSON or rounds nonce values through float64.
func strictAttributionFields(body string) (map[string]string, error) {
	var record map[string]any
	decoder := json.NewDecoder(strings.NewReader(body))
	decoder.UseNumber()
	if !json.Valid([]byte(body)) {
		return nil, fmt.Errorf("malformed attribution JSON")
	}
	if err := decoder.Decode(&record); err != nil || record == nil {
		return nil, fmt.Errorf("invalid attribution JSON object")
	}
	msg, _ := record["msg"].(string)
	var stringFields, numberFields, booleanFields []string
	switch msg {
	case nonceCommittedMessage:
		stringFields, numberFields = []string{"time", "escrow", "host", "request"}, []string{"nonce", "slot"}
	case attemptFinishedMessage, attemptNoOutcomeMessage:
		stringFields, numberFields, booleanFields = []string{"time", "escrow", "host", "request"}, []string{"nonce"}, []string{"nonce_finished"}
	case restrictionBlocked:
		stringFields, numberFields = []string{"time", "escrow", "host", "request"}, []string{"nonce"}
	case restrictionWithheld, restrictionCutOff, restrictionDeniedCrown, restrictionReturned, restrictionCutOffLifted, restrictionCrownedAgain:
		stringFields = []string{"time", "host", "model"}
		if msg == restrictionWithheld {
			if record["reason"] == failureRate {
				numberFields = []string{"failure_rate", "failure_volume"}
			}
			if _, present := record["withheld_for_ms"]; present {
				numberFields = append(numberFields, "withheld_for_ms")
			}
		}
	case settledRecordDroppedMessage:
		stringFields = []string{"time", "escrow"}
	case servedMismatchMessage:
		stringFields, numberFields = []string{"time", "escrow", "host", "model"}, []string{"nonce"}
	case gatewayBurnMessage:
		stringFields = []string{"time", "escrow", "host", "reason"}
		if _, committed := record["nonce"]; committed {
			numberFields = []string{"nonce"}
		}
	case validationPublishedMessage:
		stringFields, numberFields, booleanFields = []string{"time", "escrow_id"}, []string{"inference_id"}, []string{"result_valid"}
	case validationRetryMessage:
		stringFields, numberFields, booleanFields = []string{"time", "escrow"}, []string{"inference"}, []string{"valid"}
	}
	for _, key := range stringFields {
		if value, ok := record[key].(string); !ok || value == "" {
			return nil, fmt.Errorf("%q log has missing or non-string %s", msg, key)
		}
	}
	for _, key := range numberFields {
		if _, ok := record[key].(json.Number); !ok {
			return nil, fmt.Errorf("%q log has missing or non-number %s", msg, key)
		}
	}
	for _, key := range booleanFields {
		if _, ok := record[key].(bool); !ok {
			return nil, fmt.Errorf("%q log has missing or non-boolean %s", msg, key)
		}
	}
	if msg == validationPublishedMessage || msg == validationRetryMessage {
		if at, err := time.Parse(time.RFC3339Nano, record["time"].(string)); err != nil || at.IsZero() {
			return nil, fmt.Errorf("%q log timestamp invalid", msg)
		}
	}
	fields := map[string]string{}
	for key, value := range record {
		switch field := value.(type) {
		case string:
			fields[key] = field
		case json.Number:
			fields[key] = field.String()
		case bool:
			fields[key] = strconv.FormatBool(field)
		}
	}
	return fields, nil
}

func (e *attributionEvidence) checkRecordBudget() error {
	if len(e.Restrictions)+len(e.Commits)+len(e.Terminals)+len(e.Faults)+len(e.Negative)+len(e.Burns)+len(e.DroppedEscrows) >= attributionRecordLimit {
		return fmt.Errorf("attribution exceeds the %d record limit", attributionRecordLimit)
	}
	return nil
}

func (e *attributionEvidence) readGatewayLine(fields map[string]string) error {
	at, _ := time.Parse(time.RFC3339Nano, fields["time"])
	if !at.IsZero() && (e.GatewayFirst.IsZero() || at.Before(e.GatewayFirst)) {
		e.GatewayFirst = at
	}
	e.GatewayLast = maxTime(e.GatewayLast, at)
	attempt := attributionAttempt{
		attributionNonce: attributionNonce{Escrow: fields["escrow"], Nonce: fields["nonce"]},
		Request:          fields["request"], Host: fields["host"], Slot: fields["slot"], At: at,
		Terminal: fields["terminal"], NonceFinished: fields["nonce_finished"] == "true",
		MissedDeadline: fields["missed_receipt_deadline"] == "true" || fields["missed_first_token_deadline"] == "true",
		ExemptFault:    fields["state_divergent"] == "true" || fields["local_fault"] == "true" || fields["gateway_pressure"] == "true" || fields["phase_aborted"] == "true",
	}
	msg := fields["msg"]
	switch msg {
	case settledRecordDroppedMessage:
		if at.IsZero() || attempt.Escrow == "" {
			return fmt.Errorf("incomplete settled escrow drop record")
		}
		if e.DroppedEscrows == nil {
			e.DroppedEscrows = map[string]time.Time{}
		}
		if _, exists := e.DroppedEscrows[attempt.Escrow]; exists {
			return fmt.Errorf("duplicate settled escrow drop for %s", attempt.Escrow)
		}
		if err := e.checkRecordBudget(); err != nil {
			return err
		}
		e.DroppedEscrows[attempt.Escrow] = at
	case restrictionWithheld, restrictionCutOff, restrictionDeniedCrown, restrictionBlocked, restrictionReturned, restrictionCutOffLifted, restrictionCrownedAgain, restrictionReset, servedMismatchMessage:
		if at.IsZero() || (msg != restrictionReset && attempt.Host == "") || (msg == restrictionBlocked && (!attempt.valid() || attempt.Request == "")) {
			return fmt.Errorf("incomplete restriction record %q", msg)
		}
		if err := e.checkRecordBudget(); err != nil {
			return err
		}
		reason := fields["reason"]
		if msg == restrictionDeniedCrown && fields["strikes"] != "" {
			reason = "crown strikes=" + fields["strikes"]
		}
		if msg == restrictionBlocked {
			reason = "state divergence"
		}
		countField := fields["consecutive_failures"]
		if msg == restrictionDeniedCrown {
			countField = fields["strikes"]
		}
		count, _ := strconv.ParseUint(countField, 10, 64)
		var rate, volume float64
		if msg == restrictionWithheld && reason == failureRate {
			var err error
			rate, err = strconv.ParseFloat(fields["failure_rate"], 64)
			if err != nil {
				return fmt.Errorf("invalid withholding failure rate: %w", err)
			}
			volume, err = strconv.ParseFloat(fields["failure_volume"], 64)
			if err != nil {
				return fmt.Errorf("invalid withholding failure volume: %w", err)
			}
		}
		var withheldForMS int64
		if msg == restrictionWithheld && fields["withheld_for_ms"] != "" {
			var err error
			withheldForMS, err = strconv.ParseInt(fields["withheld_for_ms"], 10, 64)
			if err != nil || withheldForMS <= 0 || withheldForMS > math.MaxInt64/int64(time.Millisecond) {
				return fmt.Errorf("invalid withholding duration %q", fields["withheld_for_ms"])
			}
		}
		e.Restrictions = append(e.Restrictions, routingRestriction{attributionAttempt: attempt, Kind: msg, Reason: reason, Model: fields["model"], PrecedingRequest: e.precedingRequest, FailureCount: count, FailureRate: rate, FailureVolume: volume, WithheldForMS: withheldForMS})
	case nonceCommittedMessage, attemptFinishedMessage, attemptNoOutcomeMessage:
		if at.IsZero() || !attempt.valid() || attempt.Host == "" || attempt.Request == "" || (msg == nonceCommittedMessage && attempt.Slot == "") {
			return fmt.Errorf("incomplete attempt record %q", msg)
		}
		if err := e.checkRecordBudget(); err != nil {
			return err
		}
		if msg == nonceCommittedMessage {
			e.Commits = append(e.Commits, attempt)
		} else {
			e.Terminals = append(e.Terminals, attempt)
		}
		e.precedingRequest = attempt.Request
	case requestFinishedMessage:
		e.precedingRequest = attempt.Request
	case gatewayBurnMessage:
		if attempt.Nonce == "" {
			return nil // An uncommitted scheduler burn does not have a nonce.
		}
		if at.IsZero() || !attempt.valid() || attempt.Host == "" || fields["reason"] == "" {
			return fmt.Errorf("incomplete gateway burn")
		}
		if err := e.checkRecordBudget(); err != nil {
			return err
		}
		e.Burns = append(e.Burns, gatewayBurn{At: at, EscrowID: attempt.Escrow, Nonce: attempt.Nonce, Host: attempt.Host, Reason: fields["reason"]})
	case "journal skipped progress lines", "journal received an event after it closed":
		e.LogError = msg
	}
	return nil
}

func (e *attributionEvidence) readValidationLine(fields map[string]string) error {
	var key attributionNonce
	var valid string
	switch fields["msg"] {
	case validationPublishedMessage:
		key = attributionNonce{Escrow: fields["escrow_id"], Nonce: fields["inference_id"]}
		valid = fields["result_valid"]
		if fields["validation_result"] == "invalid" {
			if valid == "true" {
				return fmt.Errorf("inconsistent validation result")
			}
			valid = "false"
		}
	case validationRetryMessage:
		key = attributionNonce{Escrow: fields["escrow"], Nonce: fields["inference"]}
		valid = fields["valid"]
	default:
		return nil
	}
	if !key.valid() || (valid != "true" && valid != "false") {
		return fmt.Errorf("incomplete vote publication record")
	}
	if valid == "false" {
		if err := e.checkRecordBudget(); err != nil {
			return err
		}
		e.Negative = append(e.Negative, key)
	}
	return nil
}

func (a attributionNonce) String() string {
	return a.Escrow + "/" + a.Nonce
}

func (a attributionNonce) valid() bool {
	nonce, err := strconv.ParseUint(a.Nonce, 10, 64)
	return a.Escrow != "" && err == nil && nonce > 0
}
