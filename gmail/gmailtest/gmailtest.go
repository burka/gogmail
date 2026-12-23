// Package gmailtest lets applications that use package gmail test their code
// against a fake Gmail account instead of Google.
//
// A [Server] is an [http.RoundTripper] that answers in memory. Give it to
// [github.com/burka/gogmail/gmail.NewClient] as the Transport, with [ClientID], [ClientSecret] and
// [RefreshToken] as the credentials.
//
// It opens no sockets and starts no goroutines, so it also works inside a
// [testing/synctest] bubble, where waits for Gmail's quota take no time. Create
// the [github.com/burka/gogmail/gmail.Client] in the bubble too.
//
// The fake is strict: a request that package gmail has no reason to send fails
// the test. What Google would refuse, such as wrong credentials, it refuses the
// way Google does.
package gmailtest

import (
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// The credentials a [Server] accepts.
const (
	ClientID     = "test-client-id"
	ClientSecret = "test-client-secret"
	RefreshToken = "test-refresh-token"
)

// Label is a label of the account.
type Label struct {
	ID   string
	Name string
	// System marks Gmail's own labels, such as INBOX.
	System bool
}

// messageID matches the IDs Gmail gives to messages. Package gmail refuses
// others.
var messageID = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// Message is a message in the account.
type Message struct {
	// ID consists of letters, digits, "_" and "-".
	ID string
	// LabelIDs are the IDs, not the names, of labels given to [New].
	LabelIDs []string
	// Raw is the message as RFC822. It must not be empty.
	Raw []byte
	// Received is when Gmail got the message, which searches by time go by. The
	// zero time is before every other.
	Received time.Time
}

// Request names a kind of request to Google: [Token], [ListLabels],
// [ListMessages] or the result of [GetMessage].
type Request string

const (
	// Token obtains an access token.
	Token Request = "token"
	// ListLabels lists the labels of the account.
	ListLabels Request = "labels.list"
	// ListMessages lists one page of the messages under a label.
	ListMessages Request = "messages.list"
)

const getMessage = "messages.get "

// GetMessage downloads the message with that ID.
func GetMessage(id string) Request { return Request(getMessage + id) }

func (r Request) known() bool {
	return r == Token || r == ListLabels || r == ListMessages || strings.HasPrefix(string(r), getMessage)
}

// Response is a scripted answer to a Request.
type Response struct {
	// Status is the HTTP status; 0 is 200 OK.
	Status int
	// RetryAfter is the Retry-After header, if any.
	RetryAfter string
	// Body is sent as it is. It may be broken: JSON that ends early is what a
	// lost connection leaves behind.
	Body string
	// Err, if set, is why there is no response at all, for example because the
	// network is down. The other fields are then ignored.
	Err error
}

// Server is a fake Gmail account with Google's token endpoint. Use New to
// create one. Its methods may be called concurrently.
type Server struct {
	t testing.TB

	mu       sync.Mutex
	labels   []Label
	messages []Message // oldest first
	scripted map[Request]Response
	requests []Request
	consent  consent
}

// New returns an account with the given labels and no messages. Unexpected
// requests and mistakes in setting up the account are reported as errors of t.
func New(t testing.TB, labels ...Label) *Server {
	t.Helper()
	seen := map[string]bool{}
	for _, l := range labels {
		if l.ID == "" {
			t.Errorf("gmailtest: label %q has no ID", l.Name)
		} else if seen[l.ID] {
			t.Errorf("gmailtest: label ID %q given twice", l.ID)
		}
		seen[l.ID] = true
	}
	return &Server{t: t, labels: slices.Clone(labels), scripted: map[Request]Response{}}
}

// Add stores messages, each newer in the listing than all before it.
func (s *Server) Add(messages ...Message) {
	s.t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range messages {
		s.check(m)
		m.LabelIDs, m.Raw = slices.Clone(m.LabelIDs), slices.Clone(m.Raw)
		s.messages = append(s.messages, m)
	}
}

// check reports mistakes in a message to add.
func (s *Server) check(m Message) {
	s.t.Helper()
	if !messageID.MatchString(m.ID) {
		s.t.Errorf("gmailtest: message ID %q is not one that Gmail would give", m.ID)
	}
	if len(m.Raw) == 0 {
		s.t.Errorf("gmailtest: message %q has no Raw", m.ID)
	}
	if slices.ContainsFunc(s.messages, func(have Message) bool { return have.ID == m.ID }) {
		s.t.Errorf("gmailtest: message %q added twice", m.ID)
	}
	for _, id := range m.LabelIDs {
		if !slices.ContainsFunc(s.labels, func(l Label) bool { return l.ID == id }) {
			s.t.Errorf("gmailtest: message %q has label ID %q, which was not given to New", m.ID, id)
		}
	}
}

// Respond answers every such request with response, until Restore. API requests
// without a valid access token are refused all the same.
//
// Two answers of Google worth testing are a rate limit, which any request can
// meet, and a revoked authorization:
//
//	server.Respond(gmailtest.ListMessages, gmailtest.Response{Status: 429, RetryAfter: "600"})
//	server.Respond(gmailtest.Token, gmailtest.Response{Status: 400, Body: `{"error":"invalid_grant"}`})
//
// A client that has already fetched notices the revoked authorization only when
// its access token expires. This has the same effect on its very next fetch:
//
//	server.Respond(gmailtest.ListLabels, gmailtest.Response{Status: 401})
func (s *Server) Respond(request Request, response Response) {
	s.t.Helper()
	if !request.known() {
		s.t.Errorf("gmailtest: unknown request %q", request)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.scripted[request] = response
}

// Restore ends the effect of Respond on such requests.
func (s *Server) Restore(request Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.scripted, request)
}

// Requests returns the requests received so far, in order, including those that
// were refused. Unexpected ones, which fail the test, are left out.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

// RoundTrip answers a request to Google. It implements [http.RoundTripper].
func (s *Server) RoundTrip(req *http.Request) (*http.Response, error) {
	s.t.Helper()
	if req.Body != nil {
		defer func() { _ = req.Body.Close() }()
	}
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	response, err := s.answer(req)
	if err != nil {
		s.t.Errorf("gmailtest: unexpected request %s %s: %v", req.Method, req.URL, err)
		return nil, err
	}
	if response.Err != nil {
		return nil, response.Err
	}
	return response.http(req), nil
}
