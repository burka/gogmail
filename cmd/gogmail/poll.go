package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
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
	if *label == "" || *out == "" || *interval <= 0 {
		_, _ = fmt.Fprintf(stderr, "--label and --out are required, --interval must be positive\n%s", usage)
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
		return fmt.Errorf("create output directory: %w", err)
	}
	result, err := gmail.Fetch(ctx, j.cfg, j.query, j.write)
	// An idle repeating poller stays quiet.
	if (j.once && err == nil) || result.Handled+result.Failed > 0 {
		_, _ = fmt.Fprintf(j.stdout, "%d written, %d already done, %d failed\n", result.Handled, result.Known, result.Failed)
	}
	return err
}

// write stores one message as <id>.eml, never half written.
func (j pollJob) write(_ context.Context, message gmail.Message) error {
	if message.Number == 1 {
		_, _ = fmt.Fprintf(j.stdout, "downloading %d new message(s)\n", message.Total)
	}
	path := filepath.Join(j.outDir, message.ID+".eml")
	if err := atomicfile.Write(path, message.Raw); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(j.stdout, "wrote %s\n", path)
	return nil
}

// repeat polls until interrupted. Only errors that waiting cannot fix end it.
func (j pollJob) repeat(ctx context.Context, interval time.Duration) error {
	_, _ = fmt.Fprintf(j.stdout, "polling label %q every %s; stop with Ctrl-C\n", j.query.Label, interval)
	for {
		err := j.cycle(ctx)
		wait := interval
		var limited *gmail.RateLimitError
		if errors.As(err, &limited) {
			wait = max(interval, limited.Until.Sub(j.clock.Now()))
		}
		switch {
		case ctx.Err() != nil:
			return nil
		case errors.Is(err, gmail.ErrReauthorize), errors.Is(err, gmail.ErrLabelNotFound), errors.Is(err, gmail.ErrSystemLabel):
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
