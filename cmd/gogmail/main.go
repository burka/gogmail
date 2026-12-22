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
	"syscall"

	"github.com/burka/gogmail/gmail"
)

const usage = `Usage:
  gogmail auth [--client-secret-file FILE]
  gogmail poll --label NAME --out DIR [--since YYYY-MM-DD] [--once | --interval 1m]
  gogmail stats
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
		_, _ = io.WriteString(stdout, usage)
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
