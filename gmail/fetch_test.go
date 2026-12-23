package gmail_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/burka/gogmail/gmail"
	"github.com/burka/gogmail/gmail/gmailtest"
)

// handler records what a handler was given; errs makes it fail for an id.
type handler struct {
	got  []gmail.Message
	errs map[string]error
}

func (h *handler) handle(_ context.Context, m gmail.Message) error {
	h.got = append(h.got, m)
	return h.errs[m.ID]
}

func (h *handler) ids() []string {
	var ids []string
	for _, m := range h.got {
		ids = append(ids, m.ID)
	}
	h.got = nil
	return ids
}

func mailFake(t *testing.T, ids ...string) *gmailtest.Server {
	t.Helper()
	fake := gmailtest.New(t, wanted)
	addMail(fake, ids...)
	return fake
}

func addMail(fake *gmailtest.Server, ids ...string) {
	for _, id := range ids {
		fake.Add(gmailtest.Message{ID: id, LabelIDs: []string{"Label_1"}, Raw: []byte("mail " + id)})
	}
}

// listed is a listing of messages with those IDs, oldest last like by Gmail.
func listed(ids ...string) gmailtest.Response {
	var messages []string
	for _, id := range ids {
		messages = append(messages, fmt.Sprintf(`{"id":%q}`, id))
	}
	return gmailtest.Response{Body: `{"messages":[` + strings.Join(messages, ",") + `]}`}
}

var bills = gmail.Query{Label: "Bills"}

func fetch(cfg settings, h *handler) (gmail.Result, error) {
	return cfg.fetch(context.Background(), bills, h.handle)
}

// rateLimited reports whether Gmail asked to slow down.
func rateLimited(err error) bool {
	_, ok := errors.AsType[*gmail.RateLimitError](err)
	return ok
}

func journalPath(cfg settings) string { return filepath.Join(cfg.StateDir, "Label_1.ids") }

func TestFetchHandsOverEachNewMessageOnce(t *testing.T) {
	t.Parallel()
	fake := mailFake(t, "a", "b")
	cfg, h := config(t, fake), &handler{}

	first, err := fetch(cfg, h)

	if err != nil || first != (gmail.Result{Handled: 2}) {
		t.Fatalf("first = %+v, %v", first, err)
	}
	if got := h.got[1]; got.ID != "b" || string(got.Raw) != "mail b" || got.Number != 2 || got.Total != 2 {
		t.Fatalf("second message = %+v", got)
	}
	h.got = nil
	fake.Add(gmailtest.Message{ID: "c", LabelIDs: []string{"Label_1"}, Raw: []byte("mail c")})

	second, err := fetch(cfg, h)

	if err != nil || second != (gmail.Result{Handled: 1, Known: 2}) {
		t.Fatalf("second = %+v, %v", second, err)
	}
	if h.got[0].Number != 1 || h.got[0].Total != 1 {
		t.Errorf("position = %d/%d, want 1/1", h.got[0].Number, h.got[0].Total)
	}
	if got := h.ids(); !slices.Equal(got, []string{"c"}) {
		t.Fatalf("handled %v, want c", got)
	}
}

func TestFetchRetriesWhatTheHandlerRejected(t *testing.T) {
	t.Parallel()
	cfg := config(t, mailFake(t, "a", "bad", "c"))
	boom := errors.New("boom")
	h := &handler{errs: map[string]error{"bad": boom}}

	got, err := fetch(cfg, h)

	if !errors.Is(err, boom) || !strings.Contains(err.Error(), "message bad") || got != (gmail.Result{Handled: 2, Failed: 1}) {
		t.Fatalf("result = %+v, %v", got, err)
	}
	h.ids()
	h.errs = nil
	if got, err = fetch(cfg, h); err != nil || got != (gmail.Result{Handled: 1, Known: 2}) {
		t.Fatalf("retry = %+v, %v", got, err)
	}
	if ids := h.ids(); !slices.Equal(ids, []string{"bad"}) {
		t.Fatalf("retried %v", ids)
	}
}

// A handler's error is its own, whatever it wraps.
func TestFetchContinuesWhenTheHandlerReturnsAGmailError(t *testing.T) {
	t.Parallel()
	cfg := config(t, mailFake(t, "a", "b"))
	h := &handler{errs: map[string]error{"a": &gmail.RateLimitError{}}}

	got, err := fetch(cfg, h)

	if err == nil || got != (gmail.Result{Handled: 1, Failed: 1}) {
		t.Fatalf("result = %+v, %v", got, err)
	}
}

