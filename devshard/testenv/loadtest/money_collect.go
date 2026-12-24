package loadtest

import (
	"bufio"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"devshard/testenv/config"
	"devshard/testenv/mockopenai"
	"devshard/types"

	"google.golang.org/protobuf/encoding/protojson"
)

const executionJournalFile = "ml-executions.json"

const (
	moneyEvidenceByteLimit = 256 << 20
	moneyRunEvidenceLimit  = 4 * moneyEvidenceByteLimit
	moneyDiffLineLimit     = 16 << 20
	moneyDiffRowLimit      = 250000
	moneySnapshotAttempts  = 3
)

const (
	paidOutputCheck     = "paid-output-within-produced"
	guiltyDisputesCheck = "disputes-charge-only-the-guilty"
	refundsOnceCheck    = "dispute-refunds-once"
	servedFinishCheck   = "served-request-has-finish"
	returnedLeasesCheck = "ml-node-leases-returned"
	closedDisputesCheck = "disputes-closed-in-time"
)

func isMoneyCheck(name string) bool {
	switch name {
	case paidOutputCheck, guiltyDisputesCheck, refundsOnceCheck, servedFinishCheck, returnedLeasesCheck, closedDisputesCheck:
		return true
	default:
		return false
	}
}

func usesMoneyChecks(s Scenario) bool {
	for _, name := range s.Assertions.Invariants.Checks {
		if isMoneyCheck(name) {
			return s.Assertions.Invariants.Enabled
		}
	}
	return false
}

type moneyInferenceKey struct {
	Escrow string
	Nonce  uint64
}

func (k moneyInferenceKey) String() string {
	return fmt.Sprintf("%s/%d", k.Escrow, k.Nonce)
}

type moneyGatewayInference struct {
	Nonce  uint64                `json:"nonce"`
	Record types.InferenceRecord `json:"record"`
}

type moneyHostStats struct {
	Slot uint32 `json:"slot"`
	types.HostStats
}

type moneyEscrow struct {
	ID            string                  `json:"escrow_id"`
	Nonce         uint64                  `json:"latest_nonce"`
	FinalizeNonce uint64                  `json:"finalize_nonce"`
	Balance       uint64                  `json:"balance"`
	Fees          uint64                  `json:"fees"`
	Group         []types.SlotAssignment  `json:"group"`
	Config        types.SessionConfig     `json:"config"`
	HostStats     []moneyHostStats        `json:"host_stats"`
	Inferences    []moneyGatewayInference `json:"inferences"`
	ReadAt        time.Time               `json:"read_at"`
	Error         string                  `json:"error,omitempty"`
}

type moneyHostFinish struct {
	Service string                    `json:"service"`
	Escrow  string                    `json:"escrow"`
	Diff    uint64                    `json:"diff"`
	Index   int                       `json:"index"`
	Root    string                    `json:"root"`
	Finish  *types.MsgFinishInference `json:"finish"`
}

type moneyHostBatch struct {
	Service        string                        `json:"service"`
	Escrow         string                        `json:"escrow"`
	Diff           uint64                        `json:"diff"`
	Index          int                           `json:"index"`
	Nonce          uint64                        `json:"nonce"`
	History        bool                          `json:"history"`
	Root           string                        `json:"root"`
	Batch          *types.MsgUsageChallengeVotes `json:"batch,omitempty"`
	ViolatingSlots []uint32                      `json:"violating_slots,omitempty"`
}

type moneyHostTransaction struct {
	Service string            `json:"service"`
	Escrow  string            `json:"escrow"`
	Diff    uint64            `json:"diff"`
	Index   int               `json:"index"`
	Root    string            `json:"root"`
	Tx      *types.DevshardTx `json:"tx"`
}

// Store the protobuf oneof in its JSON wire format so saved evidence can be decoded into its concrete transaction type.
func (transaction moneyHostTransaction) MarshalJSON() ([]byte, error) {
	type fields moneyHostTransaction
	wire, err := protojson.Marshal(transaction.Tx)
	if err != nil {
		return nil, err
	}
	return json.Marshal(struct {
		fields
		Tx json.RawMessage `json:"tx"`
	}{fields(transaction), wire})
}

