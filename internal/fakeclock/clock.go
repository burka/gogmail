// Package fakeclock is a clock for tests: sleeping advances it instantly.
package fakeclock

import (
	"context"
	"sync"
	"time"
)

// Start is where every fake clock begins.
var Start = time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)

// Clock implements gmail.Clock.
type Clock struct {
	// OnSleep, if set, sees every sleep; its error ends the sleep.
	OnSleep func(time.Duration) error

	mu  sync.Mutex
	now time.Time
}

// New returns a clock standing at Start.
func New() *Clock { return &Clock{now: Start} }

// Now is the fake time.
func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// Advance moves the clock forward.
func (c *Clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// Sleep advances the clock by d without waiting.
func (c *Clock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.OnSleep != nil {
		if err := c.OnSleep(d); err != nil {
			return err
		}
	}
	c.Advance(d)
	return nil
}