func TestFetchContinuesPastAMessageThatCannotBeDownloaded(t *testing.T) {
	t.Parallel()
	fake := mailFake(t, "a", "bad", "gone", "c")
	fake.Respond(gmailtest.GetMessage("bad"), gmailtest.Response{Status: 500})
	fake.Respond(gmailtest.GetMessage("gone"), gmailtest.Response{Status: 404})
	cfg, h := config(t, fake), &handler{}

	got, err := fetch(cfg, h)

	if err == nil || !strings.Contains(err.Error(), "message bad") || got != (gmail.Result{Handled: 2, Failed: 1}) {
		t.Fatalf("result = %+v, %v", got, err)
	}
	if ids := h.ids(); !slices.Equal(ids, []string{"a", "c"}) {
		t.Fatalf("handled %v", ids)
	}
}

func TestFetchStopsWhenFurtherDownloadsCannotWork(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		status int
		want   func(error) bool
	}{
		{"rate limited", 429, rateLimited},
		{"authorization gone", 401, func(err error) bool { return errors.Is(err, gmail.ErrReauthorize) }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fake := mailFake(t, "a", "b", "c")
			fake.Respond(gmailtest.GetMessage("b"), gmailtest.Response{Status: tc.status})
			h := &handler{}

			got, err := fetch(config(t, fake), h)

			if !tc.want(err) || got != (gmail.Result{Handled: 1}) {
				t.Fatalf("result = %+v, %v", got, err)
			}
			if ids := h.ids(); !slices.Equal(ids, []string{"a"}) {
				t.Fatalf("handled %v", ids)
			}
		})
	}
}

func TestFetchStopsWhenCancelled(t *testing.T) {
	t.Parallel()
	cfg := config(t, mailFake(t, "a", "b", "c"))
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0

	got, err := cfg.fetch(ctx, bills, func(ctx context.Context, m gmail.Message) error {
		calls++
		if m.ID == "b" {
			cancel()
			return ctx.Err()
		}
		return nil
	})

	if !errors.Is(err, context.Canceled) || calls != 2 || got != (gmail.Result{Handled: 1}) {
		t.Fatalf("result = %+v, %v after %d calls", got, err, calls)
	}
}

// What the handler finished is handled, even if the context ended meanwhile.
func TestFetchRemembersASuccessDespiteCancellation(t *testing.T) {
	t.Parallel()
	cfg := config(t, mailFake(t, "a"))
	ctx, cancel := context.WithCancel(context.Background())

	got, err := cfg.fetch(ctx, bills, func(context.Context, gmail.Message) error {
		cancel()
		return nil
	})

	if err != nil || got.Handled != 1 {
		t.Fatalf("result = %+v, %v", got, err)
	}
}

func TestFetchRefusesUnsafeIDs(t *testing.T) {
	t.Parallel()
	for _, id := range []string{"../evil", "evil.eml", "a/b"} {
		t.Run(id, func(t *testing.T) {
			t.Parallel()
			h := &handler{}
			fake := mailFake(t)
			fake.Respond(gmailtest.ListMessages, listed(id))

			got, err := fetch(config(t, fake), h)

			if err == nil || got != (gmail.Result{Failed: 1}) || len(h.got) != 0 {
				t.Fatalf("result = %+v, %v", got, err)
			}
		})
	}
}

func TestFetchRefusesToRunTwiceAtOnce(t *testing.T) {
	t.Parallel()
	cfg := config(t, mailFake(t, "a"))
	var nested error

	_, err := cfg.fetch(context.Background(), bills, func(context.Context, gmail.Message) error {
		_, nested = fetch(cfg, &handler{})
		return nil
	})

	if err != nil || !errors.Is(nested, gmail.ErrBusy) {
		t.Fatalf("outer = %v, nested = %v, want ErrBusy", err, nested)
	}
	if _, err := fetch(cfg, &handler{}); err != nil {
		t.Fatalf("after the first fetch ended: %v", err)
	}
}

