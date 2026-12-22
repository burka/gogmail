package gmail_test

import (
	"context"
	"errors"
	"log"
	"os"
	"time"

	"github.com/burka/gogmail/gmail"
)

// Use the authorization saved by `gogmail auth`, with the application's own
// state directory. Not run: it talks to Google.
func ExampleFetch() {
	configDir, err := gmail.ConfigDir(os.Getenv)
	if err != nil {
		log.Fatal(err)
	}
	cfg, err := gmail.LoadConfig(configDir)
	if err != nil {
		log.Fatal(err)
	}
	cfg.StateDir = "/var/lib/myapp/gmail"

	query := gmail.Query{Label: "Bills", Since: time.Now().AddDate(0, -1, 0)}
	result, err := gmail.Fetch(context.Background(), cfg, query,
		func(ctx context.Context, m gmail.Message) error {
			// Returning nil marks the message as handled.
			return store(ctx, m.ID, m.Raw)
		})
	var limited *gmail.RateLimitError
	switch {
	case errors.As(err, &limited):
		log.Printf("try again after %s", limited.Until)
	case errors.Is(err, gmail.ErrReauthorize):
		log.Print("authorize again")
	case err != nil && !errors.Is(err, gmail.ErrBusy):
		log.Print(err)
	}
	log.Printf("%d handled, %d failed", result.Handled, result.Failed)
}

func store(context.Context, string, []byte) error { return nil }
