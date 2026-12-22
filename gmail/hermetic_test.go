package gmail_test

import (
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/burka/gogmail/internal/hermetic"
)

func TestMain(m *testing.M) { hermetic.Main(m) }

// Code under test may fall back to the real home, browser and Google, above all
// when it is deliberately broken by mutation testing.
func TestTestsCannotReachTheRealMachine(t *testing.T) {
	t.Parallel()
	for _, variable := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "PATH"} {
		if got := os.Getenv(variable); !strings.Contains(got, hermetic.DirPrefix) {
			t.Fatalf("%s = %q, want a throwaway directory", variable, got)
		}
	}
	for _, opener := range []string{"xdg-open", "open", "rundll32"} {
		if path, err := exec.LookPath(opener); err == nil {
			t.Fatalf("tests can run %s", path)
		}
	}
	// A documentation address: nothing answers there even without the guard.
	resp, err := http.Get("http://192.0.2.1/")
	if err == nil {
		_ = resp.Body.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "may not leave this machine") {
		t.Fatalf("dialing beyond loopback: %v", err)
	}
}
