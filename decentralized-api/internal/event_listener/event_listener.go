package event_listener

import (
	"context"
	"decentralized-api/apiconfig"
	"decentralized-api/broker"
	"decentralized-api/chainphase"
	"decentralized-api/cosmosclient"
	"decentralized-api/internal/bls"
	"decentralized-api/internal/event_listener/chainevents"
	"decentralized-api/internal/startup"
	"decentralized-api/statsstorage"
	"decentralized-api/upgrade"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strconv"
	"sync/atomic"
	"time"

	"common/logging"

	"github.com/gorilla/websocket"
	"github.com/productscience/inference/x/inference/types"
)

const (
	// BLS Typed Event Types (from EmitTypedEvent)
	blsKeyGenerationInitiatedEvent    = "inference.bls.EventKeyGenerationInitiated"
	blsVerifyingPhaseStartedEvent     = "inference.bls.EventVerifyingPhaseStarted"
	blsDisputePhaseStartedEvent       = "inference.bls.EventDisputePhaseStarted"
	blsDKGFailedEvent                 = "inference.bls.EventDKGFailed"
	blsGroupPublicKeyGeneratedEvent   = "inference.bls.EventGroupPublicKeyGenerated"
	blsThresholdSigningRequestedEvent = "inference.bls.EventThresholdSigningRequested"

	newBlockEventType      = "tendermint/event/NewBlock"
	txEventType            = "tendermint/event/Tx"
	systemBarrierEventType = "decentralized-api/event/Barrier"
)

// TODO: write tests properly
type EventListener struct {
	nodeBroker            *broker.Broker
	configManager         *apiconfig.ConfigManager
	transactionRecorder   cosmosclient.InferenceCosmosClient
	blsManager            *bls.BlsManager
	nodeCaughtUp          atomic.Bool
	phaseTracker          *chainphase.ChainPhaseTracker
	dispatcher            *OnNewBlockDispatcher
	cancelFunc            context.CancelFunc
	rewardRecoveryChecker *startup.RewardRecoveryChecker
	statsStorage          statsstorage.StatsStorage
	hostEvents            *apiconfig.HostEventRing
	escrowQuery           escrowQuerier
	participantAddress    string
	onNewBlockHeader      func(chainphase.BlockInfo)

	eventHandlers []EventHandler

	ws            *websocket.Conn
	blockObserver *BlockObserver
	feed          *HostEventFeed
	hostStore     HostEventStore
	hostDataDir   string
}

type EventListenerOption func(*EventListener)

func WithStatsStorage(storage statsstorage.StatsStorage) EventListenerOption {
	return func(el *EventListener) {
		el.statsStorage = storage
	}
}

// WithHostEventPersistence attaches the durable feed store. dataDir holds host_events.head.
func WithHostEventPersistence(store HostEventStore, dataDir string) EventListenerOption {
	return func(el *EventListener) {
		el.hostStore = store
		el.hostDataDir = dataDir
	}
}

// WithHostEventRing enables escrow/maintenance ingest into the GetHostEvents ring.
func WithHostEventRing(ring *apiconfig.HostEventRing) EventListenerOption {
	return func(el *EventListener) {
		el.hostEvents = ring
	}
}

// WithEscrowQuerier supplies GetEscrow for slot-membership filtering on escrow events.
func WithEscrowQuerier(q escrowQuerier) EventListenerOption {
	return func(el *EventListener) {
		el.escrowQuery = q
	}
}

// WithParticipantAddress overrides broker/recorder address lookup (tests and optional inject).
func WithParticipantAddress(addr string) EventListenerOption {
	return func(el *EventListener) {
		el.participantAddress = addr
	}
}

// WithOnNewBlockHeader is called for every committed NewBlock after the
// height/hash are parsed. Used to feed the chainoracle tipcache. Failures
// in ProcessNewBlock do not skip this callback.
func WithOnNewBlockHeader(fn func(chainphase.BlockInfo)) EventListenerOption {
	return func(el *EventListener) {
		el.onNewBlockHeader = fn
	}
}

