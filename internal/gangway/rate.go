package gangway

import (
	"sync"
	"time"
)

// burstSeconds is how many seconds of tokens the bucket holds, so an agent that
// restarts and re-attests every workload at once is absorbed rather than
// refused, while the sustained rate still bounds what Docker can be made to do.
const burstSeconds = 4

// bucket is a token bucket refilled lazily, on the request that reads it. A
// background refill would be a goroutine and a timer per proxy for a value only
// ever read from one place.
//
// It bounds the *rate* of upstream work, which the concurrency limit does not:
// eight slots that each turn over in a millisecond are eight thousand inspects a
// second against the daemon. Concurrency bounds what the proxy holds at once,
// this bounds what it can ask Docker to do over time.
type bucket struct {
	mu       sync.Mutex
	credit   int64
	capacity int64
	cost     int64
	rate     int64
	last     time.Time
}

// newBucket returns a bucket refilling at rate tokens per period. A
// non-positive rate disables the limit. Each elapsed nanosecond adds rate
// units of credit, so partial refills never round away a token at a boundary.
func newBucket(rate, capacity int, period time.Duration, now time.Time) *bucket {
	if rate <= 0 {
		return nil
	}

	// At the maximum request rate the burst costs 400,000 * 1e9 units.
	// The longer warning period only ever holds a single token.
	cost := int64(period)
	limit := int64(max(1, capacity)) * cost
	return &bucket{credit: limit, capacity: limit, cost: cost, rate: int64(rate), last: now}
}

// refill updates the credit as of now with the lock held.
func (b *bucket) refill(now time.Time) {
	elapsed := int64(now.Sub(b.last))
	if elapsed <= 0 {
		return
	}
	b.last = now
	// Check before multiplying: a long idle interval at a high rate can
	// overflow int64 even though the bucket itself always fits.
	if elapsed > (b.capacity-b.credit)/b.rate {
		b.credit = b.capacity
		return
	}
	b.credit += elapsed * b.rate
}

// allow takes one token if the bucket has one, and never blocks: a request that
// cannot be started now is refused rather than queued, the same way the
// concurrency limit answers saturation immediately.
func (b *bucket) allow(now time.Time) bool {
	if b == nil {
		return true
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	b.refill(now)

	if b.credit < b.cost {
		return false
	}

	b.credit -= b.cost
	return true
}
