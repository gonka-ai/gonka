package accounting

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"time"
)

const (
	medianPercent  = 50
	tailPercent    = 95
	farTailPercent = 99
	percentScale   = 100

	noBucketMilliseconds uint64 = 0
)

type bucketScale struct {
	name   string
	bounds []time.Duration
}

func newBucketScale(name string, smallest time.Duration, growth float64, count int) bucketScale {
	bounds := make([]time.Duration, count)
	milliseconds := float64(smallest.Milliseconds())
	for index := range bounds {
		bounds[index] = time.Duration(math.Round(milliseconds)) * time.Millisecond
		milliseconds *= growth
	}
	return bucketScale{name: name, bounds: bounds}
}

func (s bucketScale) overflow() uint8 {
	return uint8(len(s.bounds))
}

func (s bucketScale) indexOf(duration time.Duration) uint8 {
	index, _ := slices.BinarySearch(s.bounds, duration)
	return uint8(index)
}

func (s bucketScale) upperBound(index uint8) time.Duration {
	return s.bounds[min(int(index), len(s.bounds)-1)]
}

func (s bucketScale) text(index uint8) []byte {
	if index >= s.overflow() {
		return []byte(OverflowBound)
	}
	return []byte(strconv.Itoa(int(s.upperBound(index).Milliseconds())))
}

func (s bucketScale) parse(text []byte) (uint8, error) {
	if string(text) == OverflowBound {
		return s.overflow(), nil
	}
	milliseconds, err := strconv.Atoi(string(text))
	if err != nil {
		return 0, fmt.Errorf("%s bucket %q: %w", s.name, text, err)
	}
	index, known := slices.BinarySearch(s.bounds, time.Duration(milliseconds)*time.Millisecond)
	if !known {
		return 0, fmt.Errorf("%s bucket %q is not a bound of this build", s.name, text)
	}
	return uint8(index), nil
}

func percentileOf[Bucket ~uint8](buckets map[Bucket]uint64, scale bucketScale, percent uint64) uint64 {
	if len(buckets) == 0 {
		return noBucketMilliseconds
	}
	var attempts uint64
	for _, count := range buckets {
		attempts += count
	}
	rank := (attempts*percent + percentScale - 1) / percentScale
	var seen uint64
	for index := range uint16(scale.overflow()) + 1 {
		seen += buckets[Bucket(index)]
		if seen >= rank {
			return uint64(scale.upperBound(uint8(index)).Milliseconds())
		}
	}
	return noBucketMilliseconds
}
