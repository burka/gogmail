package gmail_test

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gofrs/flock"

	"github.com/burka/gogmail/gmail"
	"github.com/burka/gogmail/gmail/gmailtest"
)

// account is one account with a message "a" under the label Bills.
type account struct {
	fake *gmailtest.Server
	cfg  settings
}

// inBubble runs test with an account in a bubble of fake time.
func inBubble(t *testing.T, test func(*testing.T, account)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		fake := mailFake(t, "a")
		test(t, account{fake, config(t, fake)})
	})
}

// bubbleStart is when every bubble begins.
var bubbleStart = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)

func (a account) reader(t *testing.T) reading {
	t.Helper()
	reader, err := a.cfg.open(t.Context(), "Bills")
	if err != nil {
		t.Fatalf("open label: %v", err)
	}
	return reader
}

func (a account) record() string { return filepath.Join(a.cfg.StateDir, "ratelimit.json") }

// waitOf is how long the rate limit error asks to wait.
func waitOf(t *testing.T, err error) time.Duration {
	t.Helper()
	var limited *gmail.RateLimitError
	if !errors.As(err, &limited) {
		t.Fatalf("error = %v, want a rate limit", err)
	}
	return time.Until(limited.Until)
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
		{"429 date", "", bubbleStart.Add(3 * time.Hour).Format(http.TimeFormat), 429, 3 * time.Hour},
		{"429 garbage header", "", "soon", 429, time.Minute},
		{"429 zero seconds", "", "0", 429, time.Minute},
		{"429 negative seconds", "", "-5", 429, time.Minute},
		{"429 past date", "", bubbleStart.Add(-time.Hour).Format(http.TimeFormat), 429, time.Minute},
		{"429 huge seconds is capped", "", "99999999999", 429, 24 * time.Hour},
		{"429 seconds beyond any integer is capped", "", "999999999999999999999999", 429, 24 * time.Hour},
		{"429 negative beyond any integer", "", "-999999999999999999999999", 429, time.Minute},
		{"429 far date is capped", "", bubbleStart.AddDate(1, 0, 0).Format(http.TimeFormat), 429, 24 * time.Hour},
		{"403 rate limit", reason("rateLimitExceeded"), "", 403, time.Minute},
		{"403 user rate limit", reason("userRateLimitExceeded"), "", 403, time.Minute},
		{"403 daily limit", reason("dailyLimitExceeded"), "", 403, time.Minute},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			inBubble(t, func(t *testing.T, a account) {
				reader := a.reader(t)
				a.fake.Respond(gmailtest.ListMessages, gmailtest.Response{Status: tc.status, RetryAfter: tc.retryAfter, Body: tc.body})

				_, err := gmail.ListLabeled(reader, t.Context())

				if got := waitOf(t, err); got != tc.want {
					t.Fatalf("wait = %v, want %v", got, tc.want)
				}
				if !strings.Contains(err.Error(), "next request allowed") || !strings.Contains(err.Error(), "gmail api answered") {
					t.Errorf("error %q does not say when to try again, or why", err)
				}
				// A restarted process must not call the API either.
				calls := apiCalls(a.fake)
				_, err = a.cfg.open(t.Context(), "Bills")
				waitOf(t, err)
				// No request was made, so there is no answer to report.
				if strings.Contains(err.Error(), "(") {
					t.Errorf("blocked error %q names a cause", err)
				}
				if apiCalls(a.fake) != calls {
					t.Errorf("a blocked request reached the API")
				}
				a.fake.Restore(gmailtest.ListMessages)
				time.Sleep(tc.want)
				if _, err := gmail.ListLabeled(a.reader(t), t.Context()); err != nil {
					t.Fatalf("after waiting: %v", err)
				}
			})
		})
	}
}

