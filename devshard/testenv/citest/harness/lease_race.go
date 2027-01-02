package harness

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"devshard/storage"
	"devshard/testenv/config"
	"devshard/testenv/mockchain/adminface"
	"devshard/testenv/mockopenai"

	"github.com/stretchr/testify/require"
)

type LeaseSnapshot struct {
	Total           int
	Pending         int
	Submitted       int
	Skipped         int
	DuplicateGroups int
	Rows            []LeaseRow
}

type LeaseRow struct {
	InferenceID     uint64
	InstanceAddress string
	Status          string
	ClaimedAt       string
}

const leaseSnapshotExecTimeout = 5 * time.Second

func (s *Stack) PostgresLeaseSnapshot(t *testing.T, cfg *config.File) LeaseSnapshot {
	t.Helper()
	snap, err := s.TryPostgresLeaseSnapshot(cfg)
	require.NoError(t, err)
	return snap
}

func (s *Stack) TryPostgresLeaseSnapshot(cfg *config.File) (LeaseSnapshot, error) {
	user, db, pass := postgresCreds(cfg)
	dupRaw, err := s.ComposeExecOutputTimeout(leaseSnapshotExecTimeout, "devshard-postgres",
		"env", "PGPASSWORD="+pass,
		"psql", "-U", user, "-d", db, "-At",
		"-c", `SELECT COUNT(*) FROM (
			SELECT epoch_id, escrow_id, inference_id
			FROM devshard_validation_leases
			GROUP BY 1, 2, 3
			HAVING COUNT(*) > 1
		) d`)
	if err != nil {
		return LeaseSnapshot{}, err
	}
	dup, err := strconv.Atoi(strings.TrimSpace(dupRaw))
	if err != nil {
		return LeaseSnapshot{}, fmt.Errorf("parse duplicate_groups %q: %w", dupRaw, err)
	}

	countsRaw, err := s.ComposeExecOutputTimeout(leaseSnapshotExecTimeout, "devshard-postgres",
		"env", "PGPASSWORD="+pass,
		"psql", "-U", user, "-d", db, "-At", "-F", ",",
		"-c", `SELECT
			COUNT(*)::text,
			COUNT(*) FILTER (WHERE status = 'pending')::text,
			COUNT(*) FILTER (WHERE status = 'submitted')::text,
			COUNT(*) FILTER (WHERE status = 'skipped')::text
		FROM devshard_validation_leases`)
	if err != nil {
		return LeaseSnapshot{}, err
	}
	parts := strings.Split(strings.TrimSpace(countsRaw), ",")
	if len(parts) != 4 {
		return LeaseSnapshot{}, fmt.Errorf("unexpected counts row %q", countsRaw)
	}
	total, _ := strconv.Atoi(parts[0])
	pending, _ := strconv.Atoi(parts[1])
	submitted, _ := strconv.Atoi(parts[2])
	skipped, _ := strconv.Atoi(parts[3])

	rowsRaw, err := s.ComposeExecOutputTimeout(leaseSnapshotExecTimeout, "devshard-postgres",
		"env", "PGPASSWORD="+pass,
		"psql", "-U", user, "-d", db, "-At", "-F", "|",
		"-c", `SELECT inference_id, instance_address, status, claimed_at
			FROM devshard_validation_leases
			ORDER BY claimed_at DESC LIMIT 50`)
	if err != nil {
		return LeaseSnapshot{}, err
	}
	var rows []LeaseRow
	for _, line := range strings.Split(strings.TrimSpace(rowsRaw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		cols := strings.Split(line, "|")
		if len(cols) != 4 {
			return LeaseSnapshot{}, fmt.Errorf("unexpected lease row %q", line)
		}
		inf, err := strconv.ParseUint(cols[0], 10, 64)
		if err != nil {
			return LeaseSnapshot{}, err
		}
		rows = append(rows, LeaseRow{
			InferenceID:     inf,
			InstanceAddress: cols[1],
			Status:          cols[2],
			ClaimedAt:       cols[3],
		})
	}

	return LeaseSnapshot{
		Total:           total,
		Pending:         pending,
		Submitted:       submitted,
		Skipped:         skipped,
		DuplicateGroups: dup,
		Rows:            rows,
	}, nil
}

func postgresCreds(cfg *config.File) (user, db, pass string) {
	user = config.DefaultPostgresUser
	db = config.DefaultPostgresDB
	pass = config.DefaultPostgresPassword
	if cfg != nil {
		if cfg.Postgres.User != "" {
			user = cfg.Postgres.User
		}
		if cfg.Postgres.Database != "" {
			db = cfg.Postgres.Database
		}
		if cfg.Postgres.Password != "" {
			pass = cfg.Postgres.Password
		}
	}
	return user, db, pass
}

func RequireLeaseExclusivityPass(t *testing.T, snap LeaseSnapshot, minLeases int) {
	t.Helper()
	require.Equal(t, 0, snap.DuplicateGroups,
		"duplicate (epoch_id, escrow_id, inference_id) groups: %+v", snap)
	RequireLeaseOneOwnerPerInference(t, snap)
	require.GreaterOrEqual(t, snap.Total, minLeases,
		"lease rows=%d < min=%d (pending=%d submitted=%d skipped=%d)",
		snap.Total, minLeases, snap.Pending, snap.Submitted, snap.Skipped)
	t.Logf("citest: lease exclusivity PASS total=%d pending=%d submitted=%d skipped=%d",
		snap.Total, snap.Pending, snap.Submitted, snap.Skipped)
}

func RequireLeaseOneOwnerPerInference(t *testing.T, snap LeaseSnapshot) {
	t.Helper()
	if err := leaseOneOwnerConflict(snap); err != nil {
		t.Fatalf("%v", err)
	}
}

func leaseOneOwnerConflict(snap LeaseSnapshot) error {
	owners := make(map[uint64]string, len(snap.Rows))
	for _, r := range snap.Rows {
		if prev, ok := owners[r.InferenceID]; ok {
			if prev != r.InstanceAddress {
				return fmt.Errorf("citest: inference_id=%d has multiple owners %q and %q (status=%s)",
					r.InferenceID, prev, r.InstanceAddress, r.Status)
			}
			return fmt.Errorf("citest: inference_id=%d appears more than once in lease snapshot (owner=%s)",
				r.InferenceID, r.InstanceAddress)
		}
		owners[r.InferenceID] = r.InstanceAddress
	}
	return nil
}

var invalidMockVoteMarkers = []string{
	"not sent to the validator node",
	"validation_result=invalid",
}

// See devshard/docs/testenv.md#lease-and-fault-helpers.
func RequireMockValidationsPassed(t *testing.T, stack *Stack, cfg *config.File) {
	t.Helper()
	services := make([]string, 0, len(cfg.Hosts))
	for _, host := range cfg.Hosts {
		services = append(services, host.ID)
	}
	logs, err := stack.ComposeLogsAll(services...)
	require.NoError(t, err)
	lines := strings.Split(logs, "\n")
	for _, line := range lines {
		for _, marker := range invalidMockVoteMarkers {
			if strings.Contains(line, marker) {
				t.Fatalf("citest: validator voted invalid on a mock reply: %s\n%s", line, validationLinesFor(lines, line))
			}
		}
	}
}

var voteInferenceID = regexp.MustCompile(`\binference_?[iI]d=(\d+)\b`)

func validationLinesFor(lines []string, vote string) string {
	m := voteInferenceID.FindStringSubmatch(vote)
	if m == nil {
		return ""
	}
	var out []string
	for _, line := range lines {
		if id := voteInferenceID.FindStringSubmatch(line); id != nil && id[1] == m[1] {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

func SetValidationRate(t *testing.T, client *http.Client, mockDapiHTTP string, rateBps uint32) {
	t.Helper()
	rate := rateBps
	PatchTestenvParams(t, client, mockDapiHTTP, adminface.ParamsRequest{ValidationRate: &rate})
}

func SetValidationRate100(t *testing.T, client *http.Client, mockDapiHTTP string) {
	t.Helper()
	SetValidationRate(t, client, mockDapiHTTP, 10000)
}

func WarmEscrowOnBothReplicas(t *testing.T, stack *Stack, cfg *config.File, escrowID string) {
	t.Helper()
	for _, h := range cfg.Hosts {
		WarmEscrowOnHost(t, stack, cfg, h.ID, escrowID)
	}
}

// See devshard/docs/testenv.md#readiness-and-waiting.
func WarmEscrowOnHost(t *testing.T, stack *Stack, cfg *config.File, hostID, escrowID string) {
	t.Helper()
	require.NotEmpty(t, escrowID)
	require.NotEmpty(t, hostID)
	ver := cfg.Versiond.VersionName
	url := fmt.Sprintf("http://%s:8080/%s/sessions/%s/mempool", hostID, ver, escrowID)
	var (
		attempts int
		lastErr  string
		lastOut  string
	)
	ok := assertEventually(t, 2*time.Minute, 2*time.Second, func() bool {
		attempts++
		out, err := stack.ComposeExecOutput("mock-chain", "wget", "-q", "-O", "-", "-T", "15", url)
		if err != nil {
			lastErr = err.Error()
			maybeLogWaitAttempt(t, "warm escrow "+hostID, attempts, lastErr)
			return false
		}
		lastOut = out
		return true
	})
	if !ok {
		DumpComposeLogs(t, stack, hostID, "versiond-0", "versiond-1", "versiond-router", "gateway")
		t.Fatalf("citest: warm %s mempool not 200 after %d attempts → %s: %s", hostID, attempts, url, lastErr)
	}
	t.Logf("citest: warm %s → %s (%d bytes)", hostID, url, len(lastOut))
}

const hostDiffProbeCeil uint64 = 10000

// See devshard/docs/testenv.md#readiness-and-waiting.
func WaitHostDurableNonce(t *testing.T, stack *Stack, cfg *config.File, hostID, escrowID string, want uint64, timeout time.Duration) uint64 {
	t.Helper()
	require.NotEmpty(t, escrowID)
	require.NotEmpty(t, hostID)
	ver := cfg.Versiond.VersionName
	deadline := time.Now().Add(timeout)
	var (
		attempts int
		lastErr  string
		last     uint64
	)
	for time.Now().Before(deadline) {
		attempts++
		n, err := hostDurableNonce(stack, ver, hostID, escrowID, want)
		if err != nil {
			lastErr = err.Error()
			maybeLogWaitAttempt(t, "host durable nonce "+hostID, attempts, lastErr)
			time.Sleep(2 * time.Second)
			continue
		}
		last = n
		if n >= want {
			t.Logf("citest: %s durable nonce=%d (want>=%d) after %d attempts", hostID, n, want, attempts)
			return n
		}
		lastErr = fmt.Sprintf("nonce=%d < %d", n, want)
		time.Sleep(2 * time.Second)
	}
	DumpComposeLogs(t, stack, hostID, "versiond-0", "versiond-1", "versiond-router", "gateway")
	t.Fatalf("citest: %s durable nonce=%d < %d after %s (%d attempts): %s",
		hostID, last, want, timeout, attempts, lastErr)
	return last
}

func hostDurableNonce(stack *Stack, ver, hostID, escrowID string, want uint64) (uint64, error) {
	var max uint64
	for from := uint64(1); from <= hostDiffProbeCeil; {
		to := from + uint64(storage.DiffPageMaxNonces) - 1
		if to > hostDiffProbeCeil {
			to = hostDiffProbeCeil
		}
		url := fmt.Sprintf("http://%s:8080/%s/sessions/%s/diffs?from=%d&to=%d", hostID, ver, escrowID, from, to)
		out, err := stack.ComposeExecOutput("mock-chain", "wget", "-q", "-O", "-", "-T", "15", url)
		if err != nil {
			return 0, fmt.Errorf("%s: %w", url, err)
		}
		n, err := maxDiffNonceJSON(out)
		if err != nil {
			return 0, err
		}
		if n > max {
			max = n
		}
		if max >= want || n == 0 {
			return max, nil
		}
		from = to + 1
	}
	return max, nil
}

func maxDiffNonceJSON(raw string) (uint64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return 0, nil
	}
	var recs []struct {
		Diff struct {
			Nonce uint64 `json:"nonce"`
		} `json:"diff"`
	}
	if err := json.Unmarshal([]byte(raw), &recs); err != nil {
		return 0, fmt.Errorf("decode diffs %q: %w", truncateForLog(raw, 200), err)
	}
	var max uint64
	for _, rec := range recs {
		if rec.Diff.Nonce > max {
			max = rec.Diff.Nonce
		}
	}
	return max, nil
}

func truncateForLog(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

func DriveLeaseRaceLoad(t *testing.T, client *http.Client, gatewayURL, model string, nonStream, stream int) {
	t.Helper()
	if client == nil {
		client = GatewayChatClient()
	}
	adminKey := TestenvAdminAPIKey
	for i := 0; i < nonStream; i++ {
		req := ChatCompletionRequest{
			Model: model,
			Messages: []ChatMessage{
				{Role: "user", Content: fmt.Sprintf("citest validation lease race non-stream %d", i)},
			},
			MaxTokens: 32,
		}
		resp := PostGatewayChatCompletion(t, client, gatewayURL, adminKey, req)
		RequireMockOpenAIContent(t, resp.Choices[0].Message.Content)
	}
	for i := 0; i < stream; i++ {
		req := ChatCompletionRequest{
			Model: model,
			Messages: []ChatMessage{
				{Role: "user", Content: fmt.Sprintf("citest validation lease race stream %d", i)},
			},
			MaxTokens: 32,
		}
		content, _ := PostGatewayChatCompletionStream(t, client, gatewayURL, adminKey, req)
		RequireMockOpenAIContent(t, content)
	}
}

func PatchVersiondLeaseTTL(t *testing.T, composePath, leaseTTL, retryInterval string) {
	t.Helper()
	PatchComposeEnvKey(t, composePath, "DEVSHARD_VALIDATION_LEASE_TTL", leaseTTL)
	PatchComposeEnvKey(t, composePath, "DEVSHARD_VALIDATION_RETRY_INTERVAL", retryInterval)
}

func PauseMockOpenAI(t *testing.T, client *http.Client, mockOpenAIURL string) {
	t.Helper()
	status := 503
	PatchMockOpenAIFault(t, client, mockOpenAIURL, mockopenai.FaultPatch{HTTPStatus: &status})
}

func SlowMockOpenAI(t *testing.T, client *http.Client, mockOpenAIURL string, latencyMs int) {
	t.Helper()
	zero := 0
	PatchMockOpenAIFault(t, client, mockOpenAIURL, mockopenai.FaultPatch{
		LatencyMs:        &latencyMs,
		StreamChunkDelay: &zero,
		StreamTTFTMs:     &zero,
	})
}

func HoldLeasePendingStretch(t *testing.T, stack *Stack, cfg *config.File, minPending int, hold, tick time.Duration, onTick func(LeaseSnapshot)) LeaseSnapshot {
	t.Helper()
	if tick <= 0 {
		tick = 500 * time.Millisecond
	}
	if hold <= 0 {
		hold = 2 * time.Second
	}
	deadline := time.Now().Add(hold)
	peak := stack.PostgresLeaseSnapshot(t, cfg)
	require.GreaterOrEqual(t, peak.Pending, minPending, "stretch requires pending already elevated")
	require.Equal(t, 0, peak.DuplicateGroups)
	RequireLeaseOneOwnerPerInference(t, peak)
	if onTick != nil {
		onTick(peak)
	}
	for time.Now().Before(deadline) {
		time.Sleep(tick)
		snap := stack.PostgresLeaseSnapshot(t, cfg)
		require.Equal(t, 0, snap.DuplicateGroups, "duplicates during pending stretch: %+v", snap)
		RequireLeaseOneOwnerPerInference(t, snap)
		require.GreaterOrEqual(t, snap.Pending, minPending,
			"pending dropped during stretch (got %d want >=%d); not a sustained Validate hold",
			snap.Pending, minPending)
		if snap.Pending > peak.Pending ||
			(snap.Pending == peak.Pending && snap.Submitted > peak.Submitted) {
			peak = snap
		}
		if onTick != nil {
			onTick(snap)
		}
	}
	t.Logf("citest: pending stretch held >=%d for %s (peak pending=%d submitted=%d)",
		minPending, hold, peak.Pending, peak.Submitted)
	return peak
}

func WaitLeasePendingDrain(t *testing.T, stack *Stack, cfg *config.File, terminalAtHold, pendingAtHold int, timeout time.Duration) LeaseSnapshot {
	t.Helper()
	floor := terminalAtHold + pendingAtHold
	deadline := time.Now().Add(timeout)
	var last LeaseSnapshot
	for time.Now().Before(deadline) {
		last = stack.PostgresLeaseSnapshot(t, cfg)
		require.Equal(t, 0, last.DuplicateGroups, "duplicates while draining pending")
		terminal := last.Submitted + last.Skipped
		if last.Pending == 0 && terminal >= floor {
			t.Logf("citest: pending drained terminal=%d (submitted=%d skipped=%d floor=%d)",
				terminal, last.Submitted, last.Skipped, floor)
			return last
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatalf("citest: pending drain incomplete after %s (pending=%d submitted=%d skipped=%d want terminal>=%d)",
		timeout, last.Pending, last.Submitted, last.Skipped, floor)
	return last
}

// See devshard/docs/testenv.md#lease-and-fault-helpers.
func WaitLeasePending(t *testing.T, stack *Stack, cfg *config.File, minPending int, timeout time.Duration) LeaseSnapshot {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last LeaseSnapshot
	for time.Now().Before(deadline) {
		last = stack.PostgresLeaseSnapshot(t, cfg)
		if last.Pending >= minPending {
			return last
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatalf("citest: pending leases=%d < %d after %s (total=%d submitted=%d skipped=%d)",
		last.Pending, minPending, timeout, last.Total, last.Submitted, last.Skipped)
	return last
}

func WaitLeasePendingUnderLoad(t *testing.T, stack *Stack, cfg *config.File, minPending int, timeout time.Duration, load func(stop <-chan struct{})) LeaseSnapshot {
	t.Helper()
	stop := make(chan struct{})
	var stopOnce sync.Once
	stopLoad := func() { stopOnce.Do(func() { close(stop) }) }
	t.Cleanup(stopLoad)

	var mu sync.Mutex
	var last, hit LeaseSnapshot
	var found bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer stopLoad()
		deadline := time.Now().Add(timeout)
		for time.Now().Before(deadline) {
			snap, err := stack.TryPostgresLeaseSnapshot(cfg)
			if err != nil {
				time.Sleep(50 * time.Millisecond)
				continue
			}
			mu.Lock()
			last = snap
			if snap.Pending >= minPending {
				hit = snap
				found = true
				mu.Unlock()
				return
			}
			mu.Unlock()
			time.Sleep(50 * time.Millisecond)
		}
	}()

	loadDone := make(chan struct{})
	go func() {
		defer close(loadDone)
		load(stop)
	}()

	select {
	case <-done:
	case <-time.After(timeout + 15*time.Second):
		stopLoad()
	}
	select {
	case <-loadDone:
	case <-time.After(5 * time.Second):
		t.Logf("citest: load still running after stop")
	}

	mu.Lock()
	defer mu.Unlock()
	if !found {
		t.Fatalf("citest: pending leases=%d < %d after %s under load (total=%d submitted=%d skipped=%d)",
			last.Pending, minPending, timeout, last.Total, last.Submitted, last.Skipped)
	}
	return hit
}

func WaitLeasePendingZero(t *testing.T, stack *Stack, cfg *config.File, timeout time.Duration) LeaseSnapshot {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last LeaseSnapshot
	for time.Now().Before(deadline) {
		last = stack.PostgresLeaseSnapshot(t, cfg)
		if last.Pending == 0 {
			return last
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatalf("citest: pending leases still %d after %s (total=%d submitted=%d skipped=%d)",
		last.Pending, timeout, last.Total, last.Submitted, last.Skipped)
	return last
}

func WaitLeaseSubmittedGrowth(t *testing.T, stack *Stack, cfg *config.File, minSubmitted int, timeout time.Duration) LeaseSnapshot {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last LeaseSnapshot
	for time.Now().Before(deadline) {
		last = stack.PostgresLeaseSnapshot(t, cfg)
		require.Equal(t, 0, last.DuplicateGroups, "duplicates while waiting for submit")
		if last.Submitted >= minSubmitted {
			return last
		}
		time.Sleep(time.Second)
	}
	t.Fatalf("citest: submitted=%d < %d after %s (pending=%d total=%d)",
		last.Submitted, minSubmitted, timeout, last.Pending, last.Total)
	return last
}

func WaitLeaseTerminal(t *testing.T, stack *Stack, cfg *config.File, minTerminal int, timeout time.Duration) LeaseSnapshot {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last LeaseSnapshot
	for time.Now().Before(deadline) {
		last = stack.PostgresLeaseSnapshot(t, cfg)
		require.Equal(t, 0, last.DuplicateGroups, "duplicates while waiting for terminal leases")
		if last.Submitted+last.Skipped >= minTerminal {
			return last
		}
		time.Sleep(time.Second)
	}
	t.Fatalf("citest: terminal(submitted+skipped)=%d < %d after %s (pending=%d total=%d)",
		last.Submitted+last.Skipped, minTerminal, timeout, last.Pending, last.Total)
	return last
}
