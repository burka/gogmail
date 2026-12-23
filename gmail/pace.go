package gmail

import (
	"context"
	"sync"
	"time"
)

const (
	// Gmail allows 6,000 quota units per user per minute. A burst plus one
	// minute of refill must stay within that: 1,000 + 5,000.
	// https://developers.google.com/workspace/gmail/api/reference/quota
	unitInterval = time.Minute / 5000
	burst        = 1000 * unitInterval
)

// pace spreads the quota units of all requests of a Client.
type pace struct {
	mu sync.Mutex
	// paidUntil is when the units spent so far are paid off.
	paidUntil time.Time
}

// wait returns once units may be spent, or with the error of an ended ctx.
func (p *pace) wait(ctx context.Context, units int) error {
	select {
	case <-time.After(p.spend(units)):
		return ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	}
}

// spend books units and says how long to wait before using them.
func (p *pace) spend(units int) time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	if p.paidUntil.Before(now) {
		p.paidUntil = now
	}
	p.paidUntil = p.paidUntil.Add(time.Duration(units) * unitInterval)
	return p.paidUntil.Sub(now) - burst
}
