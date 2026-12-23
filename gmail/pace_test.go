package gmail_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/burka/gogmail/gmail"
)

// spending records when a download was requested.
type spending struct {
	next http.RoundTripper
	at   []time.Time
}

func (s *spending) RoundTrip(req *http.Request) (*http.Response, error) {
	if strings.Contains(req.URL.Path, "/messages/") {
		s.at = append(s.at, time.Now())
	}
	return s.next.RoundTrip(req)
}

// busiestMinute returns the most quota units spent within any minute.
func (s *spending) busiestMinute() int {
	const unitsPerDownload = 60
	most := 0
	for i := range s.at {
		spent := 0
		for _, at := range s.at[i:] {
			if at.Sub(s.at[i]) < time.Minute {
				spent += unitsPerDownload
			}
		}
		most = max(most, spent)
	}
	return most
}

func TestDownloadsStayWithinTheQuotaPerMinute(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var ids []string
		for i := range 150 {
			ids = append(ids, fmt.Sprintf("m%d", i))
		}
		fake := mailFake(t, ids[:10]...)
		cfg := config(t, fake)
		recorded := &spending{next: cfg.Transport}
		cfg.Transport = recorded
		client := cfg.client(t)
		start := time.Now()
		if _, err := client.Fetch(t.Context(), bills, ignore); err != nil {
			t.Fatal(err)
		}
		if took := time.Since(start); took != 0 {
			t.Errorf("a few messages took %v, want no pause", took)
		}
		// An idle hour must not save up for a larger burst.
		time.Sleep(time.Hour)
		addMail(fake, ids[10:]...)

		if _, err := client.Fetch(t.Context(), bills, ignore); err != nil {
			t.Fatal(err)
		}

		if len(recorded.at) != len(ids) {
			t.Fatalf("%d downloads, want %d", len(recorded.at), len(ids))
		}
		if got := recorded.busiestMinute(); got > 6000 || got < 5000 {
			t.Errorf("busiest minute spent %d units, want most of the 6000 allowed", got)
		}
	})
}

// Each kind of request costs its share of the 1000 units at once and 5000 per
// minute that follow.
func TestEveryRequestIsPacedByItsCost(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		units int
		send  func(context.Context, *gmail.Client, reading) error
	}{
		{"labels.list", 1, func(ctx context.Context, c *gmail.Client, _ reading) error {
			_, err := gmail.OpenLabel(c, ctx, "Bills")
			return err
		}},
		{"messages.list", 5, func(ctx context.Context, _ *gmail.Client, r reading) error {
			_, err := gmail.ListLabeled(r, ctx)
			return err
		}},
		{"messages.get", 60, func(ctx context.Context, _ *gmail.Client, r reading) error {
			_, err := gmail.Raw(r, ctx, "a")
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			inBubble(t, func(t *testing.T, a account) {
				client := a.cfg.client(t)
				label, err := gmail.OpenLabel(client, t.Context(), "Bills")
				if err != nil {
					t.Fatal(err)
				}
				start := time.Now()
				for range 6000 / tc.units {
					if err := tc.send(t.Context(), client, label); err != nil {
						t.Fatal(err)
					}
				}
				if took := time.Since(start).Round(time.Second); took != time.Minute {
					t.Errorf("6000 units took %v, want a minute", took)
				}
			})
		})
	}
}

func TestACancelledWaitCostsNothing(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var ids []string
		for i := range 100 {
			ids = append(ids, fmt.Sprintf("m%d", i))
		}
		client := config(t, mailFake(t, ids...)).client(t)
		reader, err := gmail.OpenLabel(client, t.Context(), "Bills")
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		var running sync.WaitGroup
		for _, id := range ids {
			running.Go(func() { _, _ = gmail.Raw(reader, ctx, id) })
		}
		running.Wait()
		start := time.Now()

		if _, err := gmail.Raw(reader, t.Context(), "m0"); err != nil {
			t.Fatal(err)
		}

		if waited := time.Since(start); waited > time.Second {
			t.Errorf("waited %v, want only the units of requests that were sent to count", waited)
		}
	})
}