func NewEventListener(
	configManager *apiconfig.ConfigManager,
	offChainValidator pocValidator,
	nodeBroker *broker.Broker,
	transactionRecorder cosmosclient.InferenceCosmosClient,
	phaseTracker *chainphase.ChainPhaseTracker,
	cancelFunc context.CancelFunc,
	blsManager *bls.BlsManager,
	opts ...EventListenerOption,
) *EventListener {
	// Create the new block dispatcher
	dispatcher := NewOnNewBlockDispatcherFromCosmosClient(
		nodeBroker,
		configManager,
		offChainValidator,
		&transactionRecorder,
		phaseTracker,
		DefaultReconciliationConfig,
	)

	eventHandlers := []EventHandler{
		&BlsTransactionEventHandler{},
		&InferenceFinishedEventHandler{},
		&InferenceStatusUpdatedEventHandler{},
		&SubmitProposalEventHandler{},
		&DevshardEscrowCreatedEventHandler{},
		&DevshardEscrowSettledEventHandler{},
		&MaintenanceScheduledEventHandler{},
		&MaintenanceCanceledEventHandler{},
		&WarmKeyGrantedEventHandler{},
		&WarmKeyRevokedEventHandler{},
	}

	bo := NewBlockObserver(configManager)

	el := &EventListener{
		nodeBroker:            nodeBroker,
		transactionRecorder:   transactionRecorder,
		configManager:         configManager,
		phaseTracker:          phaseTracker,
		dispatcher:            dispatcher,
		cancelFunc:            cancelFunc,
		blsManager:            blsManager,
		eventHandlers:         eventHandlers,
		blockObserver:         bo,
		rewardRecoveryChecker: startup.NewRewardRecoveryChecker(phaseTracker, &transactionRecorder, configManager),
	}
	for _, opt := range opts {
		opt(el)
	}

	// Filter out tx events the DAPI has no handler for at the producer, before
	// they take a slot in the bounded tx queue. This uses the exact same gate
	// (hasHandler) the consumer applies after dequeue, so it never drops an
	// event that would have been handled. Barrier events bypass this filter in
	// processBlock, so per-block progress still advances.
	bo.SetRelevanceFilter(el.hasHandler)
	if bo.tmClient != nil {
		bo.results = newBlockResultsCache(bo.tmClient, blockResultsCacheSize)
	}
	if el.hostEvents != nil {
		el.feed = newHostEventFeed(el)
		bo.feedNotify = el.feed.notify
	}

	return el
}

// HostEventFeed is the feed whose cursor and stall flag GetHostEvents reads.
func (el *EventListener) HostEventFeed() *HostEventFeed {
	if el == nil {
		return nil
	}
	return el.feed
}

func (el *EventListener) openWsConnAndSubscribe() {
	websocketUrl := getWebsocketUrl(el.configManager.GetChainNodeConfig().Url)
	logging.Info("Connecting to websocket at", types.EventProcessing, "url", websocketUrl)

	ws, _, err := websocket.DefaultDialer.Dial(websocketUrl, nil)
	if err != nil {
		logging.Error("Failed to connect to websocket", types.EventProcessing, "error", err)
		log.Fatal("dial:", err)
	}
	el.ws = ws

	// Subscribe only to NewBlock events; all Tx events will be polled via BlockObserver
	subscribeToEvents(el.ws, 1, "tm.event='NewBlock'")

	logging.Info("Subscribed to NewBlock only; Tx will be polled by BlockObserver.", types.EventProcessing)
}

func (el *EventListener) Start(ctx context.Context) {
	el.openWsConnAndSubscribe()
	defer el.ws.Close()

	go el.startSyncStatusChecker(ctx)

	// Start processing of Tx events sourced by BlockObserver
	el.processEvents(ctx, el.blockObserver.Queue)

	blockEventQueue := NewUnboundedQueue[*chainevents.JSONRPCResponse]()
	defer blockEventQueue.Close()
	el.processBlockEvents(ctx, blockEventQueue)

	// Start BlockObserver and the ordered host-event feed.
	go el.blockObserver.Process(ctx)
	if el.feed != nil {
		go el.feed.Run(ctx)
	}

	el.listen(ctx, blockEventQueue, el.blockObserver.Queue)
}

