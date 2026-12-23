package gmail_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/burka/gogmail/gmail"
)

const (
	topSecret  = "s3cret-of-the-client"
	topRefresh = "refresh-me-if-you-can"
)

// printed is every way a value commonly ends up in output meant for people.
func printed(v any) map[string]string {
	var text, structured bytes.Buffer
	slog.New(slog.NewTextHandler(&text, nil)).Info("x", "value", v)
	slog.New(slog.NewJSONHandler(&structured, nil)).Info("x", "value", v)
	out := map[string]string{"slog text": text.String(), "slog JSON": structured.String()}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%d"} {
		out[verb] = fmt.Sprintf(verb, v)
	}
	return out
}

func TestCredentialsAreNotPrinted(t *testing.T) {
	t.Parallel()
	credentials := gmail.Credentials{ClientID: "the-client-id", ClientSecret: topSecret, RefreshToken: topRefresh}
	opts := gmail.AuthOptions{ClientID: "the-client-id", ClientSecret: topSecret}

	for name, value := range map[string]any{"Credentials": credentials, "*Credentials": &credentials, "AuthOptions": opts, "*AuthOptions": &opts} {
		for way, out := range printed(value) {
			if strings.Contains(out, topSecret) || strings.Contains(out, topRefresh) {
				t.Errorf("%s with %s leaks: %s", name, way, out)
			}
			if !strings.Contains(out, "the-client-id") || !strings.Contains(out, "REDACTED") {
				t.Errorf("%s with %s = %s", name, way, out)
			}
		}
	}
}

func TestAnUnsetCredentialIsNotPrintedAsRedacted(t *testing.T) {
	t.Parallel()

	for way, out := range printed(gmail.Credentials{}) {
		if strings.Contains(out, "REDACTED") {
			t.Errorf("%s = %s", way, out)
		}
	}
}

// Redaction is for people; the saved authorization keeps the credentials.
func TestCredentialsAreStillEncodedAsJSON(t *testing.T) {
	t.Parallel()

	got, err := json.Marshal(gmail.Credentials{ClientID: "id", ClientSecret: topSecret, RefreshToken: topRefresh})

	want := `{"client_id":"id","client_secret":"` + topSecret + `","refresh_token":"` + topRefresh + `"}`
	if err != nil || string(got) != want {
		t.Fatalf("JSON = %s, %v", got, err)
	}
}
