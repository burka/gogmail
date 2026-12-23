package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os/exec"
	"time"

	"github.com/burka/gogmail/gmail"
)

// authorizeTimeout is how long auth waits for the consent, so that an abandoned
// browser tab does not hang the terminal.
const authorizeTimeout = 5 * time.Minute

func runAuth(ctx context.Context, args []string, d deps, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("gogmail auth", flag.ContinueOnError)
	flags.SetOutput(stderr)
	file := flags.String("client-secret-file", "", "client_secret.json downloaded from Google Cloud Console")
	if err := parseFlags(flags, args); err != nil {
		return err
	}
	path, err := credentialsPath(d.getenv)
	if err != nil {
		return err
	}
	opts := gmail.AuthOptions{Transport: d.transport, ShowURL: showURL(stdout, d.openBrowser)}
	opts.ClientID, opts.ClientSecret, err = findClient(*file, path, d.getenv)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, authorizeTimeout)
	defer cancel()
	credentials, err := gmail.Authorize(ctx, opts)
	if err != nil {
		return marked{err, errConsentFailed}
	}
	if err := credentials.Save(path); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(stdout, "Authorized; saved in %s.\nNext: gogmail poll --label NAME --out DIR\n", path)
	return nil
}

// findClient takes ID and secret together from the first source that has any:
// --client-secret-file, environment, the previous authorization.
func findClient(file, savedPath string, getenv func(string) string) (id, secret string, err error) {
	if file != "" {
		return gmail.ReadClientSecretFile(file)
	}
	id, secret = getenv("GOGMAIL_CLIENT_ID"), getenv("GOGMAIL_CLIENT_SECRET")
	if id == "" && secret == "" {
		saved, err := gmail.LoadCredentials(savedPath)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", "", marked{err, errNoAuthorization}
		}
		id, secret = saved.ClientID, saved.ClientSecret
	}
	if id == "" || secret == "" {
		return "", "", errors.New("client ID and client secret are required: pass --client-secret-file FILE " +
			"with the client_secret.json of a \"Desktop app\" OAuth client")
	}
	return id, secret, nil
}

// showURL prints the consent URL and tries to open it in a browser.
func showURL(out io.Writer, open func(string) error) func(string) error {
	return func(consentURL string) error {
		_, err := fmt.Fprintf(out, "Open this URL to authorize read-only Gmail access:\n\n  %s\n\n"+
			"Waiting up to %d minutes. The browser must run on this machine.\n",
			consentURL, int(authorizeTimeout.Minutes()))
		if err != nil {
			return err
		}
		if err := open(consentURL); err != nil {
			_, _ = fmt.Fprintf(out, "(could not open a browser: %v; use the URL above)\n", err)
		}
		return nil
	}
}

// openBrowser is best effort; the URL has already been printed.
func openBrowser(url string) error {
	cmd := exec.Command("xdg-open", url) //nolint:gosec // G204: no shell; url is the consent URL built by the library.
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}
