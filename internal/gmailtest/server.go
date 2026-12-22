// Package gmailtest is an offline stand-in for the Gmail API and Google's
// OAuth2 token endpoint.
package gmailtest

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// The credentials of the fake: the client it knows (see ExpectClient) and what
// its token endpoint hands out.
const (
	ClientID     = "test-client-id"
	ClientSecret = "test-client-secret"
	RefreshToken = "test-refresh-token"
	AuthCode     = "test-auth-code"
	accessToken  = "test-access-token"
)

const userPath = "/gmail/v1/users/me/"

// Label is a mailbox label.
type Label struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Type string `json:"type"`
}

type message struct {
	id     string
	labels []string
	raw    []byte
	at     time.Time
}

type failure struct {
	status     int
	body       string
	retryAfter string
}

// Server fakes both endpoints. Messages are listed newest first, like Gmail.
type Server struct {
	URL string

	mu         sync.Mutex
	labels     []Label
	messages   []message
	tokenError *failure
	failures   map[string]failure
	tokenCalls int
	apiCalls   int

	padded bool // whether raw bodies carry base64 padding

	clientID, clientSecret string
	challenge, redirectURI string // of the last Consent
}

// New starts a fake that is shut down when the test ends.
func New(t testing.TB, labels ...Label) *Server {
	t.Helper()
	s := &Server{labels: labels, failures: map[string]failure{}, clientID: ClientID, clientSecret: ClientSecret}
	server := httptest.NewServer(http.HandlerFunc(s.handle))
	t.Cleanup(server.Close)
	s.URL = server.URL
	return s
}

// Transport sends requests for Google's hosts to the fake and refuses all
// others.
func (s *Server) Transport() http.RoundTripper { return redirect{s.URL} }

type redirect struct{ target string }

func (r redirect) RoundTrip(req *http.Request) (*http.Response, error) {
	if host := req.URL.Host; host != "gmail.googleapis.com" && host != "oauth2.googleapis.com" {
		return nil, fmt.Errorf("fake: unexpected host %q", host)
	}
	target, err := url.Parse(r.target)
	if err != nil {
		return nil, err
	}
	req = req.Clone(req.Context())
	req.URL.Scheme, req.URL.Host, req.Host = target.Scheme, target.Host, target.Host
	return http.DefaultTransport.RoundTrip(req)
}

// ExpectClient sets the only client the token endpoint accepts.
func (s *Server) ExpectClient(id, secret string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clientID, s.clientSecret = id, secret
}

// Consent plays the user approving at consentURL: it returns what Google would
// send to the redirect URI, and remembers the PKCE challenge for the exchange.
func (s *Server) Consent(consent *url.URL) url.Values {
	s.mu.Lock()
	defer s.mu.Unlock()
	query := consent.Query()
	s.challenge, s.redirectURI = query.Get("code_challenge"), query.Get("redirect_uri")
	return url.Values{"code": {AuthCode}, "state": {query.Get("state")}}
}

// ErrorBody is an error answer in the shape of the Gmail API.
func ErrorBody(status int, reason, message string) string {
	body, err := json.Marshal(map[string]any{"error": map[string]any{
		"code":    status,
		"message": message,
		"errors":  []map[string]string{{"domain": "global", "reason": reason, "message": message}},
	}})
	if err != nil {
		panic(err) // strings and ints always marshal
	}
	return string(body)
}

// PadRaw makes message bodies carry base64 padding; Gmail documents base64url,
// which allows both.
func (s *Server) PadRaw() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.padded = true
}

// Add stores a message as the newest one, received at no particular time.
func (s *Server) Add(id string, raw []byte, labelIDs ...string) {
	s.AddAt(id, time.Time{}, raw, labelIDs...)
}

// AddAt is Add for a message received at the given time.
func (s *Server) AddAt(id string, at time.Time, raw []byte, labelIDs ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.messages = append(s.messages, message{id: id, at: at, raw: raw, labels: labelIDs})
}

// RejectToken makes every token request fail.
func (s *Server) RejectToken(status int, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tokenError = &failure{status: status, body: body}
}

// Fail makes requests to the API path suffix (e.g. "messages/a") fail.
func (s *Server) Fail(suffix string, status int, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failures[suffix] = failure{status: status, body: body}
}

// Limit is Fail with a Retry-After header.
func (s *Server) Limit(suffix string, status int, body, retryAfter string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failures[suffix] = failure{status: status, body: body, retryAfter: retryAfter}
}

// APICalls counts the requests to the Gmail API.
func (s *Server) APICalls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.apiCalls
}

