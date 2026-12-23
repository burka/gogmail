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
func importBills(ctx context.Context, cfg gmail.Config) (bills []string, err error) {
	_, err = gmail.Fetch(ctx, cfg, gmail.Query{Label: "Bills"},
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
	cfg := gmail.Config{
		ClientID:     gmailtest.ClientID,
		ClientSecret: gmailtest.ClientSecret,
		RefreshToken: gmailtest.RefreshToken,
		StateDir:     stateDir,
		Transport:    server,
	}

	bills, err := importBills(context.Background(), cfg)
	fmt.Println(bills, err)

	server.Respond(gmailtest.ListMessages, gmailtest.Response{Status: 429, RetryAfter: "600"})
	_, err = importBills(context.Background(), cfg)
	fmt.Println(errors.Is(err, gmail.ErrRateLimited))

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
	// token
	// labels.list
	// messages.list
}
