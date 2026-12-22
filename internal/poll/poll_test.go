package poll_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/burka/gogmail/gmail"
	"github.com/burka/gogmail/internal/poll"
)

type mailbox struct {
	ids     []string
	errs    map[string]error
	fetched []string
}

func (m *mailbox) ListLabeled(context.Context) ([]string, error) { return m.ids, nil }

func (m *mailbox) Raw(_ context.Context, id string) ([]byte, error) {
	m.fetched = append(m.fetched, id)
	return []byte("mail " + id), m.errs[id]
}

type fixture struct {
	out, journal string
	log          strings.Builder
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	root := t.TempDir()
	return &fixture{out: filepath.Join(root, "out"), journal: filepath.Join(root, "state", "label.ids")}
}

func (f *fixture) cycle(m *mailbox) (poll.Result, error) {
	return poll.Cycle(context.Background(), m, poll.Options{OutDir: f.out, JournalPath: f.journal, Log: &f.log})
}

func files(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestCycleWritesEachMessageOnce(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	box := &mailbox{ids: []string{"a", "b"}}

	first, err := f.cycle(box)
	if err != nil || first.Written != 2 {
		t.Fatalf("first = %+v, %v", first, err)
	}
	// A consumer may move files away; they must not come back.
	if err := os.Remove(filepath.Join(f.out, "a.eml")); err != nil {
		t.Fatal(err)
	}
	box.ids = append(box.ids, "c")
	second, err := f.cycle(box)

	if err != nil || second.Written != 1 || second.Known != 2 {
		t.Fatalf("second = %+v, %v", second, err)
	}
	if got := files(t, f.out); !slices.Equal(got, []string{"b.eml", "c.eml"}) {
		t.Fatalf("files = %v (no temporary files may remain)", got)
	}
	content, err := os.ReadFile(filepath.Join(f.out, "c.eml"))
	if err != nil || string(content) != "mail c" {
		t.Fatalf("content = %q, %v", content, err)
	}
}

func TestCycleContinuesAfterFailuresAndRetries(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	box := &mailbox{ids: []string{"a", "bad", "gone", "c"}, errs: map[string]error{
		"bad":  errors.New("boom"),
		"gone": fmt.Errorf("x: %w", gmail.ErrMessageGone),
	}}

	got, err := f.cycle(box)

	if err == nil || !strings.Contains(err.Error(), "bad: boom") || got.Written != 2 || got.Failed != 1 {
		t.Fatalf("result = %+v, %v", got, err)
	}
	box.errs = nil
	if got, err = f.cycle(box); err != nil || got.Written != 2 {
		t.Fatalf("retry = %+v, %v", got, err)
	}
}

func TestCycleStopsWhenAuthorizationIsGone(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	box := &mailbox{ids: []string{"a", "b"}, errs: map[string]error{"a": gmail.ErrReauthorize}}

	_, err := f.cycle(box)

	if !errors.Is(err, gmail.ErrReauthorize) || len(box.fetched) != 1 {
		t.Fatalf("error = %v after %v", err, box.fetched)
	}
}

func TestCycleRefusesUnsafeIDs(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	got, err := f.cycle(&mailbox{ids: []string{"../evil"}})

	if err == nil || got.Written != 0 || len(files(t, f.out)) != 0 {
		t.Fatalf("result = %+v, %v", got, err)
	}
}

func TestCycleDoesNotJournalUnwrittenMessages(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	// A directory in the way makes the final rename fail.
	if err := os.MkdirAll(filepath.Join(f.out, "a.eml", "x"), 0o700); err != nil {
		t.Fatal(err)
	}

	if _, err := f.cycle(&mailbox{ids: []string{"a"}}); err == nil {
		t.Fatal("want a write error")
	}
	if got := files(t, f.out); !slices.Equal(got, []string{"a.eml"}) {
		t.Fatalf("files = %v, want no temporary leftovers", got)
	}
	if err := os.RemoveAll(filepath.Join(f.out, "a.eml")); err != nil {
		t.Fatal(err)
	}
	if got, err := f.cycle(&mailbox{ids: []string{"a"}}); err != nil || got.Written != 1 {
		t.Fatalf("retry = %+v, %v", got, err)
	}
}

func TestCycleRecoversFromTornJournalLine(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	if err := os.MkdirAll(filepath.Dir(f.journal), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.journal, []byte("a\nb"), 0o600); err != nil {
		t.Fatal(err)
	}
	box := &mailbox{ids: []string{"a", "bc"}}

	if _, err := f.cycle(box); err != nil {
		t.Fatal(err)
	}

	journal, err := os.ReadFile(f.journal)
	if err != nil || string(journal) != "a\nbc\n" {
		t.Fatalf("journal = %q, %v", journal, err)
	}
}

func TestCycleStopsWhenRateLimited(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	box := &mailbox{ids: []string{"a", "b", "c"}, errs: map[string]error{"b": gmail.ErrRateLimited}}

	got, err := f.cycle(box)

	if !errors.Is(err, gmail.ErrRateLimited) || got.Written != 1 || len(box.fetched) != 2 {
		t.Fatalf("result = %+v, %v after %v", got, err, box.fetched)
	}
}
