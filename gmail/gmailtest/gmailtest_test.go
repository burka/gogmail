package gmailtest_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/burka/gogmail/gmail"
	"github.com/burka/gogmail/gmail/gmailtest"
)

const (
	tokenURL = "https://oauth2.googleapis.com/token"
	apiURL   = "https://gmail.googleapis.com/gmail/v1/users/me/"

	listing    = "messages?labelIds=Label_1&fields=messages/id,nextPageToken"
	rawMessage = "?format=raw&fields=labelIds,raw"
)

var (
	bills       = gmailtest.Label{ID: "Label_1", Name: "Bills"}
	credentials = gmail.Credentials{
		ClientID: gmailtest.ClientID, ClientSecret: gmailtest.ClientSecret, RefreshToken: gmailtest.RefreshToken,
	}
)

func message(id string) gmailtest.Message {
	return gmailtest.Message{ID: id, LabelIDs: []string{bills.ID}, Raw: []byte("mail " + id)}
}

// recorder is a test whose failures are expected.
type recorder struct {
	testing.TB
	mu     sync.Mutex
	errors []string
}

func (r *recorder) Helper() {}

func (r *recorder) Errorf(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.errors = append(r.errors, fmt.Sprintf(format, args...))
}

func (r *recorder) wantOneError(t *testing.T, want string) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.errors) != 1 || !strings.Contains(r.errors[0], want) {
		t.Fatalf("test errors = %q, want one with %q", r.errors, want)
	}
}

type answer struct {
	status int
	header http.Header
	body   string
}

func send(t *testing.T, server *gmailtest.Server, req *http.Request) answer {
	t.Helper()
	resp, err := server.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return answer{resp.StatusCode, resp.Header, string(body)}
}

func newRequest(t *testing.T, method, address string, form url.Values) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, address, strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	req.Header.Set("User-Agent", "test (gzip)")
	return req
}

func refreshForm() url.Values {
	return url.Values{
		"client_id": {gmailtest.ClientID}, "client_secret": {gmailtest.ClientSecret},
		"grant_type": {"refresh_token"}, "refresh_token": {gmailtest.RefreshToken},
	}
}

// authorized is a GET request to the API with the token the server hands out.
func authorized(t *testing.T, server *gmailtest.Server, pathAndQuery string) *http.Request {
	t.Helper()
	var token struct {
		AccessToken string `json:"access_token"`
	}
	decode(t, send(t, server, newRequest(t, http.MethodPost, tokenURL, refreshForm())).body, &token)
	req := newRequest(t, http.MethodGet, apiURL+pathAndQuery, nil)
	req.Header.Set("Authorization", "Bearer "+token.AccessToken)
	return req
}

func decode(t *testing.T, body string, into any) {
	t.Helper()
	if err := json.Unmarshal([]byte(body), into); err != nil {
		t.Fatalf("%v in %q", err, body)
	}
}

type page struct {
	Messages []struct {
		ID string `json:"id"`
	} `json:"messages"`
	NextPageToken string `json:"nextPageToken"`
}

func (p page) ids() (ids []string) {
	for _, m := range p.Messages {
		ids = append(ids, m.ID)
	}
	return ids
}

func TestUnexpectedRequestsFailTheTest(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, method, address, want string }{
		{"other host", "GET", "https://example.com/gmail/v1/users/me/labels", "not an address"},
		{"no TLS", "GET", "http://gmail.googleapis.com/gmail/v1/users/me/labels", "not an address"},
		{"other user", "GET", "https://gmail.googleapis.com/gmail/v1/users/you/labels", "not an address"},
		{"other method of the API", "GET", apiURL + "threads", "not a method"},
		{"attachment", "GET", apiURL + "messages/a/attachments", "not a method"},
		{"changing a message", "POST", apiURL + "messages/a?format=raw", "want method GET"},
		{"deleting a label", "DELETE", apiURL + "labels", "want method GET"},
		{"token by GET", "GET", tokenURL, "want method POST"},
		{"credentials in the address", "POST", tokenURL + "?client_secret=x", "unsupported parameter"},
		{"unknown parameter", "GET", apiURL + "messages?labelIds=Label_1&includeSpamTrash=true", "unsupported parameter"},
		{"repeated parameter", "GET", apiURL + "messages?labelIds=Label_1&labelIds=Label_2", "unsupported parameter"},
		{"whole mailbox", "GET", apiURL + "messages", "whole mailbox"},
		{"unknown search", "GET", apiURL + "messages?labelIds=Label_1&q=from:me", "unsupported search"},
		{"page too large", "GET", apiURL + "messages?labelIds=Label_1&maxResults=501", "invalid maxResults"},
		{"invented page token", "GET", apiURL + "messages?labelIds=Label_1&pageToken=x", "invalid pageToken"},
		{"parsed message", "GET", apiURL + "messages/a?format=full", "unsupported format"},
		{"everything about a listing", "GET", apiURL + "messages?labelIds=Label_1", "fields"},
		{"everything about a message", "GET", apiURL + "messages/a?format=raw", "fields"},
		{"default format", "GET", apiURL + "messages/a", "unsupported format"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			failed := &recorder{TB: t}
			server := gmailtest.New(failed, bills)
			server.Add(message("a"))
			req := authorized(t, server, "")
			req.Method = tc.method
			address, err := url.Parse(tc.address)
			if err != nil {
				t.Fatal(err)
			}
			req.URL = address
			resp, err := server.RoundTrip(req)
			if err == nil {
				_ = resp.Body.Close()
				t.Fatalf("got HTTP %d, want no response", resp.StatusCode)
			}
			failed.wantOneError(t, tc.want)
		})
	}
}