func TestBackoffDoublesUpToAnHourAndResetsOnSuccess(t *testing.T) {
	t.Parallel()
	inBubble(t, func(t *testing.T, a account) {
		reader := a.reader(t)
		list := func() error { _, err := gmail.ListLabeled(reader, t.Context()); return err }
		a.fake.Respond(gmailtest.ListMessages, gmailtest.Response{Status: 429})
		for _, minutes := range []int{1, 2, 4, 8, 16, 32, 60, 60} {
			got := waitOf(t, list())
			if got != time.Duration(minutes)*time.Minute {
				t.Fatalf("wait = %v, want %dm", got, minutes)
			}
			time.Sleep(got)
			// Success of another method does not end the backoff series.
			a.reader(t)
		}
		a.fake.Restore(gmailtest.ListMessages)
		if err := list(); err != nil {
			t.Fatal(err)
		}
		a.fake.Respond(gmailtest.ListMessages, gmailtest.Response{Status: 429})

		if got := waitOf(t, list()); got != time.Minute {
			t.Fatalf("wait after success = %v, want 1m", got)
		}
	})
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

type apiOnly struct{ token, api http.RoundTripper }

func (a apiOnly) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Path == "/token" {
		return a.token.RoundTrip(req)
	}
	return a.api.RoundTrip(req)
}

func TestADamagedRateLimitRecordNamesTheNextStep(t *testing.T) {
	t.Parallel()
	inBubble(t, func(t *testing.T, a account) {
		if err := os.WriteFile(a.record(), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}

		_, err := a.cfg.open(t.Context(), "Bills")

		if !errors.Is(err, gmail.ErrState) || !strings.Contains(err.Error(), a.record()) || !strings.Contains(err.Error(), "delete") {
			t.Fatalf("error = %v", err)
		}
		if apiCalls(a.fake) != 0 {
			t.Error("requested without a readable record")
		}
	})
}

// A clock that was ahead when it recorded a rate limit must not block the
// account until its wrong time has come.
func TestAnImpossibleRateLimitRecordDoesNotBlock(t *testing.T) {
	t.Parallel()
	for name, record := range map[string]string{
		"recorded in the future": `{"recorded":"2000-01-01T23:00:00Z","blocked_until":"2000-01-01T23:01:00Z","strikes":1}`,
		"longer than any limit":  `{"recorded":"2000-01-01T00:00:00Z","blocked_until":"2031-01-01T00:00:00Z","strikes":1}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			inBubble(t, func(t *testing.T, a account) {
				if err := os.WriteFile(a.record(), []byte(record), 0o600); err != nil {
					t.Fatal(err)
				}

				if _, err := a.cfg.open(t.Context(), "Bills"); err != nil {
					t.Fatalf("error = %v, want the impossible limit ignored", err)
				}
			})
		})
	}
}

func TestARateLimitErrorWithoutACauseUnwrapsToNil(t *testing.T) {
	t.Parallel()
	if cause := errors.Unwrap(&gmail.RateLimitError{}); cause != nil {
		t.Fatalf("cause = %v, want none", cause)
	}
	if errors.Is(&gmail.RateLimitError{}, gmail.ErrState) {
		t.Error("a rate limit without a cause is an ErrState")
	}
}

func TestOtherForbiddenIsNotARateLimit(t *testing.T) {
	t.Parallel()
	inBubble(t, func(t *testing.T, a account) {
		reader := a.reader(t)
		a.fake.Respond(gmailtest.ListMessages, gmailtest.Response{Status: 403, Body: errorBody(403, "insufficientPermissions", "no")})

		_, err := gmail.ListLabeled(reader, t.Context())

		if err == nil || errors.As(err, new(*gmail.RateLimitError)) {
			t.Fatalf("error = %v, want one that is not a rate limit", err)
		}
		if _, err := os.Stat(a.record()); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("rate limit record: %v, want none", err)
		}
	})
}

// A concurrent request may be answered with a shorter limit than the one that
// another process has recorded meanwhile.
func TestAShorterRateLimitDoesNotEndALongerOne(t *testing.T) {
	t.Parallel()
	inBubble(t, func(t *testing.T, a account) {
		slow, long := a.cfg, a.cfg
		long.Transport = apiOnly{a.fake, limiting("7200")}
		slow.Transport = overtaken{next: a.fake, others: func() { _, _ = long.open(t.Context(), "Bills") }}

		_, err := slow.open(t.Context(), "Bills")

		if got := waitOf(t, err); got != 2*time.Hour {
			t.Fatalf("wait = %v, want the longer limit", got)
		}
	})
}

func TestTheLimitOfTheLongestRetryAfterIsKept(t *testing.T) {
	t.Parallel()
	inBubble(t, func(t *testing.T, a account) {
		a.fake.Respond(gmailtest.ListLabels, gmailtest.Response{Status: 429, RetryAfter: "86400"})
		for range 2 {
			_, err := a.cfg.open(t.Context(), "Bills")
			if got := waitOf(t, err); got != 24*time.Hour {
				t.Fatalf("wait = %v, want 24h", got)
			}
		}
		if calls := apiCalls(a.fake); calls != 1 {
			t.Fatalf("%d requests, want only the one that was refused", calls)
		}
	})
}

// lockRecord keeps others from changing the rate limit record until unlock.
func (a account) lockRecord(t *testing.T) (unlock func()) {
	t.Helper()
	lock := flock.New(filepath.Join(a.cfg.StateDir, "ratelimit.lock"))
	if err := lock.Lock(); err != nil {
		t.Fatal(err)
	}
	return func() { _ = lock.Unlock() }
}

// A process that hangs with the lock must not hang the others.
func TestARateLimitIsReportedThoughTheRecordStaysLocked(t *testing.T) {
	t.Parallel()
	inBubble(t, func(t *testing.T, a account) {
		defer a.lockRecord(t)()
		a.fake.Respond(gmailtest.ListLabels, gmailtest.Response{Status: 429, RetryAfter: "600"})
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()

		_, err := a.cfg.open(ctx, "Bills")

		waitOf(t, err)
		if ctx.Err() != nil || errors.Is(err, gmail.ErrState) || !strings.Contains(err.Error(), "lock rate limit record") {
			t.Fatalf("error = %v, context: %v", err, ctx.Err())
		}
	})
}

func TestWaitingToResetTheRecordEndsWithTheContext(t *testing.T) {
	t.Parallel()
	inBubble(t, func(t *testing.T, a account) {
		if err := os.WriteFile(a.record(), []byte(`{"strikes":1,"method":"labels.list"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		defer a.lockRecord(t)()
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()

		_, err := a.cfg.open(ctx, "Bills")

		if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, gmail.ErrState) {
			t.Fatalf("error = %v, want the end of the context", err)
		}
	})
}

