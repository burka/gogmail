package gmail

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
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

// maxConsecutiveFailures stops a Fetch during an outage.
const maxConsecutiveFailures = 5

// errLedger marks a usage record without which no request can be sent.
var errLedger = errors.New("cannot account for requests")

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
// the end of ctx or an unusable journal or usage record stop the Fetch. So does
// any failure to obtain an access token, such as an error of the token endpoint
// or a captive portal answering for it, since no further message could be
// downloaded. So does an outage of the Gmail API: five downloads in a row that
// got no HTTP response or HTTP 502, 503 or 504. No other failure counts towards
// that, neither HTTP 500 nor anything about one message, so a broken message
// never blocks the others. An error of handle never stops the Fetch: a handler
// with a problem that affects every message, such as a full disk, can cancel
// ctx. If it then returns an error of its own, that message counts as failed
// and the cancellation is not reported on top of it. The Result is valid in
// every case.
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
		outcome, err := r.deliverOne(ctx, done, handle, Message{ID: id, Number: i + 1, Total: len(pending)})
		switch {
		case errors.Is(err, errMessageGone):
			// Neither handled nor failed, but answered: that ends a run of
			// failures like any other answer.
		case outcome == stopped:
			return result, errors.Join(append(failures, err)...)
		case err == nil:
			result.Handled++
		default:
			result.Failed++
			failures = append(failures, fmt.Errorf("message %s: %w", id, err))
		}
		if outcome == abandoned {
			return result, errors.Join(failures...)
		}
		if outcome != unavailable {
			inARow = 0
		} else if inARow++; inARow == maxConsecutiveFailures {
			failures = append(failures, fmt.Errorf("stopped after %d failures in a row", inARow))
			return result, errors.Join(failures...)
		}
	}
	return result, errors.Join(failures...)
}

// outcome is what became of one message, as far as the others are concerned.
type outcome int

const (
	// answered: whatever happened concerns this message only.
	answered outcome = iota
	// unavailable: the download failed as it would during an outage.
	unavailable
	// stopped: going on to further messages is pointless.
	stopped
	// abandoned: the message failed and its handler ended ctx over it, so that
	// failure is all there is to report.
	abandoned
)

// deliverOne downloads, handles and records one message.
func (r *reader) deliverOne(ctx context.Context, done *journal, handle func(context.Context, Message) error,
	message Message,
) (outcome, error) {
	// Neither send nor count a request after the end of ctx.
	if err := ctx.Err(); err != nil {
		return stopped, err
	}
	var err error
	message.Raw, err = r.download(ctx, message.ID)
	switch {
	case err == nil:
	case stopsFetch(err) || ctx.Err() != nil:
		return stopped, err
	case suggestsOutage(err):
		return unavailable, err
	default:
		return answered, err
	}
	if err := handle(ctx, message); err != nil {
		switch {
		case ctx.Err() == nil:
			return answered, err
		case errors.Is(err, ctx.Err()):
			return stopped, err
		default:
			return abandoned, err
		}
	}
	// Without a journal every further message would repeat forever.
	if err := done.add(message.ID); err != nil {
		return stopped, err
	}
	return answered, nil
}

// stopsFetch reports a failed download that says nothing about its message and
// everything about the ones still to come.
func stopsFetch(err error) bool {
	if _, ok := errors.AsType[*tokenError](err); ok {
		return true
	}
	return errors.Is(err, ErrReauthorize) || errors.Is(err, ErrBlockedByAdmin) || errors.Is(err, ErrRateLimited) || errors.Is(err, errLedger)
}

// suggestsOutage reports whether a failed download says that the service is
// unreachable or down, so that the next one is likely to fail too.
func suggestsOutage(err error) bool {
	// The http.Client returns a *url.Error when there is no response.
	if _, ok := errors.AsType[*url.Error](err); ok {
		return true
	}
	apiErr, ok := errors.AsType[*apiError](err)
	return ok && isGatewayFailure(apiErr.status)
}

func isGatewayFailure(status int) bool {
	return status == http.StatusBadGateway || status == http.StatusServiceUnavailable ||
		status == http.StatusGatewayTimeout
}

func (r *reader) download(ctx context.Context, id string) ([]byte, error) {
	if !safeID.MatchString(id) {
		return nil, errors.New("unexpected message id format")
	}
	return r.raw(ctx, id)
}
