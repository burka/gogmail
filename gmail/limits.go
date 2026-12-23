package gmail

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/gofrs/flock"

	"github.com/burka/gogmail/internal/atomicfile"
)

const (
	limitFile = "ratelimit.json"
	limitLock = "ratelimit.lock"

	// lockRetryInterval suits a lock that is held for one small file write.
	lockRetryInterval = 10 * time.Millisecond
)

// limitRecord is what has to outlive the process that met a rate limit.
type limitRecord struct {
	BlockedUntil time.Time `json:"blocked_until,omitzero"`
	// Strikes counts the rate limits of Method since its last success.
	Strikes int    `json:"strikes,omitempty"`
	Method  string `json:"method,omitempty"`
}

// limits keeps the limitRecord shared by all clients and processes of dir.
type limits struct{ dir string }

func (l limits) path() string { return filepath.Join(l.dir, limitFile) }

// check refuses with a [RateLimitError] during a rate limit. Otherwise it
// names the method whose success ends the backoff series, if any.
func (l limits) check() (limited string, err error) {
	now := time.Now()
	record, err := l.read(now)
	if err != nil {
		return "", err
	}
	if now.Before(record.BlockedUntil) {
		return "", &RateLimitError{Until: record.BlockedUntil}
	}
	return record.Method, nil
}

// limit records a rate limit answer and returns the error for it.
func (l limits) limit(ctx context.Context, method apiMethod, retryAfter string, cause error) error {
	now := time.Now()
	// Without the record, the answer alone says how long to wait.
	limit := &RateLimitError{Until: now.Add(retryDelay(retryAfter, 1, now)), cause: cause}
	err := l.update(ctx, func(record *limitRecord) {
		record.Strikes++
		record.Method = method.name
		if until := now.Add(retryDelay(retryAfter, record.Strikes, now)); until.After(record.BlockedUntil) {
			record.BlockedUntil = until
		}
		limit.Until = record.BlockedUntil
	})
	if err != nil {
		return errors.Join(limit, err)
	}
	return limit
}

// recovered ends the backoff series after the limited method worked again.
func (l limits) recovered(ctx context.Context) error {
	return l.update(ctx, func(record *limitRecord) { record.Strikes, record.Method = 0, "" })
}

// read returns the record; none yet is an empty one.
func (l limits) read(now time.Time) (limitRecord, error) {
	data, err := os.ReadFile(l.path())
	if errors.Is(err, fs.ErrNotExist) {
		return limitRecord{}, nil
	}
	if err != nil {
		return limitRecord{}, stateError("read rate limit record", err)
	}
	var record limitRecord
	if err := json.Unmarshal(data, &record); err != nil {
		return limitRecord{}, stateError(fmt.Sprintf("rate limit record %s is damaged: delete it to start over", l.path()), err)
	}
	// No answer asks for more: the clock was ahead when this was recorded.
	if record.BlockedUntil.After(now.Add(maxRetryAfter)) {
		record.BlockedUntil = time.Time{}
	}
	return record, nil
}

// update applies change under a file lock, so that no process loses the rate
// limit of another.
func (l limits) update(ctx context.Context, change func(*limitRecord)) (err error) {
	lock := flock.New(filepath.Join(l.dir, limitLock))
	if _, err := lock.TryLockContext(ctx, lockRetryInterval); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return stateError("lock rate limit record", err)
	}
	defer func() { err = errors.Join(err, lock.Unlock()) }()
	record, err := l.read(time.Now())
	if err != nil {
		return err
	}
	change(&record)
	data, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("encode rate limit record: %w", err)
	}
	if err := atomicfile.Write(l.path(), data); err != nil {
		return stateError("save rate limit record", err)
	}
	return nil
}
