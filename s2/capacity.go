package s2

import (
	"context"
	"fmt"
	"sync"
)

// capacityTracker holds metered bytes against a limit, so Submit waits
// for capacity (spec A4a).
type capacityTracker struct {
	mu   sync.Mutex
	cond *sync.Cond
	// maxBytes is MaxUnackedBytes, or 0 for no limit. It is a uint64 so
	// every valid MaxUnackedBytes fits (spec D5).
	maxBytes uint64
	curBytes int64
	closed   bool
}

func newCapacityTracker(maxBytes uint64) *capacityTracker {
	ct := &capacityTracker{maxBytes: maxBytes}
	ct.cond = sync.NewCond(&ct.mu)
	return ct
}

// blocks until there is room for the requested number of bytes
func (c *capacityTracker) reserve(ctx context.Context, bytes int64) error {
	if ctx == nil {
		ctx = context.Background()
	}

	reserved, err := c.tryReserve(ctx, bytes)
	if err != nil || reserved {
		return err
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return newSessionClosedError(nil)
	}
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return newAbortedSubmitError(err)
	}
	if c.hasCapacity(bytes) {
		c.reserveLocked(bytes)
		c.mu.Unlock()
		return nil
	}

	stopCancellationWakeup := context.AfterFunc(ctx, func() {
		c.mu.Lock()
		c.cond.Broadcast()
		c.mu.Unlock()
	})
	defer stopCancellationWakeup()
	defer c.mu.Unlock()

	for {
		if c.closed {
			return newSessionClosedError(nil)
		}
		if err := ctx.Err(); err != nil {
			return newAbortedSubmitError(err)
		}

		if c.hasCapacity(bytes) {
			c.reserveLocked(bytes)
			return nil
		}
		c.cond.Wait()
	}
}

// tryReserve reserves immediately when capacity is available and reports
// false without waiting otherwise.
func (c *capacityTracker) tryReserve(ctx context.Context, bytes int64) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if c.maxBytes > 0 && uint64(bytes) > c.maxBytes {
		return false, newValidationError(fmt.Sprintf("batch size %d exceeds MaxUnackedBytes %d", bytes, c.maxBytes))
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return false, newSessionClosedError(nil)
	}
	if err := ctx.Err(); err != nil {
		return false, newAbortedSubmitError(err)
	}
	if !c.hasCapacity(bytes) {
		return false, nil
	}
	c.reserveLocked(bytes)
	return true, nil
}

func (c *capacityTracker) reserveLocked(bytes int64) {
	c.curBytes += bytes
}

func (c *capacityTracker) release(bytes int64) {
	c.mu.Lock()
	if bytes > 0 {
		c.curBytes -= bytes
		if c.curBytes < 0 {
			c.curBytes = 0
		}
	}
	c.mu.Unlock()
	c.cond.Broadcast()
}

// wakes all waiters and causes future Reserve calls to fail.
func (c *capacityTracker) Close() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	c.mu.Unlock()
	c.cond.Broadcast()
}

func (c *capacityTracker) hasCapacity(bytes int64) bool {
	return c.maxBytes == 0 || uint64(c.curBytes+bytes) <= c.maxBytes
}