func worker(
	ctx context.Context,
	eventQueue *UnboundedQueue[*chainevents.JSONRPCResponse],
	processEvent func(event *chainevents.JSONRPCResponse, workerName string),
	workerName string) {
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case event, ok := <-eventQueue.Out:
				if !ok {
					logging.Warn(workerName+": event channel is closed", types.System)
					return
				}
				if event == nil {
					logging.Error(workerName+": received nil chain event", types.System)
				} else {
					processEvent(event, workerName)
				}
			}
		}
	}()
}

func (el *EventListener) processEvents(ctx context.Context, mainQueue *UnboundedQueue[*chainevents.JSONRPCResponse]) {
	const numWorkers = 10
	for i := 0; i < numWorkers; i++ {
		worker(ctx, mainQueue, el.processEvent, "process_events_"+strconv.Itoa(i))
	}
}

func (el *EventListener) processBlockEvents(ctx context.Context, blockQueue *UnboundedQueue[*chainevents.JSONRPCResponse]) {
	const numWorkers = 2
	for i := 0; i < numWorkers; i++ {
		worker(ctx, blockQueue, el.processEvent, "process_block_events")
	}
}

func (el *EventListener) listen(ctx context.Context, blockQueue, mainQueue *UnboundedQueue[*chainevents.JSONRPCResponse]) {
	for {
		select {
		case <-ctx.Done():
			logging.Info("Close ws connection", types.EventProcessing)
			return
		default:
			_, message, err := el.ws.ReadMessage()
			if err != nil {
				logging.Warn("Failed to read a websocket message", types.EventProcessing, "errorType", fmt.Sprintf("%T", err), "error", err)

				if websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway, websocket.CloseAbnormalClosure) {
					logging.Warn("Websocket connection closed", types.EventProcessing, "errorType", fmt.Sprintf("%T", err), "error", err)

					if upgrade.CheckForUpgrade(el.configManager) {
						logging.Error("Upgrade required! Shutting down the entire system...", types.Upgrades)
						el.cancelFunc()
						return
					}

				}

				logging.Warn("Close websocket connection", types.EventProcessing)
				el.ws.Close()

				logging.Warn("Reopen websocket", types.EventProcessing)
				time.Sleep(10 * time.Second)

				el.openWsConnAndSubscribe()
				continue
			}

			// logging.Debug("Raw websocket message received", types.EventProcessing, "raw_message_bytes", string(message))

			var event chainevents.JSONRPCResponse
			if err = json.Unmarshal(message, &event); err != nil {
				logging.Error("Error unmarshalling message to JSONRPCResponse", types.EventProcessing, "error", err, "raw_message_bytes", string(message))
				continue
			}

			// Detailed logging for event type evaluation
			isNewBlockTypeComparison := event.Result.Data.Type == newBlockEventType
			logging.Info("Event unmarshalled. Evaluating type...", types.EventProcessing,
				"event_id", event.ID,
				"subscription_query", event.Result.Query,
				"result_data_type", event.Result.Data.Type,
				"comparing_against_type", newBlockEventType,
				"is_new_block_event_type_result", isNewBlockTypeComparison)

			if isNewBlockTypeComparison {
				logging.Info("Event classified as NewBlock", types.EventProcessing, "ID", event.ID, "subscription_query", event.Result.Query, "result_data_type", event.Result.Data.Type)
				blockQueue.In <- &event
				continue
			}

			// We no longer subscribe to Tx over WS; ignore other event types
			logging.Debug("Ignoring non-NewBlock WS event", types.EventProcessing, "type", event.Result.Data.Type)
		}
	}
}

func (el *EventListener) startSyncStatusChecker(ctx context.Context) {
	chainNodeUrl := el.configManager.GetChainNodeConfig().Url
	hasTriedVersionSync := false

	ticker := time.NewTicker(syncStatusPollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		status, err := getStatus(chainNodeUrl)
		if err != nil {
			logging.Error("Error getting node status", types.EventProcessing, "error", err)
			el.feed.NoteStatusFailure()
			continue
		}
		el.feed.NoteStatusOK()
		// The node is "synced" if it's NOT catching up.
		isSynced := !status.SyncInfo.CatchingUp
		wasAlreadySynced := el.isNodeSynced()
		el.updateNodeSyncStatus(isSynced)
		el.recordSyncHeights(status.SyncInfo.EarliestBlockHeight, status.SyncInfo.LatestBlockHeight)

		if isSynced && !wasAlreadySynced && !hasTriedVersionSync {
			hasTriedVersionSync = true
			go func() {
				queryClient := el.transactionRecorder.NewInferenceQueryClient()
				if err := el.configManager.SyncVersionFromChain(queryClient); err != nil {
					logging.Debug("MLNode version sync failed after blockchain ready", types.Config, "error", err)
				} else {
					logging.Info("MLNode version synced successfully after blockchain ready", types.Config)
				}
			}()
		}

		// Note: Sync status is now handled by the dispatcher during block processing
		logging.Debug("Updated sync status", types.EventProcessing, "caughtUp", isSynced, "height", status.SyncInfo.LatestBlockHeight)
	}
}

