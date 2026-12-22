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

	"github.com/burka/gogmail/gmail"
	"github.com/burka/gogmail/internal/gmailtest"
)

type authResult struct {
	cfg gmail.Config
	err error
}

// startAuth runs the flow and returns the consent URL handed to the browser.
func startAuth(t *testing.T, ctx context.Context, opts gmail.AuthOptions, out io.Writer) (*url.URL, <-chan authResult) {
	t.Helper()
	opened := make(chan string, 1)
	opts.OpenBrowser = func(u string) error {
		opened <- u
		return nil
	}
	done := make(chan authResult, 1)
	go func() {
		cfg, err := gmail.RunAuthFlow(ctx, opts, out)
		done <- authResult{cfg, err}
	}()
	var address string
	select {
	case address = <-opened:
	case result := <-done:
		t.Fatalf("flow ended before opening the browser: %v", result.err)
	}
	consent, err := url.Parse(address)
	if err != nil {
		t.Fatalf("parse consent URL: %v", err)
	}
	return consent, done
}

// callback plays the redirect and returns the page the browser shows.
func callback(t *testing.T, consent *url.URL, query url.Values) string {
	t.Helper()
	resp, err := http.Get(consent.Query().Get("redirect_uri") + "?" + query.Encode())
	if err != nil {
		t.Fatalf("callback: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	page, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("callback body: %v", err)
	}
	return string(page)
}

func authOptions(fake *gmailtest.Server) gmail.AuthOptions {
	return gmail.AuthOptions{ClientID: "test-client-id", ClientSecret: "test-client-secret", Transport: fake.Transport()}
}

func TestRunAuthFlowReturnsRefreshToken(t *testing.T) {
	t.Parallel()
	fake := gmailtest.New(t)
	var out strings.Builder

	consent, done := startAuth(t, context.Background(), authOptions(fake), &out)
	query := consent.Query()
	page := callback(t, consent, url.Values{"code": {"c"}, "state": {query.Get("state")}})
	result := <-done

	if !strings.Contains(page, "Authorization received") || strings.Contains(out.String(), "could not open") {
		t.Errorf("page = %q, output = %q", page, out.String())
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
	for _, secret := range []string{gmailtest.RefreshToken, "test-client-secret"} {
		if strings.Contains(out.String(), secret) {
			t.Errorf("output leaks %q", secret)
		}
	}
}

func TestRunAuthFlowRejectsBadCallbacks(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		query func(state string) url.Values
		want  string
	}{
		{"state mismatch", func(string) url.Values { return url.Values{"code": {"c"}, "state": {"evil"}} }, "state mismatch"},
		{"denied", func(s string) url.Values { return url.Values{"error": {"access_denied"}, "state": {s}} }, "access_denied"},
		{"no code", func(s string) url.Values { return url.Values{"state": {s}} }, "missing authorization code"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fake := gmailtest.New(t)
			consent, done := startAuth(t, context.Background(), authOptions(fake), io.Discard)

			page := callback(t, consent, tc.query(consent.Query().Get("state")))

			if !strings.Contains(page, "failed") {
				t.Errorf("page = %q, want the failure", page)
			}

			if err := (<-done).err; err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
			if fake.TokenCalls() != 0 {
				t.Fatalf("token calls = %d, want none", fake.TokenCalls())
			}
		})
	}
}

func TestRunAuthFlowIgnoresUnrelatedRequests(t *testing.T) {
	t.Parallel()
	fake := gmailtest.New(t)
	consent, done := startAuth(t, context.Background(), authOptions(fake), io.Discard)
	favicon := strings.Replace(consent.Query().Get("redirect_uri"), "/callback", "/favicon.ico", 1)
	resp, err := http.Get(favicon)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()

	callback(t, consent, url.Values{"code": {"c"}, "state": {consent.Query().Get("state")}})

	if err := (<-done).err; err != nil {
		t.Fatalf("RunAuthFlow: %v", err)
	}
}

func TestRunAuthFlowSanitizesTokenError(t *testing.T) {
	t.Parallel()
	fake := gmailtest.New(t)
	fake.RejectToken(400, `{"error":"invalid_grant","error_description":"test-client-secret"}`)
	consent, done := startAuth(t, context.Background(), authOptions(fake), io.Discard)

	callback(t, consent, url.Values{"code": {"c"}, "state": {consent.Query().Get("state")}})

	err := (<-done).err
	if err == nil || !strings.Contains(err.Error(), "invalid_grant") || strings.Contains(err.Error(), "test-client-secret") {
		t.Fatalf("error = %v, want only the error code", err)
	}
}

func TestRunAuthFlowStopsWhenCancelled(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	_, done := startAuth(t, ctx, authOptions(gmailtest.New(t)), io.Discard)

	cancel()

	if err := (<-done).err; !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
}

func TestRunAuthFlowRequiresClientCredentials(t *testing.T) {
	t.Parallel()
	_, err := gmail.RunAuthFlow(context.Background(), gmail.AuthOptions{ClientID: "id"}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "client secret") {
		t.Fatalf("error = %v", err)
	}
}

func TestRunAuthFlowExplainsTokenEndpointFailures(t *testing.T) {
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
		{"unreachable", 0, "", true, "unreachable"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fake := gmailtest.New(t)
			opts := authOptions(fake)
			if tc.down {
				opts.Transport = offline{}
			} else {
				fake.RejectToken(tc.status, tc.body)
			}
			consent, done := startAuth(t, context.Background(), opts, io.Discard)

			callback(t, consent, url.Values{"code": {"c"}, "state": {consent.Query().Get("state")}})

			if err := (<-done).err; err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestRunAuthFlowGoesOnWithoutABrowser(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	opts := authOptions(gmailtest.New(t))
	opts.OpenBrowser = func(string) error {
		cancel()
		return errors.New("no display")
	}
	var out strings.Builder

	_, err := gmail.RunAuthFlow(ctx, opts, &out)

	// It waited for the consent until the context ended.
	if !errors.Is(err, context.Canceled) || !strings.Contains(out.String(), "could not open a browser: no display") {
		t.Fatalf("error = %v, output = %q", err, out.String())
	}
}

// offline is a network that is down.
type offline struct{}

var errOffline = errors.New("network is down")

func (offline) RoundTrip(*http.Request) (*http.Response, error) { return nil, errOffline }