// Heal removes a failure set by Fail.
func (s *Server) Heal(suffix string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.failures, suffix)
}

// TokenCalls counts the requests to the token endpoint.
func (s *Server) TokenCalls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tokenCalls
}

func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.URL.Path == "/token" {
		s.token(w, r)
		return
	}
	suffix, ok := strings.CutPrefix(r.URL.Path, userPath)
	if !ok {
		http.NotFound(w, r)
		return
	}
	s.apiCalls++
	if r.Header.Get("Authorization") != "Bearer "+accessToken {
		writeFailure(w, failure{status: http.StatusUnauthorized, body: ErrorBody(http.StatusUnauthorized, "authError", "Invalid Credentials")})
		return
	}
	if f, failing := s.failures[suffix]; failing {
		writeFailure(w, f)
		return
	}
	id, isMessage := strings.CutPrefix(suffix, "messages/")
	switch {
	case suffix == "labels":
		writeJSON(w, map[string]any{"labels": s.labels})
	case suffix == "messages":
		s.list(w, r)
	case isMessage:
		s.get(w, r, id)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) token(w http.ResponseWriter, r *http.Request) {
	s.tokenCalls++
	if s.tokenError != nil {
		writeFailure(w, *s.tokenError)
		return
	}
	if code := s.refusal(r); code != "" {
		writeFailure(w, failure{status: http.StatusBadRequest, body: `{"error":"` + code + `"}`})
		return
	}
	writeJSON(w, map[string]any{
		"access_token":  accessToken,
		"refresh_token": RefreshToken,
		"token_type":    "Bearer",
		"expires_in":    3600,
	})
}

// refusal is the RFC 6749 error code for a token request, empty if it is good.
func (s *Server) refusal(r *http.Request) string {
	// Google takes the client credentials from the form.
	if r.PostFormValue("client_id") != s.clientID || r.PostFormValue("client_secret") != s.clientSecret {
		return "invalid_client"
	}
	switch r.PostFormValue("grant_type") {
	case "refresh_token":
		if r.PostFormValue("refresh_token") != RefreshToken {
			return "invalid_grant"
		}
	case "authorization_code":
		hash := sha256.Sum256([]byte(r.PostFormValue("code_verifier")))
		if r.PostFormValue("code") != AuthCode || s.challenge != base64.RawURLEncoding.EncodeToString(hash[:]) ||
			r.PostFormValue("redirect_uri") != s.redirectURI {
			return "invalid_grant"
		}
	default:
		return "unsupported_grant_type"
	}
	return ""
}

func (s *Server) list(w http.ResponseWriter, r *http.Request) {
	// The only search the fake knows is "after:<epoch seconds>".
	after := int64(math.MinInt64)
	if q := r.URL.Query().Get("q"); q != "" {
		seconds, ok := strings.CutPrefix(q, "after:")
		var err error
		if after, err = strconv.ParseInt(seconds, 10, 64); !ok || err != nil {
			http.Error(w, "unsupported query", http.StatusBadRequest)
			return
		}
	}
	var ids []map[string]string
	for _, m := range slices.Backward(s.messages) {
		if slices.Contains(m.labels, r.URL.Query().Get("labelIds")) && m.at.Unix() > after {
			ids = append(ids, map[string]string{"id": m.id})
		}
	}
	size, err := strconv.Atoi(r.URL.Query().Get("maxResults"))
	if err != nil {
		size = 100
	}
	start, _ := strconv.Atoi(r.URL.Query().Get("pageToken"))
	end := min(start+size, len(ids))
	page := map[string]any{"messages": ids[start:end]}
	if end < len(ids) {
		page["nextPageToken"] = strconv.Itoa(end)
	}
	writeJSON(w, page)
}

func (s *Server) get(w http.ResponseWriter, r *http.Request, id string) {
	for _, m := range s.messages {
		if m.id == id && r.URL.Query().Get("format") == "raw" {
			encoding := base64.RawURLEncoding
			if s.padded {
				encoding = base64.URLEncoding
			}
			writeJSON(w, map[string]any{"id": id, "labelIds": m.labels, "raw": encoding.EncodeToString(m.raw)})
			return
		}
	}
	writeFailure(w, failure{status: http.StatusNotFound, body: ErrorBody(http.StatusNotFound, "notFound", "Requested entity was not found.")})
}

func writeFailure(w http.ResponseWriter, f failure) {
	w.Header().Set("Content-Type", "application/json")
	if f.retryAfter != "" {
		w.Header().Set("Retry-After", f.retryAfter)
	}
	w.WriteHeader(f.status)
	_, _ = w.Write([]byte(f.body))
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
