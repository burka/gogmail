package gmail

// Reading names the internal reader; tests drive single requests through it.
type Reading = *reader

var (
	NewReader   = newReader
	ListLabeled = (*reader).listLabeled
	Raw         = (*reader).raw
	LabelID     = func(r *reader) string { return r.labelID }
)

// ErrMessageGone is what Raw answers for a message Fetch has to skip.
var ErrMessageGone = errMessageGone
