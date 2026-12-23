package gmail

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	apiBaseURL = "https://gmail.googleapis.com/gmail/v1/users/me/"
	// listPageSize is the largest page the Gmail API serves.
	listPageSize = "500"
	// userAgent has to contain "gzip" for Google to compress its answers, which
	// net/http asks for and undoes by itself.
	// https://developers.google.com/workspace/gmail/api/guides/performance#gzip
	userAgent = "gogmail (gzip)"
	// maxResponseBytes bounds a success response. Gmail receives messages of
	// up to 50 MB, which base64 grows to about 67 MB.
	maxResponseBytes = 128 << 20
)

var (
	// ErrLabelNotFound means the account has no label of that name.
	ErrLabelNotFound = errors.New("gmail label not found (check the spelling; nested labels are \"Parent/Child\")")
	// ErrSystemLabel refuses INBOX, SENT etc.: that is the whole mailbox.
	ErrSystemLabel = errors.New("gmail system labels are refused: create your own label and a filter for it")
	// errMessageGone marks a message deleted or unlabeled since it was listed.
	errMessageGone = errors.New("gmail message is no longer under the label")
)

// reader reads the messages under one label.
type reader struct {
	client      *http.Client
	labelID     string
	since       time.Time // zero lists everything
	maxResponse int64
	ledger      ledger
}

// newReader resolves the label (exact name first, then ignoring case). ctx
// also bounds the token refreshes of later calls.
func newReader(ctx context.Context, cfg Config, label string) (*reader, error) {
	if cfg.RefreshToken == "" {
		return nil, ErrReauthorize
	}
	if cfg.StateDir == "" {
		return nil, errors.New("gmail: Config.StateDir is empty: choose a directory for the record of " +
			"handled messages (StateDir gives the XDG default)")
	}
	ledger := ledger{dir: cfg.StateDir, clock: cfg.Clock}
	if ledger.clock == nil {
		ledger.clock = SystemClock{}
	}
	r := &reader{client: httpClient(ctx, cfg), maxResponse: maxResponseBytes, ledger: ledger}
	id, err := r.resolveLabel(ctx, strings.TrimSpace(label))
	if err != nil {
		return nil, err
	}
	r.labelID = id
	return r, nil
}

// userLabel is the Label.Type of labels the account owner created.
const userLabel = "user"

func (r *reader) resolveLabel(ctx context.Context, name string) (string, error) {
	type label struct{ ID, Name, Type string }
	var list struct{ Labels []label }
	if err := r.get(ctx, labelsList, "labels", nil, &list); err != nil {
		return "", fmt.Errorf("list gmail labels: %w", err)
	}
	index := slices.IndexFunc(list.Labels, func(l label) bool { return l.Name == name })
	if index < 0 {
		index = slices.IndexFunc(list.Labels, func(l label) bool { return strings.EqualFold(l.Name, name) })
	}
	if index < 0 {
		var own []string
		for _, l := range list.Labels {
			if l.Type == userLabel {
				own = append(own, strconv.Quote(l.Name))
			}
		}
		return "", fmt.Errorf("%q: %w; %s", name, ErrLabelNotFound, describeLabels(own))
	}
	found := list.Labels[index]
	if found.Type != userLabel {
		return "", fmt.Errorf("%q: %w", name, ErrSystemLabel)
	}
	// The id names files in the state directory.
	if !safeID.MatchString(found.ID) {
		return "", fmt.Errorf("%q: unexpected label id format %q", name, found.ID)
	}
	return found.ID, nil
}

func describeLabels(quoted []string) string {
	if len(quoted) == 0 {
		return "the account has no labels of its own"
	}
	slices.Sort(quoted)
	return "your labels: " + strings.Join(quoted, ", ")
}

// listLabeled returns the ids of all messages under the label, oldest first
// as far as Gmail's newest-first listing order holds.
func (r *reader) listLabeled(ctx context.Context) ([]string, error) {
	query := url.Values{
		"labelIds": {r.labelID}, "maxResults": {listPageSize}, "fields": {"messages/id,nextPageToken"},
	}
	// Epoch seconds: Gmail reads a date in q as midnight Pacific time.
	// https://developers.google.com/workspace/gmail/api/guides/filtering
	if !r.since.IsZero() {
		query.Set("q", "after:"+strconv.FormatInt(r.since.Unix(), 10))
	}
	var ids []string
	seen := map[string]bool{}
	for {
		var page struct {
			Messages      []struct{ ID string }
			NextPageToken string
		}
		if err := r.get(ctx, messagesList, "messages", query, &page); err != nil {
			return nil, fmt.Errorf("list gmail messages: %w", err)
		}
		// Mail arriving while paging shifts entries onto the next page.
		for _, m := range page.Messages {
			if !seen[m.ID] {
				seen[m.ID] = true
				ids = append(ids, m.ID)
			}
		}
		if page.NextPageToken == "" {
			break
		}
		if page.NextPageToken == query.Get("pageToken") {
			return nil, errors.New("list gmail messages: page token does not advance")
		}
		query.Set("pageToken", page.NextPageToken)
	}
	slices.Reverse(ids)
	return ids, nil
}

