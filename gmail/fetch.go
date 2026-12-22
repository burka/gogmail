package gmail

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"time"

	"github.com/gofrs/flock"
)

// ErrBusy means another Fetch of the same label and state directory, in this
// or another process, has not finished yet.
var ErrBusy = errors.New("gmail fetch of this label is already running")

// Gmail ids are hexadecimal; callers may use them as file names.
var safeID = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// Message is one new message under the label.
type Message struct {
	// ID is Gmail's message id, safe to use as a file name.
	ID string
	// Raw is the message as RFC822.
	Raw []byte
	// Number counts from 1 to Total, the new messages found by this Fetch.
	Number, Total int
}

// Query selects the messages a Fetch looks at.
type Query struct {
	// Label is the name of a user label; nested ones are "Parent/Child".
	Label string
	// Since, unless zero, restricts to messages Gmail received after it. Older
	// ones are filtered out by Gmail and cost no download. Moving it earlier
	// later delivers what it had excluded, and nothing handled twice.
	Since time.Time
}

// Result counts the messages of one Fetch.
type Result struct {
	Handled int // taken by the handler now
	Known   int // handled by an earlier Fetch
	Failed  int // to be retried by the next Fetch
}

// Fetch downloads every message query selects that was not handled before and
// passes it to handle, oldest first. A message counts as handled, and is never
// passed again, only once handle returns nil. Delivery is at least once: a
// crash between handle and the record of it repeats that message.
//
// A message that fails to download or to be handled does not stop the others;
// the returned error joins these failures. A rate limit, a lost authorization
// or the end of ctx stop the Fetch. The Result is valid in every case.
func Fetch(ctx context.Context, cfg Config, query Query, handle func(context.Context, Message) error) (result Result, err error) {
	reader, err := newReader(ctx, cfg, query.Label)
	if err != nil {
		return result, err
	}
	reader.since = query.Since
	// Keyed by label ID, so renaming a label does not repeat its mail.
	base := filepath.Join(reader.ledger.dir, reader.labelID)
	lock := flock.New(base + ".lock")
	locked, err := lock.TryLock()
	if err != nil {
		return result, fmt.Errorf("lock journal: %w", err)
	}
	if !locked {
		return result, ErrBusy
	}
	defer func() { err = errors.Join(err, lock.Unlock()) }()
	done, err := openJournal(base + ".ids")
	if err != nil {
		return result, err
	}
	defer func() { err = errors.Join(err, done.file.Close()) }()
	return reader.deliver(ctx, done, handle)
}

func (r *reader) deliver(ctx context.Context, done *journal, handle func(context.Context, Message) error) (result Result, err error) {
	ids, err := r.listLabeled(ctx)
	if err != nil {
		return result, err
	}
	pending := make([]string, 0, len(ids))
	for _, id := range ids {
		if !done.processed[id] {
			pending = append(pending, id)
		}
	}
	result.Known = len(ids) - len(pending)
	var failures []error
	fail := func(id string, cause error) {
		result.Failed++
		failures = append(failures, fmt.Errorf("message %s: %w", id, cause))
	}
	for i, id := range pending {
		raw, err := r.download(ctx, id)
		switch {
		case errors.Is(err, errMessageGone):
			continue
		case errors.Is(err, ErrReauthorize) || errors.Is(err, ErrRateLimited) || ctx.Err() != nil:
			return result, err
		case err != nil:
			fail(id, err)
			continue
		}
		if err := handle(ctx, Message{ID: id, Raw: raw, Number: i + 1, Total: len(pending)}); err != nil {
			if ctx.Err() != nil {
				return result, err
			}
			fail(id, err)
			continue
		}
		// Without a journal every further message would repeat forever.
		if err := done.add(id); err != nil {
			return result, err
		}
		result.Handled++
	}
	return result, errors.Join(failures...)
}

func (r *reader) download(ctx context.Context, id string) ([]byte, error) {
	if !safeID.MatchString(id) {
		return nil, errors.New("unexpected message id format")
	}
	return r.raw(ctx, id)
}
