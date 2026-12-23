package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/burka/gogmail/gmail"
	"github.com/burka/gogmail/gmail/gmailtest"
)

type cli struct {
	env            map[string]string
	deps           deps
	stdout, stderr strings.Builder
}

func newCLI(t *testing.T, fake *gmailtest.Server) *cli {
	t.Helper()
	c := &cli{env: map[string]string{"HOME": t.TempDir()}}
	c.deps = deps{
		getenv:    func(key string) string { return c.env[key] },
		transport: fake,
	}
	return c
}

func (c *cli) run(ctx context.Context, args ...string) int {
	return run(ctx, args, c.deps, &c.stdout, &c.stderr)
}

func (c *cli) authorize(t *testing.T) {
	t.Helper()
	credentials := gmail.Credentials{
		ClientID: gmailtest.ClientID, ClientSecret: gmailtest.ClientSecret, RefreshToken: gmailtest.RefreshToken,
	}
	if err := credentials.Save(c.authorization()); err != nil {
		t.Fatal(err)
	}
}

func (c *cli) authorization() string {
	return filepath.Join(c.env["HOME"], ".config", "gogmail", "config.json")
}

// start runs args in a bubble until they wait. stop interrupts them, like
// Ctrl-C, and returns the exit code.
func (c *cli) start(t *testing.T, args ...string) (stop func() int) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	code := make(chan int, 1)
	go func() { code <- c.run(ctx, args...) }()
	synctest.Wait()
	return func() int {
		cancel()
		return <-code
	}
}

// pass lets d go by in the bubble and what is due then happen.
func pass(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

func fakeWithMail(t *testing.T) *gmailtest.Server {
	t.Helper()
	fake := gmailtest.New(t,
		gmailtest.Label{ID: "Label_1", Name: "Bills"},
		gmailtest.Label{ID: "INBOX", Name: "INBOX", System: true})
	fake.Add(gmailtest.Message{ID: "a1", LabelIDs: []string{"Label_1"}, Raw: []byte("Subject: a\r\n\r\n")})
	return fake
}

func approve(t *testing.T, fake *gmailtest.Server) func(string) error {
	return func(consentURL string) error {
		resp, err := http.Get(fake.Approve(consentURL))
		if err != nil {
			t.Error(err)
			return err
		}
		return resp.Body.Close()
	}
}

func TestAuthSavesTheAuthorizationFromEachClientSource(t *testing.T) {
	t.Parallel()
	secretFile := filepath.Join(t.TempDir(), "client_secret.json")
	file := `{"installed":{"client_id":"` + gmailtest.ClientID + `","client_secret":"` + gmailtest.ClientSecret + `"}}`
	if err := os.WriteFile(secretFile, []byte(file), 0o600); err != nil {
		t.Fatal(err)
	}
	environment := func(id, secret string) map[string]string {
		return map[string]string{"GOGMAIL_CLIENT_ID": id, "GOGMAIL_CLIENT_SECRET": secret}
	}
	// The fake refuses every client but its own, which only the source that
	// should win has.
	tests := []struct {
		name  string
		args  []string
		env   map[string]string
		saved bool
	}{
		{"file beats env", []string{"--client-secret-file", secretFile}, environment("env-id", "s"), false},
		{"env", nil, environment(gmailtest.ClientID, gmailtest.ClientSecret), false},
		{"saved authorization", nil, nil, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fake := gmailtest.New(t)
			c := newCLI(t, fake)
			maps.Copy(c.env, tc.env)
			if tc.saved {
				c.authorize(t)
			}
			c.deps.openBrowser = approve(t, fake)

			code := c.run(context.Background(), append([]string{"auth"}, tc.args...)...)

			if code != 0 {
				t.Fatalf("exit %d: %s", code, c.stderr.String())
			}
			saved, err := gmail.LoadCredentials(c.authorization())
			if err != nil || saved.ClientID != gmailtest.ClientID || saved.RefreshToken != gmailtest.RefreshToken {
				t.Fatalf("saved = %+v, %v", saved, err)
			}
		})
	}
}

// deadline records until when the token request may run.
type deadline struct {
	next http.RoundTripper
	seen time.Time
}

