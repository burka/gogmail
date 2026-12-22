package gmail_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/burka/gogmail/gmail"
)

// redirecting sends the requests for path elsewhere and records who was asked
// there.
type redirecting struct {
	next  http.RoundTripper
	path  string
	asked *[]string
}

func (r redirecting) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host == "elsewhere.example" {
		*r.asked = append(*r.asked, req.URL.String())
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	}
	if req.URL.Path != r.path {
		return r.next.RoundTrip(req)
	}
	return &http.Response{StatusCode: http.StatusTemporaryRedirect, Body: http.NoBody,
		Header: http.Header{"Location": {"https://elsewhere.example" + req.URL.Path}}}, nil
}

// A followed redirect would take the access token, or with the token request
// the client secret and refresh token, to whoever it names.
func TestRedirectsAreNotFollowed(t *testing.T) {
	t.Parallel()
	for name, path := range map[string]string{"API request": "/gmail/v1/users/me/labels", "token refresh": "/token"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg := config(t, mailFake(t))
			var asked []string
			cfg.Transport = redirecting{next: cfg.Transport, path: path, asked: &asked}

			_, err := gmail.NewReader(context.Background(), cfg, "Bills")

			if err == nil || len(asked) != 0 {
				t.Fatalf("error = %v, asked elsewhere: %v", err, asked)
			}
		})
	}
}

func TestTheCodeExchangeDoesNotFollowRedirects(t *testing.T) {
	t.Parallel()
	fake := mailFake(t)
	opts := authOptions(fake)
	var asked []string
	opts.Transport = redirecting{next: opts.Transport, path: "/token", asked: &asked}
	consent, done := startAuth(context.Background(), t, opts)

	callback(t, consent, fake.Consent(consent))

	if err := (<-done).err; err == nil || len(asked) != 0 {
		t.Fatalf("error = %v, asked elsewhere: %v", err, asked)
	}
}
