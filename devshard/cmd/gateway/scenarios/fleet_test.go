package scenarios

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"common/chainoracle/blocks"
	"common/completionapi"

	devshardpkg "devshard"
	"devshard/bridge"
	"devshard/chainoracle/blocks/headertime"
	"devshard/cmd/gateway/filters"
	"devshard/cmd/gateway/registry"
	"devshard/gatewayprotocol/streamevidence"
	"devshard/heightsync"
	"devshard/host"
	"devshard/internal/statetest"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/state"
	"devshard/storage"
	"devshard/stub"
	"devshard/types"
	"devshard/user"
)

var (
	errParticipantOffline = errors.New("participant: offline")
	errReasonNotModelled  = errors.New("not modelled by the fleet")
	errParticipantStalled = errors.New("participant: stalled until the fleet is released")
	errPromptOverContext  = errors.New("participant: prompt over the host's context length")
	errGatewayExited      = errors.New("fleet: the gateway process that owned this session exited")
)

const (
	executionTimeoutSeconds = 1920
	bytesPerToken           = 4
)

// participantBehaviour is what one participant does, read at the moment it is asked; only the validator's verdict is fixed when an escrow is built.
type participantBehaviour struct {
	delay          time.Duration
	cancelLag      time.Duration
	completionGate <-chan struct{}
	stall          bool
	offline        bool
	votesOffline   bool
	votesInvalid   bool
	inputTokens    uint64
	contextLimit   uint64
	unlisted       bool
}

// fleetEscrow keeps the user side in its own storage, so every session recovers from it as production does.
type fleetEscrow struct {
	group       []types.SlotAssignment
	store       *storage.Memory
	machine     *state.StateMachine
	open        bool
	exited      *atomic.Bool
	stopCadence func()
	session     *user.Session
	hosts       []*host.Host
	clients     []user.HostClient
	diffs       diffLog
}

// indexedEscrowSession is what the registry's own session handle offers: the session and the record reads the open-record index uses.
type indexedEscrowSession interface {
	registry.EscrowSession
	registry.OpenRecordReader
	ChatFloorOpen() bool
	AwaitChatFloor(ctx context.Context) error
	AwaitWarmupFloor(ctx context.Context) error
}

// fleetSessionHandle stops the escrow's cadence and marks its session closed when the gateway closes it.
type fleetSessionHandle struct {
	indexedEscrowSession
	escrowID    string
	fleet       *hostFleet
	closed      func()
	stopCadence func()
}

func (handle fleetSessionHandle) PrepareInferenceFn(chooser user.ParamsForHost) (*user.PreparedInference, error) {
	handle.fleet.awaitNonceDraws(handle.escrowID)
	return handle.indexedEscrowSession.PrepareInferenceFn(chooser)
}

func (handle fleetSessionHandle) Close() error {
	defer handle.closed()
	handle.stopCadence()
	return handle.indexedEscrowSession.Close()
}

// diffLog keeps every diff the session has sent, once per nonce and in nonce order.
type diffLog struct {
	mu      sync.Mutex
	entries []types.Diff
}

func (log *diffLog) record(diffs []types.Diff) {
	log.mu.Lock()
	defer log.mu.Unlock()
	for _, diff := range diffs {
		position, found := slices.BinarySearchFunc(log.entries, diff.Nonce, func(entry types.Diff, nonce uint64) int {
			switch {
			case entry.Nonce < nonce:
				return -1
			case entry.Nonce > nonce:
				return 1
			}
			return 0
		})
		if !found {
			log.entries = slices.Insert(log.entries, position, diff)
		}
	}
}

func (log *diffLog) upTo(latestNonce uint64) []types.Diff {
	log.mu.Lock()
	defer log.mu.Unlock()
	var stored []types.Diff
	for _, entry := range log.entries {
		if entry.Nonce <= latestNonce {
			stored = append(stored, entry)
		}
	}
	return stored
}

const bubbleHeightSyncK = 10

func bubbleObservedHeight() (uint64, []byte, bool) {
	return uint64(time.Now().Unix()), []byte{0xaa}, true
}

type bubbleOracle struct{}

func (bubbleOracle) Latest(context.Context) (*blocks.Header, error) {
	height := time.Now().Unix()
	return blocks.HashOnlyHeader(height, time.Unix(height, 0), "fake-chain", []byte{0xaa}), nil
}

// bubbleHeaders is the header map of the same chain: one block a second of bubble time.
type bubbleHeaders struct{ testutil.HeightClock }

func (bubbleHeaders) StoredAt(height uint64) (headertime.Record, bool) {
	if height > uint64(time.Now().Unix()) {
		return headertime.Record{}, false
	}
	return headertime.Record{Hash: []byte{0xaa}, TimeMs: int64(height) * testutil.HeightClockBlockMs}, true
}

func (o bubbleOracle) At(ctx context.Context, _ int64) (*blocks.Header, error) { return o.Latest(ctx) }

func (bubbleOracle) Prove(context.Context, string, int64) (*blocks.Proof, error) {
	return nil, blocks.ErrProveNotImplemented
}

func (bubbleOracle) Subscribe(context.Context, int64) (<-chan *blocks.Header, error) {
	closed := make(chan *blocks.Header)
	close(closed)
	return closed, nil
}