// corrupting damages the rate limit record while a request is under way.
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
	inBubble(t, func(t *testing.T, a account) {
		a.cfg.Transport = corrupting{next: a.cfg.Transport, path: a.record()}
		a.fake.Respond(gmailtest.ListMessages, gmailtest.Response{Status: 429, RetryAfter: "600"})

		_, err := gmail.ListLabeled(a.reader(t), t.Context())

		if got := waitOf(t, err); got != 10*time.Minute || !strings.Contains(err.Error(), "damaged") {
			t.Fatalf("wait = %v, error = %v", got, err)
		}
	})
}

func TestAnActiveRateLimitIsReportedAsNothingElse(t *testing.T) {
	t.Parallel()
	inBubble(t, func(t *testing.T, a account) {
		a.fake.Respond(gmailtest.ListLabels, gmailtest.Response{Status: 429, RetryAfter: "60"})
		_, _ = a.cfg.open(t.Context(), "Bills")

		_, err := a.cfg.open(t.Context(), "Bills")

		if err == nil || !strings.Contains(err.Error(), "labels: gmail rate limit reached") {
			t.Fatalf("error = %v", err)
		}
	})
}

// roundTrip is a transport made of a function.
type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// slowly answers every request after a while, so that others overlap it.
func slowly(next http.RoundTripper) http.RoundTripper {
	return roundTrip(func(req *http.Request) (*http.Response, error) {
		time.Sleep(100 * time.Millisecond)
		return next.RoundTrip(req)
	})
}

