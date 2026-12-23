package gmail_test

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/burka/gogmail/gmail"
	"github.com/burka/gogmail/gmail/gmailtest"
)

type authResult struct {
	cfg gmail.Config
	err error
}

// startAuth runs the flow and returns the consent URL handed to ShowURL.
func startAuth(ctx context.Context, t *testing.T, opts gmail.AuthOptions) (*url.URL, <-chan authResult) {
	t.Helper()
	shown := make(chan string, 1)
	opts.ShowURL = func(u string) error {
		shown <- u
		return nil
	}
	done := make(chan authResult, 1)
	go func() {
		cfg, err := gmail.Authorize(ctx, opts)
		done <- authResult{cfg, err}
	}()
	address := awaitURL(t, shown, done)
	consent, err := url.Parse(address)
	if err != nil {
		t.Fatalf("parse consent URL: %v", err)
	}
	return consent, done
}

// awaitURL returns the URL from shown, unless the flow ended without one.
func awaitURL(t *testing.T, shown <-chan string, done chan authResult) string {
	t.Helper()
	select {
	case address := <-shown:
		return address
	case result := <-done:
		// ShowURL runs before the flow ends, so a URL is there if it ran.
		select {
		case address := <-shown:
			done <- result
			return address
		default:
			t.Fatalf("flow ended before showing the URL: %v", result.err)
			return ""
		}
	}
}

// With an expired context the flow can be over before the test looks: both
// channels are then ready, and select picks one at random.
func TestAwaitURLPrefersTheURLOfAFinishedFlow(t *testing.T) {
	t.Parallel()
	for range 100 {
		shown, done := make(chan string, 1), make(chan authResult, 1)
		shown <- "u"
		done <- authResult{err: context.DeadlineExceeded}

		if got := awaitURL(t, shown, done); got != "u" || len(done) != 1 {
			t.Fatalf("url = %q, %d results left", got, len(done))
		}
	}
}

// callback plays the redirect and returns the status and page the browser gets.
func callback(t *testing.T, consent *url.URL, query url.Values) (int, string) {
	t.Helper()
	return visit(t, consent.Query().Get("redirect_uri")+"?"+query.Encode())
}

// visit opens a page of the callback server as the browser would.
func visit(t *testing.T, address string) (int, string) {
	t.Helper()
	resp, err := http.Get(address)
	if err != nil {
		t.Fatalf("callback: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	page, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("callback body: %v", err)
	}
	return resp.StatusCode, string(page)
}

func authOptions(fake *gmailtest.Server) gmail.AuthOptions {
	return gmail.AuthOptions{ClientID: gmailtest.ClientID, ClientSecret: gmailtest.ClientSecret, Transport: fake}
}

func TestAuthorizeReturnsRefreshToken(t *testing.T) {
	t.Parallel()
	fake := gmailtest.New(t)
	consent, done := startAuth(context.Background(), t, authOptions(fake))
	query := consent.Query()
	status, page := visit(t, fake.Approve(consent.String()))
	result := <-done

	if status != http.StatusOK || !strings.Contains(page, "Authorization received") {
		t.Errorf("status = %d, page = %q", status, page)
	}

	if result.err != nil || result.cfg.RefreshToken != gmailtest.RefreshToken || result.cfg.ClientID != "test-client-id" {
		t.Fatalf("result = %+v, %v", result.cfg, result.err)
	}
	for key, want := range map[string]string{
		"access_type": "offline", "prompt": "consent", "code_challenge_method": "S256",
		"scope": "https://www.googleapis.com/auth/gmail.readonly",
	} {
		if got := query.Get(key); got != want {
			t.Errorf("consent %s = %q, want %q", key, got, want)
		}
	}
	if !strings.HasPrefix(query.Get("redirect_uri"), "http://127.0.0.1:") {
		t.Errorf("redirect_uri = %q, want loopback", query.Get("redirect_uri"))
	}
	if raw, err := base64.RawURLEncoding.DecodeString(query.Get("state")); err != nil || len(raw) != 32 {
		t.Errorf("state = %q, want 256 bits", query.Get("state"))
	}
	for _, secret := range []string{gmailtest.RefreshToken, gmailtest.ClientSecret} {
		if strings.Contains(consent.String(), secret) {
			t.Errorf("consent URL leaks %q", secret)
		}
	}
}

func TestAuthorizeReportsWhyConsentFailed(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		query url.Values
		want  []string
	}{
		{"denied", url.Values{"error": {"access_denied"}}, []string{"access_denied", "declined", "test user"}},
		{"other error", url.Values{"error": {"server_error"}}, []string{"server_error"}},
		{"no code", url.Values{}, []string{"missing authorization code"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fake := gmailtest.New(t)
			consent, done := startAuth(context.Background(), t, authOptions(fake))
			tc.query.Set("state", consent.Query().Get("state"))

			_, page := callback(t, consent, tc.query)

			if !strings.Contains(page, "failed") {
				t.Errorf("page = %q, want the failure", page)
			}
			err := (<-done).err
			for _, want := range tc.want {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Fatalf("error = %v, want %q", err, want)
				}
			}
			if tokenCalls(fake) != 0 {
				t.Fatalf("token calls = %d, want none", tokenCalls(fake))
			}
		})
	}
}

