package loadtest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"devshard/cmd/gateway/journal"

	"github.com/stretchr/testify/require"
)

type gatedAttributionLog struct {
	mutex   sync.Mutex
	lines   strings.Builder
	blocked chan struct{}
	release chan struct{}
	unblock sync.Once
}

func (sink *gatedAttributionLog) Info(message string, attributes ...any) {
	sink.write(message, attributes...)
}
func (sink *gatedAttributionLog) Warn(message string, attributes ...any) {
	sink.write(message, attributes...)
}
func (sink *gatedAttributionLog) Error(message string, attributes ...any) {
	sink.write(message, attributes...)
}
func (sink *gatedAttributionLog) write(message string, attributes ...any) {
	if message == "host admitted a context length it will not exceed" {
		close(sink.blocked)
		<-sink.release
	}
	record := map[string]any{"msg": message, "time": time.Now().UTC()}
	for index := 0; index+1 < len(attributes); index += 2 {
		record[fmt.Sprint(attributes[index])] = attributes[index+1]
	}
	body, err := json.Marshal(record)
	if err != nil {
		panic(err)
	}
	sink.mutex.Lock()
	defer sink.mutex.Unlock()
	fmt.Fprintf(&sink.lines, "gateway-1 | %s\n", body)
}
func (sink *gatedAttributionLog) snapshot() string {
	sink.mutex.Lock()
	defer sink.mutex.Unlock()
	return sink.lines.String()
}
func (sink *gatedAttributionLog) unblockDelivery() { sink.unblock.Do(func() { close(sink.release) }) }

// Test flow:
// 1. Stall the real gateway journal's consumer and enqueue a cutoff followed by a refused-request marker.
// 2. Capture the prefix while all loss counters are zero, then release the sink and flush.
// 3. Require the collector to see completeness only when the marker and preceding edge have been delivered.
func TestAttributionBarrierRejectsPendingJournalEntries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sink := &gatedAttributionLog{blocked: make(chan struct{}), release: make(chan struct{})}
		events := journal.New(journal.Settings{Lines: sink})
		defer func() { sink.unblockDelivery(); require.NoError(t, events.Close()) }()
		sink.Info("gateway started")
		const participant = "gonka1participant00000002"
		events.HostContextLimit(participant, "model-a", 512, 1024)
		<-sink.blocked
		origin := time.Now().UTC()
		events.HostCutOff(participant, "model-a", "consecutive_transport_faults", 1, time.Second)
		events.RequestRefused(journal.RequestLine{RequestID: collectionBarrier, Model: collectionModel, APIKeyID: "admin", Status: http.StatusBadRequest, RefusalReason: "unsupported_model"})
		before := sink.snapshot()
		refused, dropped, late := events.Counts()
		require.Zero(t, refused)
		require.Zero(t, dropped)
		require.Zero(t, late)
		require.NotContains(t, before, restrictionCutOff)
		require.Empty(t, findAttributionBarrier(before, collectionModel, origin))
		time.Sleep(time.Second)
		sink.unblockDelivery()
		events.Flush()
		later := sink.snapshot()
		require.Equal(t, collectionBarrier, findAttributionBarrier(later, collectionModel, origin))
		path := filepath.Join(t.TempDir(), "compose.log")
		require.NoError(t, os.WriteFile(path, []byte(later), 0o644))
		evidence := &attributionEvidence{BarrierRequest: collectionBarrier, CapturedAt: origin}
		require.NoError(t, evidence.readCompose(path, nil))
		require.True(t, evidence.JournalComplete)
		require.Len(t, evidence.Restrictions, 1)
		require.True(t, evidence.RenderTimeOnly)
		require.True(t, evidence.Restrictions[0].At.After(origin))
	})
}
