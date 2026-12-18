package accounting

import "time"

// See docs/accounting.md, "Response time and output rate".
const (
	responseSmallestBound = 100 * time.Millisecond
	responseBucketGrowth  = 1.25
	responseBoundedCount  = 44
)

var responseScale = newBucketScale("response", responseSmallestBound, responseBucketGrowth, responseBoundedCount)

// ResponseBuckets counts timed attempts per bucket; a bucket no attempt fell in is absent.
type ResponseBuckets map[ResponseBucket]uint64

// ResponseBucket is a bucket's index, ascending; on the wire it is the bucket's upper bound in milliseconds.
type ResponseBucket uint8

func (bucket ResponseBucket) MarshalText() ([]byte, error) {
	return responseScale.text(uint8(bucket)), nil
}

func (bucket *ResponseBucket) UnmarshalText(text []byte) error {
	index, err := responseScale.parse(text)
	if err != nil {
		return err
	}
	*bucket = ResponseBucket(index)
	return nil
}

func responseBucketOf(duration time.Duration) ResponseBucket {
	return ResponseBucket(responseScale.indexOf(duration))
}

func (buckets ResponseBuckets) percentile(percent uint64) uint64 {
	return percentileOf(buckets, responseScale, percent)
}