// hostFleet serves every escrow the fake chain holds from real hosts, one per participant slot.
type hostFleet struct {
	t              *testing.T
	chain          *fakeChain
	creator        *signing.Secp256k1Signer
	signers        map[string]*signing.Secp256k1Signer
	order          []string
	validationRate uint32
	armedFloor     bool
	usageChallenge *usageScenario

	behavioursMu sync.Mutex
	behaviours   map[string]*participantBehaviour

	escrowsMu sync.Mutex
	escrows   map[string]*fleetEscrow

	released    chan struct{}
	releaseOnce sync.Once

	firstLongPromptContext uint64
	firstLongPromptHost    string

	sendsMu sync.Mutex
	sends   map[string]int

	drawGatesMu sync.Mutex
	drawGates   map[string]chan struct{}
}

func newHostFleet(t *testing.T, blockchain *fakeChain, creator *signing.Secp256k1Signer, participants []*signing.Secp256k1Signer, validationRate uint32) *hostFleet {
	fleet := &hostFleet{
		t: t, chain: blockchain, creator: creator, validationRate: validationRate,
		signers:    map[string]*signing.Secp256k1Signer{},
		behaviours: map[string]*participantBehaviour{},
		escrows:    map[string]*fleetEscrow{},
		released:   make(chan struct{}),
		sends:      map[string]int{},
		drawGates:  map[string]chan struct{}{},
	}
	for _, participant := range participants {
		fleet.signers[participant.Address()] = participant
		fleet.order = append(fleet.order, participant.Address())
		fleet.behaviours[participant.Address()] = &participantBehaviour{}
	}
	return fleet
}

func formatEscrowID(escrowID uint64) string { return strconv.FormatUint(escrowID, 10) }

func (f *hostFleet) behaviourOf(address string) participantBehaviour {
	f.behavioursMu.Lock()
	defer f.behavioursMu.Unlock()
	return *f.behaviours[address]
}

func (f *hostFleet) changeBehaviour(indexes []int, change func(*participantBehaviour)) {
	f.behavioursMu.Lock()
	defer f.behavioursMu.Unlock()
	if indexes == nil {
		for _, address := range f.order {
			change(f.behaviours[address])
		}
		return
	}
	for _, index := range indexes {
		change(f.behaviours[f.order[index]])
	}
}

// contextOf is the context a participant runs for one prompt: the first host sent a long prompt keeps the spec's shorter one.
func (f *hostFleet) contextOf(address string, promptBytes int) uint64 {
	f.behavioursMu.Lock()
	defer f.behavioursMu.Unlock()
	if f.firstLongPromptContext > 0 && promptBytes > longPromptBytes {
		if f.firstLongPromptHost == "" {
			f.firstLongPromptHost = address
		}
		if f.firstLongPromptHost == address {
			return f.firstLongPromptContext
		}
	}
	return f.behaviours[address].contextLimit
}

// shortenedHost is the participant that took the first long prompt, empty before one was sent.
func (f *hostFleet) shortenedHost() string {
	f.behavioursMu.Lock()
	defer f.behavioursMu.Unlock()
	return f.firstLongPromptHost
}

func (f *hostFleet) release() { f.releaseOnce.Do(func() { close(f.released) }) }

func (f *hostFleet) holdNonceDraws(escrowID string) {
	f.drawGatesMu.Lock()
	defer f.drawGatesMu.Unlock()
	f.drawGates[escrowID] = make(chan struct{})
}

func (f *hostFleet) releaseNonceDraws(escrowID string) {
	f.drawGatesMu.Lock()
	defer f.drawGatesMu.Unlock()
	if gate, held := f.drawGates[escrowID]; held {
		close(gate)
		delete(f.drawGates, escrowID)
	}
}

func (f *hostFleet) awaitNonceDraws(escrowID string) {
	f.drawGatesMu.Lock()
	gate := f.drawGates[escrowID]
	f.drawGatesMu.Unlock()
	if gate == nil {
		return
	}
	select {
	case <-gate:
	case <-f.released:
	}
}

// serving opens a session as servingSessions does, with a drain cadence standing in for production's heartbeat.
func (f *hostFleet) serving(_ context.Context, escrowID string) (registry.EscrowSession, error) {
	return f.open(escrowID, true)
}

// readOnly opens a session as readOnlySessions does, with no cadence.
func (f *hostFleet) readOnly(_ context.Context, escrowID string) (registry.EscrowSession, error) {
	return f.open(escrowID, false)
}

