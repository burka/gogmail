package gmail

import (
	"cmp"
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
	// lockTimeout is far longer than that write takes.
	lockTimeout = 5 * time.Second
)

// limitRecord is what has to outlive the process that met a rate limit.
type limitRecord struct {
	Recorded     time.Time `json:"recorded,omitzero"`
	BlockedUntil time.Time `json:"blocked_until,omitzero"`
	// Strikes counts the rate limits of Method since its last success.
	Strikes int    `json:"strikes,omitempty"`
	Method  string `json:"method,omitempty"`
}

// add notes a rate limit met at now. Whoever meets one that is known already
// can only extend it: several requests may be under way when it begins.
func (r *limitRecord) add(method string, asked time.Duration, now time.Time) {
	if !now.Before(r.BlockedUntil) {
		r.Strikes++
		r.Method = method
		asked = cmp.Or(asked, backoff(r.Strikes))
	}
	if until := now.Add(asked); until.After(r.BlockedUntil) {
		r.Recorded, r.BlockedUntil = now, until
	}
}

func (r *limitRecord) sameLimit(other limitRecord) bool {
	return r.Method == other.Method && r.Strikes == other.Strikes && r.BlockedUntil.Equal(other.BlockedUntil)
}

// limits keeps the limitRecord shared by all clients and processes of dir.
type limits struct{ dir string }

func (l limits) path() string { return filepath.Join(l.dir, limitFile) }

// guard calls request, which sends one request of method, unless a rate limit
// is in force. It records the limit that request meets, and the end of a series
// of them.
func (l limits) guard(ctx context.Context, method string, request func() error) error {
	record, err := l.read()
	if err != nil {
		return err
	}
	if time.Now().Before(record.BlockedUntil) {
		return &RateLimitError{Until: record.BlockedUntil}
	}
	err = request()
	if retryAfter, limited := rateLimit(err); limited {
		return l.limit(ctx, method, retryAfter, err)
	}
	if err == nil && record.Method == method {
		return l.recovered(ctx, record)
	}
	return err
}

// limit records a rate limit answer and returns the error for it. The answer
// counts even if ctx has ended since. It is lost only where reading its body
// failed and the status alone does not get here: from the token endpoint, or
// with HTTP 403.
func (l limits) limit(ctx context.Context, method, retryAfter string, cause error) error {
	now := time.Now()
	asked := askedDelay(retryAfter, now)
	// Without the record, the answer alone says how long to wait.
	limit := &RateLimitError{Until: now.Add(cmp.Or(asked, firstBackoff)), cause: cause}
	saving, cancel := context.WithTimeout(context.WithoutCancel(ctx), lockTimeout)
	defer cancel()
	err := l.update(saving, func(record *limitRecord) {
		record.add(method, asked, now)
		limit.Until = record.BlockedUntil
	})
	if err != nil {
		return errors.Join(limit, err)
	}
	return limit
}

// recovered ends the backoff series after the limited method worked again. If
// the record is no longer the one from before that request, a new rate limit
// began meanwhile, and its series goes on.
func (l limits) recovered(ctx context.Context, before limitRecord) error {
	return l.update(ctx, func(record *limitRecord) {
		if record.sameLimit(before) {
			record.Strikes, record.Method = 0, ""
		}
	})
}

// read returns the record; none yet is an empty one.
func (l limits) read() (limitRecord, error) {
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
	// The clock was wrong then, or is now. No answer asks for more than the
	// longest wait.
	now := time.Now()
	if record.Recorded.After(now) || record.BlockedUntil.After(now.Add(maxRetryAfter)) {
		record.BlockedUntil = time.Time{}
	}
	return record, nil
}

// update applies change under a file lock, so that no process loses the rate
// limit of another.
func (l limits) update(ctx context.Context, change func(*limitRecord)) (err error) {
	lock := flock.New(filepath.Join(l.dir, limitLock))
	if _, err := lock.TryLockContext(ctx, lockRetryInterval); err != nil {
		if errors.Is(err, ctx.Err()) {
			return fmt.Errorf("lock rate limit record: %w", err)
		}
		return stateError("lock rate limit record", err)
	}
	defer func() { err = errors.Join(err, lock.Unlock()) }()
	record, err := l.read()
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
