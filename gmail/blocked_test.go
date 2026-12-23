package gmail_test

import (
	"errors"
	"net/url"
	"testing"

	"github.com/burka/gogmail/gmail"
	"github.com/burka/gogmail/gmail/gmailtest"
)

func TestABlockByTheAdministratorEndsTheFetch(t *testing.T) {
	t.Parallel()
	apiBlock := gmailtest.Response{Status: 403,
		Body: errorBody(403, "domainPolicy", "The domain administrators have disabled Gmail apps.")}
	tests := []struct {
		name    string
		request gmailtest.Request
		answer  gmailtest.Response
	}{
		{"token", gmailtest.Token, gmailtest.Response{Status: 400, Body: `{"error":"admin_policy_enforced"}`}},
		{"labels", gmailtest.ListLabels, apiBlock},
		{"download", gmailtest.GetMessage("a"), apiBlock},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fake := mailFake(t, "a", "b")
			fake.Respond(tc.request, tc.answer)

			got, err := fetch(config(t, fake), &handler{})

			if !errors.Is(err, gmail.ErrBlockedByAdmin) || errors.Is(err, gmail.ErrReauthorize) {
				t.Fatalf("error = %v, want only ErrBlockedByAdmin", err)
			}
			if got != (gmail.Result{}) {
				t.Fatalf("result = %+v, want the Fetch to stop", got)
			}
		})
	}
}

func TestAuthorizeSaysWhenTheAdministratorBlocksTheApp(t *testing.T) {
	t.Parallel()
	consent, done := startAuth(t.Context(), t, authOptions(gmailtest.New(t)))

	callback(t, consent, url.Values{"error": {"admin_policy_enforced"}, "state": {consent.Query().Get("state")}})

	if err := (<-done).err; !errors.Is(err, gmail.ErrBlockedByAdmin) {
		t.Fatalf("error = %v, want ErrBlockedByAdmin", err)
	}
}