func (transaction *moneyHostTransaction) UnmarshalJSON(body []byte) error {
	type fields moneyHostTransaction
	var saved struct {
		fields
		Tx json.RawMessage `json:"tx"`
	}
	if err := json.Unmarshal(body, &saved); err != nil {
		return err
	}
	message := new(types.DevshardTx)
	if err := protojson.Unmarshal(saved.Tx, message); err != nil {
		return err
	}
	*transaction = moneyHostTransaction(saved.fields)
	transaction.Tx = message
	return nil
}

type moneyHostHead struct {
	Nonce uint64          `json:"nonce"`
	Peers map[string]bool `json:"matching_peers"`
}

type moneyHostStore struct {
	Participants []string                 `json:"participants"`
	Heads        map[string]moneyHostHead `json:"heads"`
}

type moneyHostJournal struct {
	Finishes     []moneyHostFinish
	Transactions []moneyHostTransaction
	Batches      []moneyHostBatch
	Roots        map[string]map[uint64]string
	BytesRead    int
}

type moneyEnd struct {
	Stores           map[string]moneyHostStore `json:"stores"`
	Escrows          map[string]moneyEscrow    `json:"escrows"`
	Finishes         []moneyHostFinish         `json:"finishes"`
	Transactions     []moneyHostTransaction    `json:"transactions,omitempty"`
	EnumerationError string                    `json:"enumeration_error,omitempty"`
	Batches          []moneyHostBatch          `json:"batches"`
	HostErrors       []string                  `json:"host_errors,omitempty"`
	Allocations      map[string]uint64         `json:"allocations"`
	LogError         string                    `json:"log_error,omitempty"`
	JournalError     string                    `json:"journal_error,omitempty"`
}

type moneyJournals struct {
	Nodes  map[string]mockopenai.ExecutionJournal `json:"nodes"`
	Errors map[string]string                      `json:"errors,omitempty"`
}

func (r *invariantRun) collectMoneyEnd(ctx context.Context, end invariantEndState) *moneyEnd {
	money := &moneyEnd{Escrows: map[string]moneyEscrow{}, EnumerationError: end.MoneyEnumerationError}
	journals := moneyJournals{Nodes: map[string]mockopenai.ExecutionJournal{}, Errors: map[string]string{}}
	urls := newHTTPMockControl(r.cfg).mlURLs
	for _, node := range slices.Sorted(maps.Keys(urls)) {
		url := urls[node]
		var snapshot mockopenai.ExecutionJournal
		if err := getMoneyJSON(ctx, url+"/testenv/executions", "", &snapshot); err != nil {
			journals.Errors[node] = err.Error()
		} else {
			journals.Nodes[node] = snapshot
		}
	}
	body, err := json.Marshal(journals)
	if err == nil && len(body) > moneyEvidenceByteLimit {
		err = fmt.Errorf("combined execution journals exceed evidence byte limit")
	}
	if err == nil {
		err = os.WriteFile(filepath.Join(r.opts.OutputDir, executionJournalFile), append(body, '\n'), 0o644)
	}
	if err != nil {
		money.JournalError = err.Error()
	}
	hosts := map[string][]string{}
	for _, host := range r.cfg.Hosts {
		service := config.PostgresServiceFor(r.cfg, host)
		hosts[service] = append(hosts[service], participantAddress(r.cfg, host))
	}
	journalsByService := map[string]moneyHostJournal{}
	historyBytes := 0
	for _, service := range config.PostgresServices(r.cfg) {
		journal, err := r.readMoneyHost(ctx, service)
		if err != nil {
			money.HostErrors = append(money.HostErrors, err.Error())
			continue
		}
		if journal.BytesRead > moneyRunEvidenceLimit-historyBytes {
			money.HostErrors = append(money.HostErrors, "combined host histories exceed evidence byte limit")
			break
		}
		historyBytes += journal.BytesRead
		journalsByService[service] = journal
		money.Finishes = append(money.Finishes, journal.Finishes...)
		money.Batches = append(money.Batches, journal.Batches...)
		money.Transactions = append(money.Transactions, journal.Transactions...)
	}
	money.Stores = moneyHostStores(journalsByService, hosts)
	escrowIDs := map[string]bool{}
	for _, escrow := range end.Devshards {
		escrowIDs[escrow.ID] = true
	}
	for _, escrow := range end.Escrows {
		escrowIDs[strconv.FormatUint(escrow.ID, 10)] = true
	}
	for id := range end.LastLiveInferences {
		escrowIDs[id] = true
	}
	for _, store := range money.Stores {
		for id := range store.Heads {
			escrowIDs[id] = true
		}
	}
	for _, id := range slices.Sorted(maps.Keys(escrowIDs)) {
		escrow := readMoneyEscrow(ctx, scopedGatewayURL(r.gatewayURL, id), r.apiKey, id)
		for _, store := range money.Stores {
			if store.Heads[id].Nonce > escrow.Nonce {
				escrow.Error = "host history ahead of gateway evidence"
			}
		}
		money.Escrows[id] = escrow
	}
	if len(money.Stores) == 0 {
		money.HostErrors = append(money.HostErrors, "no host Postgres history available")
	}
	before, allocationError := fetchAllocations(ctx, r.cfg.MockDapi.HTTPPort)
	if err := writeComposeLogs(ctx, r.opts.OutputDir, r.opts.TestenvDir, r.project, r.compose, "all"); err != nil {
		money.LogError = err.Error()
	}
	for _, id := range slices.Sorted(maps.Keys(money.Escrows)) {
		escrow := money.Escrows[id]
		if escrow.Error != "" {
			continue
		}
		var guard moneyEscrow
		if err := getMoneyJSON(ctx, scopedGatewayURL(r.gatewayURL, id)+"/v1/debug/state", r.apiKey, &guard); err != nil ||
			escrow.ID != guard.ID || escrow.Nonce > guard.Nonce || escrow.FinalizeNonce != guard.FinalizeNonce || escrow.Config != guard.Config ||
			!reflect.DeepEqual(escrow.Group, guard.Group) || !reflect.DeepEqual(escrow.HostStats, guard.HostStats) ||
			guard.Fees < escrow.Fees || guard.Balance > escrow.Balance || guard.Fees-escrow.Fees != escrow.Balance-guard.Balance {
			escrow.Error = "escrow money state changed after evidence collection"
			money.Escrows[id] = escrow
		}
	}
	after, err := fetchAllocations(ctx, r.cfg.MockDapi.HTTPPort)
	if allocationError == nil && err == nil && maps.Equal(before, after) {
		money.Allocations = after
	}
	return money
}

