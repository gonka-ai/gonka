package loadtest

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

// Test flow:
// 1. Write valid metrics evidence, then simulate a writer that fails after a complete prefix.
// 2. Stop the collector and save the attribution boundary using the normal runner path's helper.
// 3. Require the otherwise readable prefix to retain its write/close error and prevent a positive attribution verdict.
func TestAttributionMetricsWriterFailureCannotPass(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		in := penaltyFixture(t, "http_503", `,"status":503`)
		checkPenalty(t, in, replayFaultGivesNoVote, "")
		dir := t.TempDir()
		path := filepath.Join(dir, "metrics.jsonl")
		file, err := os.Create(path)
		require.NoError(t, err)
		collector := newMetricsCollector(t.Context(), file, dir, time.Second)
		collector.collect = func(context.Context) []MetricsSample { return in.Metrics }
		collector.sample()
		info, err := file.Stat()
		require.NoError(t, err)
		require.Positive(t, info.Size())
		require.NoError(t, file.Close())
		collector.sample()
		close(collector.done)
		collector.stop(t.Context())
		end := invariantEndState{Attribution: in.Attribution, MetricsBytes: info.Size()}
		collector.recordAttributionMetricsBoundary(&end)
		require.Equal(t, info.Size(), end.MetricsBytes)
		require.NotEmpty(t, end.Attribution.MetricsError)
		checkPenalty(t, in, replayFaultGivesNoVote, "closed")
	})
}