// open recovers the session from the escrow's storage and refuses to open a second one over a session still open.
func (f *hostFleet) open(escrowID string, withCadence bool) (registry.EscrowSession, error) {
	built, err := f.escrowFor(escrowID)
	if err != nil {
		return nil, err
	}
	f.escrowsMu.Lock()
	defer f.escrowsMu.Unlock()
	if built.open {
		return nil, fmt.Errorf("session for %s requested while one is still open", escrowID)
	}
	exited := &atomic.Bool{}
	clients := make([]user.HostClient, 0, len(built.clients))
	for _, client := range built.clients {
		sessionClient := *client.(*fleetClient)
		if f.behaviourOf(sessionClient.address).unlisted {
			clients = append(clients, unlistedClient{address: sessionClient.address})
			continue
		}
		sessionClient.exited = exited
		clients = append(clients, &sessionClient)
	}
	var sessionStore storage.Storage = built.store
	var nativeStore *usageSessionStore
	if f.usageChallenge != nil {
		nativeStore = &usageSessionStore{Memory: built.store}
		sessionStore = nativeStore
	}
	session, machine, err := user.RecoverSession(sessionStore, f.creator, signing.NewSecp256k1Verifier(), escrowID, "", built.group, clients)
	if err != nil {
		return nil, fmt.Errorf("opening the fleet session of %s: %w", escrowID, err)
	}
	session.SetObservedHeight(bubbleObservedHeight)
	session.SetHeightSyncCadence(bubbleHeightSyncK, uint64(len(built.group)))
	built.machine, built.open, built.exited, built.session = machine, true, exited, session
	var closeOnce sync.Once
	closed := func() {
		closeOnce.Do(func() {
			f.escrowsMu.Lock()
			defer f.escrowsMu.Unlock()
			if built.exited == exited {
				built.open = false
			}
		})
	}
	stopCadence := func() {}
	var gate []registry.HandleOption
	if withCadence {
		stopCadence = f.startDrainCadence(escrowID, session, machine)
		gate = append(gate, registry.WithChatFloorGate())
		session.SetDisableHeightSyncHeartbeat(true)
		session.StartHeartbeatLoop()
	}
	built.stopCadence = stopCadence
	handle := registry.NewSessionHandle(session, machine, gate...)
	if nativeStore != nil {
		nativeStore.closeSession = func() {
			stopCadence()
			closed()
		}
		return handle, nil
	}
	indexedHandle, indexed := handle.(indexedEscrowSession)
	if !indexed {
		stopCadence()
		built.open = false
		return nil, fmt.Errorf("the session handle of %s offers no record reads", escrowID)
	}
	return fleetSessionHandle{indexedEscrowSession: indexedHandle, escrowID: escrowID, fleet: f, closed: closed, stopCadence: stopCadence}, nil
}

// startDrainCadence models composeHeartbeatSpan's drain of queued host txs and, on an armedFloor spec, runs the session's heartbeat every 24 s as production does; the harness sends the queued txs every 24 s in one diff.
func (f *hostFleet) startDrainCadence(escrowID string, session *user.Session, machine *state.StateMachine) func() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(heightsync.DefaultHeartbeatInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-f.released:
				return
			case <-ticker.C:
				if machine.Phase() != types.PhaseActive {
					continue
				}
				if f.armedFloor {
					if err := session.MaybeHeartbeat(ctx); err != nil {
						f.t.Logf("heartbeat of %s: %v", escrowID, err)
					}
				}
				if len(session.PendingTxs()) == 0 {
					continue
				}
				if err := session.SendPendingDiff(ctx); err != nil {
					f.t.Logf("drain cadence of %s: %v", escrowID, err)
				}
			}
		}
	}()
	var stopOnce sync.Once
	return func() {
		stopOnce.Do(func() {
			cancel()
			<-done
		})
	}
}

// severOpenSessions models the exit of the gateway process that owns every session still open: its hosts stay, its calls fail, and a new session may open.
func (f *hostFleet) severOpenSessions() int {
	f.escrowsMu.Lock()
	var cadences []func()
	var sessions []*user.Session
	for _, built := range f.escrows {
		if !built.open {
			continue
		}
		built.exited.Store(true)
		built.open = false
		cadences = append(cadences, built.stopCadence)
		sessions = append(sessions, built.session)
	}
	f.escrowsMu.Unlock()
	for _, stopCadence := range cadences {
		stopCadence()
	}
	for _, session := range sessions {
		session.StopHeartbeatLoop()
	}
	return len(cadences)
}

func (f *hostFleet) userMachine(escrowID string) (*state.StateMachine, bool) {
	f.escrowsMu.Lock()
	defer f.escrowsMu.Unlock()
	built, known := f.escrows[escrowID]
	if !known || built.machine == nil {
		return nil, false
	}
	return built.machine, true
}

func (f *hostFleet) builtEscrowIDs() []string {
	f.escrowsMu.Lock()
	defer f.escrowsMu.Unlock()
	ids := make([]string, 0, len(f.escrows))
	for escrowID := range f.escrows {
		ids = append(ids, escrowID)
	}
	return ids
}

func (f *hostFleet) escrowFor(escrowID string) (*fleetEscrow, error) {
	f.escrowsMu.Lock()
	defer f.escrowsMu.Unlock()
	if built, known := f.escrows[escrowID]; known {
		return built, nil
	}
	numericID, err := strconv.ParseUint(escrowID, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("escrow id %q is not numeric: %w", escrowID, err)
	}
	record, found := f.chain.escrowRecord(numericID)
	if !found {
		return nil, fmt.Errorf("escrow %s is not on the fake chain", escrowID)
	}
	signers := make([]*signing.Secp256k1Signer, len(record.slots))
	for index, address := range record.slots {
		signers[index] = f.signers[address]
	}
	group := testutil.MakeGroup(signers)
	configuration := f.sessionConfig(len(group))
	verifier := signing.NewSecp256k1Verifier()
	built := &fleetEscrow{group: group, store: testutil.MustMemoryStore(f.t, escrowID, f.creator.Address(), configuration, group, record.amount)}
	for _, signer := range signers {
		hostMachine := statetest.MustStateMachine(f.t, escrowID, configuration, group, record.amount, f.creator.Address(), verifier, state.WithStateRootAndProtocolVersion(testutil.SessionVersion()))
		var validator devshardpkg.ValidationEngine = stub.NewValidationEngine()
		if behaviour := f.behaviourOf(signer.Address()); behaviour.votesInvalid {
			validator = invalidVerdicts{}
		}
		options := []host.HostOption{host.WithGrace(100), host.WithValidator(validator), host.WithChainOracle(bubbleOracle{})}
		if f.usageChallenge != nil {
			hostStore := testutil.MustMemoryStore(f.t, escrowID, f.creator.Address(), configuration, group, record.amount)
			options = append(options, host.WithValidator(usageScenarioValidator{valid: f.usageChallenge.assignedValid}), host.WithStorage(hostStore), host.WithEpochID(1))
		}
		hostNode, err := host.NewHost(hostMachine, signer, participantEngine{fleet: f, address: signer.Address()}, escrowID, group, nil, options...)
		if err != nil {
			return nil, fmt.Errorf("building host %s of %s: %w", signer.Address(), escrowID, err)
		}
		f.t.Cleanup(hostNode.Close)
		hostNode.Start()
		built.hosts = append(built.hosts, hostNode)
	}
	for index, hostNode := range built.hosts {
		built.clients = append(built.clients, &fleetClient{
			inner: &user.InProcessClient{Host: hostNode}, fleet: f, address: signers[index].Address(), escrow: built,
		})
	}
	f.escrows[escrowID] = built
	return built, nil
}