// recordSyncHeights stores the node's earliest height and raises the observer
// tip from Status. LatestBlockHeight is visible after SaveBlock, before apply
// has saved results, so the tip is raised only to latest-1.
func (el *EventListener) recordSyncHeights(earliest, latest int64) {
	if el.blockObserver == nil {
		return
	}
	el.blockObserver.noteEarliest(earliest)
	el.blockObserver.noteLatest(latest - 1)
}

func (el *EventListener) isNodeSynced() bool {
	return el.nodeCaughtUp.Load()
}

func (el *EventListener) updateNodeSyncStatus(status bool) {
	el.nodeCaughtUp.Store(status)
}

// processEvent is the worker function that processes a JSONRPCResponse event.
func (el *EventListener) processEvent(event *chainevents.JSONRPCResponse, workerName string) {
	switch event.Result.Data.Type {
	case newBlockEventType:
		logging.Debug("New block event received", types.EventProcessing, "type", event.Result.Data.Type, "worker", workerName)

		if el.isNodeSynced() {
			// Check for BLS events in NewBlock events (emitted from EndBlocker)
			el.handleBLSEvents(event, workerName)
		}

		// Parse the event into NewBlockInfo
		blockInfo, err := parseNewBlockInfo(event)
		if err != nil {
			logging.Error("Failed to parse new block info", types.EventProcessing, "error", err, "worker", workerName)
			return
		}

		if el.onNewBlockHeader != nil {
			el.onNewBlockHeader(*blockInfo)
		}

		// Update BlockObserver with latest height and sync status
		el.blockObserver.updateStatus(blockInfo.Height, el.isNodeSynced())

		// Process using the new dispatcher
		ctx := context.Background() // We could pass this from caller if needed
		err = el.dispatcher.ProcessNewBlock(ctx, *blockInfo)
		if err != nil {
			logging.Error("Failed to process new block", types.EventProcessing, "error", err, "worker", workerName)
		}

		// Still handle upgrade processing separately
		upgrade.ProcessNewBlockEvent(event, el.transactionRecorder, el.configManager)
		if el.isNodeSynced() {
			el.rewardRecoveryChecker.RecoverIfNeeded(blockInfo.Height)
		}

	case txEventType:
		if el.hasHandler(event) {
			el.handleMessage(event, workerName)
		}
	case systemBarrierEventType:
		heights := event.Result.Events["barrier.height"]
		if len(heights) > 0 {
			height, err := strconv.ParseInt(heights[0], 10, 64)
			if err == nil {
				el.blockObserver.signalAllEventsRead(height)
			} else {
				logging.Warn("Invalid barrier height", types.EventProcessing, "value", heights[0], "error", err)
			}
		}
	default:
		logging.Warn("Unexpected event type received", types.EventProcessing, "type", event.Result.Data.Type)
	}
}

func (el *EventListener) hasHandler(event *chainevents.JSONRPCResponse) bool {
	for _, handler := range el.eventHandlers {
		if handler.CanHandle(event) {
			return true
		}
	}
	return false
}

