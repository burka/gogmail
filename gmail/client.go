// Package gmail authorizes read-only access to a Gmail account and hands each
// new message under one of its labels to the caller, once. It parses no mail
// and schedules nothing: the application decides when to fetch.
//
// [Authorize] asks the owner of the account for access, once;
// [Credentials.Save] keeps the result. From then on, [LoadCredentials] and
// [NewClient] give a [Client], and each [Client.Fetch] passes on the messages
// that no earlier one handled.
//
// A [RateLimitError] says when to try again. After [ErrReauthorize] the owner
// has to give access again. The other Err variables name the remaining failures
// that a program may want to tell apart.
//
// Package [github.com/burka/gogmail/gmail/gmailtest] is a fake account for
// tests.
package gmail

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"time"
)

// requestTimeout keeps a stalled connection from hanging an unattended poller;
// it is generous enough for the largest message Gmail accepts.
const requestTimeout = 5 * time.Minute

// ErrState means the files in [Options].StateDir cannot be read, written or
// locked. Without them mail would be delivered again and again, or a rate limit
// ignored. The error names the file and the cause, such as a full disk.
var ErrState = errors.New("gmail state directory is unusable")

func stateError(action string, err error) error {
	return fmt.Errorf("%w: %s: %w", ErrState, action, err)
}

// Options configures [NewClient].
type Options struct {
	// StateDir holds the record of handled messages and the last rate limit;
	// required, and created if missing. Give every account its own: the
	// records do not say whose they are.
	StateDir string
	// Transport carries the requests to Google; nil is [http.DefaultTransport].
	Transport http.RoundTripper
}

// Client reads one Gmail account. It is safe for concurrent use: calls share
// the access token and the pace that keeps them within Gmail's quota, while
// each request follows the context of the call that needs it.
type Client struct {
	http     *http.Client
	tokens   *tokens
	pace     *pace
	limits   limits
	stateDir string
	// maxResponse is the largest success response accepted, in bytes.
	maxResponse int64
}

// NewClient returns a Client for the account of credentials. It sends no
// request: the first [Client.Fetch] finds out whether they still work.
func NewClient(credentials Credentials, options Options) (*Client, error) {
	if credentials.RefreshToken == "" {
		return nil, ErrReauthorize
	}
	if options.StateDir == "" {
		return nil, errors.New("gmail: Options.StateDir is empty: choose a directory for the record of handled messages")
	}
	if err := os.MkdirAll(options.StateDir, 0o700); err != nil {
		return nil, stateError("create it", err)
	}
	client := httpClient(options.Transport)
	return &Client{
		http:        client,
		tokens:      newTokens(credentials, client),
		pace:        newPace(),
		limits:      limits{dir: options.StateDir},
		stateDir:    options.StateDir,
		maxResponse: maxResponseBytes,
	}, nil
}

func httpClient(transport http.RoundTripper) *http.Client {
	return &http.Client{Transport: transport, Timeout: requestTimeout, CheckRedirect: noRedirect}
}

// noRedirect makes a redirect answer the request: following it would hand the
// access token, or the client secret and refresh token, to another address.
func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// send sends req with an access token.
func (c *Client) send(req *http.Request) (*http.Response, error) {
	token, err := c.tokens.get(req.Context())
	if err != nil {
		return nil, err
	}
	token.SetAuthHeader(req)
	req.Header.Set("User-Agent", userAgent)
	res, err := c.http.Do(req)
	if err == nil && res.StatusCode == http.StatusUnauthorized {
		c.tokens.drop(req.Context(), token)
	}
	return res, err
}
