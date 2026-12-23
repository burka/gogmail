package gmail

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"golang.org/x/oauth2"
)

// tokens obtains access tokens and reuses each until it expires.
type tokens struct {
	refresh func(context.Context) (*oauth2.Token, error)
	// current holds the last token, nil before the first. Whoever took it out
	// may refresh it; unlike a mutex, waiting for it can end with a context.
	current chan *oauth2.Token
}

func newTokens(credentials Credentials, client *http.Client, limits limits) *tokens {
	conf := oauthConfig(credentials.ClientID, credentials.ClientSecret)
	t := &tokens{current: make(chan *oauth2.Token, 1)}
	t.current <- nil
	t.refresh = func(ctx context.Context) (token *oauth2.Token, err error) {
		withClient := context.WithValue(ctx, oauth2.HTTPClient, client)
		source := conf.TokenSource(withClient, &oauth2.Token{RefreshToken: credentials.RefreshToken})
		err = limits.guard(ctx, "token", func() error {
			if token, err = source.Token(); err != nil {
				return newTokenError(err)
			}
			return nil
		})
		return token, err
	}
	return t
}

func (t *tokens) get(ctx context.Context) (*oauth2.Token, error) {
	var token *oauth2.Token
	select {
	case token = <-t.current:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if token.Valid() {
		t.current <- token
		return token, nil
	}
	fresh, err := t.refresh(ctx)
	if err != nil {
		t.current <- nil
		return nil, err
	}
	t.current <- fresh
	return fresh, nil
}

// drop forgets a token that Gmail refused, unless it was replaced already.
func (t *tokens) drop(ctx context.Context, refused *oauth2.Token) {
	select {
	case token := <-t.current:
		if token == refused {
			token = nil
		}
		t.current <- token
	case <-ctx.Done():
	}
}

// tokenError is a failure to obtain an access token. Whatever caused it, it
// concerns every request and not the one that happened to need the token.
type tokenError struct {
	cause error
	// status and retryAfter are those of an error answer of the endpoint.
	status     int
	retryAfter string
}

func (e *tokenError) Error() string { return e.cause.Error() }

func (e *tokenError) Unwrap() error { return e.cause }

func newTokenError(err error) error {
	retrieveErr, ok := errors.AsType[*oauth2.RetrieveError](err)
	if !ok {
		return &tokenError{cause: fmt.Errorf("obtain access token: %w", err)}
	}
	failure := &tokenError{cause: sanitizeTokenError(retrieveErr)}
	if response := retrieveErr.Response; response != nil {
		failure.status, failure.retryAfter = response.StatusCode, response.Header.Get("Retry-After")
	}
	return failure
}
