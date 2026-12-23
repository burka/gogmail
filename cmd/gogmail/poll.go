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
	cfg            gmail.Config
	query          gmail.Query
	outDir         string
	once           bool
	clock          gmail.Clock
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
	configDir, err := gmail.ConfigDir(d.getenv)
	if err != nil {
		return pollJob{}, err
	}
	cfg, err := gmail.LoadConfig(configDir)
	if err != nil {
		return pollJob{}, marked{err, errNoAuthorization}
	}
	cfg.Transport = d.transport
	stateDir, err := gmail.StateDir(d.getenv)
	if err != nil {
		return pollJob{}, err
	}
	cfg.StateDir, cfg.Clock = stateDir, d.clock
	return pollJob{cfg: cfg, query: query, outDir: out, clock: d.clock}, nil
}

func (j pollJob) cycle(ctx context.Context) error {
	if err := os.MkdirAll(j.outDir, 0o700); err != nil {
		return outputError(fmt.Errorf("create output directory: %w", err))
	}
	announced := false
	result, err := gmail.Fetch(ctx, j.cfg, j.query, func(_ context.Context, message gmail.Message) error {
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
	if d := gmail.DownloadEstimate(total).Round(time.Minute); d > 0 {
		estimate = fmt.Sprintf(", about %s at Gmail's rate limit", strings.TrimSuffix(d.String(), "0s"))
	}
	_, _ = fmt.Fprintf(j.stdout, "downloading %d new message(s)%s\n", total, estimate)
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
	return errors.Is(err, errOutput) || errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT)
}

// permanent reports that waiting cannot fix err.
func (j pollJob) permanent(err error) bool {
	for _, hopeless := range []error{
		gmail.ErrReauthorize, gmail.ErrBlockedByAdmin, gmail.ErrLabelNotFound, gmail.ErrSystemLabel, errOutput,
	} {
		if errors.Is(err, hopeless) {
			return true
		}
	}
	// The state directory.
	if refusedByFileSystem(err) {
		return true
	}
	// Without its usage record the library sends no request.
	_, usageErr := gmail.ReadUsage(j.cfg.StateDir)
	return usageErr != nil
}

// refusedByFileSystem reports an unwritable file or rename. Only errors of the
// file system count: a firewall refuses a connection with the same "operation
// not permitted".
func refusedByFileSystem(err error) bool {
	if pathErr, ok := errors.AsType[*fs.PathError](err); ok && unwritable(pathErr) {
		return true
	}
	linkErr, ok := errors.AsType[*os.LinkError](err)
	return ok && unwritable(linkErr)
}

// repeat polls until interrupted. Only errors that waiting cannot fix end it.
func (j pollJob) repeat(ctx context.Context, interval time.Duration) error {
	_, _ = fmt.Fprintf(j.stdout, "polling label %q every %s; stop with Ctrl-C\n", j.query.Label, interval)
	for {
		err := j.cycle(ctx)
		wait := interval
		if limited, ok := errors.AsType[*gmail.RateLimitError](err); ok {
			wait = max(interval, limited.Until.Sub(j.clock.Now()))
		}
		switch {
		case ctx.Err() != nil:
			return nil
		case err != nil && j.permanent(err):
			return err
		case err != nil:
			_, _ = fmt.Fprintf(j.stderr, "gogmail: %v\n(retrying in %s)\n", err, wait.Round(time.Second))
		}
		if err := j.clock.Sleep(ctx, wait); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
	}
}
