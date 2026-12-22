package main

import (
	"errors"

	"github.com/burka/gogmail/gmail"
)

// The library's errors do not know this command; these marks and nextStep say
// what to type.
var (
	errNoAuthorization = errors.New("no usable saved authorization")
	errConsentFailed   = errors.New("consent failed")
	errOutput          = errors.New("output directory is not writable")
)

// marked tags err for nextStep without changing its message.
type marked struct {
	error
	mark error
}

func (m marked) Unwrap() []error { return []error{m.error, m.mark} }

// nextStep is what the user can do about err, empty if the message says it all.
func nextStep(err error) string {
	switch {
	case errors.Is(err, errOutput):
		return "give --out a directory you can write to"
	case errors.Is(err, gmail.ErrClientRejected):
		return "run gogmail auth --client-secret-file FILE with a newly downloaded client_secret.json"
	case errors.Is(err, errConsentFailed):
		return "fix the cause above, then run the same gogmail auth command again"
	case errors.Is(err, errNoAuthorization):
		return "run gogmail auth --client-secret-file FILE with the client_secret.json of your \"Desktop app\" OAuth client"
	case errors.Is(err, gmail.ErrReauthorize):
		return "run gogmail auth"
	}
	return ""
}
