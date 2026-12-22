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

// maxConsecutiveFailures stops a Fetch that is unlikely to succeed at all.
const maxConsecutiveFailures = 5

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
// the returned error joins these failures. A rate limit, a lost authorization,
// the end of ctx or five failures in a row stop the Fetch. The Result is valid
// in every case.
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
	inARow := 0
	for i, id := range pending {
		stop, err := r.deliverOne(ctx, done, handle, Message{ID: id, Number: i + 1, Total: len(pending)})
		switch {
		case errors.Is(err, errMessageGone):
		case stop:
			return result, errors.Join(append(failures, err)...)
		case err != nil:
			result.Failed++
			failures = append(failures, fmt.Errorf("message %s: %w", id, err))
			if inARow++; inARow == maxConsecutiveFailures {
				failures = append(failures, fmt.Errorf("stopped after %d failures in a row", inARow))
				return result, errors.Join(failures...)
			}
		default:
			result.Handled++
			inARow = 0
		}
	}
	return result, errors.Join(failures...)
}

// deliverOne downloads, handles and records one message. stop reports that
// going on to further messages is pointless.
func (r *reader) deliverOne(ctx context.Context, done *journal, handle func(context.Context, Message) error,
	message Message,
) (stop bool, err error) {
	message.Raw, err = r.download(ctx, message.ID)
	if err != nil {
		stop = errors.Is(err, ErrReauthorize) || errors.Is(err, ErrRateLimited) || ctx.Err() != nil
		return stop, err
	}
	if err := handle(ctx, message); err != nil {
		return ctx.Err() != nil, err
	}
	// Without a journal every further message would repeat forever.
	if err := done.add(message.ID); err != nil {
		return true, err
	}
	return false, nil
}

func (r *reader) download(ctx context.Context, id string) ([]byte, error) {
	if !safeID.MatchString(id) {
		return nil, errors.New("unexpected message id format")
	}
	return r.raw(ctx, id)
}
