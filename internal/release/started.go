package release

import "time"

// Started is when this process began, by the wall clock, asked now. A release
// counts only if it was shown after that ([Intent.Fresh]).
//
// It is the later of two answers: what the clock said then, and what it says
// now less the time this machine has been awake since. A clock that was behind
// as the process began would otherwise let in what was shown before it.
func Started() func() time.Time {
	at := time.Now()
	return func() time.Time {
		now := time.Now()
		return startedAt(at, now, now.Sub(at)) // by the monotonic clock, which stands while the machine sleeps
	}
}

func startedAt(at, now time.Time, awake time.Duration) time.Time {
	at, now = at.Round(0), now.Round(0).Add(-awake)
	if now.After(at) {
		return now
	}
	return at
}
