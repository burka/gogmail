package gmail

import (
	"context"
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
	// paidUntil holds when the units spent so far are paid off. Whoever took it
	// out is next to spend; unlike a mutex, waiting for it can end with a context.
	paidUntil chan time.Time
}

func newPace() *pace {
	p := &pace{paidUntil: make(chan time.Time, 1)}
	p.paidUntil <- time.Time{}
	return p
}

// wait returns once units may be spent, or with the error of an ended ctx. Then
// it has spent none.
func (p *pace) wait(ctx context.Context, units int) error {
	var paidUntil time.Time
	select {
	case paidUntil = <-p.paidUntil:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { p.paidUntil <- paidUntil }()
	now := time.Now()
	next := now
	if paidUntil.After(now) {
		next = paidUntil
	}
	next = next.Add(time.Duration(units) * unitInterval)
	select {
	case <-time.After(next.Sub(now) - burst):
	case <-ctx.Done():
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	paidUntil = next
	return nil
}