// raw returns the RFC822 bytes of a message, re-checking that it still carries
// the label so nothing outside it is ever handed out.
func (r *reader) raw(ctx context.Context, id string) ([]byte, error) {
	var message struct {
		LabelIDs []string
		Raw      string
	}
	query := url.Values{"format": {"raw"}, "fields": {"labelIds,raw"}}
	err := r.get(ctx, messagesGet, "messages/"+url.PathEscape(id), query, &message)
	var apiErr *apiError
	if errors.As(err, &apiErr) && apiErr.status == http.StatusNotFound {
		return nil, errMessageGone
	}
	if err != nil {
		return nil, fmt.Errorf("get gmail message: %w", err)
	}
	if !slices.Contains(message.LabelIDs, r.labelID) {
		return nil, errMessageGone
	}
	decoded, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(message.Raw, "="))
	if err != nil || len(decoded) == 0 {
		return nil, errors.New("get gmail message: empty or undecodable body")
	}
	return decoded, nil
}

// get sends one request: paced, counted, and not at all during a rate limit.
func (r *reader) get(ctx context.Context, method apiMethod, path string, query url.Values, into any) error {
	pause, limited, err := r.ledger.admit(ctx, method)
	if errors.Is(err, ErrRateLimited) {
		return err
	}
	if err != nil {
		return fmt.Errorf("%w: %w", errLedger, err)
	}
	if pause > 0 {
		if err := r.ledger.clock.Sleep(ctx, pause); err != nil {
			return err
		}
	}
	err = r.send(ctx, path, query, into)
	if retryAfter, rateLimited := rateLimit(err); rateLimited {
		return r.ledger.limit(ctx, method, retryAfter, err)
	}
	if err == nil && limited == method.name {
		return r.ledger.recovered(ctx)
	}
	return err
}

func (r *reader) send(ctx context.Context, path string, query url.Values, into any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiBaseURL+path+"?"+query.Encode(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", userAgent)
	res, err := r.client.Do(req)
	// The request was never sent, so the client's wrapping of it would mislead.
	if tokenErr, ok := errors.AsType[*tokenError](err); ok {
		return tokenErr
	}
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return readAPIError(res)
	}
	err = json.NewDecoder(http.MaxBytesReader(nil, res.Body, r.maxResponse)).Decode(into)
	if tooLarge, ok := errors.AsType[*http.MaxBytesError](err); ok {
		return fmt.Errorf("gmail response exceeds %d bytes: %w", tooLarge.Limit, err)
	}
	if err != nil {
		return fmt.Errorf("decode gmail response: %w", err)
	}
	return nil
}

type apiError struct {
	status     int
	message    string
	reasons    []string
	retryAfter string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("gmail api answered http %d: %s", e.status, e.message)
}

func readAPIError(res *http.Response) error {
	var body struct {
		Error struct {
			Message string
			Errors  []struct{ Reason string }
		}
	}
	// A body that is not Google's error JSON leaves the status text.
	_ = json.NewDecoder(io.LimitReader(res.Body, 1<<16)).Decode(&body)
	err := &apiError{status: res.StatusCode, message: body.Error.Message, retryAfter: res.Header.Get("Retry-After")}
	for _, detail := range body.Error.Errors {
		err.reasons = append(err.reasons, detail.Reason)
	}
	if err.message == "" {
		err.message = http.StatusText(res.StatusCode)
	}
	if res.StatusCode == http.StatusUnauthorized {
		return fmt.Errorf("%w [%w]", ErrReauthorize, err)
	}
	if slices.Contains(err.reasons, "insufficientPermissions") {
		return fmt.Errorf("the Gmail permission was not granted (tick it on the consent screen): %w [%w]",
			ErrReauthorize, err)
	}
	// https://developers.google.com/workspace/gmail/api/guides/handle-errors
	if slices.Contains(err.reasons, "domainPolicy") {
		return fmt.Errorf("%w [%w]", ErrBlockedByAdmin, err)
	}
	if slices.Contains(err.reasons, "accessNotConfigured") {
		return fmt.Errorf("enable the Gmail API in the Google Cloud project of your OAuth client: %w", err)
	}
	return err
}