func TestConcurrentRequestsMeetOneRateLimitOnce(t *testing.T) {
	t.Parallel()
	for _, limited := range []gmailtest.Request{gmailtest.Token, gmailtest.ListLabels} {
		t.Run(string(limited), func(t *testing.T) {
			t.Parallel()
			inBubble(t, func(t *testing.T, a account) {
				a.cfg.Transport = slowly(a.fake)
				client := a.cfg.client(t)
				a.fake.Respond(limited, gmailtest.Response{Status: 429})
				fetchAll := func() {
					var running sync.WaitGroup
					for range 8 {
						running.Go(func() {
							if _, err := client.Fetch(t.Context(), bills, ignore); !rateLimited(err) {
								t.Errorf("error = %v, want a rate limit", err)
							}
						})
					}
					running.Wait()
				}
				for _, want := range []time.Duration{time.Minute, 2 * time.Minute} {
					start := time.Now()
					fetchAll()
					_, err := client.Fetch(t.Context(), bills, ignore)
					wait := waitOf(t, err)
					if got := (time.Since(start) + wait).Round(time.Second); got != want {
						t.Fatalf("blocked for %v, want %v", got, want)
					}
					time.Sleep(wait)
				}
				if got := tokenCalls(a.fake); limited == gmailtest.Token && got != 2 {
					t.Errorf("%d token requests, want one per rate limit", got)
				}
			})
		})
	}
}

// A request may wait for its turn while another one meets a rate limit.
func TestARequestThatWaitedChecksTheRateLimitAgain(t *testing.T) {
	t.Parallel()
	inBubble(t, func(t *testing.T, a account) {
		reader := a.reader(t)
		for range 17 { // the units that are free at once
			if _, err := gmail.Raw(reader, t.Context(), "a"); err != nil {
				t.Fatal(err)
			}
		}
		calls := apiCalls(a.fake)
		var running sync.WaitGroup
		running.Go(func() {
			_, err := gmail.Raw(reader, t.Context(), "a")
			waitOf(t, err)
		})
		synctest.Wait()
		other := a.cfg
		other.Transport = apiOnly{a.fake, limiting("600")}
		_, err := other.open(t.Context(), "Bills")
		waitOf(t, err)
		running.Wait()
		if got := apiCalls(a.fake); got != calls {
			t.Errorf("%d requests during the rate limit", got-calls)
		}
	})
}

func TestARateLimitIsRecordedThoughTheContextEnds(t *testing.T) {
	t.Parallel()
	for name, lockedFor := range map[string]time.Duration{"record free": 0, "record in use": 50 * time.Millisecond} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			inBubble(t, func(t *testing.T, a account) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				a.fake.Respond(gmailtest.ListLabels, gmailtest.Response{Status: 429, RetryAfter: "3600"})
				ending := a.cfg
				ending.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
					res, err := a.fake.RoundTrip(req)
					if err == nil && res.StatusCode == http.StatusTooManyRequests {
						if lockedFor > 0 {
							time.AfterFunc(lockedFor, a.lockRecord(t))
						}
						cancel()
					}
					return res, err
				})
				_, _ = ending.open(ctx, "Bills")

				_, err := a.cfg.open(t.Context(), "Bills")

				if got := waitOf(t, err).Round(time.Second); got != time.Hour || apiCalls(a.fake) != 1 {
					t.Fatalf("wait = %v after %d requests, want 1h after one", got, apiCalls(a.fake))
				}
			})
		})
	}
}

// A request that began before a rate limit may succeed after it.
func TestALateSuccessKeepsTheStrikesOfANewRateLimit(t *testing.T) {
	t.Parallel()
	inBubble(t, func(t *testing.T, a account) {
		if err := os.WriteFile(a.record(), []byte(`{"strikes":2,"method":"labels.list"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		limited := a.cfg
		limited.Transport = apiOnly{a.fake, limiting("")}
		late := a.cfg
		late.Transport = apiOnly{a.fake, roundTrip(func(req *http.Request) (*http.Response, error) {
			_, err := limited.open(t.Context(), "Bills")
			if got := waitOf(t, err); got != 4*time.Minute {
				t.Errorf("wait = %v, want 4m for the third strike", got)
			}
			return a.fake.RoundTrip(req)
		})}
		if _, err := late.open(t.Context(), "Bills"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(4 * time.Minute)

		_, err := limited.open(t.Context(), "Bills")

		if got := waitOf(t, err); got != 8*time.Minute {
			t.Fatalf("wait = %v, want 8m for the fourth strike", got)
		}
	})
}
