package gmail

import (
	"errors"
	"fmt"

	"golang.org/x/oauth2"
)

const (
	scopeReadonly   = "https://www.googleapis.com/auth/gmail.readonly"
	defaultAuthURL  = "https://accounts.google.com/o/oauth2/v2/auth"
	defaultTokenURL = "https://oauth2.googleapis.com/token" //nolint:gosec // G101: public endpoint, not a credential.
)

// ErrReauthorize means the saved authorization no longer works: call
// [Authorize] again.
var ErrReauthorize = errors.New("gmail authorization is missing, expired or revoked: authorize again " +
	"(Google apps in \"Testing\" status expire refresh tokens after 7 days)")

// ErrClientRejected means Google no longer accepts the OAuth client, so
// authorizing again needs a newly downloaded client secret. Errors that match
// it match [ErrReauthorize] too.
var ErrClientRejected = errors.New("google rejected the OAuth client (deleted, or its secret changed)")

// ErrBlockedByAdmin means the administrator of the account's Google Workspace
// does not let this application read Gmail. Authorizing again does not help.
var ErrBlockedByAdmin = errors.New("the Google Workspace administrator of this account blocks the app: " +
	"ask them to allow Gmail access for your OAuth client")

// adminPolicyEnforced is the OAuth error code for ErrBlockedByAdmin.
// https://developers.google.com/identity/protocols/oauth2/native-app#authorization-errors-admin-policy-enforced
const adminPolicyEnforced = "admin_policy_enforced"

func oauthConfig(clientID, clientSecret string) *oauth2.Config {
	return &oauth2.Config{
		ClientID:     clientID,
		ClientSecret: clientSecret,
		// Google takes the credentials in the form; guessing costs a second request.
		Endpoint: oauth2.Endpoint{AuthURL: defaultAuthURL, TokenURL: defaultTokenURL, AuthStyle: oauth2.AuthStyleInParams},
		Scopes:   []string{scopeReadonly},
	}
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
	case "invalid_grant":
		return fmt.Errorf("%w [%s]", ErrReauthorize, err.ErrorCode)
	case "invalid_client", "unauthorized_client":
		return fmt.Errorf("%w [%s]: %w", ErrClientRejected, err.ErrorCode, ErrReauthorize)
	case adminPolicyEnforced:
		return fmt.Errorf("%w [%s]", ErrBlockedByAdmin, err.ErrorCode)
	default:
		return fmt.Errorf("token endpoint answered %q", err.ErrorCode)
	}
}
