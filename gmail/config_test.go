package gmail_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/burka/gogmail/gmail"
)

func env(values map[string]string) func(string) string {
	return func(key string) string { return values[key] }
}

func TestConfigDir(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		env  map[string]string
		want string
	}{
		{"xdg", map[string]string{"XDG_CONFIG_HOME": "/x", "HOME": "/h"}, "/x/gogmail"},
		{"home", map[string]string{"HOME": "/h"}, "/h/.config/gogmail"},
		{"relative xdg is ignored", map[string]string{"XDG_CONFIG_HOME": "x", "HOME": "/h"}, "/h/.config/gogmail"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := gmail.ConfigDir(env(tc.env))
			if err != nil || got != tc.want {
				t.Fatalf("ConfigDir = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
	if _, err := gmail.ConfigDir(env(nil)); err == nil {
		t.Fatal("want an error without HOME")
	}
}

func TestSaveAndLoadConfigIsPrivate(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "gogmail")
	want := gmail.Config{ClientID: "id", ClientSecret: "secret", RefreshToken: "token"}

	if err := gmail.SaveConfig(dir, want); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	got, err := gmail.LoadConfig(dir)

	if err != nil || got != want {
		t.Fatalf("LoadConfig = %+v, %v; want %+v", got, err, want)
	}
	assertMode(t, dir, 0o700)
	assertMode(t, filepath.Join(dir, "config.json"), 0o600)
}

// The directory is the caller's choice and may hold other things.
func TestSaveConfigKeepsTheModeOfAnExistingDirectory(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o750); err != nil {
		t.Fatal(err)
	}

	if err := gmail.SaveConfig(dir, gmail.Config{}); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}

	assertMode(t, dir, 0o750)
	assertMode(t, filepath.Join(dir, "config.json"), 0o600)
}

func assertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Errorf("mode of %s = %o, want %o", path, got, want)
	}
}

func TestLoadConfigErrors(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if _, err := gmail.LoadConfig(dir); err == nil || !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing config error = %v, want the next step", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := gmail.LoadConfig(dir); err == nil || !strings.Contains(err.Error(), "authorize again") {
		t.Fatalf("broken config error = %v, want the next step", err)
	}
}

func TestReadClientSecretFile(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, content, wantErr string
	}{
		{"desktop", `{"installed":{"client_id":"id","client_secret":"secret"}}`, ""},
		{"web client", `{"web":{"client_id":"id","client_secret":"secret"}}`, "Desktop app"},
		{"not json", `nope`, "client_secret"},
		{"empty", `{}`, "Desktop app"},
		{"no secret", `{"installed":{"client_id":"id"}}`, "Desktop app"},
		{"no id", `{"installed":{"client_secret":"secret"}}`, "Desktop app"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "client_secret.json")
			if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			id, secret, err := gmail.ReadClientSecretFile(path)
			if tc.wantErr == "" {
				if err != nil || id != "id" || secret != "secret" {
					t.Fatalf("got %q %q %v", id, secret, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want it to contain %q", err, tc.wantErr)
			}
		})
	}
}