// Anyone on this machine can reach the callback: without the state a request
// must neither complete nor abort the flow.
func TestAuthorizeKeepsWaitingAfterAForeignCallback(t *testing.T) {
	t.Parallel()
	fake := gmailtest.New(t)
	consent, done := startAuth(context.Background(), t, authOptions(fake))

	for _, query := range []url.Values{
		{"code": {"c"}, "state": {"evil"}},
		{"error": {"access_denied"}},
	} {
		if status, _ := callback(t, consent, query); status != http.StatusBadRequest {
			t.Errorf("status for %v = %d, want 400", query, status)
		}
	}
	visit(t, fake.Approve(consent.String()))

	if err := (<-done).err; err != nil {
		t.Fatalf("Authorize: %v", err)
	}
}

func TestAuthorizeIgnoresUnrelatedRequests(t *testing.T) {
	t.Parallel()
	fake := gmailtest.New(t)
	consent, done := startAuth(context.Background(), t, authOptions(fake))
	favicon := strings.Replace(consent.Query().Get("redirect_uri"), "/callback", "/favicon.ico", 1)
	resp, err := http.Get(favicon)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()

	visit(t, fake.Approve(consent.String()))

	if err := (<-done).err; err != nil {
		t.Fatalf("Authorize: %v", err)
	}
}

func TestAuthorizeSanitizesTokenError(t *testing.T) {
	t.Parallel()
	fake := gmailtest.New(t)
	fake.Respond(gmailtest.Token, gmailtest.Response{Status: 400, Body: `{"error":"invalid_grant","error_description":"test-client-secret"}`})
	consent, done := startAuth(context.Background(), t, authOptions(fake))

	visit(t, fake.Approve(consent.String()))

	err := (<-done).err
	if err == nil || !strings.Contains(err.Error(), "invalid_grant") || strings.Contains(err.Error(), "test-client-secret") {
		t.Fatalf("error = %v, want only the error code", err)
	}
}

func TestAuthorizeStopsWhenCancelled(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	_, done := startAuth(ctx, t, authOptions(gmailtest.New(t)))

	cancel()

	if err := (<-done).err; !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
}