func (d *deadline) RoundTrip(req *http.Request) (*http.Response, error) {
	d.seen, _ = req.Context().Deadline()
	return d.next.RoundTrip(req)
}

// The token request runs under the deadline set before the URL was shown, which
// is earlier than any request timeout starting later.
func TestAuthGivesUpAfterItsTimeout(t *testing.T) {
	t.Parallel()
	fake := gmailtest.New(t)
	c := newCLI(t, fake)
	c.authorize(t)
	recorded := &deadline{next: fake}
	c.deps.transport = recorded
	var shown time.Time
	c.deps.openBrowser = func(consentURL string) error {
		shown = time.Now()
		return approve(t, fake)(consentURL)
	}
	before := time.Now()

	if code := c.run(t.Context(), "auth"); code != 0 {
		t.Fatalf("exit %d: %s", code, c.stderr.String())
	}

	if got := recorded.seen; got.Before(before.Add(authorizeTimeout)) || got.After(shown.Add(authorizeTimeout)) {
		t.Fatalf("deadline = %v, want %v after the start", got, authorizeTimeout)
	}
}

func TestPollOnceWritesEmlAndJournal(t *testing.T) {
	t.Parallel()
	c := newCLI(t, fakeWithMail(t))
	c.authorize(t)
	out := filepath.Join(t.TempDir(), "out")

	code := c.run(context.Background(), "poll", "--label", "Bills", "--out", out, "--once")

	if code != 0 {
		t.Fatalf("exit %d: %s", code, c.stderr.String())
	}
	if _, err := os.Stat(filepath.Join(out, "a1.eml")); err != nil {
		t.Fatal(err)
	}
	journal := filepath.Join(c.env["HOME"], ".local", "state", "gogmail", "Label_1.ids")
	if data, err := os.ReadFile(journal); err != nil || string(data) != "a1\n" {
		t.Fatalf("journal = %q, %v", data, err)
	}
	if !strings.Contains(c.stdout.String(), "1 written") {
		t.Errorf("stdout = %q, want a summary", c.stdout.String())
	}
}

func TestPollRepeatsAfterTemporaryFailures(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fake := fakeWithMail(t)
		fake.Respond(gmailtest.ListMessages, gmailtest.Response{Status: 500})
		c := newCLI(t, fake)
		c.authorize(t)
		out := t.TempDir()

		stop := c.start(t, "poll", "--label", "Bills", "--out", out, "--interval", "5m")
		fake.Restore(gmailtest.ListMessages)
		pass(5 * time.Minute)
		if _, err := os.Stat(filepath.Join(out, "a1.eml")); err != nil {
			t.Error(err)
		}
		pass(5 * time.Minute) // one idle cycle
		code := stop()

		if code != 0 || !strings.Contains(c.stderr.String(), "(retrying in 5m0s)") {
			t.Errorf("exit %d, stderr = %q, want the retry announced", code, c.stderr.String())
		}
		if got := strings.Count(c.stdout.String(), "already done"); got != 1 {
			t.Errorf("summaries = %d, want none for idle or listing-failed cycles: %s", got, c.stdout.String())
		}
	})
}

func TestPollWaitsLongerAfterEachFailureInARow(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fake := fakeWithMail(t)
		fake.Respond(gmailtest.ListMessages, gmailtest.Response{Status: 500})
		c := newCLI(t, fake)
		c.authorize(t)
		attempts := func() int {
			listings := 0
			for _, request := range fake.Requests() {
				if request == gmailtest.ListMessages {
					listings++
				}
			}
			return listings
		}

		stop := c.start(t, "poll", "--label", "Bills", "--out", t.TempDir(), "--interval", "5m")
		for i, minutes := range []time.Duration{5, 10, 15, 15} {
			pass(minutes*time.Minute - time.Second)
			if got := attempts(); got != i+1 {
				t.Fatalf("%d attempts, want %d before %d minutes have passed", got, i+1, minutes)
			}
			pass(time.Second)
			if got := attempts(); got != i+2 {
				t.Fatalf("%d attempts, want %d after %d minutes", got, i+2, minutes)
			}
		}
		fake.Restore(gmailtest.ListMessages)
		pass(15 * time.Minute) // succeeds
		before := attempts()
		fake.Respond(gmailtest.ListMessages, gmailtest.Response{Status: 500})
		pass(10 * time.Minute) // fails after 5 minutes, then again after 5
		if got := attempts() - before; got != 2 {
			t.Errorf("%d attempts after a success, want the interval to start over", got)
		}

		if code := stop(); code != 0 {
			t.Errorf("exit %d: %s", code, c.stderr.String())
		}
	})
}

