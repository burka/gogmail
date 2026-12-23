package gmail

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"time"
)

const (
	// The quota window is a minute, so shorter waits are pointless; daily and
	// bandwidth limits last hours, so longer ones only delay recovery.
	firstBackoff = time.Minute
	maxBackoff   = time.Hour
	// maxRetryAfter bounds what a Retry-After header can ask for.
	maxRetryAfter = 24 * time.Hour
)

// apiMethod is a Gmail API method and its cost in quota units.
type apiMethod struct {
	name  string
	units int
}

var (
	labelsList   = apiMethod{"labels.list", 1}
	messagesList = apiMethod{"messages.list", 5}
	messagesGet  = apiMethod{"messages.get", 60} // with format=raw
)

// RateLimitError means Gmail or Google's token endpoint asked to slow down.
// Until then [Client.Fetch] fails with it without calling the API, also after a
// restart.
type RateLimitError struct {
	// Until is when the next request is allowed.
	Until time.Time
	cause error
}

func (e *RateLimitError) Error() string {
	message := fmt.Sprintf("gmail rate limit reached: next request allowed at %s", e.Until.Format("2006-01-02 15:04:05 MST"))
	if e.cause != nil {
		message += fmt.Sprintf(" (%v)", e.cause)
	}
	return message
}

// Unwrap returns the answer that asked to slow down, or nil if the limit was
// known already and no request was sent.
func (e *RateLimitError) Unwrap() error { return e.cause }

// rateLimit reports whether the API or the token endpoint asked to slow down,
// and the Retry-After header it sent.
func rateLimit(err error) (retryAfter string, limited bool) {
	if apiErr, ok := errors.AsType[*apiError](err); ok {
		return apiErr.retryAfter, isRateLimit(apiErr)
	}
	if tokenErr, ok := errors.AsType[*tokenError](err); ok {
		return tokenErr.retryAfter, tokenErr.status == http.StatusTooManyRequests
	}
	return "", false
}

func isRateLimit(err *apiError) bool {
	if err.status == http.StatusTooManyRequests {
		return true
	}
	limits := []string{"rateLimitExceeded", "userRateLimitExceeded", "dailyLimitExceeded"}
	return err.status == http.StatusForbidden &&
		slices.ContainsFunc(err.reasons, func(r string) bool { return slices.Contains(limits, r) })
}

// askedDelay reads a Retry-After header (seconds or HTTP date); 0 without a
// usable one.
func askedDelay(retryAfter string, now time.Time) time.Duration {
	// Beyond the range of int, Atoi still returns the nearest value.
	seconds, err := strconv.Atoi(retryAfter)
	if (err == nil || errors.Is(err, strconv.ErrRange)) && seconds > 0 {
		return time.Duration(min(seconds, int(maxRetryAfter/time.Second))) * time.Second
	}
	if at, err := http.ParseTime(retryAfter); err == nil && at.After(now) {
		return min(at.Sub(now), maxRetryAfter)
	}
	return 0
}

// backoff doubles with every strike.
func backoff(strikes int) time.Duration {
	delay := firstBackoff
	for i := 1; i < strikes && delay < maxBackoff; i++ {
		delay *= 2
	}
	return min(delay, maxBackoff)
}