func TestFetchRecoversFromTornJournalLine(t *testing.T) {
	t.Parallel()
	cfg := config(t, mailFake(t, "a", "bc"))
	if err := os.WriteFile(journalPath(cfg), []byte("a\nb"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := fetch(cfg, &handler{}); err != nil {
		t.Fatal(err)
	}

	journal, err := os.ReadFile(journalPath(cfg))
	if err != nil || string(journal) != "a\nbc\n" {
		t.Fatalf("journal = %q, %v", journal, err)
	}
	assertMode(t, journalPath(cfg), 0o600)
}

func TestFetchReportsAnUnusableJournal(t *testing.T) {
	t.Parallel()
	fake := mailFake(t, "a")
	cfg, h := config(t, fake), &handler{}
	if err := os.Mkdir(journalPath(cfg), 0o700); err != nil {
		t.Fatal(err)
	}

	_, err := fetch(cfg, h)

	if !errors.Is(err, gmail.ErrState) || !strings.Contains(err.Error(), "journal") || len(h.got) != 0 {
		t.Fatalf("error = %v after %d messages", err, len(h.got))
	}
}

func TestFetchSinceSkipsOlderMailAndBackfillsWhenMovedEarlier(t *testing.T) {
	t.Parallel()
	day := func(d int) time.Time { return time.Date(2026, 1, d, 12, 0, 0, 0, time.UTC) }
	fake := gmailtest.New(t, wanted)
	for d, id := range []string{"jan1", "jan2", "jan3", "jan4"} {
		fake.Add(gmailtest.Message{ID: id, LabelIDs: []string{"Label_1"}, Raw: []byte("x"), Received: day(d + 1)})
	}
	cfg, h := config(t, fake), &handler{}
	since := func(at time.Time) (gmail.Result, []string) {
		t.Helper()
		got, err := cfg.fetch(context.Background(), gmail.Query{Label: "Bills", Since: at}, h.handle)
		if err != nil {
			t.Fatal(err)
		}
		return got, h.ids()
	}
	downloads := func() int {
		count := 0
		for _, request := range fake.Requests() {
			if strings.HasPrefix(string(request), string(gmailtest.GetMessage(""))) {
				count++
			}
		}
		return count
	}
	steps := []struct {
		since     time.Time
		want      []string
		known     int
		downloads int
	}{
		{day(2).Add(time.Hour), []string{"jan3", "jan4"}, 0, 2},
		{day(1).Add(time.Hour), []string{"jan2"}, 2, 3},
		{time.Time{}, []string{"jan1"}, 3, 4},
	}
	for _, step := range steps {
		got, ids := since(step.since)
		if !slices.Equal(ids, step.want) || got.Known != step.known || downloads() != step.downloads {
			t.Fatalf("since %v: handled %v, %+v, %d downloads", step.since, ids, got, downloads())
		}
	}
}

// A body that cannot be delivered whole must stay unhandled.
func TestFetchNeverHandsOverAnEmptyOrDamagedBody(t *testing.T) {
	t.Parallel()
	for name, raw := range map[string]string{"empty": "", "damaged": "bWFpbA$$"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fake := mailFake(t, "a")
			fake.Respond(gmailtest.GetMessage("a"), gmailtest.Response{Body: `{"labelIds":["Label_1"],"raw":"` + raw + `"}`})
			h := &handler{}

			got, err := fetch(config(t, fake), h)

			if err == nil || got != (gmail.Result{Failed: 1}) || len(h.got) != 0 {
				t.Fatalf("result = %+v, %v; handed over %+v", got, err, h.got)
			}
		})
	}
}

// The download after the cancelled one is not a failure of that message.
func TestFetchStopsBeforeTheNextDownloadWhenCancelled(t *testing.T) {
	t.Parallel()
	cfg := config(t, mailFake(t, "a", "b"))
	ctx, cancel := context.WithCancel(context.Background())

	got, err := cfg.fetch(ctx, bills, func(context.Context, gmail.Message) error {
		cancel()
		return nil
	})

	if !errors.Is(err, context.Canceled) || got != (gmail.Result{Handled: 1}) {
		t.Fatalf("result = %+v, %v", got, err)
	}
}

