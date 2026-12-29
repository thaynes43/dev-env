package portal

import (
	"testing"
	"time"
)

func TestAskDecisionTimeUsesNewYorkAndThePageClock(t *testing.T) {
	for _, tc := range []struct {
		at, now, local, relative string
	}{
		{"2026-01-12T18:00:00Z", "2026-01-12T17:42:00Z", "12 Jan 2026, 1:00 pm EST", "in 18 min"},
		{"2026-07-12T18:00:00Z", "2026-07-12T18:18:00Z", "12 Jul 2026, 2:00 pm EDT", "18 min ago"},
		{"2026-01-12T18:00:00Z", "2026-01-12T16:01:00Z", "12 Jan 2026, 1:00 pm EST", "in 1 hr 59 min"},
		{"2026-07-12T18:00:00Z", "2026-07-13T17:59:00Z", "12 Jul 2026, 2:00 pm EDT", "23 hr 59 min ago"},
		{"2026-07-12T18:00:00Z", "2026-07-13T18:00:00Z", "12 Jul 2026, 2:00 pm EDT", "1 d ago"},
	} {
		t.Run(tc.relative, func(t *testing.T) {
			at, err := time.Parse(time.RFC3339, tc.at)
			if err != nil {
				t.Fatal(err)
			}
			now, err := time.Parse(time.RFC3339, tc.now)
			if err != nil {
				t.Fatal(err)
			}
			// The operator may supply a timestamp with its own offset.
			at = at.In(time.FixedZone("fixture", 8*60*60))
			want := askDecisionTime{UTC: tc.at, Local: tc.local, Relative: tc.relative}
			if got := decisionTime(at, now); got != want {
				t.Fatalf("got %+v, want %+v", got, want)
			}
		})
	}
}
