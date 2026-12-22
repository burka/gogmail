// Command gogmail writes the mail under a Gmail label into a directory.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"
)

const usage = `Usage:
  gogmail auth [--client-secret-file FILE | --client-id ID --client-secret SECRET]
  gogmail poll --label NAME --out DIR [--once | --interval 1m]
`

// errUsage marks a wrong invocation, reported by the flag set or usage text.
var errUsage = errors.New("usage")

// deps are the process's surroundings, replaced in tests.
type deps struct {
	getenv      func(string) string
	apiBaseURL  string
	tokenURL    string
	openBrowser func(string) error
	sleep       func(context.Context, time.Duration) error
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], deps{getenv: os.Getenv, sleep: sleep}, os.Stdout, os.Stderr)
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

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}
