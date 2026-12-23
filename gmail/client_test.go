package gmail_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/burka/gogmail/gmail"
	"github.com/burka/gogmail/gmail/gmailtest"
)

func ignore(context.Context, gmail.Message) error { return nil }

func TestTheAccessTokenIsReusedUntilItExpires(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fake := mailFake(t, "a")
		client := config(t, fake).client(t)
		for _, step := range []struct {
			later time.Duration
			calls int
		}{{0, 1}, {time.Minute, 1}, {time.Hour, 2}} {
			time.Sleep(step.later)
			if _, err := client.Fetch(t.Context(), bills, ignore); err != nil {
				t.Fatal(err)
			}
			if got := tokenCalls(fake); got != step.calls {
				t.Fatalf("%d token requests after another %v, want %d", got, step.later, step.calls)
			}
		}
	})
}

// Google can revoke an access token before it expires.
func TestARefusedAccessTokenIsReplacedOnce(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name            string
		refused, tokens int
		want            error
	}{
		{"new token works", 1, 2, nil},
		{"new token is refused too", 2, 2, gmail.ErrReauthorize},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fake := mailFake(t, "a")
			cfg := config(t, fake)
			refusals := 0
			cfg.Transport = apiOnly{fake, roundTrip(func(req *http.Request) (*http.Response, error) {
				if refusals > 0 {
					refusals--
					return &http.Response{StatusCode: http.StatusUnauthorized, Body: http.NoBody}, nil
				}
				return fake.RoundTrip(req)
			})}
			client := cfg.client(t)
			if _, err := client.Fetch(t.Context(), bills, ignore); err != nil {
				t.Fatal(err)
			}
			addMail(fake, "b")
			refusals = tc.refused

			got, err := client.Fetch(t.Context(), bills, ignore)

			if !errors.Is(err, tc.want) || (err == nil && got.Handled != 1) {
				t.Errorf("result = %+v, %v, want error %v", got, err, tc.want)
			}
			if calls := tokenCalls(fake); calls != tc.tokens {
				t.Errorf("%d token requests, want %d", calls, tc.tokens)
			}
			if _, err := client.Fetch(t.Context(), bills, ignore); err != nil {
				t.Errorf("afterwards: %v", err)
			}
		})
	}
}

func TestADeletedStateDirIsCreatedAgain(t *testing.T) {
	t.Parallel()
	cfg := config(t, mailFake(t, "a"))
	client := cfg.client(t)
	if err := os.RemoveAll(cfg.StateDir); err != nil {
		t.Fatal(err)
	}

	got, err := client.Fetch(t.Context(), bills, ignore)

	if err != nil || got.Handled != 1 {
		t.Fatalf("result = %+v, %v", got, err)
	}
}

func TestConcurrentFetchesShareTheTokenAndThePace(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const labels, messages = 4, 25
		var all []gmailtest.Label
		for l := range labels {
			id := fmt.Sprintf("L%d", l)
			all = append(all, gmailtest.Label{ID: id, Name: id})
		}
		fake := gmailtest.New(t, all...)
		for i := range labels * messages {
			id := all[i%labels].ID
			fake.Add(gmailtest.Message{ID: fmt.Sprintf("m%d", i), LabelIDs: []string{id}, Raw: []byte("x")})
		}
		client := config(t, fake).client(t)
		start := time.Now()
		var running sync.WaitGroup
		for l := range labels {
			running.Go(func() {
				got, err := client.Fetch(t.Context(), gmail.Query{Label: fmt.Sprintf("L%d", l)}, ignore)
				if err != nil || got.Handled != messages {
					t.Errorf("label %d: %+v, %v", l, got, err)
				}
			})
		}
		running.Wait()

		if got := tokenCalls(fake); got != 1 {
			t.Errorf("%d token requests, want one", got)
		}
		// As long as one Fetch of all 100 messages would take.
		if took := time.Since(start).Round(time.Minute); took != time.Minute {
			t.Errorf("took %v, want about a minute", took)
		}
	})
}

// stalling holds every token request until its context ends.
type stalling struct{ next http.RoundTripper }

func (s stalling) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Path != "/token" {
		return s.next.RoundTrip(req)
	}
	<-req.Context().Done()
	return nil, req.Context().Err()
}

func TestEachFetchFollowsItsOwnContextWhileTheTokenIsRefreshed(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		cfg := config(t, mailFake(t, "a"))
		cfg.Transport = stalling{cfg.Transport}
		client := cfg.client(t)
		start := time.Now()
		var running sync.WaitGroup
		fetchFor := func(patience time.Duration) {
			running.Go(func() {
				ctx, cancel := context.WithTimeout(t.Context(), patience)
				defer cancel()
				_, err := client.Fetch(ctx, bills, ignore)
				if took := time.Since(start); !errors.Is(err, context.DeadlineExceeded) || took != patience {
					t.Errorf("error = %v after %v, want the end of its context after %v", err, took, patience)
				}
			})
		}

		fetchFor(2 * time.Minute) // refreshes the token
		synctest.Wait()
		fetchFor(time.Minute) // waits for it
		running.Wait()
	})
}

func TestPacingEndsWithTheContext(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var ids []string
		for i := range 100 {
			ids = append(ids, fmt.Sprintf("m%d", i))
		}
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		start := time.Now()

		got, err := config(t, mailFake(t, ids...)).fetch(ctx, bills, ignore)

		if !errors.Is(err, context.DeadlineExceeded) || got.Failed != 0 || time.Since(start) != 30*time.Second {
			t.Fatalf("result = %+v, %v after %v", got, err, time.Since(start))
		}
	})
}

func TestAnUnusableStateDirIsAnErrState(t *testing.T) {
	t.Parallel()
	cfg := config(t, mailFake(t))
	file := filepath.Join(cfg.StateDir, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.StateDir = filepath.Join(file, "below")

	if _, err := gmail.NewClient(cfg.Credentials, cfg.Options); !errors.Is(err, gmail.ErrState) || !strings.Contains(err.Error(), file) {
		t.Fatalf("error = %v, want ErrState naming the path", err)
	}
}

func TestAClientPrintsNoCredentials(t *testing.T) {
	t.Parallel()
	cfg := config(t, mailFake(t))
	cfg.ClientSecret, cfg.RefreshToken = topSecret, topRefresh

	for way, out := range printed(cfg.client(t)) {
		if strings.Contains(out, topSecret) || strings.Contains(out, topRefresh) {
			t.Errorf("%s leaks: %s", way, out)
		}
	}
}
