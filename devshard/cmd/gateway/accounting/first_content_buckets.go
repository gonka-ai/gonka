package accounting

import "time"

// See docs/accounting.md, "Time to first content".
const (
	firstContentSmallestBound = 10 * time.Millisecond
	firstContentBucketGrowth  = 1.25
	firstContentBoundedCount  = 50
)

var firstContentScale = newBucketScale("first-content", firstContentSmallestBound, firstContentBucketGrowth, firstContentBoundedCount)

// FirstContentBuckets counts timed attempts per bucket; a bucket no attempt fell in is absent.
type FirstContentBuckets map[FirstContentBucket]uint64

// FirstContentBucket is a bucket's index, ascending; on the wire it is the bucket's upper bound in milliseconds.
type FirstContentBucket uint8

func (bucket FirstContentBucket) MarshalText() ([]byte, error) {
	return firstContentScale.text(uint8(bucket)), nil
}

func (bucket *FirstContentBucket) UnmarshalText(text []byte) error {
	index, err := firstContentScale.parse(text)
	if err != nil {
		return err
	}
	*bucket = FirstContentBucket(index)
	return nil
}

func bucketOf(delay time.Duration) FirstContentBucket {
	return FirstContentBucket(firstContentScale.indexOf(delay))
}

func (buckets FirstContentBuckets) percentile(percent uint64) uint64 {
	return percentileOf(buckets, firstContentScale, percent)
}
