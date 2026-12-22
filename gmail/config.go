// Package gmail authorizes read-only access to a Gmail account and hands each
// new message under one of its labels to the caller, once. It parses no mail
// and schedules nothing: the application decides when to Fetch.
package gmail

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"

	"github.com/burka/gogmail/internal/atomicfile"
)

const configFile = "config.json"

// Config is one account's authorization. The other fields are never saved.
type Config struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	RefreshToken string `json:"refresh_token"`

	// StateDir holds the record of handled messages and API requests; required
	// to Fetch. The function StateDir gives the XDG default, which the gogmail
	// command uses.
	StateDir string `json:"-"`
	// Clock is nil for SystemClock.
	Clock Clock `json:"-"`
	// Transport carries the requests to Google; nil is http.DefaultTransport.
	Transport http.RoundTripper `json:"-"`
}

// ConfigDir is $XDG_CONFIG_HOME/gogmail, by default ~/.config/gogmail.
func ConfigDir(getenv func(string) string) (string, error) {
	return xdgDir(getenv, "XDG_CONFIG_HOME", ".config", "config")
}

func xdgDir(getenv func(string) string, variable, fallback, kind string) (string, error) {
	// The XDG specification says to ignore relative paths.
	if base := getenv(variable); filepath.IsAbs(base) {
		return filepath.Join(base, "gogmail"), nil
	}
	home := getenv("HOME")
	if home == "" {
		return "", fmt.Errorf("cannot locate the %s directory: set HOME or %s", kind, variable)
	}
	return filepath.Join(home, fallback, "gogmail"), nil
}

// LoadConfig reads the authorization saved in dir.
func LoadConfig(dir string) (Config, error) {
	path := filepath.Join(dir, configFile)
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Config{}, fmt.Errorf("not authorized yet (%s is missing): %w", path, err)
	}
	if err != nil {
		return Config{}, fmt.Errorf("read config: %w", err)
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return Config{}, fmt.Errorf("config %s is not valid JSON: authorize again: %w", path, err)
	}
	return cfg, nil
}

// SaveConfig writes cfg to a file in dir readable by the owner only, creating
// dir with the same restriction if it does not exist. The file is
// replaced atomically so a failed write cannot destroy a working token.
func SaveConfig(dir string, cfg Config) error {
	data, err := json.MarshalIndent(cfg, "", "  ") //nolint:gosec // G117: saving the credentials is the purpose.
	if err != nil {
		return fmt.Errorf("encode config: %w", err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create config directory: %w", err)
	}
	if err := atomicfile.Write(filepath.Join(dir, configFile), data); err != nil {
		return fmt.Errorf("save config: %w", err)
	}
	return nil
}

// ReadClientSecretFile extracts the client ID and secret from the
// client_secret.json that Google Cloud Console offers for download.
func ReadClientSecretFile(path string) (id, secret string, err error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", "", fmt.Errorf("read client secret file: %w", err)
	}
	var file struct {
		Installed struct {
			ClientID     string `json:"client_id"`
			ClientSecret string `json:"client_secret"`
		} `json:"installed"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return "", "", fmt.Errorf("%s is not a client_secret.json: invalid JSON: %w", path, err)
	}
	if file.Installed.ClientID == "" || file.Installed.ClientSecret == "" {
		return "", "", fmt.Errorf("%s holds no \"Desktop app\" client: create an OAuth client of type \"Desktop app\" and download its JSON", path)
	}
	return file.Installed.ClientID, file.Installed.ClientSecret, nil
}
