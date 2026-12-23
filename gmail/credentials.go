package gmail

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/burka/gogmail/internal/atomicfile"
)

// Credentials is the read-only access to one Gmail account that [Authorize]
// obtained. [fmt] and [log/slog] print it without its secrets.
type Credentials struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	RefreshToken string `json:"refresh_token"`
}

// LoadCredentials reads what [Credentials.Save] wrote. The error of a missing
// file matches [fs.ErrNotExist].
func LoadCredentials(path string) (Credentials, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Credentials{}, fmt.Errorf("not authorized yet (%s is missing): %w", path, err)
	}
	if err != nil {
		return Credentials{}, fmt.Errorf("read credentials: %w", err)
	}
	var credentials Credentials
	if err := json.Unmarshal(data, &credentials); err != nil {
		return Credentials{}, fmt.Errorf("%s is not valid JSON: authorize again: %w", path, err)
	}
	return credentials, nil
}

// Save writes c as JSON to a file that only its owner can read, creating the
// directory with the same restriction if it does not exist. The file is
// replaced atomically, so a failed write cannot destroy a working token.
func (c Credentials) Save(path string) error {
	data, err := json.MarshalIndent(c, "", "  ") //nolint:gosec // G117: saving the credentials is the purpose.
	if err != nil {
		return fmt.Errorf("encode credentials: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create credentials directory: %w", err)
	}
	if err := atomicfile.Write(path, data); err != nil {
		return fmt.Errorf("save credentials: %w", err)
	}
	return nil
}

// ReadClientSecretFile extracts the client ID and secret from the
// client_secret.json that Google Cloud Console offers for download.
func ReadClientSecretFile(path string) (clientID, clientSecret string, err error) {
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
