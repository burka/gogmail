package gmail

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"time"

	"github.com/gofrs/flock"
)

// ErrBusy means another [Client.Fetch] of the same label and state directory, in this
// or another process, has not finished yet.
var ErrBusy = errors.New("gmail fetch of this label is already running")

// ErrStop ends a [Client.Fetch] when its handler returns it, possibly wrapped, because
// going on is pointless: the disk is full, or it has enough for now.
var ErrStop = errors.New("gmail fetch stopped by its handler")

// Gmail ids are hexadecimal; callers may use them as file names.
var safeID = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// maxConsecutiveFailures stops a Fetch during an outage.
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

// Query selects the messages a [Client.Fetch] looks at.
type Query struct {
	// Label is the name of a user label; nested ones are "Parent/Child".
	Label string
	// Since, unless zero, restricts to messages Gmail received after it. Older
	// ones are filtered out by Gmail and cost no download. Moving it earlier
	// later delivers what it had excluded, and nothing handled twice.
	Since time.Time
}

// Result counts the messages of one [Client.Fetch].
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
// the returned error joins these failures. A [RateLimitError], a lost
// authorization, the end of ctx or an [ErrState] stop the Fetch. So does any
// failure to obtain an access token, such as an error of the token endpoint
// or a captive portal answering for it, since no further message could be
// downloaded. So does an outage of the Gmail API: five downloads in a row that
// got no HTTP response or HTTP 502, 503 or 504. No other failure counts towards
// that, neither HTTP 500 nor anything about one message, so a broken message
// never blocks the others.
//
// An error of handle does not stop the Fetch either, unless it wraps [ErrStop]:
// then Fetch returns it, and the message comes again next time without being
// counted in the [Result]. The Result is valid in every case.
func (c *Client) Fetch(ctx context.Context, query Query, handle func(context.Context, Message) error) (result Result, err error) {
	// Again: it may have been deleted since NewClient.
	if err := createStateDir(c.stateDir); err != nil {
		return result, err
	}
	reader, err := c.openLabel(ctx, query.Label)
	if err != nil {
		return result, err
	}
	reader.since = query.Since
	// Keyed by label ID, so renaming a label does not repeat its mail.
	base := filepath.Join(c.stateDir, reader.labelID)
	lock := flock.New(base + ".lock")
	locked, err := lock.TryLock()
	if err != nil {
		return result, stateError("lock journal", err)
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
	pending := slices.DeleteFunc(ids, func(id string) bool { return done.processed[id] })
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
		if outcome != unavailable {
			inARow = 0
		} else if inARow++; inARow == maxConsecutiveFailures {
			failures = append(failures, fmt.Errorf("stopped after %d failures in a row", inARow))
			break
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
)

// deliverOne downloads, handles and records one message.
func (r *reader) deliverOne(ctx context.Context, done *journal, handle func(context.Context, Message) error,
	message Message,
) (outcome, error) {
	// Send no request after the end of ctx.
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
		if errors.Is(err, ErrStop) || ctx.Err() != nil && errors.Is(err, ctx.Err()) {
			return stopped, err
		}
		return answered, err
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
	if _, ok := errors.AsType[*RateLimitError](err); ok {
		return true
	}
	return errors.Is(err, ErrReauthorize) || errors.Is(err, ErrBlockedByAdmin) || errors.Is(err, ErrState)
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