func TestFetchReportsWhyItCannotStart(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		label string
		spoil func(*testing.T, settings, *gmailtest.Server)
		want  string
	}{
		{"unknown label", "Nope", func(*testing.T, settings, *gmailtest.Server) {}, "not found"},
		{"listing fails", "Bills", func(_ *testing.T, _ settings, fake *gmailtest.Server) {
			fake.Respond(gmailtest.ListMessages, gmailtest.Response{Status: 500})
		}, "500"},
		{"lock unusable", "Bills", func(t *testing.T, cfg settings, _ *gmailtest.Server) {
			lock := filepath.Join(cfg.StateDir, "Label_1.lock")
			if err := os.Symlink(lock, lock); err != nil {
				t.Fatal(err)
			}
		}, "lock journal"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fake := mailFake(t, "a")
			cfg, h := config(t, fake), &handler{}
			tc.spoil(t, cfg, fake)

			got, err := cfg.fetch(context.Background(), gmail.Query{Label: tc.label}, h.handle)

			if err == nil || !strings.Contains(err.Error(), tc.want) || got != (gmail.Result{}) || len(h.got) != 0 {
				t.Fatalf("result = %+v, %v", got, err)
			}
		})
	}
}

// Paging can list one message twice when new mail shifts the pages.
func TestFetchHandsOverARepeatedlyListedMessageOnce(t *testing.T) {
	t.Parallel()
	fake := mailFake(t, "a")
	fake.Respond(gmailtest.ListMessages, gmailtest.Response{Body: `{"messages":[{"id":"a"},{"id":"a"}]}`})
	h := &handler{}

	result, err := fetch(config(t, fake), h)

	if got := h.ids(); err != nil || result.Handled != 1 || len(got) != 1 {
		t.Fatalf("handled %q, result %+v, %v", got, result, err)
	}
}

// A default would silently share the record with the CLI and other programs.
func TestFetchRequiresAStateDir(t *testing.T) {
	t.Parallel()
	fake := mailFake(t, "a")
	cfg := config(t, fake)
	cfg.StateDir = ""
	h := &handler{}

	_, err := fetch(cfg, h)

	if err == nil || !strings.Contains(err.Error(), "StateDir") || tokenCalls(fake) != 0 || len(h.got) != 0 {
		t.Fatalf("error = %v after %d token calls", err, tokenCalls(fake))
	}
}

func TestFetchKeepsEarlierFailuresWhenItStops(t *testing.T) {
	t.Parallel()
	fake := mailFake(t, "a", "b", "c")
	fake.Respond(gmailtest.GetMessage("a"), gmailtest.Response{Status: 500})
	fake.Respond(gmailtest.GetMessage("b"), gmailtest.Response{Status: 429})

	got, err := fetch(config(t, fake), &handler{})

	if !rateLimited(err) || !strings.Contains(err.Error(), "message a") || got != (gmail.Result{Failed: 1}) {
		t.Fatalf("result = %+v, %v", got, err)
	}
}

func TestFetchKeepsEarlierFailuresWhenTheHandlerIsCancelled(t *testing.T) {
	t.Parallel()
	cfg := config(t, mailFake(t, "a", "b"))
	ctx, cancel := context.WithCancel(context.Background())
	boom := errors.New("boom")

	_, err := cfg.fetch(ctx, bills, func(ctx context.Context, m gmail.Message) error {
		if m.ID == "a" {
			return boom
		}
		cancel()
		return ctx.Err()
	})

	if !errors.Is(err, boom) || !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want both causes", err)
	}
}

// failing makes the download of each id answer with status.
func failing(fake *gmailtest.Server, status int, ids ...string) {
	for _, id := range ids {
		fake.Respond(gmailtest.GetMessage(id), gmailtest.Response{Status: status})
	}
}

func answering(fake *gmailtest.Server, body string, ids ...string) {
	for _, id := range ids {
		fake.Respond(gmailtest.GetMessage(id), gmailtest.Response{Body: body})
	}
}

