package gmail

import (
	"fmt"
	"log/slog"
)

// Format keeps the credentials out of what fmt prints for a Config, but only
// where fmt asks for it. Go does not for an unexported struct field, nor for
// %p or %w applied to a Config that is not a pointer: those print the secrets.
// A struct that embeds Config inherits this method and LogValue, and so prints
// as the Config alone; use a named field to keep its other fields.
func (c Config) Format(f fmt.State, _ rune) {
	_, _ = fmt.Fprintf(f, "gmail.Config{ClientID:%q ClientSecret:%q RefreshToken:%q StateDir:%q}",
		c.ClientID, redact(c.ClientSecret), redact(c.RefreshToken), c.StateDir)
}

// LogValue keeps the credentials out of log/slog records.
func (c Config) LogValue() slog.Value {
	return slog.GroupValue(slog.String("ClientID", c.ClientID), slog.String("ClientSecret", redact(c.ClientSecret)),
		slog.String("RefreshToken", redact(c.RefreshToken)), slog.String("StateDir", c.StateDir))
}

// Format keeps the client secret out of what fmt prints, with the limits and
// the effect on embedding described for Config.Format.
func (o AuthOptions) Format(f fmt.State, _ rune) {
	_, _ = fmt.Fprintf(f, "gmail.AuthOptions{ClientID:%q ClientSecret:%q}", o.ClientID, redact(o.ClientSecret))
}

// LogValue keeps the client secret out of log/slog records.
func (o AuthOptions) LogValue() slog.Value {
	return slog.GroupValue(slog.String("ClientID", o.ClientID), slog.String("ClientSecret", redact(o.ClientSecret)))
}

// redact hides a secret but still shows whether there is one.
func redact(secret string) string {
	if secret == "" {
		return ""
	}
	return "REDACTED"
}
