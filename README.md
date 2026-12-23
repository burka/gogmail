# gogmail

gogmail saves each new mail under one Gmail label as an `.eml` file. It is a
command-line tool and a Go library. Access is read-only (`gmail.readonly`):
nothing in your mailbox is changed, and no label is added or removed.

This project is not affiliated with, endorsed by or sponsored by Google.
Gmail is a trademark of Google LLC.

## Requirements

- Linux (the only supported platform)
- Go 1.26 or later
- Your own Google Cloud OAuth client (see below)

## Install

```sh
go install github.com/burka/gogmail/cmd/gogmail@latest
```

## Set up a Google OAuth client (once)

1. In the [Google Cloud Console](https://console.cloud.google.com/), create or
   select a project and enable the **Gmail API**.
2. Under **Google Auth platform**, configure the consent screen and choose the
   audience (see the table below).
3. Under **Google Auth platform > Clients**, create a client of type
   **Desktop app** and download its `client_secret_….json` right away: Google
   shows the full secret only at creation time.

To read your own mailbox, choose the
[**Personal**](https://support.google.com/cloud/answer/15549945) user type. Its
onboarding page creates the OAuth client in one step, in place of steps 2 and 3,
and it needs no verification, shows no "unverified app" screen and has no user
cap. An existing External or Internal app cannot be switched to Personal, or the
reverse. Google Workspace admins may still need to allow restricted services.

The user type, and for External the publishing status, decide who can authorize
and whether the authorization expires after 7 days:

| Setting | Who can authorize | Effect on the refresh token |
|---|---|---|
| Personal | only the Google Account that created the app | no 7-day expiry |
| Internal (Google Workspace and Cloud Identity organizations only) | members of the organization | no 7-day expiry |
| External, **Testing** | only the test users you list, so add yourself | **expires after 7 days** |
| External, **In production** | any Google account | no 7-day expiry |

`gmail.readonly` is a restricted scope. Google
[exempts personal use](https://support.google.com/cloud/answer/13464323) from
verification, but an unverified External app may show an "unverified app"
warning during consent.

A refresh token can stop working in any setting, for example when you revoke the
access, change your Google password or do not use it for six months
([details](https://developers.google.com/identity/protocols/oauth2#expiration)).
Google also
[deletes OAuth clients](https://support.google.com/cloud/answer/15549257) that
have been inactive for six months.

## First run

In Gmail, create a label of your own and a filter that applies it. Then:

```sh
gogmail auth --client-secret-file client_secret.json
gogmail poll --label Bills --out ~/bills --once
```

`auth` prints a consent URL and tries to open it in your browser. It waits up to
5 minutes.

### SSH and headless machines

Google redirects the browser to a temporary server on `127.0.0.1`, so **the
browser must run on the same machine as `gogmail auth`**. There is no device or
copy-and-paste flow. The result of an authorization is the single file
`config.json` (see [Files](#files)), which gogmail reads on every `poll`. It
holds your client secret and refresh token, so treat it like a password.

## Commands

| Command | What it does |
|---|---|
| `gogmail auth [--client-secret-file FILE]` | authorize read-only access |
| `gogmail poll --label NAME --out DIR` | write new mail to `DIR`, repeatedly |
| `gogmail version` | show the version |
| `gogmail help` | show help; `gogmail COMMAND -h` lists a command's flags |

`auth` takes the OAuth client from `--client-secret-file`, else from the
variables `GOGMAIL_CLIENT_ID` and `GOGMAIL_CLIENT_SECRET`, else from the saved
authorization. So to authorize again, `gogmail auth` is enough.

Flags of `poll`:

| Flag | Meaning |
|---|---|
| `--label NAME` | label to read (required) |
| `--out DIR` | directory for the `.eml` files (required; created if missing) |
| `--once` | poll once and exit |
| `--interval DURATION` | pause between polls (default `1m`), longer after failures |
| `--since YYYY-MM-DD` | only mail received from this day on, midnight local time |

## Behaviour

**Files.** A message is written as `<message-id>.eml` with mode `0600`. It first
appears as a hidden temporary file that is then renamed, so watch for `*.eml`.

**Journal.** gogmail records handled message ids per label, not per output
directory or account. A message is written once, even if you move or delete the
file, and a new `--out` does not fetch it again. Delivery is at least once: a
crash between writing and recording repeats a message. To fetch everything
again, delete the label's `.ids` file. A second run on the same label and state
directory fails as busy while the first is still fetching.

**Label matching.** `--label` takes the name of a label you created; nested ones
are `Parent/Child`. An exact match wins over a case-insensitive one. System
labels such as `INBOX` are refused. Mail in Spam and Trash is not fetched.

**Volume.** All result pages are read, with no cap on the number of messages.
`--since` is applied by Gmail, so older mail is not downloaded; an earlier date
later on fetches it without repeating what was handled. A single API response is
limited to 128 MiB.

**Rate limits and quota.** Requests are paced below Gmail's
[per-user quota](https://developers.google.com/workspace/gmail/api/reference/quota):
after the first 16 or so messages, a large backlog downloads at about 80 per
minute. When Gmail reports a rate limit (429, or 403 with a rate limit reason),
or Google's token endpoint answers 429, nothing more is sent until it ends, also
after a restart. gogmail follows `Retry-After` (at most 24 hours), else it waits
1, 2, 4 and so on up to 60 minutes. Processes that share a state directory share
a reported rate limit, but each paces only its own requests.

**Errors.** A message that fails does not stop the others and is retried by the
next run. A failure to obtain an access token ends the current run at once,
whether the token endpoint is down, answers with an error or is replaced by a
captive portal: no further message could be downloaded. So does an outage of the
Gmail API: five downloads in a row that got no HTTP response or HTTP 502, 503 or
504. No other failure counts towards that, neither HTTP 500 nor anything about
one message, so a broken message never blocks the others. A full disk or exceeded
disk quota also ends the current run, since no further message could be written,
and so does a journal or rate limit record that cannot be used.

A repeating `poll` retries after errors. It doubles its wait with every further
failed run in a row, up to 15 minutes or `--interval` if that is longer, and
returns to the interval after a run without errors. It exits only for errors that
waiting cannot fix: the authorization no longer works, the administrator of a
Google Workspace blocks the app, the label does not exist or is a system label,
or the output or state directory cannot be used (no permission, read-only file
system, a file in the way, or a damaged record). `Ctrl-C` or `SIGTERM` ends it.

**Credentials.** Redirects are not followed, so tokens and the client secret are
only sent where the request was addressed. `Credentials` and `AuthOptions` show the
client secret and refresh token as `REDACTED` when printed with `fmt` or passed
to `log/slog`. Go bypasses this for an unexported struct field and for the `%p`
and `%w` verbs applied to a non-pointer value, and encoding as JSON, also as part
of another value in a `slog` record, includes the secrets. A struct that embeds
`Credentials` or `AuthOptions` prints as that value alone, so use a named field.

**Exit codes.** `0` success, `1` failure, `2` wrong usage.

## Files

| What | Where |
|---|---|
| Authorization | `$XDG_CONFIG_HOME/gogmail/config.json`, by default `~/.config/gogmail/`; mode `0600` |
| Journal and lock per label | `$XDG_STATE_HOME/gogmail/<label-id>.ids` and `.lock`, by default `~/.local/state/gogmail/` |
| Last rate limit | `ratelimit.json` and `ratelimit.lock` in the same state directory |

`usage.json` and `usage.lock` from v0.1.0 are unused and can be deleted.

One configuration directory holds one account. For a second account, set both
`XDG_CONFIG_HOME` and `XDG_STATE_HOME` to other directories.

## Library

The package `github.com/burka/gogmail/gmail` authorizes and fetches. It parses
no mail and schedules nothing: your application decides when to fetch.

The credentials file is the one that `gogmail auth` or your own program saved:

```go
package main

import (
	"context"
	"errors"
	"log"
	"time"

	"github.com/burka/gogmail/gmail"
)

func main() {
	credentials, err := gmail.LoadCredentials("/etc/myapp/gmail.json")
	if err != nil {
		log.Fatal(err)
	}
	client, err := gmail.NewClient(credentials, gmail.Options{StateDir: "/var/lib/myapp/gmail"})
	if err != nil {
		log.Fatal(err)
	}

	query := gmail.Query{Label: "Bills", Since: time.Now().AddDate(0, -1, 0)}
	result, err := client.Fetch(context.Background(), query,
		func(ctx context.Context, m gmail.Message) error {
			// Returning nil marks the message as handled.
			return store(ctx, m.ID, m.Raw)
		})
	var limited *gmail.RateLimitError
	switch {
	case errors.As(err, &limited):
		log.Printf("try again after %s", limited.Until)
	case errors.Is(err, gmail.ErrReauthorize):
		log.Print("authorize again")
	case err != nil && !errors.Is(err, gmail.ErrBusy):
		log.Print(err)
	}
	log.Printf("%d handled, %d failed", result.Handled, result.Failed)
}

func store(context.Context, string, []byte) error { return nil }
```

- `Client.Fetch` passes each message not yet handled to your function as raw
  RFC 822, oldest first. `Message.Number` and `Message.Total` serve progress
  output. To end a fetch early, return `gmail.ErrStop`, wrapped or not; that
  message comes again next time.
- A `Client` is safe for concurrent use. Create one per account and keep it: its
  calls share the access token and the pacing.
- `Options.StateDir` is required. Give every account its own directory: the
  journal and the rate limit in it do not say whose they are.
- To authorize from your own program, call `gmail.Authorize` with an
  `AuthOptions.ShowURL` callback and a context with a deadline, then
  `Credentials.Save`.
- To test your code without Google, use the fake account in
  `github.com/burka/gogmail/gmail/gmailtest`.

The API may change before v1.0.

## Development

`make ci` runs build, vet, gofmt, golangci-lint and `go test -race ./...`. It
needs [golangci-lint](https://golangci-lint.run/) 2 on your `PATH` and a C
compiler for the race detector. The tests use a fake Gmail server and need no
Google account.

## License

[MIT](LICENSE)