// Messages that can never be delivered must not block the mail behind them,
// not even when Gmail always fails to serve them.
func TestFetchGoesOnPastMessagesThatFailOnTheirOwn(t *testing.T) {
	t.Parallel()
	bad := []string{"a", "b", "c", "d", "e"}
	tests := []struct {
		name  string
		spoil func(*gmailtest.Server, *handler)
	}{
		{"rejected by the handler", func(_ *gmailtest.Server, h *handler) {
			for _, id := range bad {
				h.errs[id] = errors.New("boom")
			}
		}},
		{"always a server error", func(fake *gmailtest.Server, _ *handler) { failing(fake, 500, bad...) }},
		{"refused by Gmail", func(fake *gmailtest.Server, _ *handler) { failing(fake, 400, bad...) }},
		{"empty answer", func(fake *gmailtest.Server, _ *handler) { answering(fake, "", bad...) }},
		{"answer is not JSON", func(fake *gmailtest.Server, _ *handler) { answering(fake, "<html>", bad...) }},
		{"empty message", func(fake *gmailtest.Server, _ *handler) {
			answering(fake, `{"labelIds":["Label_1"],"raw":""}`, bad...)
		}},
		{"undecodable message", func(fake *gmailtest.Server, _ *handler) {
			answering(fake, `{"labelIds":["Label_1"],"raw":"$$"}`, bad...)
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fake := mailFake(t, "a", "b", "c", "d", "e", "good")
			h := &handler{errs: map[string]error{}}
			tc.spoil(fake, h)

			got, err := fetch(config(t, fake), h)

			if err == nil || got != (gmail.Result{Handled: 1, Failed: 5}) || !slices.Contains(h.ids(), "good") {
				t.Fatalf("result = %+v, %v", got, err)
			}
		})
	}
}

func TestFetchGoesOnPastUnsafeIDs(t *testing.T) {
	t.Parallel()
	h := &handler{}
	fake := mailFake(t, "good")
	fake.Respond(gmailtest.ListMessages, listed("good", "e.", "d.", "c.", "b.", "a."))

	got, err := fetch(config(t, fake), h)

	if err == nil || got != (gmail.Result{Handled: 1, Failed: 5}) {
		t.Fatalf("result = %+v, %v", got, err)
	}
}

// An outage must not cost a request for every message of the label.
func TestFetchStopsAfterFiveFailuresInARow(t *testing.T) {
	t.Parallel()
	var ids []string
	for i := range 8 {
		ids = append(ids, fmt.Sprintf("m%d", i))
	}
	tests := []struct {
		name string
		cfg  func(*testing.T) settings
	}{
		{"bad gateway", unavailableDownloads(502, ids)},
		{"service unavailable", unavailableDownloads(503, ids)},
		{"gateway timeout", unavailableDownloads(504, ids)},
		{"network down", func(t *testing.T) settings {
			cfg := config(t, mailFake(t, ids...))
			cfg.Transport = downloadsOffline{cfg.Transport}
			return cfg
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, err := fetch(tc.cfg(t), &handler{})

			if err == nil || !strings.Contains(err.Error(), "5 failures in a row") || got != (gmail.Result{Failed: 5}) {
				t.Fatalf("result = %+v, %v", got, err)
			}
		})
	}
}

func unavailableDownloads(status int, ids []string) func(*testing.T) settings {
	return func(t *testing.T) settings {
		fake := mailFake(t, ids...)
		failing(fake, status, ids...)
		return config(t, fake)
	}
}

// tokenOutage hands out access tokens that expire at once, so that every
// request needs a new one. After the first left tokens it answers as broken
// says, counting those attempts.
type tokenOutage struct {
	next   http.RoundTripper
	left   int
	broken tokenAnswer
	failed int
}

func (o *tokenOutage) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Path != "/token" {
		return o.next.RoundTrip(req)
	}
	if o.left == 0 {
		o.failed++
		return o.broken.RoundTrip(req)
	}
	o.left--
	res, err := o.next.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	var token map[string]any
	if err := json.NewDecoder(res.Body).Decode(&token); err != nil {
		return nil, err
	}
	token["expires_in"] = 1
	short, err := json.Marshal(token)
	if err != nil {
		return nil, err
	}
	return tokenAnswer{status: res.StatusCode, contentType: "application/json", body: string(short)}.RoundTrip(req)
}

// tokenAnswer is what the token endpoint answers: a response, or err.
type tokenAnswer struct {
	status      int
	contentType string
	body        string
	retryAfter  string
	err         error
}

func (a tokenAnswer) RoundTrip(*http.Request) (*http.Response, error) {
	if a.err != nil {
		return nil, a.err
	}
	header := http.Header{"Content-Type": {a.contentType}}
	if a.retryAfter != "" {
		header.Set("Retry-After", a.retryAfter)
	}
	return &http.Response{StatusCode: a.status, Body: io.NopCloser(strings.NewReader(a.body)), Header: header}, nil
}

