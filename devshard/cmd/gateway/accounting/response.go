package accounting

import (
	"slices"
	"strings"
	"time"

	"devshard/cmd/gateway/engine"
)

// ResponseTiming is the time from send to last chunk, the output tokens and the time to first content of the finished attempts it timed. See docs/accounting.md, "Response time and output rate".
type ResponseTiming struct {
	ResponseMillisecondsTotal             uint64 `json:"response_ms_total"`
	ResponseAttempts                      uint64 `json:"response_attempts"`
	ResponseOutputTokens                  uint64 `json:"response_output_tokens"`
	ResponseFirstContentMillisecondsTotal uint64 `json:"response_first_content_ms_total"`
	ResponseFirstContentAttempts          uint64 `json:"response_first_content_attempts"`
}

func (t *ResponseTiming) add(other ResponseTiming) {
	t.ResponseMillisecondsTotal += other.ResponseMillisecondsTotal
	t.ResponseAttempts += other.ResponseAttempts
	t.ResponseOutputTokens += other.ResponseOutputTokens
	t.ResponseFirstContentMillisecondsTotal += other.ResponseFirstContentMillisecondsTotal
	t.ResponseFirstContentAttempts += other.ResponseFirstContentAttempts
}

// ModelResponse is one model's response time and output tokens over an epoch's escrows, with the distribution of the time.
type ModelResponse struct {
	Model string `json:"model"`
	ResponseTiming
	ResponseP50Milliseconds uint64          `json:"response_p50_ms"`
	ResponseP95Milliseconds uint64          `json:"response_p95_ms"`
	ResponseP99Milliseconds uint64          `json:"response_p99_ms"`
	ResponseBuckets         ResponseBuckets `json:"response_buckets,omitempty"`
}

func (m *ModelResponse) absorb(escrow *escrowLedger) {
	for _, timing := range escrow.response {
		m.add(timing)
	}
	m.ResponseBuckets = addInto(m.ResponseBuckets, escrow.responseBuckets)
}

func (m *ModelResponse) setPercentiles() {
	m.ResponseP50Milliseconds = m.ResponseBuckets.percentile(medianPercent)
	m.ResponseP95Milliseconds = m.ResponseBuckets.percentile(tailPercent)
	m.ResponseP99Milliseconds = m.ResponseBuckets.percentile(farTailPercent)
}

func (b *Book) responseByModel(admitted []string) map[uint64][]ModelResponse {
	byEpoch := make(map[uint64][]ModelResponse)
	for epoch, models := range b.escrowsByEpochAndModel(admitted) {
		for model, escrows := range models {
			entry := ModelResponse{Model: model}
			for _, escrow := range escrows {
				entry.absorb(escrow)
			}
			entry.setPercentiles()
			byEpoch[epoch] = append(byEpoch[epoch], entry)
		}
		slices.SortFunc(byEpoch[epoch], func(left, right ModelResponse) int { return strings.Compare(left.Model, right.Model) })
	}
	return byEpoch
}

func (e *escrowLedger) addResponse(nonce uint64, record *nonceRecord, duration, firstContentDelay time.Duration, tokens int64) {
	if record.responseTimed || duration <= engine.NoResponseDuration || tokens <= 0 {
		return
	}
	record.responseTimed = true
	slotID := e.slotOf(nonce)
	answer := ResponseTiming{
		ResponseMillisecondsTotal: uint64(duration.Round(time.Millisecond).Milliseconds()),
		ResponseAttempts:          1,
		ResponseOutputTokens:      uint64(tokens),
	}
	if firstContentDelay > engine.NoFirstContent {
		answer.ResponseFirstContentMillisecondsTotal = uint64(firstContentDelay.Milliseconds())
		answer.ResponseFirstContentAttempts = 1
	}
	timing := e.response[slotID]
	timing.add(answer)
	e.response[slotID] = timing
	e.responseBuckets[responseBucketOf(duration)]++
}
