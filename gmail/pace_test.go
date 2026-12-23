package gmail_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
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
