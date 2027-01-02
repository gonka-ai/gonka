package observability

import "github.com/prometheus/client_golang/prometheus"

func RequestTerminalCounterForTest(terminal Terminal, reason Reason) prometheus.Counter {
	ensureMetrics()
	return requestTerminalTotal.WithLabelValues(string(terminal), string(reason))
}

func DiffForkDetectedForTest(escrowID string) prometheus.Counter {
	ensureMetrics()
	if escrowID == "" {
		escrowID = "unknown"
	}
	return diffForkDetectedTotal.WithLabelValues(escrowID)
}

func DiffPersistRetryForTest(result string) prometheus.Counter {
	ensureMetrics()
	if result == "" {
		result = "unknown"
	}
	return diffPersistRetryTotal.WithLabelValues(result)
}