func getMoneyJSON(ctx context.Context, url, key string, out any) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	if key != "" {
		request.Header.Set("Authorization", "Bearer "+key)
	}
	response, err := (&http.Client{Timeout: 10 * time.Second}).Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s returned %d", url, response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, moneyEvidenceByteLimit+1))
	if err != nil {
		return err
	}
	if len(body) > moneyEvidenceByteLimit {
		return fmt.Errorf("money evidence exceeds byte limit")
	}
	return json.Unmarshal(body, out)
}

func readMoneyEscrow(ctx context.Context, url, key, id string) (escrow moneyEscrow) {
	for attempt := 0; attempt < moneySnapshotAttempts; attempt++ {
		escrow = moneyEscrow{}
		if err := getMoneyJSON(ctx, url+"/v1/debug/state", key, &escrow); err != nil {
			escrow.Error = err.Error()
			return escrow
		}
		var records struct {
			ID         string                  `json:"escrow_id"`
			Inferences []moneyGatewayInference `json:"inferences"`
		}
		if err := getMoneyJSON(ctx, url+"/v1/debug/inferences", key, &records); err != nil {
			escrow.Error = err.Error()
			return escrow
		}
		var guard moneyEscrow
		if err := getMoneyJSON(ctx, url+"/v1/debug/state", key, &guard); err != nil {
			escrow.Error = err.Error()
			return escrow
		}
		if escrow.ID == id && records.ID == id && records.Inferences != nil && reflect.DeepEqual(escrow, guard) {
			escrow.Inferences = records.Inferences
			escrow.ReadAt = time.Now().UTC()
			return escrow
		}
	}
	escrow.Error = "escrow changed during collection or returned an incomplete view"
	return escrow
}

const moneyDiffQuery = "SELECT escrow_id, nonce, encode(post_state_root, 'hex'), encode(txs_proto, 'hex') FROM devshard_diffs ORDER BY escrow_id, nonce"

