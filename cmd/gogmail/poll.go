package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"time"

	"github.com/burka/gogmail/gmail"
	"github.com/burka/gogmail/internal/poll"
)

type pollJob struct {
	cfg            gmail.Config
	label          string
	outDir         string
	stateDir       string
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
	if err := parseFlags(flags, args); err != nil {
		return err
	}
	if *label == "" || *out == "" || *interval <= 0 {
		_, _ = fmt.Fprintf(stderr, "--label and --out are required, --interval must be positive\n%s", usage)
		return errUsage
	}
	job, err := newPollJob(d, *label, *out)
	if err != nil {
		return err
	}
	job.stdout, job.stderr, job.once = stdout, stderr, *once
	if *once {
		return job.cycle(ctx)
	}
	return job.repeat(ctx, *interval, d.sleep)
}

func newPollJob(d deps, label, out string) (pollJob, error) {
	configDir, err := gmail.ConfigDir(d.getenv)
	if err != nil {
		return pollJob{}, err
	}
	cfg, err := gmail.LoadConfig(configDir)
	if err != nil {
		return pollJob{}, err
	}
	cfg.APIBaseURL, cfg.TokenURL = d.apiBaseURL, d.tokenURL
	stateDir, err := stateDir(d.getenv)
	if err != nil {
		return pollJob{}, err
	}
	return pollJob{cfg: cfg, label: label, outDir: out, stateDir: stateDir}, nil
}

// stateDir is $XDG_STATE_HOME/gogmail, by default ~/.local/state/gogmail.
func stateDir(getenv func(string) string) (string, error) {
	if base := getenv("XDG_STATE_HOME"); filepath.IsAbs(base) {
		return filepath.Join(base, "gogmail"), nil
	}
	home := getenv("HOME")
	if home == "" {
		return "", errors.New("cannot locate the state directory: set HOME or XDG_STATE_HOME")
	}
	return filepath.Join(home, ".local", "state", "gogmail"), nil
}

func (j pollJob) cycle(ctx context.Context) error {
	reader, err := gmail.NewReader(ctx, j.cfg, j.label)
	if err != nil {
		return err
	}
	result, err := poll.Cycle(ctx, reader, poll.Options{
		OutDir: j.outDir,
		// Keyed by label ID, so renaming a label does not repeat its mail.
		JournalPath: filepath.Join(j.stateDir, reader.LabelID()+".ids"),
		Log:         j.stdout,
	})
	// An idle repeating poller stays quiet.
	if j.once || result.Written+result.Failed > 0 {
		_, _ = fmt.Fprintf(j.stdout, "%d written, %d already done, %d failed\n", result.Written, result.Known, result.Failed)
	}
	return err
}

// repeat polls until interrupted. Only errors that waiting cannot fix end it.
func (j pollJob) repeat(ctx context.Context, interval time.Duration, sleep func(context.Context, time.Duration) error) error {
	_, _ = fmt.Fprintf(j.stdout, "polling label %q every %s; stop with Ctrl-C\n", j.label, interval)
	for {
		err := j.cycle(ctx)
		switch {
		case ctx.Err() != nil:
			return nil
		case errors.Is(err, gmail.ErrReauthorize), errors.Is(err, gmail.ErrLabelNotFound), errors.Is(err, gmail.ErrSystemLabel):
			return err
		case err != nil:
			_, _ = fmt.Fprintf(j.stderr, "gogmail: %v\n(retrying in %s)\n", err, interval)
		}
		if err := sleep(ctx, interval); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
	}
}
