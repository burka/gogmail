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
	// Gmail allows 6,000 quota units per user per minute. A burst plus one
	// minute of refill must stay within that: 1,000 + 5,000.
	// https://developers.google.com/workspace/gmail/api/reference/quota
	unitInterval = time.Minute / 5000
	burstUnits   = 1000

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

// QuotaUnits is what one request of an API method costs, for the method names
// that key Usage.Days (such as "messages.get"); 0 for any other name.
func QuotaUnits(method string) int {
	for _, m := range []apiMethod{labelsList, messagesList, messagesGet} {
		if m.name == method {
			return m.units
		}
	}
	return 0
}

// DownloadEstimate is how long Fetch takes at least to download that many
// messages within Gmail's quota, not counting transfer time.
func DownloadEstimate(messages int) time.Duration {
	return time.Duration(max(0, messages*messagesGet.units-burstUnits)) * unitInterval
}

// ErrRateLimited means Gmail or Google's token endpoint asked to slow down; see
// RateLimitError.
var ErrRateLimited = errors.New("gmail rate limit reached")

// RateLimitError says when the next request is allowed. Until then Fetch
// fails with it without calling the API, also after a restart.
type RateLimitError struct {
	Until time.Time
	cause error
}

func (e *RateLimitError) Error() string {
	message := fmt.Sprintf("%v: next request allowed at %s", ErrRateLimited, e.Until.Format("2006-01-02 15:04:05 MST"))
	if e.cause != nil {
		message += fmt.Sprintf(" (%v)", e.cause)
	}
	return message
}

// Unwrap makes errors.Is(err, ErrRateLimited) hold.
func (e *RateLimitError) Unwrap() []error {
	if e.cause == nil {
		return []error{ErrRateLimited}
	}
	return []error{ErrRateLimited, e.cause}
}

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

// retryDelay honours a Retry-After header (seconds or HTTP date). Without one
// it doubles with every strike.
func retryDelay(retryAfter string, strikes int, now time.Time) time.Duration {
	// Beyond the range of int, Atoi still returns the nearest value.
	seconds, err := strconv.Atoi(retryAfter)
	if (err == nil || errors.Is(err, strconv.ErrRange)) && seconds > 0 {
		return time.Duration(min(seconds, int(maxRetryAfter/time.Second))) * time.Second
	}
	if at, err := http.ParseTime(retryAfter); err == nil && at.After(now) {
		return min(at.Sub(now), maxRetryAfter)
	}
	delay := firstBackoff
	for i := 1; i < strikes && delay < maxBackoff; i++ {
		delay *= 2
	}
	return min(delay, maxBackoff)
}