func (el *EventListener) handleBLSEvents(event *chainevents.JSONRPCResponse, workerName string) {
	// Check for BLS events in NewBlock events (emitted from EndBlocker)
	// Note: Threshold signing events are handled separately in handleBLSTransactionEvents

	if epochIdValues := event.Result.Events[blsKeyGenerationInitiatedEvent+".epoch_id"]; len(epochIdValues) > 0 {
		logging.Info("Key generation initiated event received", types.EventProcessing, "worker", workerName)
		err := el.blsManager.ProcessKeyGenerationInitiated(event)
		if err != nil {
			el.logBLSEventError("Failed to process key generation initiated event", err, workerName)
		}
	}

	if epochIdValues := event.Result.Events[blsVerifyingPhaseStartedEvent+".epoch_id"]; len(epochIdValues) > 0 {
		logging.Info("Verifying phase started event received", types.EventProcessing, "worker", workerName)
		err := el.blsManager.ProcessVerifyingPhaseStarted(event)
		if err != nil {
			el.logBLSEventError("Failed to process verifying phase started event", err, workerName)
		}
	}

	if epochIdValues := event.Result.Events[blsDisputePhaseStartedEvent+".epoch_id"]; len(epochIdValues) > 0 {
		logging.Info("Dispute phase started event received", types.EventProcessing, "worker", workerName)
		err := el.blsManager.ProcessDisputePhaseStarted(event)
		if err != nil {
			el.logBLSEventError("Failed to process dispute phase started event", err, workerName)
		}
	}

	if epochIdValues := event.Result.Events[blsDKGFailedEvent+".epoch_id"]; len(epochIdValues) > 0 {
		logging.Info("DKG failed event received", types.EventProcessing, "worker", workerName)
		err := el.blsManager.ProcessDKGFailed(event)
		if err != nil {
			el.logBLSEventError("Failed to process DKG failed event", err, workerName)
		}
	}

	if epochIdValues := event.Result.Events[blsGroupPublicKeyGeneratedEvent+".epoch_id"]; len(epochIdValues) > 0 {
		logging.Info("Group public key generated event received", types.EventProcessing, "worker", workerName)
		err := el.blsManager.ProcessGroupPublicKeyGenerated(event)
		if err != nil {
			el.logBLSEventError("Failed to process group public key generated event", err, workerName)
		}
	}
}

func (el *EventListener) logBLSEventError(message string, err error, workerName string) {
	if errors.Is(err, bls.ErrOperationQueuedForRetry) {
		logging.Warn(message+" (queued for async retry)", types.EventProcessing,
			"error", err,
			"worker", workerName)
		return
	}
	logging.Error(message, types.EventProcessing, "error", err, "worker", workerName)
}

func (el *EventListener) handleMessage(event *chainevents.JSONRPCResponse, name string) {
	if waitForEventHeight(event, el.configManager, name) {
		logging.Warn("Event height not reached yet, skipping", types.EventProcessing, "event", event)
		return
	}

	for _, handler := range el.eventHandlers {
		if handler.CanHandle(event) {
			logging.Info("Handling event", types.EventProcessing, "event", event, "handler", handler.GetName(), "worker", name)
			err := handler.Handle(event, el)
			if err != nil {
				logging.Error("Failed to handle event", types.EventProcessing, "error", err, "event", event)
			}
		}
	}
}

type EventHandler interface {
	GetName() string
	CanHandle(event *chainevents.JSONRPCResponse) bool
	Handle(event *chainevents.JSONRPCResponse, el *EventListener) error
}
type BlsTransactionEventHandler struct{}

func (e *BlsTransactionEventHandler) GetName() string {
	return "bls_transaction"
}

func (e *BlsTransactionEventHandler) CanHandle(event *chainevents.JSONRPCResponse) bool {
	return len(event.Result.Events[blsThresholdSigningRequestedEvent+".request_id"]) > 0
}

func (e *BlsTransactionEventHandler) Handle(event *chainevents.JSONRPCResponse, el *EventListener) error {
	if el.isNodeSynced() {
		return el.blsManager.ProcessThresholdSigningRequested(event)
	}
	return nil
}

type InferenceFinishedEventHandler struct {
}

func (e *InferenceFinishedEventHandler) GetName() string {
	return "inference_finished"
}

func (e *InferenceFinishedEventHandler) CanHandle(event *chainevents.JSONRPCResponse) bool {
	return len(event.Result.Events["inference_finished.inference_id"]) > 0
}