func TestPollNeverWaitsLessThanTheInterval(t *testing.T) {
	t.Parallel()
	for failures := 1; failures < 100; failures++ {
		if got := retryWait(2*time.Hour, failures); got != 2*time.Hour {
			t.Fatalf("wait after %d failures = %v, want the interval", failures, got)
		}
	}
}

func TestPollExitsOnPermanentErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, label, want string
		revoked           bool
	}{
		{"system label", "INBOX", "system label", false},
		{"unknown label", "Nope", "not found", false},
		{"revoked token", "Bills", "gogmail auth", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				fake := fakeWithMail(t)
				if tc.revoked {
					fake.Respond(gmailtest.Token, gmailtest.Response{Status: 400, Body: `{"error":"invalid_grant"}`})
				}
				c := newCLI(t, fake)
				c.authorize(t)

				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()

				// Waiting would end in exit code 0 with the context.
				code := c.run(ctx, "poll", "--label", tc.label, "--out", t.TempDir())

				if code != 1 || !strings.Contains(c.stderr.String(), tc.want) {
					t.Fatalf("exit %d: %s", code, c.stderr.String())
				}
			})
		})
	}
}

func TestPollOnceReportsRateLimitAndDoesNotCallAgain(t *testing.T) {
	t.Parallel()
	fake := fakeWithMail(t)
	fake.Respond(gmailtest.ListMessages, gmailtest.Response{Status: 429, RetryAfter: "600"})
	c := newCLI(t, fake)
	c.authorize(t)
	args := []string{"poll", "--label", "Bills", "--out", t.TempDir(), "--once"}
	c.run(context.Background(), args...)
	calls := fake.Requests()
	c.stderr.Reset()

	code := c.run(context.Background(), args...)

	if code != 1 || !slices.Equal(fake.Requests(), calls) || !strings.Contains(c.stderr.String(), "next request allowed") {
		t.Fatalf("exit %d, requests %v -> %v: %s", code, calls, fake.Requests(), c.stderr.String())
	}
	// A run that did not get as far as the mail has nothing to summarize.
	if got := c.stdout.String(); got != "" {
		t.Errorf("stdout = %q", got)
	}
}

func TestPollWaitsUntilTheRateLimitEnds(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fake := fakeWithMail(t)
		fake.Respond(gmailtest.GetMessage("a1"), gmailtest.Response{Status: 429, RetryAfter: "600"})
		c := newCLI(t, fake)
		c.authorize(t)
		out := t.TempDir()

		stop := c.start(t, "poll", "--label", "Bills", "--out", out)
		fake.Restore(gmailtest.GetMessage("a1"))
		calls := len(fake.Requests())
		pass(10*time.Minute - time.Second)
		if got := len(fake.Requests()); got != calls {
			t.Errorf("%d requests during the rate limit", got-calls)
		}
		pass(time.Second)
		code := stop()

		if _, err := os.Stat(filepath.Join(out, "a1.eml")); err != nil || code != 0 {
			t.Fatalf("exit %d, %v: %s", code, err, c.stderr.String())
		}
	})
}

func TestUsageErrors(t *testing.T) {
	t.Parallel()
	tests := [][]string{
		nil,
		{"nope"},
		{"poll"},
		{"poll", "--label", "x"},
		{"poll", "--label", "x", "--out", "y", "--interval", "0s"},
		{"poll", "--label", "x", "--out", "y", "extra"},
		{"poll", "--label", "x", "--out", "y", "--since", "1.2.2026"},
		{"auth", "--nope"},
	}
	for _, args := range tests {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			t.Parallel()
			c := newCLI(t, gmailtest.New(t))
			if code := c.run(context.Background(), args...); code != 2 {
				t.Fatalf("exit %d, want 2: %s", code, c.stderr.String())
			}
		})
	}
	c := newCLI(t, gmailtest.New(t))
	c.deps.openBrowser = func(string) error { return nil }
	if code := c.run(context.Background(), "auth"); code != 1 || !strings.Contains(c.stderr.String(), "client_secret") {
		t.Fatalf("exit %d: %s", code, c.stderr.String())
	}
	c = newCLI(t, gmailtest.New(t))
	if code := run(context.Background(), []string{"help"}, c.deps, &c.stdout, io.Discard); code != 0 {
		t.Fatalf("help exit %d", code)
	}
}

