// Command gogmail writes the mail under a Gmail label into a directory.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"

	"github.com/burka/gogmail/gmail"
)

const usage = `Usage:
  gogmail auth [--client-secret-file FILE]
  gogmail poll --label NAME --out DIR [--since YYYY-MM-DD] [--once | --interval 1m]
  gogmail stats
  gogmail version
  gogmail help
`

const help = `gogmail fetches the mail under one Gmail label into .eml files (read-only access).

` + usage + `
First run:
  1. In a Google Cloud project, enable the Gmail API and create an OAuth client
     of type "Desktop app". Download its client_secret.json.
  2. gogmail auth --client-secret-file client_secret.json
  3. gogmail poll --label NAME --out DIR
"gogmail COMMAND -h" lists the flags of a command.

auth takes the OAuth client from --client-secret-file, else from the variables
GOGMAIL_CLIENT_ID and GOGMAIL_CLIENT_SECRET, else from the saved authorization.

Files:
  authorization   $XDG_CONFIG_HOME/gogmail, by default ~/.config/gogmail
  handled mail    $XDG_STATE_HOME/gogmail, by default ~/.local/state/gogmail

Exit codes: 0 success, 1 failure, 2 wrong usage.
`

// errUsage marks a wrong invocation, reported by the flag set or usage text.
var errUsage = errors.New("usage")

// deps are the process's surroundings, replaced in tests.
type deps struct {
	getenv      func(string) string
	transport   http.RoundTripper // nil outside tests
	openBrowser func(string) error
	clock       gmail.Clock
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	// After the first signal a second one kills as usual.
	context.AfterFunc(ctx, stop)
	code := run(ctx, os.Args[1:], deps{getenv: os.Getenv, clock: gmail.SystemClock{}, openBrowser: openBrowser}, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, d deps, stdout, stderr io.Writer) int {
	command := ""
	if len(args) > 0 {
		command, args = args[0], args[1:]
	}
	var err error
	switch command {
	case "auth":
		err = runAuth(ctx, args, d, stdout, stderr)
	case "poll":
		err = runPoll(ctx, args, d, stdout, stderr)
	case "stats":
		err = runStats(args, d, stdout, stderr)
	case "help", "-h", "--help":
		_, _ = io.WriteString(stdout, help)
		return 0
	case "version":
		_, _ = fmt.Fprintln(stdout, versionLine(debug.ReadBuildInfo()))
		return 0
	default:
		_, _ = io.WriteString(stderr, usage)
		return 2
	}
	switch {
	case err == nil || errors.Is(err, flag.ErrHelp):
		return 0
	case errors.Is(err, errUsage):
		return 2
	}
	_, _ = fmt.Fprintf(stderr, "gogmail: %v\n", err)
	if next := nextStep(err); next != "" {
		_, _ = fmt.Fprintf(stderr, "Next: %s\n", next)
	}
	return 1
}

func versionLine(info *debug.BuildInfo, ok bool) string {
	if !ok {
		return "gogmail (version unknown)"
	}
	version := info.Main.Version
	if version == "" {
		version = "(devel)"
	}
	return fmt.Sprintf("gogmail %s (%s)", version, info.GoVersion)
}

func parseFlags(flags *flag.FlagSet, args []string) error {
	err := flags.Parse(args)
	switch {
	case errors.Is(err, flag.ErrHelp):
		return err
	case err != nil:
		return errUsage
	case flags.NArg() > 0:
		_, _ = fmt.Fprintf(flags.Output(), "unexpected argument %q\n%s", flags.Arg(0), usage)
		return errUsage
	}
	return nil
}