// tokensRunOut fetches twenty messages with a token endpoint that works for the
// two listing requests only.
func tokensRunOut(t *testing.T, broken tokenAnswer) (settings, *tokenOutage) {
	t.Helper()
	var ids []string
	for i := range 20 {
		ids = append(ids, fmt.Sprintf("m%d", i))
	}
	cfg := config(t, mailFake(t, ids...))
	outage := &tokenOutage{next: cfg.Transport, left: 2, broken: broken}
	cfg.Transport = outage
	return cfg, outage
}

// Without a token no message can be downloaded, whatever the reason.
func TestFetchStopsAtOnceWhenNoTokenCanBeObtained(t *testing.T) {
	t.Parallel()
	const jsonType = "application/json"
	tests := []struct {
		name   string
		broken tokenAnswer
		want   string
	}{
		{"server error", tokenAnswer{status: 500, contentType: jsonType}, "http 500"},
		{"bad gateway", tokenAnswer{status: 502, contentType: jsonType}, "http 502"},
		{"unavailable", tokenAnswer{status: 503, contentType: jsonType}, "http 503"},
		{"gateway timeout", tokenAnswer{status: 504, contentType: jsonType}, "http 504"},
		{"refused", tokenAnswer{status: 400, contentType: jsonType, body: `{"error":"invalid_request"}`}, "invalid_request"},
		{"captive portal", tokenAnswer{status: 200, contentType: "text/html", body: "<html>log in</html>"}, "cannot parse"},
		{"no token in the answer", tokenAnswer{status: 200, contentType: jsonType, body: "{}"}, "missing access_token"},
		{"network down", tokenAnswer{err: errOffline}, errOffline.Error()},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg, outage := tokensRunOut(t, tc.broken)
			h := &handler{}

			got, err := fetch(cfg, h)

			if err == nil || !strings.Contains(err.Error(), tc.want) || rateLimited(err) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
			if outage.failed != 1 || got != (gmail.Result{}) || len(h.got) != 0 {
				t.Fatalf("%d token attempts, result %+v", outage.failed, got)
			}
		})
	}
}

func TestFetchHonoursARateLimitOfTheTokenEndpoint(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		cfg, outage := tokensRunOut(t, tokenAnswer{status: 429, contentType: "application/json", retryAfter: "600"})

		got, err := fetch(cfg, &handler{})

		if wait := waitOf(t, err); wait != 10*time.Minute || got != (gmail.Result{}) || outage.failed != 1 {
			t.Fatalf("result = %+v, %v after %d token attempts", got, err, outage.failed)
		}
		if _, err := fetch(cfg, &handler{}); !rateLimited(err) || outage.failed != 1 {
			t.Fatalf("next fetch: %v after %d token attempts", err, outage.failed)
		}
	})
}

// downloadsOffline loses the network once the messages are listed.
type downloadsOffline struct{ next http.RoundTripper }

func (d downloadsOffline) RoundTrip(req *http.Request) (*http.Response, error) {
	if strings.Contains(req.URL.Path, "/messages/") {
		return nil, errOffline
	}
	return d.next.RoundTrip(req)
}

func TestFetchGoesOnWhenFailuresAreNotInARow(t *testing.T) {
	t.Parallel()
	fake := mailFake(t, "f1", "f2", "f3", "f4", "ok", "f5", "f6", "f7", "f8")
	failing(fake, 503, "f1", "f2", "f3", "f4", "f5", "f6", "f7", "f8")

	got, _ := fetch(config(t, fake), &handler{})

	if got != (gmail.Result{Handled: 1, Failed: 8}) {
		t.Fatalf("result = %+v", got)
	}
}

// A message that vanished was answered for, so Google is not down.
func TestFetchEndsARunOfFailuresAtAGoneMessage(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		gone func(*gmailtest.Server)
	}{
		{"deleted", func(fake *gmailtest.Server) { failing(fake, 404, "gone") }},
		{"label removed", func(fake *gmailtest.Server) { answering(fake, `{"labelIds":[]}`, "gone") }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fake := mailFake(t, "f1", "f2", "f3", "f4", "gone", "f5", "ok")
			failing(fake, 503, "f1", "f2", "f3", "f4", "f5")
			tc.gone(fake)

			got, _ := fetch(config(t, fake), &handler{})

			if got != (gmail.Result{Handled: 1, Failed: 5}) {
				t.Fatalf("result = %+v", got)
			}
		})
	}
}

