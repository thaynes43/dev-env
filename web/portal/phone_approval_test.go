package portal

import (
	"strings"
	"testing"
	"time"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

func TestPhoneApprovalRequesterClosure(t *testing.T) {
	now := time.Date(2026, time.December, 30, 19, 0, 0, 0, time.UTC)
	ask := apiv1.Ask{
		ID: "ask-0123456789abcdef", Type: apiv1.AskTypeApproval,
		Question: `Approve the <fixture> check?`, State: apiv1.AskStateWithdrawn,
		CreatedAt: now.Add(-time.Hour), ExpiresAt: now.Add(time.Hour),
		Scope:   &apiv1.AskScope{Action: "Run a check", Target: "Fixture", ExpiresAt: now.Add(time.Hour)},
		Context: apiv1.AskContext{SessionName: "fixture-session", SessionUID: "fixture-uid"},
		Closure: &apiv1.AskClosure{Reason: apiv1.AskClosureRequesterEnded, At: now},
	}
	raw, _, err := RenderPhoneApproval(PhoneApprovalPage{
		Screen: "request", Ask: &ask, Now: now, CanAnswer: true, CSRF: "fixture", Digest: "fixture",
	}, 128<<10)
	if err != nil {
		t.Fatal(err)
	}
	body := string(raw)
	if !strings.Contains(body, askRequesterEndedText) || !strings.Contains(body, "&lt;fixture&gt;") ||
		strings.Contains(body, "<fixture>") || strings.Contains(body, "<form") ||
		strings.Contains(body, "The agent took this request back.") {
		t.Fatal("phone approval did not render the escaped, read-only closure")
	}
}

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
