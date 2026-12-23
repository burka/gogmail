package gmail

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"
)

// AuthorizeTimeout is how long Authorize waits for the consent, so that an
// abandoned browser tab does not hang the program.
const AuthorizeTimeout = 5 * time.Minute

// AuthOptions configures Authorize.
type AuthOptions struct {
	// ClientID and ClientSecret of a "Desktop app" OAuth client; required.
	ClientID     string
	ClientSecret string
	// ShowURL brings the consent URL to the user, for example by printing it
	// and opening a browser; required. Its error aborts the authorization.
	ShowURL func(consentURL string) error
	// Transport carries the token request; nil is http.DefaultTransport.
	Transport http.RoundTripper
}

type callbackResult struct {
	code string
	err  error
}

// Authorize runs the interactive OAuth2 consent for read-only Gmail access
// over a loopback redirect (PKCE, state-checked), so the browser has to run on
// the same machine. It returns the credentials for SaveConfig.
func Authorize(ctx context.Context, opts AuthOptions) (Config, error) {
	clientID, clientSecret := strings.TrimSpace(opts.ClientID), strings.TrimSpace(opts.ClientSecret)
	if clientID == "" || clientSecret == "" {
		return Config{}, errors.New("gmail auth: client ID and client secret are required")
	}
	if opts.ShowURL == nil {
		return Config{}, errors.New("gmail auth: AuthOptions.ShowURL is required")
	}
	ctx, cancel := context.WithTimeout(ctx, AuthorizeTimeout)
	defer cancel()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return Config{}, fmt.Errorf("gmail auth: open loopback listener: %w", err)
	}
	ctx = withTransport(ctx, opts.Transport)
	conf := oauthConfig(clientID, clientSecret)
	conf.RedirectURL = fmt.Sprintf("http://%s/callback", listener.Addr())
	state, verifier := oauth2.GenerateVerifier(), oauth2.GenerateVerifier()

	callbacks := make(chan callbackResult, 1)
	stop := serveCallback(ctx, listener, state, callbacks)
	defer stop()

	consentURL := conf.AuthCodeURL(state, oauth2.AccessTypeOffline, oauth2.ApprovalForce, oauth2.S256ChallengeOption(verifier))
	if err := opts.ShowURL(consentURL); err != nil {
		return Config{}, fmt.Errorf("gmail auth: show consent URL: %w", err)
	}
	code, err := awaitCode(ctx, callbacks)
	if err != nil {
		return Config{}, fmt.Errorf("gmail auth: %w", err)
	}
	refreshToken, err := exchange(ctx, conf, code, verifier)
	if err != nil {
		return Config{}, fmt.Errorf("gmail auth: %w", err)
	}
	return Config{ClientID: clientID, ClientSecret: clientSecret, RefreshToken: refreshToken}, nil
}

func awaitCode(ctx context.Context, callbacks <-chan callbackResult) (string, error) {
	select {
	case cb := <-callbacks:
		return cb.code, cb.err
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return "", fmt.Errorf("no consent received (the browser must run on this machine, "+
				"because Google redirects it to 127.0.0.1): %w", ctx.Err())
		}
		return "", fmt.Errorf("cancelled before consent: %w", ctx.Err())
	}
}

func exchange(ctx context.Context, conf *oauth2.Config, code, verifier string) (string, error) {
	token, err := conf.Exchange(ctx, code, oauth2.VerifierOption(verifier))
	var retrieveErr *oauth2.RetrieveError
	switch {
	case errors.As(err, &retrieveErr):
		return "", fmt.Errorf("token exchange rejected: %w", sanitizeTokenError(retrieveErr))
	case err != nil:
		return "", fmt.Errorf("token exchange failed: check the network and authorize again: %w", err)
	case token.RefreshToken == "":
		return "", errors.New("google returned no refresh token: remove the app's access at " +
			"https://myaccount.google.com/permissions and authorize again")
	}
	return token.RefreshToken, nil
}

// serveCallback answers the redirect on listener. The returned stop function
// waits until the response has reached the browser.
func serveCallback(ctx context.Context, listener net.Listener, state string, callbacks chan<- callbackResult) (stop func()) {
	mux := http.NewServeMux()
	mux.Handle("/callback", callbackHandler(state, callbacks))
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = server.Serve(listener) }()
	return func() {
		// Shutdown, unlike Close, does not cut off the response in flight.
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if server.Shutdown(shutdownCtx) != nil {
			_ = server.Close()
		}
	}
}

// callbackHandler ignores every request without the state of this flow and
// delivers exactly one result.
func callbackHandler(wantState string, callbacks chan<- callbackResult) http.Handler {
	var once sync.Once
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if query.Get("state") != wantState {
			http.Error(w, "This request does not belong to the running authorization.", http.StatusBadRequest)
			return
		}
		result := callbackResult{code: query.Get("code")}
		switch {
		case query.Get("error") != "":
			result.err = refusal(query.Get("error"))
		case result.code == "":
			result.err = errors.New("callback missing authorization code")
		}
		once.Do(func() { callbacks <- result })
		message := "Authorization received. You can close this tab and return to the terminal."
		if result.err != nil {
			message = "Authorization failed. You can close this tab."
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, message)
	})
}

// refusal explains the error code Google redirected with.
func refusal(code string) error {
	if code == adminPolicyEnforced {
		return fmt.Errorf("%w [%s]", ErrBlockedByAdmin, code)
	}
	cause := ""
	if code == "access_denied" {
		cause = " (consent was declined, or the account is not a test user of the OAuth app)"
	}
	return fmt.Errorf("google refused the authorization: %q%s", code, cause)
}