func (e *InferenceFinishedEventHandler) Handle(event *chainevents.JSONRPCResponse, el *EventListener) error {
	if el.statsStorage == nil {
		return nil
	}
	records, err := parseInferenceFinishedRecords(event.Result.Events)
	if err != nil {
		logging.Warn("Failed to parse inference_finished records for stats storage", types.EventProcessing, "error", err)
		return nil
	}
	for _, rec := range records {
		if err := el.statsStorage.UpsertInference(context.Background(), rec); err != nil {
			logging.Error("Failed to upsert inference_finished record to stats storage", types.EventProcessing,
				"inference_id", rec.InferenceID, "error", err)
		}
	}
	return nil
}

func parseInferenceFinishedRecords(events map[string][]string) ([]statsstorage.InferenceRecord, error) {
	ids := events["inference_finished.inference_id"]
	if len(ids) == 0 {
		return nil, errors.New("missing inference_finished.inference_id")
	}

	records := make([]statsstorage.InferenceRecord, 0, len(ids))
	for i, id := range ids {
		var (
			rec statsstorage.InferenceRecord
			ok  bool
			err error
		)
		rec.InferenceID = id
		rec.RequestedBy, ok = getEventValue(events, "inference_finished.requested_by", i)
		if !ok {
			return nil, fmt.Errorf("missing requested_by for inference %s", id)
		}
		rec.Model, ok = getEventValue(events, "inference_finished.model", i)
		if !ok {
			return nil, fmt.Errorf("missing model for inference %s", id)
		}
		rec.Status, ok = getEventValue(events, "inference_finished.status", i)
		if !ok {
			return nil, fmt.Errorf("missing status for inference %s", id)
		}
		rec.EpochID, err = parseEventUint64(events, "inference_finished.epoch_id", i)
		if err != nil {
			return nil, fmt.Errorf("parse epoch_id for inference %s: %w", id, err)
		}
		rec.PromptTokenCount, err = parseEventUint64(events, "inference_finished.prompt_token_count", i)
		if err != nil {
			return nil, fmt.Errorf("parse prompt_token_count for inference %s: %w", id, err)
		}
		rec.CompletionTokenCount, err = parseEventUint64(events, "inference_finished.completion_token_count", i)
		if err != nil {
			return nil, fmt.Errorf("parse completion_token_count for inference %s: %w", id, err)
		}
		rec.ActualCostInCoins, err = parseEventInt64(events, "inference_finished.actual_cost_in_coins", i)
		if err != nil {
			return nil, fmt.Errorf("parse actual_cost_in_coins for inference %s: %w", id, err)
		}
		rec.StartBlockTimestamp, err = parseEventUnixMillis(events, "inference_finished.start_block_timestamp", i)
		if err != nil {
			return nil, fmt.Errorf("parse start_block_timestamp for inference %s: %w", id, err)
		}
		rec.EndBlockTimestamp, err = parseEventUnixMillis(events, "inference_finished.end_block_timestamp", i)
		if err != nil {
			return nil, fmt.Errorf("parse end_block_timestamp for inference %s: %w", id, err)
		}
		rec.TotalTokenCount = rec.PromptTokenCount + rec.CompletionTokenCount
		rec.InferenceTimestamp = rec.EndBlockTimestamp
		if rec.InferenceTimestamp == 0 {
			rec.InferenceTimestamp = rec.StartBlockTimestamp
		}
		records = append(records, rec)
	}
	return records, nil
}

func getEventValue(events map[string][]string, key string, idx int) (string, bool) {
	values := events[key]
	if len(values) == 0 {
		return "", false
	}
	if idx < len(values) {
		return values[idx], true
	}
	return "", false
}

func parseEventUint64(events map[string][]string, key string, idx int) (uint64, error) {
	v, ok := getEventValue(events, key, idx)
	if !ok {
		return 0, fmt.Errorf("missing key %s", key)
	}
	parsed, err := strconv.ParseUint(v, 10, 64)
	if err != nil {
		return 0, err
	}
	return parsed, nil
}

func parseEventUnixMillis(events map[string][]string, key string, idx int) (statsstorage.UnixMillis, error) {
	v, ok := getEventValue(events, key, idx)
	if !ok {
		return 0, fmt.Errorf("missing key %s", key)
	}
	parsed, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0, err
	}
	if parsed != 0 && parsed < statsstorage.UnixMillisTimestampThreshold {
		return 0, fmt.Errorf("timestamp is in seconds %s", v)
	}
	return statsstorage.UnixMillis(parsed), nil
}

