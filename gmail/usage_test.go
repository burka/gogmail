package gmail_test

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gofrs/flock"

	"github.com/burka/gogmail/gmail"
	"github.com/burka/gogmail/gmail/gmailtest"
	"github.com/burka/gogmail/internal/fakeclock"
)

type account struct {
	fake  *gmailtest.Server
	clock *fakeclock.Clock
	cfg   gmail.Config
}

func newAccount(t *testing.T) account {
	t.Helper()
	fake := gmailtest.New(t, wanted)
	fake.Add(gmailtest.Message{ID: "a", LabelIDs: []string{"Label_1"}, Raw: []byte("x")})
	cfg := config(t, fake)
	clock := fakeclock.New()
	cfg.Clock = clock
	return account{fake: fake, clock: clock, cfg: cfg}
}

func (a account) reader(t *testing.T) reading {
	t.Helper()
	reader, err := gmail.NewReader(context.Background(), a.cfg, "Bills")
	if err != nil {
		t.Fatalf("NewReader: %v", err)
	}
	return reader
}

func (a account) usage(t *testing.T) gmail.Usage {
	t.Helper()
	usage, err := gmail.ReadUsage(a.cfg.StateDir)
	if err != nil {
		t.Fatalf("ReadUsage: %v", err)
	}
	return usage
}

// wait is how long the rate limit error asks to wait.
func (a account) wait(t *testing.T, err error) time.Duration {
	t.Helper()
	var limited *gmail.RateLimitError
	if !errors.As(err, &limited) || !errors.Is(err, gmail.ErrRateLimited) {
		t.Fatalf("error = %v, want a rate limit", err)
	}
	return limited.Until.Sub(a.clock.Now())
}

func TestStateDir(t *testing.T) {
	t.Parallel()
	tests := []struct {
		env  map[string]string
		want string
	}{
		{map[string]string{"XDG_STATE_HOME": "/s", "HOME": "/h"}, "/s/gogmail"},
		{map[string]string{"XDG_STATE_HOME": "relative", "HOME": "/h"}, "/h/.local/state/gogmail"},
		{nil, ""},
	}
	for _, tc := range tests {
		got, err := gmail.StateDir(func(k string) string { return tc.env[k] })
		if got != tc.want || (err == nil) != (tc.want != "") {
			t.Errorf("StateDir(%v) = %q, %v", tc.env, got, err)
		}
	}
}

func TestRequestsAreCountedPerMethodAndDay(t *testing.T) {
	t.Parallel()
	a := newAccount(t)
	reader := a.reader(t)
	ctx := context.Background()
	for range 2 {
		if _, err := gmail.ListLabeled(reader, ctx); err != nil {
			t.Fatal(err)
		}
	}
	a.clock.Advance(24 * time.Hour)
	if _, err := gmail.Raw(reader, ctx, "a"); err != nil {
		t.Fatal(err)
	}
	// Failed requests consume quota too.
	_, _ = gmail.Raw(reader, ctx, "deleted")

	days := a.usage(t).Days

	if want := map[string]int{"labels.list": 1, "messages.list": 2}; !maps.Equal(days["2026-03-10"], want) {
		t.Errorf("first day = %v, want %v", days["2026-03-10"], want)
	}
	if want := map[string]int{"messages.get": 2}; !maps.Equal(days["2026-03-11"], want) {
		t.Errorf("second day = %v, want %v", days["2026-03-11"], want)
	}
	entries, err := os.ReadDir(a.cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		info, err := os.Stat(filepath.Join(a.cfg.StateDir, e.Name()))
		if err != nil || info.Mode().Perm() != 0o600 || strings.Contains(e.Name(), ".tmp-") {
			t.Errorf("state file %s: %v; want 0600 and no leftovers", e.Name(), err)
		}
	}
}

func TestConcurrentReadersLoseNoCounts(t *testing.T) {
	t.Parallel()
	a := newAccount(t)
	var group sync.WaitGroup
	for range 4 {
		reader := a.reader(t)
		group.Go(func() {
			for range 5 {
				if _, err := gmail.ListLabeled(reader, context.Background()); err != nil {
					t.Error(err)
				}
			}
		})
	}
	group.Wait()

	if got := a.usage(t).Days["2026-03-10"]["messages.list"]; got != 20 {
		t.Fatalf("messages.list = %d, want 20", got)
	}
}