func (r *invariantRun) readMoneyHost(ctx context.Context, service string) (moneyHostJournal, error) {
	command := exec.CommandContext(ctx, "docker", "compose", "-p", r.project, "-f", r.compose, "exec", "-T", service,
		"psql", "-X", "-U", r.cfg.Postgres.User, "-d", r.cfg.Postgres.Database, "-tA", "-F", "\t", "-c", moneyDiffQuery)
	command.Dir = r.opts.TestenvDir
	pipe, err := command.StdoutPipe()
	if err != nil {
		return moneyHostJournal{}, err
	}
	if err := command.Start(); err != nil {
		return moneyHostJournal{}, err
	}
	journal, parseError := scanMoneyDiffs(service, pipe)
	// Consume the remainder after a parse error so the command can exit.
	if parseError != nil {
		_, _ = io.Copy(io.Discard, pipe)
	}
	waitError := command.Wait()
	if parseError != nil {
		return moneyHostJournal{}, parseError
	}
	if waitError != nil {
		return moneyHostJournal{}, fmt.Errorf("%s: %w", service, waitError)
	}
	return journal, nil
}

func parseMoneyDiffs(service, output string) (moneyHostJournal, error) {
	return scanMoneyDiffs(service, strings.NewReader(output))
}

func scanMoneyDiffs(service string, reader io.Reader) (moneyHostJournal, error) {
	return scanMoneyDiffsWithinLimits(service, reader, moneyDiffRowLimit, moneyEvidenceByteLimit)
}

func scanMoneyDiffsWithinLimits(service string, reader io.Reader, rowLimit, byteLimit int) (moneyHostJournal, error) {
	journal := moneyHostJournal{Roots: map[string]map[uint64]string{}}
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64<<10), moneyDiffLineLimit)
	rows, bytesRead := 0, 0
	for scanner.Scan() {
		line := scanner.Text()
		rows++
		bytesRead += len(line) + 1
		if rows > rowLimit || bytesRead > byteLimit {
			return moneyHostJournal{}, fmt.Errorf("%s: diff history exceeds collection limit", service)
		}
		if line == "" {
			continue
		}
		fields := strings.Split(line, "\t")
		if len(fields) != 4 || fields[0] == "" {
			return moneyHostJournal{}, fmt.Errorf("%s: malformed diff row", service)
		}
		diff, nonceError := strconv.ParseUint(fields[1], 10, 64)
		wire, hexError := hex.DecodeString(fields[3])
		if nonceError != nil || hexError != nil || diff == 0 {
			return moneyHostJournal{}, fmt.Errorf("%s: invalid diff %s/%s", service, fields[0], fields[1])
		}
		transactions, err := types.DecodeDiffTransactions(wire)
		if err != nil {
			return moneyHostJournal{}, fmt.Errorf("%s: decode diff %s/%d: %w", service, fields[0], diff, err)
		}
		// Keep only the identity and root strings, without retaining the hexadecimal transaction column.
		escrowID, rootText := strings.Clone(fields[0]), strings.Clone(fields[2])
		if journal.Roots[escrowID] == nil {
			journal.Roots[escrowID] = map[uint64]string{}
		}
		if _, exists := journal.Roots[escrowID][diff]; exists {
			return moneyHostJournal{}, fmt.Errorf("%s: duplicate diff %s/%d", service, fields[0], diff)
		}
		root, rootError := hex.DecodeString(fields[2])
		if rootError != nil || len(root) != moneyHashLength {
			return moneyHostJournal{}, fmt.Errorf("%s: malformed diff root", service)
		}
		journal.Roots[escrowID][diff] = rootText
		for index, transaction := range transactions {
			if finish := transaction.GetFinishInference(); finish != nil {
				journal.Finishes = append(journal.Finishes, moneyHostFinish{Service: service, Escrow: escrowID, Diff: diff, Root: rootText, Index: index, Finish: finish})
			}
			if batch := transaction.GetUsageChallengeVotes(); batch != nil {
				row := moneyHostBatch{Service: service, Escrow: escrowID, Diff: diff, Index: index, Nonce: batch.InferenceId, History: batch.ClosedByMl, Root: rootText, Batch: batch}
				for _, vote := range batch.Votes {
					if vote != nil && vote.Outcome == types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION {
						row.ViolatingSlots = append(row.ViolatingSlots, vote.VoterSlot)
					}
				}
				journal.Batches = append(journal.Batches, row)
			}
			if transaction.GetStartInference() != nil || transaction.GetUsageChallenge() != nil || transaction.GetUsageChallengeVote() != nil || transaction.GetValidation() != nil || transaction.GetValidationVote() != nil || transaction.GetErrorMiss() != nil {
				journal.Transactions = append(journal.Transactions, moneyHostTransaction{service, escrowID, diff, index, rootText, transaction})
			}
		}
	}
	journal.BytesRead = bytesRead
	return journal, scanner.Err()
}

