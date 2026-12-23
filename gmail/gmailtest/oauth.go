package gmailtest

import (
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/url"
)

const authCode = "test-auth-code"

// consent is what the token endpoint has to remember of an approval.
type consent struct{ challenge, redirectURI string }

// Approve plays the user who grants access at consentURL, the address that an
// authorization shows. It returns the address Google then sends the browser to;
// a GET request to it, over the real loopback network, completes the
// authorization.
func (s *Server) Approve(consentURL string) (redirectURL string) {
	s.t.Helper()
	address, err := url.Parse(consentURL)
	if err != nil {
		s.t.Errorf("gmailtest: consent URL: %v", err)
		return ""
	}
	query := address.Query()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.consent = consent{challenge: query.Get("code_challenge"), redirectURI: query.Get("redirect_uri")}
	return s.consent.redirectURI + "?" + url.Values{"code": {authCode}, "state": {query.Get("state")}}.Encode()
}

func (s *Server) token(req *http.Request) Response {
	if code := s.refusal(req); code != "" {
		return Response{Status: http.StatusBadRequest, Body: encode(map[string]string{"error": code})}
	}
	return success(map[string]any{
		"access_token":  accessToken,
		"refresh_token": RefreshToken,
		"token_type":    "Bearer",
		"expires_in":    3600,
	})
}

// refusal is the RFC 6749 error code for a token request, empty if it is good.
func (s *Server) refusal(req *http.Request) string {
	form := req.Clone(req.Context()) // parsing changes the request, which is the caller's
	// Google takes the client credentials from the form.
	if form.PostFormValue("client_id") != ClientID || form.PostFormValue("client_secret") != ClientSecret {
		return "invalid_client"
	}
	switch form.PostFormValue("grant_type") {
	case "refresh_token":
		if form.PostFormValue("refresh_token") != RefreshToken {
			return "invalid_grant"
		}
	case "authorization_code":
		hash := sha256.Sum256([]byte(form.PostFormValue("code_verifier")))
		approved := consent{
			challenge:   base64.RawURLEncoding.EncodeToString(hash[:]),
			redirectURI: form.PostFormValue("redirect_uri"),
		}
		if form.PostFormValue("code") != authCode || approved != s.consent {
			return "invalid_grant"
		}
	default:
		return "unsupported_grant_type"
	}
	return ""
}