func TestRateLimitResponsesStopAllRequests(t *testing.T) {
	t.Parallel()
	reason := func(r string) string { return errorBody(403, r, "slow down") }
	tests := []struct {
		name, body, retryAfter string
		status                 int
		want                   time.Duration
	}{
		{"429 without header", "", "", 429, time.Minute},
		{"429 seconds", "", "120", 429, 2 * time.Minute},
		{"429 date", "", fakeclock.Start.Add(3 * time.Hour).Format(http.TimeFormat), 429, 3 * time.Hour},
		{"429 garbage header", "", "soon", 429, time.Minute},
		{"429 zero seconds", "", "0", 429, time.Minute},
		{"429 negative seconds", "", "-5", 429, time.Minute},
		{"429 past date", "", fakeclock.Start.Add(-time.Hour).Format(http.TimeFormat), 429, time.Minute},
		{"429 huge seconds is capped", "", "99999999999", 429, 24 * time.Hour},
		{"429 seconds beyond any integer is capped", "", "999999999999999999999999", 429, 24 * time.Hour},
		{"429 negative beyond any integer", "", "-999999999999999999999999", 429, time.Minute},
		{"429 far date is capped", "", fakeclock.Start.AddDate(1, 0, 0).Format(http.TimeFormat), 429, 24 * time.Hour},
		{"403 rate limit", reason("rateLimitExceeded"), "", 403, time.Minute},
		{"403 user rate limit", reason("userRateLimitExceeded"), "", 403, time.Minute},
		{"403 daily limit", reason("dailyLimitExceeded"), "", 403, time.Minute},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := newAccount(t)
			reader := a.reader(t)
			a.fake.Respond(gmailtest.ListMessages, gmailtest.Response{Status: tc.status, RetryAfter: tc.retryAfter, Body: tc.body})

			_, err := gmail.ListLabeled(reader, context.Background())

			if got := a.wait(t, err); got != tc.want {
				t.Fatalf("wait = %v, want %v", got, tc.want)
			}
			if !strings.Contains(err.Error(), "next request allowed") || !strings.Contains(err.Error(), "gmail api answered") {
				t.Errorf("error %q does not say when to try again, or why", err)
			}
			// A restarted process must not call the API either.
			calls := apiCalls(a.fake)
			_, err = gmail.NewReader(context.Background(), a.cfg, "Bills")
			a.wait(t, err)
			// No request was made, so there is no answer to report.
			if strings.Contains(err.Error(), "(") {
				t.Errorf("blocked error %q names a cause", err)
			}
			if apiCalls(a.fake) != calls {
				t.Errorf("a blocked request reached the API")
			}
			a.fake.Restore(gmailtest.ListMessages)
			a.clock.Advance(tc.want)
			if _, err := gmail.ListLabeled(a.reader(t), context.Background()); err != nil {
				t.Fatalf("after waiting: %v", err)
			}
		})
	}
}

func TestOtherForbiddenIsNotARateLimit(t *testing.T) {
	t.Parallel()
	a := newAccount(t)
	reader := a.reader(t)
	a.fake.Respond(gmailtest.ListMessages, gmailtest.Response{Status: 403, Body: errorBody(403, "domainPolicy", "not allowed")})

	_, err := gmail.ListLabeled(reader, context.Background())

	if err == nil || errors.Is(err, gmail.ErrRateLimited) || !a.usage(t).NotBefore.IsZero() {
		t.Fatalf("error = %v, want a plain error", err)
	}
}

func TestBackoffDoublesUpToAnHourAndResetsOnSuccess(t *testing.T) {
	t.Parallel()
	a := newAccount(t)
	reader := a.reader(t)
	list := func() error { _, err := gmail.ListLabeled(reader, context.Background()); return err }
	a.fake.Respond(gmailtest.ListMessages, gmailtest.Response{Status: 429})
	for _, minutes := range []int{1, 2, 4, 8, 16, 32, 60, 60} {
		got := a.wait(t, list())
		if got != time.Duration(minutes)*time.Minute {
			t.Fatalf("wait = %v, want %dm", got, minutes)
		}
		a.clock.Advance(got)
		// Success of another method does not end the backoff series.
		a.reader(t)
	}
	a.fake.Restore(gmailtest.ListMessages)
	if err := list(); err != nil {
		t.Fatal(err)
	}
	a.fake.Respond(gmailtest.ListMessages, gmailtest.Response{Status: 429})

	if got := a.wait(t, list()); got != time.Minute {
		t.Fatalf("wait after success = %v, want 1m", got)
	}
}

// overtaken answers with a short rate limit after another request of the same
// account has met a long one.
type overtaken struct {
	next   http.RoundTripper
	others func()
}

func (o overtaken) RoundTrip(req *http.Request) (*http.Response, error) {
	if !strings.HasSuffix(req.URL.Path, "/labels") {
		return o.next.RoundTrip(req)
	}
	o.others()
	return tooMany("60"), nil
}

func tooMany(retryAfter string) *http.Response {
	return &http.Response{StatusCode: http.StatusTooManyRequests, Body: http.NoBody,
		Header: http.Header{"Retry-After": {retryAfter}}}
}

