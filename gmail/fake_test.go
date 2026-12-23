package gmail_test

import (
	"encoding/json"

	"github.com/burka/gogmail/gmail/gmailtest"
)

func tokenCalls(fake *gmailtest.Server) (calls int) {
	for _, request := range fake.Requests() {
		if request == gmailtest.Token {
			calls++
		}
	}
	return calls
}

func apiCalls(fake *gmailtest.Server) int { return len(fake.Requests()) - tokenCalls(fake) }

// errorBody is an error answer in the shape of the Gmail API.
func errorBody(status int, reason, message string) string {
	body, err := json.Marshal(map[string]any{"error": map[string]any{
		"code":    status,
		"message": message,
		"errors":  []map[string]string{{"domain": "global", "reason": reason, "message": message}},
	}})
	if err != nil {
		panic(err) // strings and ints always marshal
	}
	return string(body)
}
