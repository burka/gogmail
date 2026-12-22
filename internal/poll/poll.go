// Package poll writes the messages of a mailbox into a directory, each once.
package poll

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"

	"github.com/burka/gogmail/gmail"
	"github.com/burka/gogmail/internal/atomicfile"
)

// Gmail ids are hexadecimal; anything else must not become a file name.
var safeID = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// Mailbox is implemented by gmail.Reader.
type Mailbox interface {
	ListLabeled(ctx context.Context) ([]string, error)
	Raw(ctx context.Context, id string) ([]byte, error)
}

// Options says where messages and the record of them go.
type Options struct {
	OutDir      string
	JournalPath string
	Log         io.Writer
}

// Result counts the messages of one cycle.
type Result struct {
	Written, Known, Failed int
}

// Cycle writes every message not yet in the journal as <id>.eml. A message
// that fails does not stop the others and is retried next time. Delivery is at
// least once: a crash between writing and journaling repeats that message.
func Cycle(ctx context.Context, mailbox Mailbox, opts Options) (result Result, err error) {
	if err := os.MkdirAll(opts.OutDir, 0o700); err != nil {
		return result, fmt.Errorf("create output directory: %w", err)
	}
	done, err := openJournal(opts.JournalPath)
	if err != nil {
		return result, err
	}
	defer func() { err = errors.Join(err, done.file.Close()) }()
	ids, err := mailbox.ListLabeled(ctx)
	if err != nil {
		return result, err
	}
	pending := make([]string, 0, len(ids))
	for _, id := range ids {
		if !done.processed[id] {
			pending = append(pending, id)
		}
	}
	result.Known = len(ids) - len(pending)
	if len(pending) > 0 {
		_, _ = fmt.Fprintf(opts.Log, "downloading %d new message(s)\n", len(pending))
	}
	var failures []error
	for _, id := range pending {
		path, err := save(ctx, mailbox, opts.OutDir, id)
		switch {
		case errors.Is(err, gmail.ErrMessageGone):
			continue
		case errors.Is(err, gmail.ErrReauthorize) || errors.Is(err, gmail.ErrRateLimited) || ctx.Err() != nil:
			return result, err
		case err != nil:
			result.Failed++
			failures = append(failures, fmt.Errorf("message %s: %w", id, err))
			continue
		}
		// Without a journal every further message would repeat forever.
		if err := done.add(id); err != nil {
			return result, err
		}
		result.Written++
		_, _ = fmt.Fprintf(opts.Log, "wrote %s\n", path)
	}
	return result, errors.Join(failures...)
}

func save(ctx context.Context, mailbox Mailbox, dir, id string) (string, error) {
	if !safeID.MatchString(id) {
		return "", errors.New("unexpected message id format")
	}
	raw, err := mailbox.Raw(ctx, id)
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, id+".eml")
	return path, atomicfile.Write(path, raw)
}
