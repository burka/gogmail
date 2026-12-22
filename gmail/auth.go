package gmail

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"
)

// authTimeout keeps an abandoned browser tab from hanging the command.
const authTimeout = 5 * time.Minute

// AuthOptions configures RunAuthFlow. ClientID and ClientSecret are required;
// OpenBrowser defaults to the system browser.
type AuthOptions struct {
	ClientID     string
	ClientSecret string
	Transport    http.RoundTripper
	OpenBrowser  func(consentURL string) error
}

type callbackResult struct {
	code string
	err  error
}

// RunAuthFlow runs the interactive OAuth2 consent for read-only Gmail access
// over a loopback redirect (PKCE, state-checked). Only the consent URL is
// written to out; the credentials are returned for SaveConfig.
func RunAuthFlow(ctx context.Context, opts AuthOptions, out io.Writer) (Config, error) {
	clientID, clientSecret := strings.TrimSpace(opts.ClientID), strings.TrimSpace(opts.ClientSecret)
	if clientID == "" || clientSecret == "" {
		return Config{}, errors.New("gmail auth: client ID and client secret are required: " +
			"pass --client-secret-file with the client_secret.json of a \"Desktop app\" OAuth client")
	}
	ctx, cancel := context.WithTimeout(ctx, authTimeout)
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
	if err := showConsent(consentURL, opts.OpenBrowser, out); err != nil {
		return Config{}, err
	}
	select {
	case <-ctx.Done():
		return Config{}, fmt.Errorf("gmail auth: no consent received: %w", ctx.Err())
	case cb := <-callbacks:
		if cb.err != nil {
			return Config{}, fmt.Errorf("gmail auth: %w", cb.err)
		}
		refreshToken, err := exchange(ctx, conf, cb.code, verifier)
		if err != nil {
			return Config{}, fmt.Errorf("gmail auth: %w", err)
		}
		return Config{ClientID: clientID, ClientSecret: clientSecret, RefreshToken: refreshToken}, nil
	}
}

func showConsent(consentURL string, open func(string) error, out io.Writer) error {
	if _, err := fmt.Fprintf(out, "Open this URL to authorize read-only Gmail access:\n\n  %s\n\n", consentURL); err != nil {
		return fmt.Errorf("gmail auth: write consent URL: %w", err)
	}
	if open == nil {
		open = openBrowser
	}
	if err := open(consentURL); err != nil {
		_, _ = fmt.Fprintf(out, "(could not open a browser: %v; use the URL above)\n", err)
	}
	return nil
}

func exchange(ctx context.Context, conf *oauth2.Config, code, verifier string) (string, error) {
	token, err := conf.Exchange(ctx, code, oauth2.VerifierOption(verifier))
	var retrieveErr *oauth2.RetrieveError
	switch {
	case errors.As(err, &retrieveErr) && retrieveErr.ErrorCode != "":
		return "", fmt.Errorf("token exchange rejected: %s; run `gogmail auth` again", retrieveErr.ErrorCode)
	case errors.As(err, &retrieveErr):
		return "", fmt.Errorf("token exchange rejected: %w", sanitizeTokenError(retrieveErr))
	case err != nil:
		return "", errors.New("token endpoint unreachable: check the network and run `gogmail auth` again")
	case token.RefreshToken == "":
		return "", errors.New("google returned no refresh token: remove the app's access at " +
			"https://myaccount.google.com/permissions and run `gogmail auth` again")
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
		_ = server.Shutdown(shutdownCtx)
	}
}

// callbackHandler checks state before trusting the code and delivers exactly
// one result.
func callbackHandler(wantState string, callbacks chan<- callbackResult) http.Handler {
	var once sync.Once
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		result := callbackResult{code: query.Get("code")}
		switch {
		case query.Get("error") != "":
			result.err = fmt.Errorf("google returned an error: %q", query.Get("error"))
		case query.Get("state") != wantState:
			result.err = errors.New("callback state mismatch (possible CSRF); aborting")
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

// openBrowser is best effort; the URL has already been printed.
func openBrowser(url string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}