func TestAPIRequestsHaveToAcceptCompression(t *testing.T) {
	t.Parallel()
	failed := &recorder{TB: t}
	server := gmailtest.New(failed)
	req := authorized(t, server, "labels")
	req.Header.Set("User-Agent", "test")
	resp, err := server.RoundTrip(req)
	if err == nil {
		_ = resp.Body.Close()
		t.Fatalf("got HTTP %d, want no response", resp.StatusCode)
	}
	failed.wantOneError(t, "gzip")
}

func TestMistakesInTheSetupFailTheTest(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		setup func(*gmailtest.Server)
		want  string
	}{
		{"duplicate message", func(s *gmailtest.Server) { s.Add(message("a"), message("a")) }, `"a" added twice`},
		{"label name for its ID", func(s *gmailtest.Server) {
			s.Add(gmailtest.Message{ID: "a", LabelIDs: []string{"Bills"}, Raw: []byte("x")})
		}, `label ID "Bills"`},
		{"message without content", func(s *gmailtest.Server) { s.Add(gmailtest.Message{ID: "a"}) }, `"a" has no Raw`},
		{"message without ID", func(s *gmailtest.Server) { s.Add(gmailtest.Message{Raw: []byte("x")}) }, `message ID ""`},
		{"file name for a message ID", func(s *gmailtest.Server) { s.Add(message("a.eml")) }, `message ID "a.eml"`},
		{"unknown request", func(s *gmailtest.Server) { s.Respond("messages", gmailtest.Response{}) }, `unknown request "messages"`},
		{"broken consent URL", func(s *gmailtest.Server) { s.Approve(":") }, "consent URL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			failed := &recorder{TB: t}
			tc.setup(gmailtest.New(failed, bills))
			failed.wantOneError(t, tc.want)
		})
	}
}

func TestLabelsNeedDistinctIDs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		labels []gmailtest.Label
		want   string
	}{
		{"no ID", []gmailtest.Label{{Name: "Bills"}}, `label "Bills" has no ID`},
		{"same ID", []gmailtest.Label{bills, {ID: bills.ID, Name: "Other"}}, `label ID "Label_1" given twice`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			failed := &recorder{TB: t}
			gmailtest.New(failed, tc.labels...)
			failed.wantOneError(t, tc.want)
		})
	}
}

func TestWrongCredentialsAreRefusedLikeByGoogle(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, field, value, want string }{
		{"client id", "client_id", "x", "invalid_client"},
		{"client secret", "client_secret", "x", "invalid_client"},
		{"refresh token", "refresh_token", "x", "invalid_grant"},
		{"code nobody approved", "grant_type", "authorization_code", "invalid_grant"},
		{"grant type", "grant_type", "password", "unsupported_grant_type"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			form := refreshForm()
			form.Set(tc.field, tc.value)
			got := send(t, gmailtest.New(t), newRequest(t, http.MethodPost, tokenURL, form))
			if got.status != 400 || got.body != `{"error":"`+tc.want+`"}` {
				t.Fatalf("got %d %s", got.status, got.body)
			}
		})
	}
}

