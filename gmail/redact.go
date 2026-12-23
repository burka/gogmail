package gmail

import (
	"fmt"
	"log/slog"
)

// Format keeps the secrets out of what fmt prints, but only where fmt asks for
// it. Go does not for an unexported struct field, nor for %p or %w applied to
// Credentials that are not a pointer: those print the secrets. A struct that
// embeds Credentials inherits this method and [Credentials.LogValue], and so prints as the
// Credentials alone; use a named field to keep its other fields.
func (c Credentials) Format(f fmt.State, _ rune) {
	_, _ = fmt.Fprintf(f, "gmail.Credentials{ClientID:%q ClientSecret:%q RefreshToken:%q}",
		c.ClientID, redact(c.ClientSecret), redact(c.RefreshToken))
}

// LogValue keeps the secrets out of [log/slog] records.
func (c Credentials) LogValue() slog.Value {
	return slog.GroupValue(slog.String("ClientID", c.ClientID), slog.String("ClientSecret", redact(c.ClientSecret)),
		slog.String("RefreshToken", redact(c.RefreshToken)))
}

// Format keeps the client secret out of what fmt prints, with the limits and
// the effect on embedding described for [Credentials.Format].
func (o AuthOptions) Format(f fmt.State, _ rune) {
	_, _ = fmt.Fprintf(f, "gmail.AuthOptions{ClientID:%q ClientSecret:%q}", o.ClientID, redact(o.ClientSecret))
}

// LogValue keeps the client secret out of [log/slog] records.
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
