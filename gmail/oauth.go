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
var ErrReauthorize = errors.New("gmail authorization is missing, expired or revoked: run `gogmail auth` " +
	"(Google apps in \"Testing\" status expire refresh tokens after 7 days)")

func oauthConfig(clientID, clientSecret, tokenURL string) *oauth2.Config {
	if tokenURL == "" {
		tokenURL = defaultTokenURL
	}
	return &oauth2.Config{
		ClientID:     clientID,
		ClientSecret: clientSecret,
		Endpoint:     oauth2.Endpoint{AuthURL: defaultAuthURL, TokenURL: tokenURL},
		Scopes:       []string{scopeReadonly},
	}
}

// httpClient returns a client that refreshes access tokens as needed.
func httpClient(ctx context.Context, cfg Config) *http.Client {
	ctx = context.WithValue(ctx, oauth2.HTTPClient, &http.Client{Timeout: requestTimeout})
	conf := oauthConfig(cfg.ClientID, cfg.ClientSecret, cfg.TokenURL)
	client := oauth2.NewClient(ctx, conf.TokenSource(ctx, &oauth2.Token{RefreshToken: cfg.RefreshToken}))
	client.Timeout = requestTimeout
	return client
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
	case "invalid_grant", "invalid_client", "unauthorized_client":
		return fmt.Errorf("%w [%s]", ErrReauthorize, err.ErrorCode)
	default:
		return fmt.Errorf("token endpoint answered %q", err.ErrorCode)
	}
}
