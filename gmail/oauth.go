package gmail

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"golang.org/x/oauth2"
)

const (
	scopeReadonly   = "https://www.googleapis.com/auth/gmail.readonly"
	defaultAuthURL  = "https://accounts.google.com/o/oauth2/v2/auth"
	defaultTokenURL = "https://oauth2.googleapis.com/token" //nolint:gosec // G101: public endpoint, not a credential.

	// requestTimeout keeps a stalled connection from hanging an unattended
	// poller; it is generous enough for the largest message Gmail accepts.
	requestTimeout = 5 * time.Minute
)

// ErrReauthorize means the saved authorization no longer works.
var ErrReauthorize = errors.New("gmail authorization is missing, expired or revoked: authorize again " +
	"(Google apps in \"Testing\" status expire refresh tokens after 7 days)")

// ErrClientRejected means Google no longer accepts the OAuth client, so
// authorizing again needs a newly downloaded client secret. Errors that match
// it match ErrReauthorize too.
var ErrClientRejected = errors.New("google rejected the OAuth client (deleted, or its secret changed)")

func oauthConfig(clientID, clientSecret string) *oauth2.Config {
	return &oauth2.Config{
		ClientID:     clientID,
		ClientSecret: clientSecret,
		// Google takes the credentials in the form; guessing costs a second request.
		Endpoint: oauth2.Endpoint{AuthURL: defaultAuthURL, TokenURL: defaultTokenURL, AuthStyle: oauth2.AuthStyleInParams},
		Scopes:   []string{scopeReadonly},
	}
}

// withTransport makes oauth2 send its requests over transport.
func withTransport(ctx context.Context, transport http.RoundTripper) context.Context {
	client := &http.Client{Transport: transport, Timeout: requestTimeout, CheckRedirect: noRedirect}
	return context.WithValue(ctx, oauth2.HTTPClient, client)
}

// noRedirect makes a redirect answer the request: following it would hand the
// access token, which oauth2 adds to every request, or the client secret and
// refresh token to another host.
func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// httpClient returns a client that refreshes access tokens as needed.
func httpClient(ctx context.Context, cfg Config) *http.Client {
	ctx = withTransport(ctx, cfg.Transport)
	conf := oauthConfig(cfg.ClientID, cfg.ClientSecret)
	return oauth2.NewClient(ctx, conf.TokenSource(ctx, &oauth2.Token{RefreshToken: cfg.RefreshToken}))
}

// sanitizeTokenError keeps only the RFC 6749 error code or the HTTP status of
// a token endpoint failure: the response body may echo secrets.
func sanitizeTokenError(err *oauth2.RetrieveError) error {
	switch err.ErrorCode {
	case "":
		if err.Response == nil {
			return errors.New("token endpoint failed")
		}
		return fmt.Errorf("token endpoint answered http %d", err.Response.StatusCode)
	case "invalid_grant":
		return fmt.Errorf("%w [%s]", ErrReauthorize, err.ErrorCode)
	case "invalid_client", "unauthorized_client":
		return fmt.Errorf("%w [%s]: %w", ErrClientRejected, err.ErrorCode, ErrReauthorize)
	default:
		return fmt.Errorf("token endpoint answered %q", err.ErrorCode)
	}
}
