package gmail_test

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/burka/gogmail/gmail"
)

// Ask for consent once and keep the result. Not run: it talks to Google.
func ExampleAuthorize() {
	id, secret, err := gmail.ReadClientSecretFile("client_secret.json")
	if err != nil {
		log.Fatal(err)
	}
	// Do not wait forever for an abandoned browser tab.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	credentials, err := gmail.Authorize(ctx, gmail.AuthOptions{
		ClientID:     id,
		ClientSecret: secret,
		ShowURL: func(url string) error {
			_, err := fmt.Println("Open in a browser on this machine:", url)
			return err
		},
	})
	if err != nil {
		log.Print(err)
		return
	}
	if err := credentials.Save("/etc/myapp/gmail.json"); err != nil {
		log.Print(err)
	}
}

// Fetch new mail once; run it again whenever it suits. Not run: it talks to
// Google.
func ExampleClient_Fetch() {
	credentials, err := gmail.LoadCredentials("/etc/myapp/gmail.json")
	if err != nil {
		log.Fatal(err)
	}
	client, err := gmail.NewClient(credentials, gmail.Options{StateDir: "/var/lib/myapp/gmail"})
	if err != nil {
		log.Fatal(err)
	}

	query := gmail.Query{Label: "Bills", Since: time.Now().AddDate(0, -1, 0)}
	result, err := client.Fetch(context.Background(), query,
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