type limiting string

func (l limiting) RoundTrip(*http.Request) (*http.Response, error) { return tooMany(string(l)), nil }

func TestAShorterRateLimitDoesNotEndALongerOne(t *testing.T) {
	t.Parallel()
	a := newAccount(t)
	other := a.cfg
	// The token request has to reach the fake.
	other.Transport = apiOnly{token: a.cfg.Transport, api: limiting("3600")}
	a.cfg.Transport = overtaken{next: a.cfg.Transport, others: func() {
		_, _ = gmail.NewReader(context.Background(), other, "Bills")
	}}

	_, err := gmail.NewReader(context.Background(), a.cfg, "Bills")

	if got := a.wait(t, err); got != time.Hour {
		t.Fatalf("wait = %v, want the longer limit", got)
	}
	if got := a.usage(t).NotBefore; !got.Equal(fakeclock.Start.Add(time.Hour)) {
		t.Fatalf("NotBefore = %v", got)
	}
}

type apiOnly struct{ token, api http.RoundTripper }

func (a apiOnly) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Path == "/token" {
		return a.token.RoundTrip(req)
	}
	return a.api.RoundTrip(req)
}

// spending records when each API request left and what it costs.
type spending struct {
	next  http.RoundTripper
	clock *fakeclock.Clock

	at    []time.Time
	units []int
}

func (s *spending) RoundTrip(req *http.Request) (*http.Response, error) {
	if path, ok := strings.CutPrefix(req.URL.Path, "/gmail/v1/users/me/"); ok {
		// https://developers.google.com/workspace/gmail/api/reference/quota
		units := 60 // messages.get
		switch path {
		case "labels":
			units = 1
		case "messages":
			units = 5
		}
		s.at, s.units = append(s.at, s.clock.Now()), append(s.units, units)
	}
	return s.next.RoundTrip(req)
}

// busiestMinute is the most units spent within any 60 seconds.
func (s *spending) busiestMinute() (most int) {
	for first := range s.at {
		sum := 0
		for i := first; i < len(s.at) && s.at[i].Sub(s.at[first]) < time.Minute; i++ {
			sum += s.units[i]
		}
		most = max(most, sum)
	}
	return most
}

// Gmail allows 6,000 quota units per user per minute.
func TestDownloadsStayWithinThePerMinuteQuota(t *testing.T) {
	t.Parallel()
	a := newAccount(t)
	spent := &spending{next: a.cfg.Transport, clock: a.clock}
	a.cfg.Transport = spent
	reader := a.reader(t)
	download := func(n int) time.Duration {
		for range n {
			if _, err := gmail.Raw(reader, context.Background(), "a"); err != nil {
				t.Fatal(err)
			}
		}
		return a.clock.Now().Sub(fakeclock.Start)
	}

	if got := download(10); got != 0 {
		t.Fatalf("10 messages took %v, want no pause for a small batch", got)
	}
	// An idle spell must not earn a second burst.
	a.clock.Advance(time.Hour)
	// 300 messages are 18,000 units: three minutes' worth.
	if got := download(300) - time.Hour; got < 2*time.Minute || got > 4*time.Minute {
		t.Fatalf("300 messages took %v", got)
	}
	if got := spent.busiestMinute(); got > 6000 {
		t.Fatalf("%d quota units within one minute, want at most 6000", got)
	}
}

func TestCorruptUsageFileNamesTheNextStep(t *testing.T) {
	t.Parallel()
	a := newAccount(t)
	path := filepath.Join(a.cfg.StateDir, "usage.json")
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := gmail.NewReader(context.Background(), a.cfg, "Bills")

	if err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "delete") {
		t.Fatalf("error = %v", err)
	}
	if apiCalls(a.fake) != 0 {
		t.Error("requested without a readable record")
	}
}

func TestAClockSetBackDoesNotStallTheReader(t *testing.T) {
	t.Parallel()
	a := newAccount(t)
	a.reader(t)
	a.clock.Advance(-24 * time.Hour)
	before := a.clock.Now()

	a.reader(t)

	if waited := a.clock.Now().Sub(before); waited != 0 {
		t.Fatalf("waited %v after the clock was set back", waited)
	}
}

func TestARateLimitRecordedByAClockFarAheadDoesNotBlock(t *testing.T) {
	t.Parallel()
	a := newAccount(t)
	a.clock.Advance(10 * 365 * 24 * time.Hour)
	a.fake.Respond(gmailtest.ListLabels, gmailtest.Response{Status: 429, RetryAfter: "60"})
	if _, err := gmail.NewReader(t.Context(), a.cfg, "Bills"); !errors.Is(err, gmail.ErrRateLimited) {
		t.Fatalf("error = %v, want a rate limit", err)
	}
	a.clock.Advance(-10 * 365 * 24 * time.Hour)

	// The next answer counts, not the nonsense on record.
	_, err := gmail.NewReader(t.Context(), a.cfg, "Bills")
	if got := a.wait(t, err); got != time.Minute {
		t.Fatalf("wait = %v, want the 1m Gmail asked for", got)
	}
}