func TestErrStopEndsTheFetchAndTheMessageComesAgain(t *testing.T) {
	t.Parallel()
	cfg := config(t, mailFake(t, "a", "b", "c"))
	full := fmt.Errorf("disk full: %w", gmail.ErrStop)
	h := &handler{errs: map[string]error{"b": full}}

	got, err := fetch(cfg, h)

	if !errors.Is(err, full) || got != (gmail.Result{Handled: 1}) {
		t.Fatalf("result = %+v, %v", got, err)
	}
	if ids := h.ids(); !slices.Equal(ids, []string{"a", "b"}) {
		t.Fatalf("handed over %v, want nothing after the stop", ids)
	}
	h.errs = nil
	if got, err = fetch(cfg, h); err != nil || got != (gmail.Result{Handled: 2, Known: 1}) {
		t.Fatalf("next result = %+v, %v", got, err)
	}
	if ids := h.ids(); !slices.Equal(ids, []string{"b", "c"}) {
		t.Fatalf("handed over %v next", ids)
	}
}

func TestErrStopKeepsEarlierFailures(t *testing.T) {
	t.Parallel()
	cfg := config(t, mailFake(t, "a", "b"))
	boom := errors.New("boom")

	got, err := fetch(cfg, &handler{errs: map[string]error{"a": boom, "b": gmail.ErrStop}})

	if !errors.Is(err, boom) || !errors.Is(err, gmail.ErrStop) || got != (gmail.Result{Failed: 1}) {
		t.Fatalf("result = %+v, %v", got, err)
	}
}

// An error that is not about the end of the context is a failure of its own.
func TestAHandlerFailingAsTheContextEndsIsAFailure(t *testing.T) {
	t.Parallel()
	cfg := config(t, mailFake(t, "a", "b"))
	ctx, cancel := context.WithCancel(t.Context())
	boom := errors.New("boom")

	got, err := cfg.fetch(ctx, bills, func(context.Context, gmail.Message) error {
		cancel()
		return boom
	})

	if !errors.Is(err, boom) || !errors.Is(err, context.Canceled) || got != (gmail.Result{Failed: 1}) {
		t.Fatalf("result = %+v, %v", got, err)
	}
}

func TestFetchReportsANetworkFailure(t *testing.T) {
	t.Parallel()
	cfg := config(t, mailFake(t, "a"))
	cfg.Transport = offline{}

	got, err := fetch(cfg, &handler{})

	if !errors.Is(err, errOffline) || errors.Is(err, gmail.ErrReauthorize) || got != (gmail.Result{}) {
		t.Fatalf("result = %+v, %v", got, err)
	}
}

func TestFetchStopsWhenTheJournalCannotBeWritten(t *testing.T) {
	t.Parallel()
	cfg := config(t, mailFake(t, "a", "b"))
	h := &handler{}

	got, err := gmail.FetchWithBrokenJournal(t.Context(), cfg.client(t), "Bills", h.handle)

	if !errors.Is(err, gmail.ErrState) || !strings.Contains(err.Error(), "write journal") || len(h.got) != 1 || got != (gmail.Result{}) {
		t.Fatalf("result = %+v, %v after %d messages", got, err, len(h.got))
	}
}

// Without the record of rate limits no further request may be sent.
func TestFetchStopsWhenTheRateLimitRecordFails(t *testing.T) {
	t.Parallel()
	cfg := config(t, mailFake(t, "a", "b", "c"))

	got, err := cfg.fetch(t.Context(), bills, func(context.Context, gmail.Message) error {
		return os.Mkdir(filepath.Join(cfg.StateDir, "ratelimit.json"), 0o700)
	})

	if !errors.Is(err, gmail.ErrState) || !strings.Contains(err.Error(), "rate limit record") || got != (gmail.Result{Handled: 1}) {
		t.Fatalf("result = %+v, %v", got, err)
	}
}

// The label ID names files in StateDir.
func TestFetchRefusesAnUnsafeLabelID(t *testing.T) {
	t.Parallel()
	fake := gmailtest.New(t, gmailtest.Label{ID: "../evil", Name: "Bills"})

	_, err := fetch(config(t, fake), &handler{})

	if err == nil || !strings.Contains(err.Error(), "label id") {
		t.Fatalf("error = %v", err)
	}
}
