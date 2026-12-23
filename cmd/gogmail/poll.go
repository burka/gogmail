package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/burka/gogmail/gmail"
	"github.com/burka/gogmail/internal/atomicfile"
)

type pollJob struct {
	client         *gmail.Client
	query          gmail.Query
	outDir         string
	once           bool
	stdout, stderr io.Writer
}

func runPoll(ctx context.Context, args []string, d deps, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("gogmail poll", flag.ContinueOnError)
	flags.SetOutput(stderr)
	label := flags.String("label", "", "Gmail label to read (required)")
	out := flags.String("out", "", "directory for the .eml files (required)")
	once := flags.Bool("once", false, "poll once and exit")
	interval := flags.Duration("interval", time.Minute, "pause between polls")
	since := flags.String("since", "", "only mail received from this day on (YYYY-MM-DD, local time)")
	if err := parseFlags(flags, args); err != nil {
		return err
	}
	if wrong := wrongFlags(*label, *out, *interval); wrong != "" {
		_, _ = fmt.Fprintf(stderr, "%s\n%s", wrong, usage)
		return errUsage
	}
	query := gmail.Query{Label: *label}
	if *since != "" {
		day, err := time.ParseInLocation(time.DateOnly, *since, time.Local)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "--since %q is not a date like 2026-01-31\n%s", *since, usage)
			return errUsage
		}
		query.Since = day
	}
	job, err := newPollJob(d, query, *out)
	if err != nil {
		return err
	}
	job.stdout, job.stderr, job.once = stdout, stderr, *once
	if *once {
		return job.cycle(ctx)
	}
	return job.repeat(ctx, *interval)
}

// wrongFlags names what is wrong with them, empty if nothing is.
func wrongFlags(label, out string, interval time.Duration) string {
	switch {
	case label == "" && out == "":
		return "--label and --out are required"
	case label == "":
		return "--label is required"
	case out == "":
		return "--out is required"
	case interval <= 0:
		return "--interval must be positive"
	}
	return ""
}

func newPollJob(d deps, query gmail.Query, out string) (pollJob, error) {
	path, err := credentialsPath(d.getenv)
	if err != nil {
		return pollJob{}, err
	}
	credentials, err := gmail.LoadCredentials(path)
	if err != nil {
		return pollJob{}, marked{err, errNoAuthorization}
	}
	state, err := stateDir(d.getenv)
	if err != nil {
		return pollJob{}, err
	}
	client, err := gmail.NewClient(credentials, gmail.Options{StateDir: state, Transport: d.transport})
	if err != nil {
		return pollJob{}, err
	}
	return pollJob{client: client, query: query, outDir: out}, nil
}

func (j pollJob) cycle(ctx context.Context) error {
	if err := os.MkdirAll(j.outDir, 0o700); err != nil {
		return outputError(fmt.Errorf("create output directory: %w", err))
	}
	announced := false
	result, err := j.client.Fetch(ctx, j.query, func(_ context.Context, message gmail.Message) error {
		// Not at Number 1: that download may have failed.
		if !announced {
			announced = true
			j.announce(message.Total)
		}
		err := j.write(message)
		if failsEveryWrite(err) {
			return marked{err, gmail.ErrStop}
		}
		return err
	})
	// Only a message that could not be written stops the Fetch.
	if errors.Is(err, gmail.ErrStop) {
		result.Failed++
	}
	// An idle repeating poller stays quiet.
	if (j.once && err == nil) || result.Handled+result.Failed > 0 {
		_, _ = fmt.Fprintf(j.stdout, "%d written, %d already done, %d failed\n", result.Handled, result.Known, result.Failed)
	}
	return err
}

// announce says what is coming, and how long it takes if that is noticeable.
func (j pollJob) announce(total int) {
	estimate := ""
	if d := downloadEstimate(total).Round(time.Minute); d > 0 {
		estimate = fmt.Sprintf(", about %s at Gmail's rate limit", strings.TrimSuffix(d.String(), "0s"))
	}
	_, _ = fmt.Fprintf(j.stdout, "downloading %d new message(s)%s\n", total, estimate)
}

// downloadEstimate is how long total downloads take at Gmail's rate limit.
// Its numbers repeat the pace in gmail/pace.go and the cost of messages.get in
// gmail/ratelimit.go, which package gmail does not export.
func downloadEstimate(total int) time.Duration {
	const (
		unitsPerDownload = 60
		unitsAtOnce      = 1000
		unitsPerMinute   = 5000
	)
	return time.Duration(max(0, total*unitsPerDownload-unitsAtOnce)) * time.Minute / unitsPerMinute
}

// write stores one message as <id>.eml, never half written.
func (j pollJob) write(message gmail.Message) error {
	path := filepath.Join(j.outDir, message.ID+".eml")
	if err := atomicfile.Write(path, message.Raw); err != nil {
		return outputError(err)
	}
	_, _ = fmt.Fprintf(j.stdout, "wrote %s (%d/%d)\n", path, message.Number, message.Total)
	return nil
}

// outputError marks err if --out can never be written as it is.
func outputError(err error) error {
	if unwritable(err) {
		return marked{err, errOutput}
	}
	return err
}

// unwritable reports a file system refusal that lasts until someone acts.
func unwritable(err error) bool {
	return errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.EROFS)
}

// failsEveryWrite reports that the next message could not be written either.
func failsEveryWrite(err error) bool {
	return errors.Is(err, errOutput) || diskFull(err)
}

func diskFull(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT)
}

// permanent reports that waiting cannot fix err.
func permanent(err error) bool {
	for _, hopeless := range []error{
		gmail.ErrReauthorize, gmail.ErrBlockedByAdmin, gmail.ErrLabelNotFound, gmail.ErrSystemLabel, errOutput,
	} {
		if errors.Is(err, hopeless) {
			return true
		}
	}
	// Space on the disk may be freed, unlike permissions or a damaged file.
	return errors.Is(err, gmail.ErrState) && !diskFull(err)
}

// maxRetryWait keeps new mail from waiting long after an outage, or behind a
// message that fails in every round.
const maxRetryWait = 15 * time.Minute

// retryWait doubles the interval with every further failed round in a row.
func retryWait(interval time.Duration, failures int) time.Duration {
	wait := interval
	for i := 1; i < failures && wait < maxRetryWait; i++ {
		wait *= 2
	}
	return max(interval, min(wait, maxRetryWait))
}

// repeat polls until interrupted. Only errors that waiting cannot fix end it.
func (j pollJob) repeat(ctx context.Context, interval time.Duration) error {
	_, _ = fmt.Fprintf(j.stdout, "polling label %q every %s; stop with Ctrl-C\n", j.query.Label, interval)
	failures := 0
	for {
		err := j.cycle(ctx)
		if err == nil {
			failures = 0
		} else {
			failures++
		}
		wait := retryWait(interval, failures)
		if limited, ok := errors.AsType[*gmail.RateLimitError](err); ok {
			wait = max(wait, time.Until(limited.Until))
		}
		switch {
		case ctx.Err() != nil:
			return nil
		case err != nil && permanent(err):
			return err
		case err != nil:
			_, _ = fmt.Fprintf(j.stderr, "gogmail: %v\n(retrying in %s)\n", err, wait.Round(time.Second))
		}
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return nil
		}
	}
}