func moneyHostStores(journals map[string]moneyHostJournal, hosts map[string][]string) map[string]moneyHostStore {
	stores := map[string]moneyHostStore{}
	for service, journal := range journals {
		store := moneyHostStore{Participants: hosts[service], Heads: map[string]moneyHostHead{}}
		for escrow, roots := range journal.Roots {
			head := moneyHostHead{Peers: map[string]bool{}}
			for nonce := range roots {
				head.Nonce = max(head.Nonce, nonce)
			}
			root := roots[head.Nonce]
			for peer, other := range journals {
				if service != peer && root != "" && other.Roots[escrow][head.Nonce] == root {
					head.Peers[peer] = true
				}
			}
			store.Heads[escrow] = head
		}
		stores[service] = store
	}
	return stores
}

type moneyAttempt struct {
	Key     moneyInferenceKey
	Request string
	Host    string
	Node    string
}

type moneyLease struct {
	Node     string
	ID       string
	Escrow   string
	Request  string
	Model    string
	Outcome  string
	Acquired bool
	Released bool
}

type moneyLog struct {
	ProgressDropped int
	Attempts        map[moneyInferenceKey][]moneyAttempt
	Winners         map[string][]moneyAttempt
	Requests        map[string][]string
	Openings        map[moneyInferenceKey][]string
	Warmups         map[moneyInferenceKey][]string
	Polls           map[moneyInferenceKey]string
	Leases          []moneyLease
}

func readMoneyLog(path string) (moneyLog, error) {
	file, err := os.Open(path)
	if err != nil {
		return moneyLog{}, err
	}
	defer file.Close()
	return parseMoneyLog(bufio.NewScanner(file))
}