func parseEventInt64(events map[string][]string, key string, idx int) (int64, error) {
	v, ok := getEventValue(events, key, idx)
	if !ok {
		return 0, fmt.Errorf("missing key %s", key)
	}
	parsed, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0, err
	}
	return parsed, nil
}

type inferenceStatusUpdateRecord struct {
	InferenceID string
	Status      string
}

type InferenceStatusUpdatedEventHandler struct {
}

func (e *InferenceStatusUpdatedEventHandler) GetName() string {
	return "inference_status_updated"
}

func (e *InferenceStatusUpdatedEventHandler) CanHandle(event *chainevents.JSONRPCResponse) bool {
	return len(event.Result.Events["inference_status_updated.inference_id"]) > 0
}

func (e *InferenceStatusUpdatedEventHandler) Handle(event *chainevents.JSONRPCResponse, el *EventListener) error {
	if el.statsStorage == nil {
		return nil
	}
	records, err := parseInferenceStatusUpdatedRecords(event.Result.Events)
	if err != nil {
		logging.Warn("Failed to parse inference_status_updated records for stats storage", types.EventProcessing, "error", err)
		return nil
	}
	for _, rec := range records {
		err := el.statsStorage.UpdateInferenceStatus(context.Background(), rec.InferenceID, rec.Status)
		if err != nil {
			if errors.Is(err, statsstorage.ErrInferenceRecordNotFound) {
				logging.Warn("Ignoring inference_status_updated for unknown inference in stats storage", types.EventProcessing,
					"inference_id", rec.InferenceID, "status", rec.Status)
				continue
			}
			logging.Error("Failed to update inference status in stats storage", types.EventProcessing,
				"inference_id", rec.InferenceID, "status", rec.Status, "error", err)
		}
	}
	return nil
}

func parseInferenceStatusUpdatedRecords(events map[string][]string) ([]inferenceStatusUpdateRecord, error) {
	ids := events["inference_status_updated.inference_id"]
	if len(ids) == 0 {
		return nil, errors.New("missing inference_status_updated.inference_id")
	}
	statuses := events["inference_status_updated.status"]
	if len(statuses) == 0 {
		return nil, errors.New("missing inference_status_updated.status")
	}

	records := make([]inferenceStatusUpdateRecord, 0, len(ids))
	for i, id := range ids {
		status, ok := getEventValue(events, "inference_status_updated.status", i)
		if !ok {
			return nil, fmt.Errorf("missing status for inference %s", id)
		}
		records = append(records, inferenceStatusUpdateRecord{
			InferenceID: id,
			Status:      status,
		})
	}
	return records, nil
}

type SubmitProposalEventHandler struct{}

func (e *SubmitProposalEventHandler) GetName() string {
	return "submit_proposal"
}

func (e *SubmitProposalEventHandler) CanHandle(event *chainevents.JSONRPCResponse) bool {
	return len(event.Result.Events["submit_proposal.proposal_id"]) > 0
}

func (e *SubmitProposalEventHandler) Handle(event *chainevents.JSONRPCResponse, el *EventListener) error {
	proposalIds := event.Result.Events["submit_proposal.proposal_id"]
	if len(proposalIds) == 0 {
		return errors.New("proposal_id not found in event")
	}
	logging.Debug("Handling `submit_proposal` event", types.EventProcessing, "proposalId", proposalIds[0])
	return nil
}

func waitForEventHeight(event *chainevents.JSONRPCResponse, currentConfig *apiconfig.ConfigManager, name string) bool {
	heightString := event.Result.Events["tx.height"][0]
	expectedHeight, err := strconv.ParseInt(heightString, 10, 64)
	if err != nil {
		logging.Error("Failed to parse height", types.EventProcessing, "error", err)
		return true
	}
	for currentConfig.GetHeight() < expectedHeight {
		logging.Info("Height race condition! Waiting for height to catch up", types.EventProcessing, "currentHeight", currentConfig.GetHeight(), "expectedHeight", expectedHeight, "worker", name)
		time.Sleep(100 * time.Millisecond)
	}
	return false
}