func (f *hostFleet) sessionConfig(groupSize int) types.SessionConfig {
	params, _, _ := f.chain.EscrowParams(context.Background())
	configuration := testutil.DefaultConfig(groupSize)
	configuration.TokenPrice = params.TokenPrice
	configuration.FeePerNonce = params.FeePerNonce
	configuration.CreateDevshardFee = params.CreateDevshardFee
	configuration.ExecutionTimeout = executionTimeoutSeconds
	if f.usageChallenge != nil && f.usageChallenge.sealDuringPoll {
		configuration.ExecutionTimeout = 120
		configuration.InferenceSealGraceNonces = 1
		configuration.AutoSealEveryNNonces = 1
	}
	if f.validationRate > 0 {
		configuration.ValidationRate = f.validationRate
	}
	return types.NormalizeSessionConfig(configuration, groupSize)
}

// participantEngine answers the way its participant currently behaves.
type participantEngine struct {
	fleet   *hostFleet
	address string
}

func (e participantEngine) Execute(ctx context.Context, request devshardpkg.ExecuteRequest) (*devshardpkg.ExecuteResult, error) {
	behaviour := e.fleet.behaviourOf(e.address)
	if behaviour.stall {
		<-e.fleet.released
		return nil, errParticipantStalled
	}
	if behaviour.completionGate != nil {
		select {
		case <-behaviour.completionGate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if behaviour.delay > 0 {
		timer := time.NewTimer(behaviour.delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	contextLimit := e.fleet.contextOf(e.address, len(request.Prompt))
	if inputTokens := uint64(len(request.Prompt)) / bytesPerToken; contextLimit > 0 && inputTokens+request.MaxTokens > contextLimit {
		writeContextRefusal(request, contextLimit, inputTokens)
		return nil, errPromptOverContext
	}
	answer := stub.NewInferenceEngine()
	if behaviour.inputTokens > 0 {
		answer.InputTokens = behaviour.inputTokens
	}
	if err := signStreamedAnswer(answer); err != nil {
		return nil, err
	}
	if usage := e.fleet.usageChallenge; usage != nil && usage.replay != nil && request.MaxTokens == usageReplayMaxTokens {
		answer.ResponseBody = usage.replay.body
		answer.ResponseHash = usage.replay.bodyHash
		answer.ServedHash = usage.replay.servedHash
	}
	if usage := e.fleet.usageChallenge; usage != nil && usage.noOutputTokens {
		answer.OutputTokens = 0
	}
	return answer.Execute(ctx, request)
}

// signStreamedAnswer makes the Finish commit to the stream writeStreamedAnswer sends, so an honest participant's answer binds.
func signStreamedAnswer(answer *stub.InferenceEngine) error {
	var stream bytes.Buffer
	writeStreamedAnswer(&stream)
	body, err := streamevidence.Payload(streamevidence.DataLines(stream.Bytes()))
	if err != nil {
		return fmt.Errorf("storing the streamed answer: %w", err)
	}
	served, err := stub.HashServedView(body)
	if err != nil {
		return err
	}
	stored := sha256.Sum256(body)
	answer.ResponseBody, answer.ResponseHash, answer.ServedHash = body, stored[:], served
	return nil
}

// writeContextRefusal relays vLLM's context-length 400 the way cmd/devshardd/inference/execute.go:101-110 does: one data event with the id overwritten, then [DONE].
func writeContextRefusal(request devshardpkg.ExecuteRequest, contextLimit, inputTokens uint64) {
	if request.ResponseWriter == nil {
		return
	}
	message := fmt.Sprintf("This model's maximum context length is %d tokens. However, you requested %d output tokens and your prompt contains %d input tokens, for a total of %d tokens. Please reduce the length of the input prompt or the number of requested output tokens.",
		contextLimit, request.MaxTokens, inputTokens, inputTokens+request.MaxTokens)
	body, err := json.Marshal(map[string]any{
		"error": map[string]any{"message": message, "type": "BadRequestError", "param": "input_tokens", "code": http.StatusBadRequest},
		"id":    fmt.Sprintf("devshard-%s-%d", request.EscrowID, request.InferenceID),
	})
	if err != nil {
		return
	}
	fmt.Fprintf(request.ResponseWriter, "data: %s\n\ndata: [DONE]\n\n", body)
}

// streamResponseWriter hands the attempt's stream to the engine as transport/server.go:505 does; it is no http.Flusher, so the stub engine's success path writes nothing to it.
type streamResponseWriter struct {
	stream io.Writer
	header http.Header
}

func (w *streamResponseWriter) Header() http.Header {
	if w.header == nil {
		w.header = http.Header{}
	}
	return w.header
}

func (w *streamResponseWriter) Write(chunk []byte) (int, error) { return w.stream.Write(chunk) }

func (w *streamResponseWriter) WriteHeader(int) {}

// invalidVerdicts votes every validation invalid.
type invalidVerdicts struct{}

func (invalidVerdicts) Validate(context.Context, devshardpkg.ValidateRequest) (*devshardpkg.ValidateResult, error) {
	return &devshardpkg.ValidateResult{Valid: false, Reason: "participant votes invalid"}, nil
}

// fleetClient is one participant as the session sees it: offline when told, and a timeout verifier replaying transport/server.go in process.
type fleetClient struct {
	inner   *user.InProcessClient
	fleet   *hostFleet
	address string
	escrow  *fleetEscrow
	exited  *atomic.Bool
}

func (c *fleetClient) gatewayExited() bool { return c.exited != nil && c.exited.Load() }

func (c *fleetClient) Send(ctx context.Context, request host.HostRequest, stream io.Writer, receiptHandler func(*host.HostResponse)) (*host.HostResponse, error) {
	if c.gatewayExited() {
		return nil, errGatewayExited
	}
	if c.fleet.behaviourOf(c.address).offline {
		return nil, errParticipantOffline
	}
	c.fleet.countSend(c.address)
	c.escrow.diffs.record(request.Diffs)
	guarded := &guardedWriter{target: stream}
	guardedReceipts := func(response *host.HostResponse) {
		if receiptHandler != nil && !guarded.isClosed() {
			receiptHandler(response)
		}
	}
	type sent struct {
		response *host.HostResponse
		err      error
	}
	done := make(chan sent, 1)
	go func() {
		response, err := c.sendInProcess(ctx, request, guarded, guardedReceipts)
		done <- sent{response: response, err: err}
	}()
	select {
	case result := <-done:
		return result.response, result.err
	case <-ctx.Done():
		guarded.close()
		time.Sleep(c.fleet.behaviourOf(c.address).cancelLag)
		return nil, ctx.Err()
	}
}

// sendInProcess is user.InProcessClient.Send with the stream handed to the engine, so an engine's own events reach the gateway as they do over HTTP.
func (c *fleetClient) sendInProcess(ctx context.Context, request host.HostRequest, stream io.Writer, receiptHandler func(*host.HostResponse)) (*host.HostResponse, error) {
	hostNode := c.inner.Host
	var replay *usageReplayRace
	var attempt int
	if usage := c.fleet.usageChallenge; usage != nil && usage.replay != nil && request.Payload != nil && request.Payload.MaxTokens == usageReplayMaxTokens {
		replay = usage.replay
		attempt = int(replay.attempts.Add(1))
		if attempt == 1 {
			receiptHandler = nil
		}
	}
	response, err := hostNode.HandleRequest(ctx, request)
	if err != nil {
		return nil, err
	}
	if receiptHandler != nil {
		receiptHandler(response)
	}
	if usage := c.fleet.usageChallenge; usage != nil && usage.interruptedStream != nil &&
		request.Payload != nil && request.Payload.MaxTokens == usageScenarioMaxTokens && response.ExecutionJob != nil {
		return nil, usage.interruptedStream.interrupt(ctx, hostNode, response.ExecutionJob)
	}
	var received bytes.Buffer
	stream = io.MultiWriter(stream, &received)
	defer func() { response.ReceivedResponseHashes = receivedHashes(received.String()) }()
	switch {
	case response.ExecutionJob != nil:
		if replay != nil {
			if err := replay.awaitRelease(ctx, attempt, request.Nonce); err != nil {
				return nil, err
			}
		}
		response.ExecutionJob.ResponseWriter = &streamResponseWriter{stream: stream}
		if result, executeErr := hostNode.RunExecution(ctx, response.ExecutionJob); executeErr == nil && result != nil && len(result.ResponseBody) > 0 {
			if replay != nil {
				replay.write(stream, attempt)
			} else if usage := c.fleet.usageChallenge; usage != nil && request.Payload != nil && request.Payload.MaxTokens == usageScenarioMaxTokens {
				usage.recordStreamNonce(request.Nonce)
				writeDisputedScenarioStream(stream, usage.finishBeforeStreamEnds)
				if usage.finishBeforeStreamEnds {
					<-ctx.Done()
				}
			} else {
				writeStreamedAnswer(stream)
			}
		}
		response.Mempool = hostNode.MempoolTxs()
	case len(response.CachedResponseBody) > 0:
		writeStreamedAnswer(stream)
	}
	return response, nil
}

// receivedHashes hashes the stream line by line, as the HTTP client does while it parses the response.
func receivedHashes(stream string) [][32]byte {
	hasher := completionapi.NewReceivedResponseHasher()
	for line := range strings.SplitSeq(stream, "\n") {
		hasher.Add(line)
	}
	return hasher.Sums()
}

// writeStreamedAnswer is the role marker, one content delta that finishes the answer and [DONE], as user.InProcessClient writes them.
func writeStreamedAnswer(stream io.Writer) {
	fmt.Fprintf(stream, "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\n")
	fmt.Fprintf(stream, "data: {\"choices\":[{\"delta\":{\"content\":\"stub\"},\"finish_reason\":\"stop\"}]}\n\n")
	fmt.Fprintf(stream, "data: [DONE]\n\n")
}

func (c *fleetClient) GetSignatures(ctx context.Context, nonce uint64) (map[uint32][]byte, error) {
	if c.gatewayExited() {
		return nil, errGatewayExited
	}
	if c.fleet.behaviourOf(c.address).offline {
		return nil, errParticipantOffline
	}
	return c.inner.GetSignatures(ctx, nonce)
}

func (c *fleetClient) VerifyTimeout(ctx context.Context, inferenceID uint64, reason types.TimeoutReason, payload *host.InferencePayload, diffs []types.Diff, _ host.TimeoutArtifacts) (bool, []byte, uint32, []*types.DevshardTx, string, error) {
	if c.gatewayExited() {
		return false, nil, 0, nil, "", errGatewayExited
	}
	behaviour := c.fleet.behaviourOf(c.address)
	if behaviour.offline || behaviour.votesOffline {
		return false, nil, 0, nil, "", errParticipantOffline
	}
	verifier := c.inner.Host
	if len(diffs) > 0 {
		c.escrow.diffs.record(diffs)
		verifier.ApplyCatchUpDiffs(diffs)
	}
	snapshot, record, found := verifier.SnapshotForTimeout(inferenceID)
	if !found || record == nil {
		return false, nil, 0, nil, "", fmt.Errorf("inference %d not found", inferenceID)
	}
	mempool := verifier.MempoolTxs()
	executor := c.executorFor(inferenceID)
	var accept bool
	var err error
	switch reason {
	case types.TimeoutReason_TIMEOUT_REASON_REFUSED:
		accept, err = host.VerifyRefusedTimeout(ctx, snapshot, inferenceID, record, payload, mempool, executor, verifier, verifier)
	case types.TimeoutReason_TIMEOUT_REASON_EXECUTION:
		accept, err = host.VerifyExecutionTimeout(ctx, snapshot, inferenceID, record, mempool, executor, verifier, verifier)
	default:
		return false, nil, 0, nil, "", errReasonNotModelled
	}
	if err != nil {
		return false, nil, 0, nil, "", err
	}
	if !accept {
		return false, nil, 0, host.RecoveryTxsFor(verifier.MempoolTxs(), inferenceID), "", nil
	}
	content, err := types.CanonicalSignedBytes(&types.TimeoutVoteContent{
		EscrowId: verifier.EscrowID(), InferenceId: inferenceID, Reason: reason, Accept: true,
	})
	if err != nil {
		return false, nil, 0, nil, "", err
	}
	signature, err := verifier.Signer().Sign(content)
	if err != nil {
		return false, nil, 0, nil, "", err
	}
	return true, signature, verifier.PrimarySlot(), nil, "", nil
}

func (c *fleetClient) VerifyErrorMiss(context.Context, uint64, []types.Diff, host.TimeoutArtifacts) (bool, []byte, uint32, []*types.DevshardTx, string, error) {
	return false, nil, 0, nil, "", errReasonNotModelled
}

func (c *fleetClient) executorFor(inferenceID uint64) host.ExecutorClient {
	executorIndex := int(inferenceID % uint64(len(c.escrow.hosts)))
	executorAddress := c.escrow.group[executorIndex].ValidatorAddress
	if c.fleet.behaviourOf(executorAddress).offline {
		return nil
	}
	return executorAdapter{executor: c.escrow.hosts[executorIndex], fleet: c.fleet}
}

// executorAdapter answers a verifier's questions to the executor in process, as transport/server.go:816-859 does over HTTP.
type executorAdapter struct {
	executor *host.Host
	fleet    *hostFleet
}

func (a executorAdapter) GetMempool(context.Context) ([]*types.DevshardTx, error) {
	return a.executor.MempoolTxs(), nil
}

func (a executorAdapter) ChallengeCatchUp(ctx context.Context, inferenceID uint64, diffs []types.DiffWire, _ string) error {
	done := make(chan error, 1)
	go func() {
		_, _, err := a.executor.ChallengeReceiptWire(ctx, inferenceID, nil, diffs, nil)
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-a.fleet.released:
		return errParticipantStalled
	}
}

func (a executorAdapter) ChallengeReceipt(ctx context.Context, inferenceID uint64, payload *host.InferencePayload, diffs []types.Diff) ([]byte, []*types.DevshardTx, error) {
	type challenged struct {
		receipt []byte
		err     error
	}
	done := make(chan challenged, 1)
	go func() {
		receipt, _, err := a.executor.ChallengeReceipt(ctx, inferenceID, payload, diffs)
		done <- challenged{receipt: receipt, err: err}
	}()
	select {
	case result := <-done:
		if result.err != nil {
			return nil, nil, result.err
		}
		return result.receipt, host.RecoveryTxsFor(a.executor.MempoolTxs(), inferenceID), nil
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	case <-a.fleet.released:
		return nil, nil, errParticipantStalled
	}
}

// guardedWriter drops writes once the caller of Send has given up, so a late stream never races the caller.
type guardedWriter struct {
	mu     sync.Mutex
	target io.Writer
	closed bool
}

func (w *guardedWriter) Write(chunk []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || w.target == nil {
		return len(chunk), nil
	}
	return w.target.Write(chunk)
}

func (w *guardedWriter) isClosed() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.closed
}

func (w *guardedWriter) close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
}

func testFleetSigners(t *testing.T, count int) []*signing.Secp256k1Signer {
	t.Helper()
	signers := make([]*signing.Secp256k1Signer, count)
	for index := range signers {
		signers[index] = testutil.MustGenerateKey(t)
	}
	return signers
}

func testFleetChain(participants []*signing.Secp256k1Signer, creator *signing.Secp256k1Signer) *fakeChain {
	addresses := make([]string, len(participants))
	for index, participant := range participants {
		addresses[index] = participant.Address()
	}
	shape := testFakeChain(inferenceEpoch()).shape
	shape.participants = addresses
	shape.wallets = map[string]uint64{creator.Address(): 10_000_000}
	return newFakeChain(shape)
}

// Test flow:
//  1. Build a fleet over a chain that holds no escrow 4242.
//  2. Assert asking the fleet to serve escrow 4242 returns an error rather than stopping the test.
func TestFleetRefusesAnEscrowTheChainDoesNotHold(t *testing.T) {
	participants, creator := testFleetSigners(t, 4), testutil.MustGenerateKey(t)
	fleet := newHostFleet(t, testFleetChain(participants, creator), creator, participants, 0)
	t.Cleanup(fleet.release)

	if _, err := fleet.serving(context.Background(), "4242"); err == nil {
		t.Fatalf("serving(4242) = nil error, want an error for an escrow the chain does not hold")
	}
}

// openFlooredSession opens a serving session, as the registry does, and waits until its height floor is open.
func openFlooredSession(t *testing.T, fleet *hostFleet, escrowID string) registry.EscrowSession {
	t.Helper()
	session, err := fleet.serving(t.Context(), escrowID)
	if err != nil {
		t.Fatalf("serving(%s) = %v, want nil", escrowID, err)
	}
	t.Cleanup(func() { _ = session.Close() })
	gate, gated := session.(indexedEscrowSession)
	if !gated {
		t.Fatalf("the handle %T offers no floor gate", session)
	}
	if err := gate.AwaitChatFloor(t.Context()); err != nil {
		t.Fatalf("AwaitChatFloor() = %v, want nil", err)
	}
	return session
}

// prepareFleetInference commits one start on a floored session, ready to send to its executor.
func prepareFleetInference(t *testing.T, session registry.EscrowSession) *user.PreparedInference {
	t.Helper()
	prepared, err := session.PrepareInferenceFn(func(user.HostBinding) (user.InferenceParams, bool, context.Context, error) {
		return user.InferenceParams{Model: "llama", Prompt: testutil.TestPrompt, InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: time.Now().Unix()}, false, nil, nil
	})
	if err != nil {
		t.Fatalf("PrepareInferenceFn() = %v, want nil", err)
	}
	return prepared
}

// Test flow:
//  1. Fund escrow on the chain and make every participant stall after its receipt, inside a bubble.
//  2. Send a prepared request to its stalling executor with a context that ends after one second.
//  3. Assert Send returns the cancellation within that second rather than blocking on the stalled host.
func TestFleetClientReturnsWhenTheCallerGivesUp(t *testing.T) {
	participants, creator := testFleetSigners(t, 4), testutil.MustGenerateKey(t)
	synctest.Test(t, func(t *testing.T) {
		blockchain := testFleetChain(participants, creator)
		escrowID := formatEscrowID(blockchain.fundEscrow(creator.Address(), "scenario-model", 1_000_000))
		fleet := newHostFleet(t, blockchain, creator, participants, 0)
		t.Cleanup(fleet.release)
		session := openFlooredSession(t, fleet, escrowID)
		fleet.changeBehaviour(nil, func(behaviour *participantBehaviour) { behaviour.stall = true })
		prepared := prepareFleetInference(t, session)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		started := time.Now()

		_, sendErr := session.UserSession().SendOnly(ctx, prepared, nil, nil)

		if !errors.Is(sendErr, context.DeadlineExceeded) {
			t.Fatalf("Send() = %v, want context.DeadlineExceeded once the caller gives up", sendErr)
		}
		if elapsed := time.Since(started); elapsed > time.Second {
			t.Fatalf("Send() returned after %s, want at most 1s", elapsed)
		}
	})
}

// Test flow:
//  1. Fund an escrow on the chain and give every participant a one-token context, inside a bubble.
//  2. Send a prepared request to its executor, collecting the stream.
//  3. Assert the stream is vLLM's 400 relayed as devshardd relays it, one data event and [DONE], and that the gateway's parser reads the host's limit and the request's total from it.
func TestFleetHostOverItsContextRelaysVLLMsRefusal(t *testing.T) {
	participants, creator := testFleetSigners(t, 4), testutil.MustGenerateKey(t)
	synctest.Test(t, func(t *testing.T) {
		blockchain := testFleetChain(participants, creator)
		escrowID := formatEscrowID(blockchain.fundEscrow(creator.Address(), "scenario-model", 1_000_000))
		fleet := newHostFleet(t, blockchain, creator, participants, 0)
		t.Cleanup(fleet.release)
		session := openFlooredSession(t, fleet, escrowID)
		fleet.changeBehaviour(nil, func(behaviour *participantBehaviour) { behaviour.contextLimit = 1 })
		prepared := prepareFleetInference(t, session)
		var stream bytes.Buffer

		_, sendErr := session.UserSession().SendOnly(t.Context(), prepared, &stream, nil)

		events := strings.Split(strings.TrimSuffix(stream.String(), "\n\n"), "\n\n")
		if sendErr != nil || len(events) != 2 || events[1] != "data: [DONE]" {
			t.Fatalf("Send() = %v with stream %q, want nil and one data event before [DONE]", sendErr, stream.String())
		}
		var refusal struct {
			Error struct {
				Message string `json:"message"`
				Code    int    `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(strings.TrimPrefix(events[0], "data: ")), &refusal); err != nil || refusal.Error.Code != http.StatusBadRequest {
			t.Fatalf("json.Unmarshal(%q) = %v with code %d, want nil and 400", events[0], err, refusal.Error.Code)
		}
		wantRequested := uint64(len(testutil.TestPrompt))/bytesPerToken + testutil.TestMaxTokens
		if contextLimit, contextRequested := filters.CapabilityLimits(refusal.Error.Message); contextLimit != 1 || contextRequested != wantRequested {
			t.Fatalf("CapabilityLimits(%q) = (%d, %d), want (1, %d)", refusal.Error.Message, contextLimit, contextRequested, wantRequested)
		}
	})
}

// Test flow:
//  1. Open a serving session on a funded escrow inside a bubble, then sever every open session as a gateway exit would.
//  2. Assert one session was severed and a new serving session opens over it.
//  3. Assert the severed session can no longer reach its hosts: its finalize fails.
func TestFleetSeveredSessionLosesItsHostsAndMakesRoomForANewOne(t *testing.T) {
	participants, creator := testFleetSigners(t, 4), testutil.MustGenerateKey(t)
	synctest.Test(t, func(t *testing.T) {
		blockchain := testFleetChain(participants, creator)
		escrowID := formatEscrowID(blockchain.fundEscrow(creator.Address(), "scenario-model", 1_000_000))
		fleet := newHostFleet(t, blockchain, creator, participants, 0)
		t.Cleanup(fleet.release)
		severed, err := fleet.serving(t.Context(), escrowID)
		if err != nil {
			t.Fatalf("serving(%s) = %v, want nil", escrowID, err)
		}

		severedCount := fleet.severOpenSessions()
		reopened, reopenErr := fleet.serving(t.Context(), escrowID)

		if severedCount != 1 || reopenErr != nil {
			t.Fatalf("severOpenSessions() = %d, serving again = %v, want 1 and nil", severedCount, reopenErr)
		}
		t.Cleanup(func() { _ = reopened.Close() })
		withSession, exposed := severed.(interface{ UserSession() *user.Session })
		if !exposed {
			t.Fatalf("the severed handle %T exposes no user session", severed)
		}
		if err := withSession.UserSession().Finalize(t.Context()); err == nil {
			t.Fatalf("Finalize() on the severed session = nil, want an error: its hosts are gone with the process")
		}
	})
}

// Test flow:
//  1. Record diffs out of order with a repeated nonce in a diff log.
//  2. Ask the log for the diffs up to nonce 2.
//  3. Assert the answer holds nonces 1 and 2 once each, in order.
func TestFleetDiffLogKeepsNonceOrderAndDropsRepeats(t *testing.T) {
	var log diffLog
	log.record([]types.Diff{{Nonce: 3}, {Nonce: 1}})
	log.record([]types.Diff{{Nonce: 2}, {Nonce: 1}})

	stored := log.upTo(2)

	if len(stored) != 2 || stored[0].Nonce != 1 || stored[1].Nonce != 2 {
		t.Fatalf("upTo(2) = %v, want nonces [1 2]", stored)
	}
}

func (f *hostFleet) GetHostInfo(address string) (*bridge.HostInfo, error) {
	if f.behaviourOf(address).unlisted {
		return nil, fmt.Errorf("participant %s: %w", address, bridge.ErrParticipantNotFound)
	}
	return &bridge.HostInfo{URL: "fleet://" + address}, nil
}

func (f *hostFleet) countSend(address string) {
	f.sendsMu.Lock()
	defer f.sendsMu.Unlock()
	f.sends[address]++
}

func (f *hostFleet) sendsTo(address string) int {
	f.sendsMu.Lock()
	defer f.sendsMu.Unlock()
	return f.sends[address]
}

type unlistedClient struct{ address string }

func (c unlistedClient) Send(context.Context, host.HostRequest, io.Writer, func(*host.HostResponse)) (*host.HostResponse, error) {
	return nil, fmt.Errorf("host %s: %w", c.address, user.ErrHostAbsentFromChain)
}

// inferencesStartedOn counts the attempts started on an escrow, read from the diffs its hosts were sent; drain diffs start none.
func (f *hostFleet) inferencesStartedOn(escrowID string) int {
	f.escrowsMu.Lock()
	built, known := f.escrows[escrowID]
	f.escrowsMu.Unlock()
	if !known {
		return 0
	}
	started := 0
	for _, diff := range built.diffs.upTo(math.MaxUint64) {
		for _, transaction := range diff.Txs {
			if transaction.GetStartInference() != nil {
				started++
			}
		}
	}
	return started
}
