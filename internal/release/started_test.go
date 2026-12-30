package release

import (
	"testing"
	"time"
)

func TestStartedAt_IsTheLaterOfTheTwoAnswers(t *testing.T) {
	at := time.Unix(1_800_000_000, 0)
	for name, tc := range map[string]struct {
		clock, awake time.Duration
		want         time.Duration
	}{
		"a clock that ran along":        {time.Hour, time.Hour, 0},
		"a clock that was a day behind": {25 * time.Hour, time.Hour, 24 * time.Hour},
		"a clock that was put back":     {-time.Hour, time.Hour, 0},
		"an hour's sleep":               {2 * time.Hour, time.Hour, time.Hour},
	} {
		if got := startedAt(at, at.Add(tc.clock), tc.awake); !got.Equal(at.Add(tc.want)) {
			t.Errorf("%s: %s after the start", name, got.Sub(at))
		}
	}
	if got := Started()(); time.Since(got).Abs() > time.Minute {
		t.Errorf("this process began %s", got)
	}
}