func TestAuthorizeRequiresItsOptions(t *testing.T) {
	t.Parallel()
	show := func(string) error { return nil }
	tests := []struct {
		name, want string
		opts       gmail.AuthOptions
	}{
		{"no secret", "client secret", gmail.AuthOptions{ClientID: "id", ShowURL: show}},
		{"no id", "client ID", gmail.AuthOptions{ClientSecret: "s", ShowURL: show}},
		{"no ShowURL", "ShowURL", gmail.AuthOptions{ClientID: "id", ClientSecret: "s"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := gmail.Authorize(context.Background(), tc.opts)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestAuthorizeStopsWhenTheURLCannotBeShown(t *testing.T) {
	t.Parallel()
	opts := authOptions(gmailtest.New(t))
	broken := errors.New("no terminal")
	opts.ShowURL = func(string) error { return broken }

	if _, err := gmail.Authorize(context.Background(), opts); !errors.Is(err, broken) {
		t.Fatalf("error = %v, want %v", err, broken)
	}
}

func TestAuthorizeNamesTheLikelyCauseOfATimeout(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithDeadline(context.Background(), time.Unix(0, 0))
	defer cancel()
	_, done := startAuth(ctx, t, authOptions(gmailtest.New(t)))

	err := (<-done).err

	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "this machine") {
		t.Fatalf("error = %v", err)
	}
}

func TestAuthorizeKeepsTheCauseOfATokenFailure(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	opts := authOptions(gmailtest.New(t))
	opts.Transport = offline{}
	consent, done := startAuth(ctx, t, opts)

	callback(t, consent, url.Values{"code": {"c"}, "state": {consent.Query().Get("state")}})

	if err := (<-done).err; !errors.Is(err, errOffline) {
		t.Fatalf("error = %v, want it to wrap %v", err, errOffline)
	}
}

func TestAuthorizeSaysWhenGoogleRejectsTheClient(t *testing.T) {
	t.Parallel()
	for code, wantClient := range map[string]bool{"invalid_client": true, "unauthorized_client": true, "invalid_grant": false} {
		t.Run(code, func(t *testing.T) {
			t.Parallel()
			fake := gmailtest.New(t)
			fake.Respond(gmailtest.Token, gmailtest.Response{Status: 400, Body: `{"error":"` + code + `"}`})
			consent, done := startAuth(context.Background(), t, authOptions(fake))

			visit(t, fake.Approve(consent.String()))

			err := (<-done).err
			if !errors.Is(err, gmail.ErrReauthorize) || errors.Is(err, gmail.ErrClientRejected) != wantClient {
				t.Fatalf("error = %v, client rejected = %v", err, wantClient)
			}
		})
	}
}

func TestAuthorizeExplainsTokenEndpointFailures(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		status int
		body   string
		down   bool
		want   string
	}{
		{"no error code", 500, "oops", false, "http 500"},
		{"no refresh token", 200, `{"access_token":"a","token_type":"Bearer"}`, false, "no refresh token"},
		{"unreachable", 0, "", true, "check the network"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fake := gmailtest.New(t)
			opts := authOptions(fake)
			if tc.down {
				opts.Transport = offline{}
			} else {
				fake.Respond(gmailtest.Token, gmailtest.Response{Status: tc.status, Body: tc.body})
			}
			consent, done := startAuth(context.Background(), t, opts)

			visit(t, fake.Approve(consent.String()))

			if err := (<-done).err; err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}

// The token request runs under the deadline set when Authorize began, which is
// earlier than any request timeout starting after the URL was shown.
func TestAuthorizeGivesUpAfterAuthorizeTimeout(t *testing.T) {
	t.Parallel()
	fake := gmailtest.New(t)
	opts := authOptions(fake)
	recorded := deadlines{next: opts.Transport, seen: map[string]time.Time{}}
	opts.Transport = recorded
	before := time.Now()
	consent, done := startAuth(context.Background(), t, opts)
	shown := time.Now()

	visit(t, fake.Approve(consent.String()))

	if err := (<-done).err; err != nil {
		t.Fatalf("Authorize: %v", err)
	}
	got := recorded.seen["/token"]
	if got.Before(before.Add(gmail.AuthorizeTimeout)) || got.After(shown.Add(gmail.AuthorizeTimeout)) {
		t.Fatalf("deadline = %v, want %v after the start", got, gmail.AuthorizeTimeout)
	}
}

// offline is a network that is down.
type offline struct{}

var errOffline = errors.New("network is down")

func (offline) RoundTrip(*http.Request) (*http.Response, error) { return nil, errOffline }
