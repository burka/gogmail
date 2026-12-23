package gmail_test

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/burka/gogmail/gmail"
	"github.com/burka/gogmail/gmail/gmailtest"
)

var (
	wanted = gmailtest.Label{ID: "Label_1", Name: "Bills"}
	other  = gmailtest.Label{ID: "Label_2", Name: "Other"}
	inbox  = gmailtest.Label{ID: "INBOX", Name: "INBOX", System: true}
)

type reading = gmail.Reading

// settings is what a client is made of, for a test to change first.
type settings struct {
	gmail.Credentials
	gmail.Options
}

func config(t *testing.T, fake *gmailtest.Server) settings {
	t.Helper()
	return settings{
		gmail.Credentials{
			ClientID: gmailtest.ClientID, ClientSecret: gmailtest.ClientSecret, RefreshToken: gmailtest.RefreshToken,
		},
		gmail.Options{StateDir: t.TempDir(), Transport: fake},
	}
}

func (s settings) client(t *testing.T) *gmail.Client {
	t.Helper()
	client, err := gmail.NewClient(s.Credentials, s.Options)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return client
}

// open reads the label with a client of its own, like a new process.
func (s settings) open(ctx context.Context, label string) (reading, error) {
	client, err := gmail.NewClient(s.Credentials, s.Options)
	if err != nil {
		return nil, err
	}
	return gmail.OpenLabel(client, ctx, label)
}

// fetch fetches with a client of its own, like a new process.
func (s settings) fetch(ctx context.Context, query gmail.Query, handle func(context.Context, gmail.Message) error) (gmail.Result, error) {
	client, err := gmail.NewClient(s.Credentials, s.Options)
	if err != nil {
		return gmail.Result{}, err
	}
	return client.Fetch(ctx, query, handle)
}

func newReader(t *testing.T, fake *gmailtest.Server, label string) reading {
	t.Helper()
	reader, err := config(t, fake).open(t.Context(), label)
	if err != nil {
		t.Fatalf("open label: %v", err)
	}
	return reader
}

func TestFetchResolvesLabelIgnoringCase(t *testing.T) {
	t.Parallel()
	fake := gmailtest.New(t, inbox, wanted)

	if got := gmail.LabelID(newReader(t, fake, "bills")); got != "Label_1" {
		t.Fatalf("label ID = %q, want Label_1", got)
	}
}

