package broker

import (
	"common/logging"
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/productscience/inference/x/inference/types"
)

var ErrLockNotFound = errors.New("lock not found")

// lockTTLMargin covers the time between the end of an execution and its Release.
const lockTTLMargin = time.Minute

const raisedLockTTLMessage = "ML node lock TTL raised above the configured value"

func (b *Broker) queueReleaseNode(nodeId string, registrationSeq uint64, outcome InferenceResult, prefixHashes []uint64) {
	queueErr := b.QueueMessage(ReleaseNode{
		NodeId:          nodeId,
		RegistrationSeq: registrationSeq,
		Outcome:         outcome,
		PrefixHashes:    prefixHashes,
		Response:        make(chan bool, 1),
	})
	// QueueMessage can only fail if the response channel has capacity 0 (broker.go line 449-452)
	if queueErr != nil {
		logging.Error("Error releasing node", types.Nodes, "error", queueErr, "nodeId", nodeId, "outcome", outcome)
	}
}

// AcquireMLNode queues a LockAvailableNode command, waits for a node,
// records it in the lock map, and returns (lockID, inferenceURL, nodeID).
func (b *Broker) AcquireMLNode(ctx context.Context, model string, skipNodeIDs []string, sessionKey string, prefixHashes []uint64) (lockID, endpoint, nodeID string, err error) {
	if len(prefixHashes) > maxPrefixHashes {
		prefixHashes = nil
	}
	ch := make(chan *Node, 2)
	err = b.QueueMessage(LockAvailableNode{
		Model:        model,
		SkipNodeIDs:  skipNodeIDs,
		SessionKey:   sessionKey,
		PrefixHashes: prefixHashes,
		Response:     ch,
	})
	if err != nil {
		return
	}

	select {
	case <-ctx.Done():
		go func() {
			if node := <-ch; node != nil {
				b.queueReleaseNode(node.Id, node.RegistrationSeq, InferenceError{Message: "context cancelled"}, nil)
			}
		}()
		return "", "", "", ctx.Err()
	case node := <-ch:
		if node == nil {
			return "", "", "", ErrNoNodesAvailable
		}
		lockID := uuid.New().String()
		b.lockMapMu.Lock()
		b.lockMap[lockID] = lockEntry{nodeID: node.Id, registrationSeq: node.RegistrationSeq, createdAt: time.Now(), prefixHashes: prefixHashes}
		b.lockMapMu.Unlock()
		version := b.configManager.GetCurrentNodeVersion()
		return lockID, node.InferenceUrlWithVersion(version), node.Id, nil
	}
}

// ReleaseMLNode removes the lock from the map and queues a ReleaseNode command.
// ReleaseMLNode drops lockID and returns the node it held. Unknown locks
// return ("", ErrLockNotFound). The request's prefix hashes reach the node's index only on a successful outcome.
func (b *Broker) ReleaseMLNode(lockID string, outcome InferenceResult) (nodeID string, err error) {
	b.lockMapMu.Lock()
	entry, ok := b.lockMap[lockID]
	delete(b.lockMap, lockID)
	b.lockMapMu.Unlock()

	if !ok {
		return "", ErrLockNotFound
	}
	b.queueReleaseNode(entry.nodeID, entry.registrationSeq, outcome, entry.prefixHashes)
	return entry.nodeID, nil
}

// lockTTL returns the configured TTL, raised when needed so that a lock outlasts the longest devshard execution.
// The default timeout is a floor: the param is 0 until the first sync, and an escrow created with the default keeps it after the param is lowered.
func lockTTL(configuredSeconds int, executionTimeoutSeconds int64) time.Duration {
	longestExecution := time.Duration(max(executionTimeoutSeconds, types.DefaultDevshardExecutionTimeout)) * time.Second
	return max(time.Duration(configuredSeconds)*time.Second, longestExecution+lockTTLMargin)
}

// logRaisedLockTTL logs an effective TTL above the configured one, once for each effective value, because evictions run every reconciliationInterval.
func (b *Broker) logRaisedLockTTL(configuredSeconds int, effective time.Duration) {
	if configuredSeconds <= 0 || effective <= time.Duration(configuredSeconds)*time.Second {
		return
	}
	b.lockMapMu.Lock()
	alreadyLogged := b.loggedLockTTL == effective
	b.loggedLockTTL = effective
	b.lockMapMu.Unlock()
	if !alreadyLogged {
		logging.Info(raisedLockTTLMessage, types.Nodes, "configured_seconds", configuredSeconds, "effective_seconds", int64(effective/time.Second))
	}
}

// evictExpiredLocks is called from reconcilerLoop to release locks held longer than the TTL.
// It collects expired entries without holding lockMapMu while calling QueueMessage,
// to avoid a deadlock if the queue is momentarily full.
func (b *Broker) evictExpiredLocks() {
	configuredSeconds := b.configManager.GetApiConfig().NodeManagerLockTTLSeconds
	ttl := lockTTL(configuredSeconds, b.configManager.GetDevshardVersions().ExecutionTimeout)
	b.logRaisedLockTTL(configuredSeconds, ttl)

	now := time.Now()
	b.lockMapMu.Lock()
	var expired []lockEntry
	for lockID, entry := range b.lockMap {
		if now.Sub(entry.createdAt) > ttl {
			expired = append(expired, entry)
			delete(b.lockMap, lockID)
		}
	}
	b.lockMapMu.Unlock()

	for _, entry := range expired {
		b.queueReleaseNode(entry.nodeID, entry.registrationSeq, InferenceError{Message: "lock TTL expired"}, nil)
	}
}
