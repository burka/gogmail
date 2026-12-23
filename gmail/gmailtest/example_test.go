package gmailtest_test

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"testing"

	"github.com/burka/gogmail/gmail"
	"github.com/burka/gogmail/gmail/gmailtest"
)

// importBills is the code of the application under test.
func importBills(ctx context.Context, client *gmail.Client) (bills []string, err error) {
	_, err = client.Fetch(ctx, gmail.Query{Label: "Bills"},
		func(_ context.Context, m gmail.Message) error {
			bills = append(bills, string(m.Raw))
			return nil
		})
	return bills, err
}

// Test an application's fetch, first of a new message and then during a rate
// limit.
func Example() {
	t := new(testing.T)                           // in a test, its own t
	stateDir, err := os.MkdirTemp("", "example-") // in a test, t.TempDir()
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(stateDir) }()

	server := gmailtest.New(t, gmailtest.Label{ID: "Label_1", Name: "Bills"})
	server.Add(gmailtest.Message{ID: "a", LabelIDs: []string{"Label_1"}, Raw: []byte("Subject: March")})
	client, err := gmail.NewClient(gmail.Credentials{
		ClientID:     gmailtest.ClientID,
		ClientSecret: gmailtest.ClientSecret,
		RefreshToken: gmailtest.RefreshToken,
	}, gmail.Options{StateDir: stateDir, Transport: server})
	if err != nil {
		log.Print(err)
		return
	}

	bills, err := importBills(context.Background(), client)
	fmt.Println(bills, err)

	server.Respond(gmailtest.ListMessages, gmailtest.Response{Status: 429, RetryAfter: "600"})
	_, err = importBills(context.Background(), client)
	var limited *gmail.RateLimitError
	fmt.Println(errors.As(err, &limited))

	for _, request := range server.Requests() {
		fmt.Println(request)
	}
	// Output:
	// [Subject: March] <nil>
	// true
	// token
	// labels.list
	// messages.list
	// messages.get a
	// labels.list
	// messages.list
}