func TestPollRetriesAMessageItCouldNotWrite(t *testing.T) {
	t.Parallel()
	c := newCLI(t, fakeWithMail(t))
	c.authorize(t)
	out := t.TempDir()
	// A directory in the way makes the final rename fail.
	blocker := filepath.Join(out, "a1.eml")
	if err := os.MkdirAll(filepath.Join(blocker, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	args := []string{"poll", "--label", "Bills", "--out", out, "--once"}
	if code := c.run(context.Background(), args...); code != 1 || !strings.Contains(c.stdout.String(), "1 failed") {
		t.Fatalf("exit %d: %s%s", code, c.stdout.String(), c.stderr.String())
	}
	if entries, err := os.ReadDir(out); err != nil || len(entries) != 1 {
		t.Fatalf("entries = %v, %v; want no temporary leftovers", entries, err)
	}
	if err := os.RemoveAll(blocker); err != nil {
		t.Fatal(err)
	}
	c.stdout.Reset()

	code := c.run(context.Background(), args...)

	if code != 0 || !strings.Contains(c.stdout.String(), "1 written") {
		t.Fatalf("exit %d: %s%s", code, c.stdout.String(), c.stderr.String())
	}
}

func TestPollSinceWritesOnlyNewerMailUntilMovedEarlier(t *testing.T) {
	t.Parallel()
	fake := gmailtest.New(t, gmailtest.Label{ID: "Label_1", Name: "Bills"})
	// --since means local midnight.
	midnight := time.Date(2026, 2, 1, 0, 0, 0, 0, time.Local)
	fake.Add(gmailtest.Message{ID: "old", LabelIDs: []string{"Label_1"}, Raw: []byte("x"), Received: midnight.Add(-time.Minute)})
	fake.Add(gmailtest.Message{ID: "new", LabelIDs: []string{"Label_1"}, Raw: []byte("x"), Received: midnight.Add(time.Minute)})
	c := newCLI(t, fake)
	c.authorize(t)
	out := t.TempDir()
	poll := func(since string) []string {
		t.Helper()
		c.stdout.Reset()
		if code := c.run(context.Background(), "poll", "--label", "Bills", "--out", out, "--once", "--since", since); code != 0 {
			t.Fatalf("exit %d: %s", code, c.stderr.String())
		}
		var names []string
		entries, err := os.ReadDir(out)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			names = append(names, e.Name())
		}
		return names
	}

	if got := poll("2026-02-01"); !slices.Equal(got, []string{"new.eml"}) {
		t.Fatalf("files = %v", got)
	}
	got := poll("2026-01-01")

	if !slices.Equal(got, []string{"new.eml", "old.eml"}) || !strings.Contains(c.stdout.String(), "1 written, 1 already done") {
		t.Fatalf("files = %v: %s", got, c.stdout.String())
	}
}

func TestPollAnnouncesNewMailOnceAndAlwaysSummarizesOnce(t *testing.T) {
	t.Parallel()
	fake := fakeWithMail(t)
	fake.Add(gmailtest.Message{ID: "a2", LabelIDs: []string{"Label_1"}, Raw: []byte("x")})
	c := newCLI(t, fake)
	c.authorize(t)
	args := []string{"poll", "--label", "Bills", "--out", t.TempDir(), "--once"}

	c.run(context.Background(), args...)
	first := c.stdout.String()
	c.stdout.Reset()
	c.run(context.Background(), args...)

	if !strings.HasPrefix(first, "downloading 2 new message(s)\nwrote ") || strings.Count(first, "downloading") != 1 {
		t.Errorf("first run = %q", first)
	}
	for _, want := range []string{"a1.eml (1/2)\n", "a2.eml (2/2)\n"} {
		if !strings.Contains(first, want) {
			t.Errorf("first run lacks %q: %q", want, first)
		}
	}
	if got := c.stdout.String(); got != "0 written, 2 already done, 0 failed\n" {
		t.Errorf("idle run = %q", got)
	}
}

// Nothing is saved yet, so a plain "gogmail auth" would lack the client.
func TestAFailedFirstConsentAsksToRunTheSameCommandAgain(t *testing.T) {
	t.Parallel()
	c := newCLI(t, gmailtest.New(t))
	c.env["GOGMAIL_CLIENT_ID"], c.env["GOGMAIL_CLIENT_SECRET"] = "id", "s"
	ctx, cancel := context.WithCancel(context.Background())
	c.deps.openBrowser = func(string) error {
		cancel()
		return nil
	}

	code := c.run(ctx, "auth")

	if code != 1 || !strings.Contains(c.stderr.String(), "run the same gogmail auth command again\n") {
		t.Fatalf("exit %d: %s", code, c.stderr.String())
	}
}

func TestAuthReportsADamagedSavedAuthorization(t *testing.T) {
	t.Parallel()
	c := newCLI(t, gmailtest.New(t))
	if err := os.MkdirAll(filepath.Dir(c.authorization()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(c.authorization(), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}

	code := c.run(context.Background(), "auth")

	got := c.stderr.String()
	if code != 1 || !strings.Contains(got, "is not valid JSON") || !strings.Contains(got, "Next: run gogmail auth --client-secret-file") {
		t.Fatalf("exit %d: %s", code, got)
	}
}

// Client ID and secret never come from two different sources.
func TestAuthDoesNotMixClientSources(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		env  map[string]string
	}{
		{"only the id variable", map[string]string{"GOGMAIL_CLIENT_ID": "env-id"}},
		{"only the secret variable", map[string]string{"GOGMAIL_CLIENT_SECRET": "s"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := newCLI(t, gmailtest.New(t))
			c.authorize(t)
			maps.Copy(c.env, tc.env)
			c.deps.openBrowser = func(string) error {
				t.Error("consent started with half a client")
				return nil
			}
			ctx, cancel := context.WithCancel(context.Background())
			cancel()

			code := c.run(ctx, "auth")

			if code != 1 || !strings.Contains(c.stderr.String(), "client ID and client secret are required") {
				t.Fatalf("exit %d: %s", code, c.stderr.String())
			}
		})
	}
}

func TestAuthFailsWhenTheAuthorizationCannotBeSaved(t *testing.T) {
	t.Parallel()
	fake := gmailtest.New(t)
	c := newCLI(t, fake)
	// A file where the directory belongs.
	if err := os.WriteFile(filepath.Join(c.env["HOME"], ".config"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	c.env["GOGMAIL_CLIENT_ID"], c.env["GOGMAIL_CLIENT_SECRET"] = gmailtest.ClientID, gmailtest.ClientSecret
	c.deps.openBrowser = approve(t, fake)

	code := c.run(context.Background(), "auth")

	if code != 1 || strings.Contains(c.stdout.String(), "Authorized") {
		t.Fatalf("exit %d: %s%s", code, c.stdout.String(), c.stderr.String())
	}
}

func TestPollRequiresALabel(t *testing.T) {
	t.Parallel()
	c := newCLI(t, fakeWithMail(t))
	c.authorize(t)

	code := c.run(context.Background(), "poll", "--out", t.TempDir(), "--once")

	if code != 2 || !strings.Contains(c.stderr.String(), "--label is required\n") {
		t.Fatalf("exit %d: %s", code, c.stderr.String())
	}
}

func TestAuthShowsTheURLAndHowLongItWaitsWithoutABrowser(t *testing.T) {
	t.Parallel()
	fake := gmailtest.New(t)
	c := newCLI(t, fake)
	c.authorize(t)
	ctx, cancel := context.WithCancel(context.Background())
	c.deps.openBrowser = func(string) error {
		cancel()
		return errors.New("no display")
	}

	code := c.run(ctx, "auth")

	out := c.stdout.String()
	for _, want := range []string{"https://accounts.google.com/", "Waiting up to 5 minutes", "this machine", "could not open a browser: no display"} {
		if !strings.Contains(out, want) {
			t.Errorf("stdout lacks %q: %s", want, out)
		}
	}
	if strings.Contains(out, gmailtest.ClientSecret) {
		t.Errorf("stdout leaks the client secret: %s", out)
	}
	if code != 1 || !strings.Contains(c.stderr.String(), "Next: ") || !strings.Contains(c.stderr.String(), "gogmail auth") {
		t.Fatalf("exit %d: %s", code, c.stderr.String())
	}
}

func TestOpenBrowserReportsAMissingOpener(t *testing.T) {
	t.Parallel()
	// hermetic leaves nothing on PATH.
	if err := openBrowser("http://127.0.0.1/"); err == nil {
		t.Fatal("want an error")
	}
}

func TestPollNamesTheNextStep(t *testing.T) {
	t.Parallel()
	const firstAuth = "Next: run gogmail auth --client-secret-file FILE"
	tests := []struct {
		name, token, want string
		authorized        bool
	}{
		{"never authorized", "", firstAuth, false},
		{"revoked", "invalid_grant", "Next: run gogmail auth\n", true},
		{"client rejected", "invalid_client", "newly downloaded", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fake := fakeWithMail(t)
			if tc.token != "" {
				fake.Respond(gmailtest.Token, gmailtest.Response{Status: 400, Body: `{"error":"` + tc.token + `"}`})
			}
			c := newCLI(t, fake)
			if tc.authorized {
				c.authorize(t)
			}

			code := c.run(context.Background(), "poll", "--label", "Bills", "--out", t.TempDir(), "--once")

			got := c.stderr.String()
			if code != 1 || !strings.Contains(got, tc.want) || strings.Count(got, "Next: ") != 1 {
				t.Fatalf("exit %d: %s", code, got)
			}
		})
	}
}

func TestAuthRefusesSecretsOnTheCommandLine(t *testing.T) {
	t.Parallel()
	c := newCLI(t, gmailtest.New(t))

	if code := c.run(context.Background(), "auth", "--client-secret", "s"); code != 2 {
		t.Fatalf("exit %d: %s", code, c.stderr.String())
	}
}

func TestPollAnnouncesEvenWhenTheFirstDownloadFails(t *testing.T) {
	t.Parallel()
	fake := fakeWithMail(t)
	fake.Add(gmailtest.Message{ID: "a2", LabelIDs: []string{"Label_1"}, Raw: []byte("x")})
	fake.Respond(gmailtest.GetMessage("a1"), gmailtest.Response{Status: 500})
	c := newCLI(t, fake)
	c.authorize(t)

	c.run(context.Background(), "poll", "--label", "Bills", "--out", t.TempDir(), "--once")

	if got := c.stdout.String(); !strings.HasPrefix(got, "downloading 2 new message(s)\nwrote ") {
		t.Errorf("stdout = %q", got)
	}
}

func TestPollAnnouncesHowLongALargeDownloadTakes(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fake := fakeWithMail(t)
		for i := range 999 {
			fake.Add(gmailtest.Message{ID: fmt.Sprintf("b%d", i), LabelIDs: []string{"Label_1"}, Raw: []byte("x")})
		}
		c := newCLI(t, fake)
		c.authorize(t)

		// The first message needs no pacing, so the announcement precedes the stop.
		c.start(t, "poll", "--label", "Bills", "--out", t.TempDir())()

		want := "downloading 1000 new message(s), about 12m at Gmail's rate limit\n"
		if got := c.stdout.String(); !strings.Contains(got, "\n"+want) {
			t.Errorf("stdout = %.200q", got)
		}
	})
}

func TestDownloadEstimate(t *testing.T) {
	t.Parallel()
	for messages, want := range map[int]time.Duration{0: 0, 16: 0, 100: time.Minute, 1000: 708 * time.Second} {
		if got := downloadEstimate(messages); got != want {
			t.Errorf("downloadEstimate(%d) = %v, want %v", messages, got, want)
		}
	}
}

func TestPollNamesOnlyTheWrongFlags(t *testing.T) {
	t.Parallel()
	tests := []struct {
		args []string
		want string
	}{
		{[]string{"--out", "y"}, "--label is required\n"},
		{[]string{"--label", "x"}, "--out is required\n"},
		{nil, "--label and --out are required\n"},
		{[]string{"--label", "x", "--out", "y", "--interval", "-1s"}, "--interval must be positive\n"},
	}
	for _, tc := range tests {
		t.Run(tc.want, func(t *testing.T) {
			t.Parallel()
			c := newCLI(t, gmailtest.New(t))

			code := c.run(context.Background(), append([]string{"poll"}, tc.args...)...)

			if got := c.stderr.String(); code != 2 || !strings.HasPrefix(got, tc.want) {
				t.Fatalf("exit %d: %s", code, got)
			}
		})
	}
}

// Waiting cannot repair a broken disk or directory.
func TestPollExitsWhenItCannotKeepWhatItFetches(t *testing.T) {
	t.Parallel()
	file := func(t *testing.T) string {
		path := filepath.Join(t.TempDir(), "file")
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	readOnly := func(t *testing.T) string {
		dir := t.TempDir()
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	tests := []struct {
		name, want string
		out        func(*testing.T) string
		record     string                  // of the last rate limit
		state      func(*testing.T) string // XDG_STATE_HOME, "" for the default
	}{
		{"out below a file", "--out", func(t *testing.T) string { return filepath.Join(file(t), "out") }, "", nil},
		{"out is read-only", "--out", readOnly, "", nil},
		{"damaged rate limit record", "damaged", (*testing.T).TempDir, "{", nil},
		{"state below a file", "not a directory", (*testing.T).TempDir, "", file},
		{"state is read-only", "permission denied", (*testing.T).TempDir, "", func(t *testing.T) string {
			home := t.TempDir()
			dir := filepath.Join(home, "gogmail")
			if err := os.Mkdir(dir, 0o500); err != nil {
				t.Fatal(err)
			}
			return home
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				c := newCLI(t, fakeWithMail(t))
				c.authorize(t)
				if tc.state != nil {
					c.env["XDG_STATE_HOME"] = tc.state(t)
				}
				if tc.record != "" {
					state := filepath.Join(c.env["HOME"], ".local", "state", "gogmail")
					if err := os.MkdirAll(state, 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(state, "ratelimit.json"), []byte(tc.record), 0o600); err != nil {
						t.Fatal(err)
					}
				}

				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()

				// Waiting would end in exit code 0 with the context.
				code := c.run(ctx, "poll", "--label", "Bills", "--out", tc.out(t))

				if code != 1 || !strings.Contains(c.stderr.String(), tc.want) {
					t.Fatalf("exit %d: %s", code, c.stderr.String())
				}
			})
		})
	}
}

// interrupting cancels the run while a message is downloading, like Ctrl-C.
type interrupting struct {
	next   http.RoundTripper
	cancel context.CancelFunc
}

func (i interrupting) RoundTrip(req *http.Request) (*http.Response, error) {
	if strings.HasSuffix(req.URL.Path, "/messages/a1") {
		i.cancel()
		return nil, context.Canceled
	}
	return i.next.RoundTrip(req)
}

func TestPollStopsQuietlyOnCtrlCDuringADownload(t *testing.T) {
	t.Parallel()
	c := newCLI(t, fakeWithMail(t))
	c.authorize(t)
	ctx, cancel := context.WithCancel(context.Background())
	c.deps.transport = interrupting{next: c.deps.transport, cancel: cancel}
	out := t.TempDir()

	code := c.run(ctx, "poll", "--label", "Bills", "--out", out)

	if entries, err := os.ReadDir(out); code != 0 || c.stderr.Len() != 0 || err != nil || len(entries) != 0 {
		t.Fatalf("exit %d, files %v: %s", code, entries, c.stderr.String())
	}
}

func TestHelpExplainsTheFirstRun(t *testing.T) {
	t.Parallel()
	c := newCLI(t, gmailtest.New(t))

	code := c.run(context.Background(), "help")

	for _, want := range []string{"read-only", "Desktop app", "gogmail version", "GOGMAIL_CLIENT_ID", "XDG_STATE_HOME", "Exit codes"} {
		if !strings.Contains(c.stdout.String(), want) {
			t.Errorf("exit %d, help lacks %q", code, want)
		}
	}
}

func TestVersionCommand(t *testing.T) {
	t.Parallel()
	c := newCLI(t, gmailtest.New(t))

	code := c.run(context.Background(), "version")

	if code != 0 || !strings.HasPrefix(c.stdout.String(), "gogmail ") {
		t.Fatalf("exit %d: %s%s", code, c.stdout.String(), c.stderr.String())
	}
}

func TestVersionLine(t *testing.T) {
	t.Parallel()
	built := &debug.BuildInfo{GoVersion: "go1.27.5", Main: debug.Module{Version: "v0.1.0"}}
	tests := []struct {
		info *debug.BuildInfo
		ok   bool
		want string
	}{
		{built, true, "gogmail v0.1.0 (go1.27.5)"},
		{&debug.BuildInfo{GoVersion: "go1.27.5"}, true, "gogmail (devel) (go1.27.5)"},
		{nil, false, "gogmail (version unknown)"},
	}
	for _, tc := range tests {
		if got := versionLine(tc.info, tc.ok); got != tc.want {
			t.Errorf("versionLine = %q, want %q", got, tc.want)
		}
	}
}

func TestPollDownloadsNoMoreOnceItCannotWrite(t *testing.T) {
	t.Parallel()
	fake := fakeWithMail(t)
	fake.Add(gmailtest.Message{ID: "a2", LabelIDs: []string{"Label_1"}, Raw: []byte("x")})
	c := newCLI(t, fake)
	c.authorize(t)
	out := t.TempDir()
	if err := os.Chmod(out, 0o500); err != nil {
		t.Fatal(err)
	}

	code := c.run(context.Background(), "poll", "--label", "Bills", "--out", out, "--once")

	want := []gmailtest.Request{gmailtest.Token, gmailtest.ListLabels, gmailtest.ListMessages, gmailtest.GetMessage("a1")}
	if code != 1 || !slices.Equal(fake.Requests(), want) || !strings.Contains(c.stdout.String(), "1 failed") {
		t.Fatalf("exit %d after %v: %s%s", code, fake.Requests(), c.stdout.String(), c.stderr.String())
	}
	if got := c.stderr.String(); strings.Contains(got, "context canceled") {
		t.Errorf("stderr reports the command's own cancel: %s", got)
	}
}

// A full disk or quota fails every message, a single blocked file only one.
func TestWhichWriteErrorsEndTheRun(t *testing.T) {
	t.Parallel()
	for cause, want := range map[error]bool{
		syscall.ENOSPC: true, syscall.EDQUOT: true, syscall.EROFS: true, syscall.EACCES: true,
		syscall.EISDIR: false, syscall.ENAMETOOLONG: false,
	} {
		err := outputError(&fs.PathError{Op: "open", Path: "out", Err: cause})
		if got := failsEveryWrite(err); got != want {
			t.Errorf("failsEveryWrite(%v) = %v, want %v", cause, got, want)
		}
	}
}

func TestWhichFetchErrorsWaitingCannotFix(t *testing.T) {
	t.Parallel()
	state := func(err error) error { return fmt.Errorf("%w: write journal: %w", gmail.ErrState, err) }
	refused := &net.OpError{Op: "dial", Err: &os.SyscallError{Syscall: "connect", Err: syscall.EPERM}}
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"blocked by the administrator", gmail.ErrBlockedByAdmin, true},
		{"state not ours", state(syscall.EACCES), true},
		{"read-only state", state(syscall.EROFS), true},
		{"damaged state", state(errors.New("damaged")), true},
		{"full disk", state(&fs.PathError{Op: "write", Path: "x.ids", Err: syscall.ENOSPC}), false},
		{"quota used up", state(syscall.EDQUOT), false},
		// A firewall may lift again, unlike the permissions of a file.
		{"connection forbidden", &url.Error{Op: "Get", URL: "u", Err: refused}, false},
	}
	for _, tc := range tests {
		if got := permanent(tc.err); got != tc.want {
			t.Errorf("%s: permanent = %v, want %v", tc.name, got, tc.want)
		}
	}
}