func TestFetchRefusesLabels(t *testing.T) {
	t.Parallel()
	tests := []struct {
		label string
		want  error
	}{
		{"INBOX", gmail.ErrSystemLabel},
		{"inbox", gmail.ErrSystemLabel},
		{"Missing", gmail.ErrLabelNotFound},
		{" ", gmail.ErrLabelNotFound},
	}
	for _, tc := range tests {
		t.Run(tc.label, func(t *testing.T) {
			t.Parallel()
			fake := gmailtest.New(t, inbox, wanted)
			_, err := config(t, fake).open(t.Context(), tc.label)
			if !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestListLabeledReturnsAllMessagesBeyondOneThousandOldestFirst(t *testing.T) {
	t.Parallel()
	fake := gmailtest.New(t, wanted, other)
	var want []string
	for i := range 1234 {
		id := fmt.Sprintf("m%04d", i)
		fake.Add(gmailtest.Message{ID: id, LabelIDs: []string{"Label_1"}, Raw: []byte("x")})
		want = append(want, id)
	}
	fake.Add(gmailtest.Message{ID: "other", LabelIDs: []string{"Label_2"}, Raw: []byte("x")})

	got, err := gmail.ListLabeled(newReader(t, fake, "Bills"), context.Background())

	if err != nil {
		t.Fatalf("ListLabeled: %v", err)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %d ids, want all %d oldest first", len(got), len(want))
	}
}

func TestListLabeledEmptyLabel(t *testing.T) {
	t.Parallel()
	got, err := gmail.ListLabeled(newReader(t, gmailtest.New(t, wanted), "Bills"), context.Background())
	if err != nil || len(got) != 0 {
		t.Fatalf("got %v, %v; want nothing", got, err)
	}
}

// Every length modulo three, with and without padding.
func TestRawReturnsMessageBytes(t *testing.T) {
	t.Parallel()
	for _, padded := range []bool{false, true} {
		for _, want := range []string{"Subject: hi\r\n\r\n\xff\xfe?>", "a", "ab", "abc"} {
			t.Run(fmt.Sprintf("padded=%v len=%d", padded, len(want)), func(t *testing.T) {
				t.Parallel()
				fake := gmailtest.New(t, wanted)
				fake.Add(gmailtest.Message{ID: "a", LabelIDs: []string{"Label_1"}, Raw: []byte(want)})
				if padded { // Gmail documents base64url, which allows both.
					raw := base64.URLEncoding.EncodeToString([]byte(want))
					fake.Respond(gmailtest.GetMessage("a"), gmailtest.Response{Body: `{"labelIds":["Label_1"],"raw":"` + raw + `"}`})
				}

				got, err := gmail.Raw(newReader(t, fake, "Bills"), context.Background(), "a")

				if err != nil || string(got) != want {
					t.Fatalf("Raw = %q, %v; want %q", got, err, want)
				}
			})
		}
	}
}

func TestRawSkipsMessagesNoLongerAvailable(t *testing.T) {
	t.Parallel()
	fake := gmailtest.New(t, wanted, other)
	fake.Add(gmailtest.Message{ID: "relabeled", LabelIDs: []string{"Label_2"}, Raw: []byte("x")})
	reader := newReader(t, fake, "Bills")

	for _, id := range []string{"relabeled", "deleted"} {
		if _, err := gmail.Raw(reader, context.Background(), id); !errors.Is(err, gmail.ErrMessageGone) {
			t.Errorf("Raw(%q) error = %v, want ErrMessageGone", id, err)
		}
	}
}

func TestExpiredRefreshTokenAsksForReauthorization(t *testing.T) {
	t.Parallel()
	for _, code := range []string{"invalid_grant", "invalid_client"} {
		t.Run(code, func(t *testing.T) {
			t.Parallel()
			fake := gmailtest.New(t, wanted)
			fake.Respond(gmailtest.Token, gmailtest.Response{Status: 400, Body: `{"error":"` + code + `","error_description":"leak test-client-secret"}`})

			_, err := config(t, fake).open(t.Context(), "Bills")

			if !errors.Is(err, gmail.ErrReauthorize) {
				t.Fatalf("error = %v, want ErrReauthorize", err)
			}
			for _, part := range []string{"authorize again", "7 days", code} {
				if !strings.Contains(err.Error(), part) {
					t.Errorf("error %q lacks %q", err, part)
				}
			}
			if strings.Contains(err.Error(), "gogmail ") {
				t.Errorf("library error %q names a CLI command", err)
			}
			if strings.Contains(err.Error(), "test-client-secret") {
				t.Errorf("error %q leaks the client secret", err)
			}
		})
	}
}

func TestTemporaryTokenFailureIsNotReauthorization(t *testing.T) {
	t.Parallel()
	fake := gmailtest.New(t, wanted)
	fake.Respond(gmailtest.Token, gmailtest.Response{Status: 503, Body: "secret body"})

	_, err := config(t, fake).open(t.Context(), "Bills")

	if err == nil || errors.Is(err, gmail.ErrReauthorize) || strings.Contains(err.Error(), "secret body") || !strings.Contains(err.Error(), "503") {
		t.Fatalf("error = %v, want a sanitized temporary error", err)
	}
}

func TestAPIErrorsNameTheNextStep(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"api disabled", 403, errorBody(403, "accessNotConfigured", "Gmail API has not been used"), "enable the Gmail API"},
		{"unauthorized", 401, errorBody(401, "authError", "Invalid Credentials"), "authorize again"},
		{"server error", 500, `oops`, "500: Internal Server Error"},
		{"google's message", 500, errorBody(500, "backendError", "Backend Error"), "500: Backend Error"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fake := gmailtest.New(t, wanted)
			fake.Respond(gmailtest.ListLabels, gmailtest.Response{Status: tc.status, Body: tc.body})

			_, err := config(t, fake).open(t.Context(), "Bills")

			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestNewClientRequiresAuthorization(t *testing.T) {
	t.Parallel()
	_, err := gmail.NewClient(gmail.Credentials{}, gmail.Options{StateDir: t.TempDir()})
	if !errors.Is(err, gmail.ErrReauthorize) {
		t.Fatalf("error = %v, want ErrReauthorize", err)
	}
}

// The fake is only worth something if it refuses what Google refuses.
func TestWrongCredentialsAreRefused(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, want string
		spoil      func(*settings)
	}{
		{"client id", "invalid_client", func(c *settings) { c.ClientID = "other" }},
		{"client secret", "invalid_client", func(c *settings) { c.ClientSecret = "other" }},
		{"refresh token", "invalid_grant", func(c *settings) { c.RefreshToken = "other" }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fake := gmailtest.New(t, wanted)
			cfg := config(t, fake)
			tc.spoil(&cfg)

			_, err := cfg.open(t.Context(), "Bills")

			if !errors.Is(err, gmail.ErrReauthorize) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %s", err, tc.want)
			}
			if apiCalls(fake) != 0 || tokenCalls(fake) != 1 {
				t.Fatalf("calls: %d API, %d token", apiCalls(fake), tokenCalls(fake))
			}
		})
	}
}

func TestLabelNotFoundListsTheUserLabels(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		labels []gmailtest.Label
		want   string
	}{
		{"some", []gmailtest.Label{inbox, {ID: "Label_2", Name: "Work/Old"}, wanted}, `your labels: "Bills", "Work/Old"`},
		{"none", []gmailtest.Label{inbox}, "the account has no labels of its own"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fake := gmailtest.New(t, tc.labels...)

			_, err := config(t, fake).open(t.Context(), "Nope")

			if !errors.Is(err, gmail.ErrLabelNotFound) || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "INBOX") {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestOnlyUserLabelsAreRead(t *testing.T) {
	t.Parallel()
	fake := gmailtest.New(t)
	fake.Respond(gmailtest.ListLabels, gmailtest.Response{Body: `{"labels":[{"id":"CATEGORY_X","name":"X","type":""}]}`})

	_, err := config(t, fake).open(t.Context(), "X")

	if !errors.Is(err, gmail.ErrSystemLabel) {
		t.Fatalf("error = %v, want ErrSystemLabel", err)
	}
}

func TestOversizedResponsesAreRefused(t *testing.T) {
	t.Parallel()
	fake := gmailtest.New(t, wanted)
	fake.Add(gmailtest.Message{ID: "a", LabelIDs: []string{"Label_1"}, Raw: []byte(strings.Repeat("x", 4096))})
	reader := newReader(t, fake, "Bills")
	gmail.LimitResponses(reader, 1024)

	_, err := gmail.Raw(reader, context.Background(), "a")

	var tooLarge *http.MaxBytesError
	if !errors.As(err, &tooLarge) || !strings.Contains(err.Error(), "response exceeds 1024 bytes") {
		t.Fatalf("error = %v, want *http.MaxBytesError naming the limit", err)
	}
	if gmail.SuggestsOutage(err) {
		t.Error("an oversized message must not stop the Fetch")
	}
}

// An error answer is not trusted to be small: only its start is read.
func TestOnlyTheStartOfAnErrorBodyIsRead(t *testing.T) {
	t.Parallel()
	fake := gmailtest.New(t, wanted)
	fake.Respond(gmailtest.ListLabels, gmailtest.Response{Status: 500, Body: `{"padding":"` + strings.Repeat("x", 1<<16) + `","error":{"message":"beyond the limit"}}`})

	_, err := config(t, fake).open(t.Context(), "Bills")

	if err == nil || !strings.Contains(err.Error(), "500: Internal Server Error") {
		t.Fatalf("error = %.200v", err)
	}
}

// deadlines records until when each request may run.
type deadlines struct {
	next http.RoundTripper
	seen map[string]time.Time
}

func (d deadlines) RoundTrip(req *http.Request) (*http.Response, error) {
	d.seen[req.URL.Path], _ = req.Context().Deadline()
	return d.next.RoundTrip(req)
}

// A stalled connection must not hang an unattended poller.
func TestEveryRequestHasATimeout(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		cfg := config(t, gmailtest.New(t, wanted))
		recorded := deadlines{next: cfg.Transport, seen: map[string]time.Time{}}
		cfg.Transport = recorded

		if _, err := cfg.open(t.Context(), "Bills"); err != nil {
			t.Fatal(err)
		}

		for _, path := range []string{"/token", "/gmail/v1/users/me/labels"} {
			if got := time.Until(recorded.seen[path]); got != 5*time.Minute {
				t.Errorf("%s has %v left, want 5 minutes", path, got)
			}
		}
	})
}

func TestMissingScopeAsksForReauthorization(t *testing.T) {
	t.Parallel()
	fake := gmailtest.New(t, wanted)
	fake.Respond(gmailtest.ListLabels, gmailtest.Response{Status: 403, Body: errorBody(403, "insufficientPermissions", "Insufficient Permission")})

	_, err := config(t, fake).open(t.Context(), "Bills")

	if !errors.Is(err, gmail.ErrReauthorize) || !strings.Contains(err.Error(), "consent screen") {
		t.Fatalf("error = %v", err)
	}
}

func TestListLabeledStopsWhenThePageTokenDoesNotAdvance(t *testing.T) {
	t.Parallel()
	fake := gmailtest.New(t, wanted)
	fake.Respond(gmailtest.ListMessages, gmailtest.Response{Body: `{"messages":[{"id":"a"}],"nextPageToken":"again"}`})

	_, err := gmail.ListLabeled(newReader(t, fake, "Bills"), context.Background())

	if err == nil || !strings.Contains(err.Error(), "does not advance") {
		t.Fatalf("error = %v", err)
	}
}