func TestTheLimitOfTheLongestRetryAfterIsKept(t *testing.T) {
	t.Parallel()
	a := newAccount(t)
	a.fake.Respond(gmailtest.ListLabels, gmailtest.Response{Status: 429, RetryAfter: "86400"})
	for range 2 {
		_, err := gmail.NewReader(t.Context(), a.cfg, "Bills")
		if got := a.wait(t, err); got != 24*time.Hour {
			t.Fatalf("wait = %v, want 24h", got)
		}
	}
	if calls := apiCalls(a.fake); calls != 1 {
		t.Fatalf("%d requests, want only the one that was refused", calls)
	}
}

func TestWaitingForTheRecordEndsWithTheContext(t *testing.T) {
	t.Parallel()
	a := newAccount(t)
	lock := flock.New(filepath.Join(a.cfg.StateDir, "usage.lock"))
	if err := lock.Lock(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Unlock() }()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()

		if _, err := gmail.NewReader(ctx, a.cfg, "Bills"); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %v, want the end of the context", err)
		}
	})
}

// A nil element would crash whoever walks the error tree.
func TestARateLimitErrorWithoutACauseUnwrapsToNoNil(t *testing.T) {
	t.Parallel()
	err := &gmail.RateLimitError{Until: fakeclock.Start}
	if slices.Contains(err.Unwrap(), nil) {
		t.Fatalf("Unwrap() = %v", err.Unwrap())
	}
}

// corrupting damages the usage file while a request is under way.
type corrupting struct {
	next http.RoundTripper
	path string
}

func (c corrupting) RoundTrip(req *http.Request) (*http.Response, error) {
	if strings.HasSuffix(req.URL.Path, "/messages") {
		if err := os.WriteFile(c.path, []byte("{"), 0o600); err != nil {
			return nil, err
		}
	}
	return c.next.RoundTrip(req)
}

func TestARateLimitThatCannotBeRecordedIsStillOne(t *testing.T) {
	t.Parallel()
	a := newAccount(t)
	a.cfg.Transport = corrupting{next: a.cfg.Transport, path: filepath.Join(a.cfg.StateDir, "usage.json")}
	a.fake.Respond(gmailtest.ListMessages, gmailtest.Response{Status: 429, RetryAfter: "600"})

	_, err := gmail.ListLabeled(a.reader(t), context.Background())

	if got := a.wait(t, err); got != 10*time.Minute || !strings.Contains(err.Error(), "damaged") {
		t.Fatalf("wait = %v, error = %v", got, err)
	}
}

func TestAUsageFileWithoutDaysIsUsable(t *testing.T) {
	t.Parallel()
	a := newAccount(t)
	if err := os.WriteFile(filepath.Join(a.cfg.StateDir, "usage.json"), []byte(`{"days":null}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if usage := a.usage(t); usage.Days == nil {
		t.Error("ReadUsage gave no map")
	}
	a.reader(t)
}

func TestUsageKeepsThirtyOneDays(t *testing.T) {
	t.Parallel()
	a := newAccount(t)
	for range 40 {
		a.reader(t)
		a.clock.Advance(24 * time.Hour)
	}

	days := a.usage(t).Days

	// Requests ran from 2026-03-10 to 2026-04-18.
	if len(days) != 31 || days["2026-03-18"] != nil || days["2026-03-19"] == nil || days["2026-04-18"] == nil {
		t.Fatalf("%d days kept: %v", len(days), days)
	}
}

func TestDownloadEstimate(t *testing.T) {
	t.Parallel()
	// 1000 units pass at once, the rest at 5000 per minute.
	for messages, want := range map[int]time.Duration{0: 0, 16: 0, 100: time.Minute, 1000: 708 * time.Second} {
		if got := gmail.DownloadEstimate(messages); got != want {
			t.Errorf("DownloadEstimate(%d) = %v, want %v", messages, got, want)
		}
	}
}

func TestAnActiveRateLimitIsReportedAsNothingElse(t *testing.T) {
	t.Parallel()
	a := newAccount(t)
	a.fake.Respond(gmailtest.ListLabels, gmailtest.Response{Status: 429, RetryAfter: "60"})
	_, _ = gmail.NewReader(context.Background(), a.cfg, "Bills")

	_, err := gmail.NewReader(context.Background(), a.cfg, "Bills")

	if err == nil || !strings.Contains(err.Error(), "labels: gmail rate limit reached") {
		t.Fatalf("error = %v", err)
	}
}
