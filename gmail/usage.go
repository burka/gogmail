package gmail

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/gofrs/flock"

	"github.com/burka/gogmail/internal/atomicfile"
)

const (
	usageFile = "usage.json"
	lockFile  = "usage.lock"
	keptDays  = 31

	// lockRetryInterval suits a lock that is held for one small file write.
	lockRetryInterval = 10 * time.Millisecond
)

// Usage records the requests sent to the Gmail API from one state directory,
// by all Fetches and processes that share it. It covers the last 31 days with
// requests. Weigh the counts with QuotaUnits to compare them with Gmail's
// quota.
type Usage struct {
	// Days counts requests by local date (YYYY-MM-DD) and API method.
	Days map[string]map[string]int `json:"days"`
	// NotBefore is when the last rate limit ends.
	NotBefore time.Time `json:"not_before,omitzero"`
}

// record is the usage file: Usage plus what pacing and backoff remember.
type record struct {
	Usage
	// Strikes counts the rate limits of LimitedMethod since its last success.
	Strikes       int    `json:"strikes,omitempty"`
	LimitedMethod string `json:"limited_method,omitempty"`
	// PacedUntil is when the quota units spent so far are paid off.
	PacedUntil time.Time `json:"paced_until,omitzero"`
}

// StateDir is $XDG_STATE_HOME/gogmail, by default ~/.local/state/gogmail.
func StateDir(getenv func(string) string) (string, error) {
	return xdgDir(getenv, "XDG_STATE_HOME", filepath.Join(".local", "state"), "state")
}

// ReadUsage reads the record in stateDir; none yet is an empty Usage.
func ReadUsage(stateDir string) (Usage, error) {
	r, err := readRecord(stateDir)
	return r.Usage, err
}

func readRecord(stateDir string) (record, error) {
	usage := record{Usage: Usage{Days: map[string]map[string]int{}}}
	path := filepath.Join(stateDir, usageFile)
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return usage, nil
	}
	if err != nil {
		return usage, fmt.Errorf("read usage record: %w", err)
	}
	if err := json.Unmarshal(data, &usage); err != nil {
		return usage, fmt.Errorf("usage record %s is damaged: delete it to start over: %w", path, err)
	}
	if usage.Days == nil { // "days": null
		usage.Days = map[string]map[string]int{}
	}
	return usage, nil
}

// ledger updates the Usage shared by all readers and processes of a directory.
type ledger struct {
	dir   string
	clock Clock
}

// admit counts a request about to be sent and says how long to pace it. During
// a rate limit it refuses with a RateLimitError and counts nothing.
func (l ledger) admit(ctx context.Context, method apiMethod) (pause time.Duration, limited string, err error) {
	err = l.update(ctx, func(u *record, now time.Time) error {
		if now.Before(u.NotBefore) {
			return &RateLimitError{Until: u.NotBefore}
		}
		paced := u.PacedUntil
		// A clock set back must not stall the reader for long.
		if paced.Before(now) || paced.After(now.Add(time.Minute)) {
			paced = now
		}
		u.PacedUntil = paced.Add(time.Duration(method.units) * unitInterval)
		pause = max(0, u.PacedUntil.Sub(now)-burstUnits*unitInterval)
		u.count(method.name, now.Add(pause))
		limited = u.LimitedMethod
		return nil
	})
	return pause, limited, err
}

// limit records a rate limit answer and returns the error for it.
func (l ledger) limit(ctx context.Context, method apiMethod, retryAfter string, cause error) error {
	// Without the record, the answer alone says how long to wait.
	now := l.clock.Now()
	limit := &RateLimitError{Until: now.Add(retryDelay(retryAfter, 1, now)), cause: cause}
	err := l.update(ctx, func(u *record, now time.Time) error {
		u.Strikes++
		u.LimitedMethod = method.name
		if until := now.Add(retryDelay(retryAfter, u.Strikes, now)); until.After(u.NotBefore) {
			u.NotBefore = until
		}
		limit.Until = u.NotBefore
		return nil
	})
	if err != nil {
		return errors.Join(limit, err)
	}
	return limit
}

// recovered ends the backoff series after the limited method worked again.
func (l ledger) recovered(ctx context.Context) error {
	return l.update(ctx, func(u *record, _ time.Time) error {
		u.Strikes, u.LimitedMethod = 0, ""
		return nil
	})
}

func (u *Usage) count(method string, at time.Time) {
	day := at.Format(time.DateOnly)
	if u.Days[day] == nil {
		u.Days[day] = map[string]int{}
	}
	u.Days[day][method]++
	days := slices.Sorted(maps.Keys(u.Days))
	for _, old := range days[:max(0, len(days)-keptDays)] {
		delete(u.Days, old)
	}
}

// update applies change under a file lock, so no process loses another's
// counts or rate limit. Nothing is saved if change fails.
func (l ledger) update(ctx context.Context, change func(*record, time.Time) error) (err error) {
	if err := os.MkdirAll(l.dir, 0o700); err != nil {
		return fmt.Errorf("create state directory: %w", err)
	}
	lock := flock.New(filepath.Join(l.dir, lockFile))
	if _, err := lock.TryLockContext(ctx, lockRetryInterval); err != nil {
		return fmt.Errorf("lock usage record: %w", err)
	}
	defer func() { err = errors.Join(err, lock.Unlock()) }()
	usage, err := readRecord(l.dir)
	if err != nil {
		return err
	}
	now := l.clock.Now()
	// No answer asks for more: the clock was ahead when this was recorded.
	if usage.NotBefore.After(now.Add(maxRetryAfter)) {
		usage.NotBefore = time.Time{}
	}
	if err := change(&usage, now); err != nil {
		return err
	}
	data, err := json.Marshal(usage)
	if err != nil {
		return fmt.Errorf("encode usage record: %w", err)
	}
	if err := atomicfile.Write(filepath.Join(l.dir, usageFile), data); err != nil {
		return fmt.Errorf("save usage record: %w", err)
	}
	return nil
}