func TestCodeIsOnlyGoodForItsConsent(t *testing.T) {
	t.Parallel()
	const redirect = "http://127.0.0.1:1/callback"
	// The example of RFC 7636, appendix B.
	const verifier, challenge = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk", "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
	server := gmailtest.New(t)
	consent := url.Values{"redirect_uri": {redirect}, "state": {"s"}, "code_challenge": {challenge}}
	approved, err := url.Parse(server.Approve("https://accounts.google.com/o/oauth2/auth?" + consent.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(approved.String(), redirect+"?") || approved.Query().Get("state") != "s" {
		t.Fatalf("redirected to %s", approved)
	}
	for _, tc := range []struct {
		name, field, value string
		status             int
	}{
		{"as approved", "", "", 200},
		{"other code", "code", "x", 400},
		{"other verifier", "code_verifier", "x", 400},
		{"other redirect", "redirect_uri", "http://127.0.0.1:2/callback", 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			form := url.Values{
				"client_id": {gmailtest.ClientID}, "client_secret": {gmailtest.ClientSecret},
				"grant_type": {"authorization_code"}, "code": {approved.Query().Get("code")},
				"code_verifier": {verifier}, "redirect_uri": {redirect},
			}
			if tc.field != "" {
				form.Set(tc.field, tc.value)
			}
			got := send(t, server, newRequest(t, http.MethodPost, tokenURL, form))
			if got.status != tc.status || (tc.status == 200) != strings.Contains(got.body, gmailtest.RefreshToken) {
				t.Fatalf("got %d %s", got.status, got.body)
			}
		})
	}
}

func TestAPIRequestsNeedTheAccessTokenEvenIfScripted(t *testing.T) {
	t.Parallel()
	server := gmailtest.New(t)
	server.Respond(gmailtest.ListLabels, gmailtest.Response{Body: "scripted"})
	got := send(t, server, newRequest(t, http.MethodGet, apiURL+"labels", nil))
	if got.status != 401 || !strings.Contains(got.body, "Invalid Credentials") {
		t.Fatalf("got %d %s", got.status, got.body)
	}
	if want := []gmailtest.Request{gmailtest.ListLabels}; !slices.Equal(server.Requests(), want) {
		t.Fatalf("requests = %v, want the refused one in it", server.Requests())
	}
}

func TestLabelsAreUserOrSystemLabels(t *testing.T) {
	t.Parallel()
	server := gmailtest.New(t, bills, gmailtest.Label{ID: "INBOX", Name: "INBOX", System: true})
	got := send(t, server, authorized(t, server, "labels"))
	want := `{"labels":[{"id":"Label_1","name":"Bills","type":"user"},{"id":"INBOX","name":"INBOX","type":"system"}]}`
	if got.status != 200 || got.body != want {
		t.Fatalf("got %d %s", got.status, got.body)
	}
}

func TestMessagesAreListedNewestFirstInPages(t *testing.T) {
	t.Parallel()
	server := gmailtest.New(t, bills, gmailtest.Label{ID: "Label_2", Name: "Other"})
	server.Add(message("a"), message("b"), gmailtest.Message{ID: "x", LabelIDs: []string{"Label_2"}, Raw: []byte("x")}, message("c"))
	var first, last page
	decode(t, send(t, server, authorized(t, server, listing+"&maxResults=2")).body, &first)
	decode(t, send(t, server, authorized(t, server, listing+"&maxResults=2&pageToken="+first.NextPageToken)).body, &last)
	if !slices.Equal(first.ids(), []string{"c", "b"}) || !slices.Equal(last.ids(), []string{"a"}) || last.NextPageToken != "" {
		t.Fatalf("pages = %+v, %+v", first, last)
	}
}

func TestSearchFindsMessagesReceivedAfter(t *testing.T) {
	t.Parallel()
	server := gmailtest.New(t, bills)
	for id, seconds := range map[string]int64{"before": 99, "at": 100, "after": 101} {
		m := message(id)
		m.Received = time.Unix(seconds, 0)
		server.Add(m)
	}
	server.Add(message("undated"))
	var found page
	decode(t, send(t, server, authorized(t, server, listing+"&q=after:100")).body, &found)
	if !slices.Equal(found.ids(), []string{"after"}) {
		t.Fatalf("found %v", found.ids())
	}
}

func TestMessageIsServedRawAsItWasAdded(t *testing.T) {
	t.Parallel()
	server := gmailtest.New(t, bills)
	m := message("a")
	server.Add(m)
	m.Raw[0], m.LabelIDs[0] = 'X', "changed"
	var got struct {
		LabelIDs []string `json:"labelIds"`
		Raw      string   `json:"raw"`
	}
	decode(t, send(t, server, authorized(t, server, "messages/a"+rawMessage)).body, &got)
	raw, err := base64.RawURLEncoding.DecodeString(got.Raw)
	if err != nil || string(raw) != "mail a" || !slices.Equal(got.LabelIDs, []string{bills.ID}) {
		t.Fatalf("raw %q, labels %v, %v", raw, got.LabelIDs, err)
	}
	if missing := send(t, server, authorized(t, server, "messages/b"+rawMessage)); missing.status != 404 {
		t.Fatalf("unknown message: got %d", missing.status)
	}
}

func TestRespondScriptsAnswersUntilRestore(t *testing.T) {
	t.Parallel()
	server := gmailtest.New(t, bills)
	server.Add(message("a"), message("b"))
	get := func(id string) *http.Request { return authorized(t, server, "messages/"+id+rawMessage) }

	server.Respond(gmailtest.GetMessage("a"), gmailtest.Response{Status: 429, RetryAfter: "7", Body: `{"broken`})
	got := send(t, server, get("a"))
	if got.status != 429 || got.header.Get("Retry-After") != "7" || got.body != `{"broken` {
		t.Fatalf("got %+v", got)
	}
	if other := send(t, server, get("b")); other.status != 200 {
		t.Fatalf("other message: got %d", other.status)
	}

	down := errors.New("network is down")
	server.Respond(gmailtest.GetMessage("a"), gmailtest.Response{Err: down})
	resp, err := server.RoundTrip(get("a"))
	if !errors.Is(err, down) {
		_ = resp.Body.Close()
		t.Fatalf("error = %v", err)
	}

	server.Restore(gmailtest.GetMessage("a"))
	if healed := send(t, server, get("a")); healed.status != 200 {
		t.Fatalf("after Restore: got %d", healed.status)
	}
}

type closeRecorder struct {
	io.Reader
	closed bool
}

func (c *closeRecorder) Close() error {
	c.closed = true
	return nil
}

func TestEndedRequestGetsNoResponseAndItsBodyIsClosed(t *testing.T) {
	t.Parallel()
	server := gmailtest.New(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	body := &closeRecorder{Reader: strings.NewReader("")}
	req := newRequest(t, http.MethodPost, tokenURL, nil).WithContext(ctx)
	req.Body = body
	resp, err := server.RoundTrip(req)
	if !errors.Is(err, context.Canceled) {
		_ = resp.Body.Close()
		t.Fatalf("error = %v", err)
	}
	if !body.closed || len(server.Requests()) != 0 {
		t.Fatalf("body closed: %v, requests %v", body.closed, server.Requests())
	}
}

func TestServerMayBeUsedConcurrently(t *testing.T) {
	t.Parallel()
	server := gmailtest.New(t, bills)
	const users = 16
	var group sync.WaitGroup
	for i := range users {
		id := fmt.Sprintf("m%d", i)
		req := authorized(t, server, "messages/"+id+rawMessage)
		group.Go(func() {
			server.Add(message(id))
			server.Respond(gmailtest.ListLabels, gmailtest.Response{Status: 500})
			server.Restore(gmailtest.ListLabels)
			resp, err := server.RoundTrip(req)
			if err != nil {
				t.Error(err)
				return
			}
			_ = resp.Body.Close()
			if resp.StatusCode != 200 || !slices.Contains(server.Requests(), gmailtest.GetMessage(id)) {
				t.Errorf("%s: HTTP %d", id, resp.StatusCode)
			}
		})
	}
	group.Wait()
	if got := len(server.Requests()); got != 2*users { // a token and a message each
		t.Fatalf("%d requests", got)
	}
}

func TestFetchRunsInASynctestBubble(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		const messages = 100
		server := gmailtest.New(t, bills)
		for i := range messages {
			server.Add(message(fmt.Sprintf("m%d", i)))
		}
		client, err := gmail.NewClient(credentials, gmail.Options{StateDir: stateDir, Transport: server})
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		result, err := client.Fetch(t.Context(), gmail.Query{Label: bills.Name},
			func(context.Context, gmail.Message) error { return nil })
		if err != nil || result.Handled != messages {
			t.Fatalf("result %+v, %v", result, err)
		}
		// The client keeps to Gmail's quota, in the time of the bubble.
		if took := time.Since(start).Round(time.Minute); took != time.Minute {
			t.Fatalf("took %s of fake time, want about a minute", took)
		}
	})
}

// The documentation of Respond promises this.
func TestARevokedAuthorizationIsNoticedOnceTheAccessTokenIsRefused(t *testing.T) {
	t.Parallel()
	server := gmailtest.New(t, bills)
	client, err := gmail.NewClient(credentials, gmail.Options{StateDir: t.TempDir(), Transport: server})
	if err != nil {
		t.Fatal(err)
	}
	fetch := func() error {
		_, err := client.Fetch(t.Context(), gmail.Query{Label: bills.Name}, func(context.Context, gmail.Message) error { return nil })
		return err
	}
	if err := fetch(); err != nil {
		t.Fatal(err)
	}

	server.Respond(gmailtest.Token, gmailtest.Response{Status: 400, Body: `{"error":"invalid_grant"}`})
	if err := fetch(); err != nil {
		t.Errorf("with a valid access token: %v", err)
	}
	server.Restore(gmailtest.Token)
	server.Respond(gmailtest.ListLabels, gmailtest.Response{Status: 401})
	if err := fetch(); !errors.Is(err, gmail.ErrReauthorize) {
		t.Errorf("with a refused access token: %v, want ErrReauthorize", err)
	}
}
