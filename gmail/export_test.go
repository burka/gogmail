package gmail

import (
	"context"
	"os"
)

// Reading names the internal reader; tests drive single requests through it.
type Reading = *reader

var (
	OpenLabel   = (*Client).openLabel
	ListLabeled = (*reader).listLabeled
	Raw         = (*reader).raw
	LabelID     = func(r *reader) string { return r.labelID }
)

// SuggestsOutage says whether a download error counts towards stopping a Fetch.
var SuggestsOutage = suggestsOutage

// ErrMessageGone is what Raw answers for a message Fetch has to skip.
var ErrMessageGone = errMessageGone

// FetchWithBrokenJournal delivers with a journal that rejects every write.
func FetchWithBrokenJournal(ctx context.Context, c *Client, label string, handle func(context.Context, Message) error) (Result, error) {
	r, err := c.openLabel(ctx, label)
	if err != nil {
		return Result{}, err
	}
	file, err := os.Open(os.DevNull) // read-only
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = file.Close() }()
	return r.deliver(ctx, &journal{file: file, processed: map[string]bool{}}, handle)
}

// LimitResponses lowers the largest response r accepts.
func LimitResponses(r Reading, bytes int64) { r.maxResponse = bytes }
