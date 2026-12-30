package portal

import (
	"testing"
	"time"
)

func TestPhoneApprovalTimeUsesEasternDateAndWords(t *testing.T) {
	winter := time.Date(2026, time.December, 30, 2, 32, 0, 0, time.UTC)
	summer := time.Date(2026, time.June, 30, 1, 32, 0, 0, time.UTC)
	for _, test := range []struct {
		at          time.Time
		until       time.Duration
		date, words string
	}{
		{winter, 29 * 24 * time.Hour, "29 Dec 2026, 9:32 pm EST", "in 29 days"},
		{summer, 24 * time.Hour, "29 Jun 2026, 9:32 pm EDT", "in 1 day"},
	} {
		got := phoneTime(test.at, test.at.Add(-test.until))
		if got.Local != test.date || got.Relative != test.words {
			t.Errorf("got %q (%s), want %q (%s)", got.Local, got.Relative, test.date, test.words)
		}
	}
	if got := PhoneApprovalSetupDate(winter); got != "29 Dec 2026" {
		t.Errorf("phone setup date %q crosses the wrong midnight", got)
	}
}