func parseMoneyLog(scanner *bufio.Scanner) (moneyLog, error) {
	out := moneyLog{
		Attempts: map[moneyInferenceKey][]moneyAttempt{}, Winners: map[string][]moneyAttempt{},
		Requests: map[string][]string{}, Openings: map[moneyInferenceKey][]string{}, Polls: map[moneyInferenceKey]string{}, Warmups: map[moneyInferenceKey][]string{},
	}
	scanner.Buffer(make([]byte, 64<<10), 8<<20)
	var bytesRead uint64
	for scanner.Scan() {
		line := scanner.Text()
		bytesRead += uint64(len(line)) + 1
		if bytesRead > 4*moneyEvidenceByteLimit {
			return out, fmt.Errorf("money log exceeds collection limit")
		}
		if !strings.Contains(line, "nonce committed") && !strings.Contains(line, "attempt crowned") &&
			!strings.Contains(line, "request finished") && !strings.Contains(line, "usage challenge ") &&
			!strings.Contains(line, "escrow warmed") && !strings.Contains(line, "mlnode_") && !strings.Contains(line, "journal skipped progress lines") {
			continue
		}
		jsonStart := strings.IndexByte(line, '{')
		if jsonStart < 0 || !json.Valid([]byte(line[jsonStart:])) {
			return out, fmt.Errorf("malformed money log line")
		}
		decoder := json.NewDecoder(strings.NewReader(line[jsonStart:]))
		decoder.UseNumber()
		var values map[string]any
		if err := decoder.Decode(&values); err != nil {
			return out, err
		}
		fields := map[string]string{}
		for key, value := range values {
			switch field := value.(type) {
			case string:
				fields[key] = field
			case json.Number:
				fields[key] = field.String()
			}
		}
		nonce, nonceError := strconv.ParseUint(fields["nonce"], 10, 64)
		key := moneyInferenceKey{fields["escrow"], nonce}
		attempt := moneyAttempt{Key: key, Request: fields["request"], Host: fields["host"]}
		switch fields["msg"] {
		case "nonce committed", "attempt crowned", "usage challenge opening", "usage challenge poll", "escrow warmed":
			if !strings.Contains(line[:jsonStart], "gateway") {
				return out, fmt.Errorf("gateway money event from unexpected service")
			}
			if nonceError != nil || nonce == 0 || key.Escrow == "" {
				return out, fmt.Errorf("money log %s has no inference identity", fields["msg"])
			}
		}
		switch fields["msg"] {
		case "journal skipped progress lines":
			out.ProgressDropped++
		case "nonce committed":
			if attempt.Request == "" || attempt.Host == "" {
				return out, fmt.Errorf("committed attempt has no request or host")
			}
			out.Attempts[key] = append(out.Attempts[key], attempt)
		case "attempt crowned":
			if attempt.Request == "" || attempt.Host == "" {
				return out, fmt.Errorf("winner has no request or host")
			}
			out.Winners[attempt.Request] = append(out.Winners[attempt.Request], attempt)
		case "request finished":
			if !strings.Contains(line[:jsonStart], "gateway") {
				return out, fmt.Errorf("gateway completion from unexpected service")
			}
			if attempt.Request == "" || fields["outcome"] == "" {
				return out, fmt.Errorf("request completion has no identity or outcome")
			}
			out.Requests[attempt.Request] = append(out.Requests[attempt.Request], fields["outcome"])
		case "usage challenge opening":
			if fields["action"] == "" {
				return out, fmt.Errorf("usage challenge opening has no action")
			}
			if fields["action"] == "applied" {
				diff, err := strconv.ParseUint(fields["diff_nonce"], 10, 64)
				if err != nil || diff == 0 || fields["reason"] == "" {
					return out, fmt.Errorf("malformed applied opening")
				}
				out.Openings[key] = append(out.Openings[key], fields["reason"])
			}
		case "escrow warmed":
			var row struct {
				Served bool `json:"served"`
			}
			if err := json.Unmarshal([]byte(line[jsonStart:]), &row); err != nil {
				return out, err
			}
			if row.Served {
				out.Warmups[key] = append(out.Warmups[key], fields["model"])
			}
		case "usage challenge poll":
			if fields["action"] == "" {
				return out, fmt.Errorf("usage challenge poll has no action")
			}
			if fields["action"] == "finished" {
				if _, exists := out.Polls[key]; exists || fields["outcome"] == "" {
					return out, fmt.Errorf("duplicate or malformed terminal poll for %s", key)
				}
				out.Polls[key] = fields["outcome"]
			}
		}
		switch fields["stage"] {
		case "mlnode_acquire":
			if fields["outcome"] == "acquired" {
				out.Leases = append(out.Leases, moneyLease{
					Node: fields["node_id"], ID: fields["lock_id"], Escrow: fields["escrow_id"],
					Request: fields["request_id"], Model: fields["model"], Acquired: true,
				})
			}
		case "mlnode_release":
			var row struct {
				Released bool `json:"released"`
			}
			if index := strings.IndexByte(line, '{'); index >= 0 && json.Unmarshal([]byte(line[index:]), &row) == nil && row.Released {
				out.Leases = append(out.Leases, moneyLease{
					Node: fields["node_id"], ID: fields["lock_id"], Request: fields["request_id"],
					Outcome: fields["outcome"], Released: true,
				})
			}
		}
	}
	return out, scanner.Err()
}

func readMoneyJournalArtifact(dir string, journals *moneyJournals) error {
	return readBoundedMoneyArtifact(dir, executionJournalFile, moneyEvidenceByteLimit, journals)
}

func readBoundedMoneyArtifact(dir, name string, byteLimit int64, output any) error {
	file, err := os.Open(filepath.Join(dir, name))
	if err != nil {
		return fmt.Errorf("read %s: %w", name, err)
	}
	defer file.Close()
	body, err := io.ReadAll(io.LimitReader(file, byteLimit+1))
	if err != nil {
		return err
	}
	if int64(len(body)) > byteLimit {
		return fmt.Errorf("%s exceeds evidence byte limit", name)
	}
	return json.Unmarshal(body, output)
}
