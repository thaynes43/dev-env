package apiserver

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

func setDuetAllowance(t *testing.T, f *fixture, agent, used string, readAt, resetsAt time.Time) {
	t.Helper()
	reading := StoredSessionReading{
		Session: "allowance-fixture", Source: protocol.AllowanceSourceOf(agent), ReadAt: readAt, ReportedAt: readAt,
		Windows: []protocol.AllowanceWindow{{Minutes: protocol.WeeklyAllowanceMinutes, UsedPercent: used, ResetsAt: resetsAt}},
	}
	data, err := json.Marshal(sessionAllowanceEntry{Schema: SessionAllowanceSchema, Provider: agent, Readings: []StoredSessionReading{reading}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	key := client.ObjectKey{Namespace: SessionAllowanceNamespace, Name: SessionAllowanceName}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}}
	switch err := f.c.Get(ctx, key, cm); {
	case apierrors.IsNotFound(err):
		cm.Data = map[string]string{sessionAllowanceKey(agent): string(data)}
		if err := f.c.Create(ctx, cm); err != nil {
			t.Fatal(err)
		}
	case err != nil:
		t.Fatal(err)
	default:
		cm.Data[sessionAllowanceKey(agent)] = string(data)
		if err := f.c.Update(ctx, cm); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDuetWeeklyAllowance(t *testing.T) {
	for _, tc := range []struct {
		name, used, reason string
		age, reset         time.Duration
		status             int
	}{
		{"below cutoff", "69.999999", "", time.Hour, time.Hour, http.StatusCreated},
		{"at cutoff", "70", "reached the 70 percent cutoff", time.Hour, time.Hour, http.StatusTooManyRequests},
		{"above cutoff", "100", "reached the 70 percent cutoff", time.Hour, time.Hour, http.StatusTooManyRequests},
		{"reset passed", "100", "", time.Hour, -time.Minute, http.StatusCreated},
		{"reset now", "100", "", time.Hour, 0, http.StatusCreated},
		{"last day boundary", "30", "", 24 * time.Hour, time.Hour, http.StatusCreated},
		{"stale even after reset", "100", "older than 24 hours", 25 * time.Hour, -time.Hour, http.StatusServiceUnavailable},
		{"only the other provider has a reading", "", "no claude weekly allowance reading", time.Hour, time.Hour, http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := meatballFixture(t, duetPolicy())
			bindDuetFixture(t, f)
			installDuetLedger(t, f)
			setDuetAllowance(t, f, "codex", "100", f.now.Add(-time.Hour), f.now.Add(time.Hour))
			if tc.used != "" {
				setDuetAllowance(t, f, "claude", tc.used, f.now.Add(-tc.age), f.now.Add(tc.reset))
			}
			w := f.do(http.MethodPost, apiv1.SessionsPath, tokDuet, duetRequest())
			if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.reason) {
				t.Fatalf("allowance gate: %d %s", w.Code, w.Body.String())
			}
			if tc.status != http.StatusCreated {
				wantDuetStartReason(t, w, tc.status, apiv1.ReasonStartNotCharged)
			}
		})
	}
}

func TestDuetWindowUsesEasternTimeAndReportsNextOpening(t *testing.T) {
	parse := func(raw string) time.Time {
		t.Helper()
		when, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			t.Fatal(err)
		}
		return when
	}
	for _, tc := range []struct {
		name, now, opening string
	}{
		{"before winter opening", "2026-12-28T11:59:59Z", "2026-12-28T07:00:00-05:00"},
		{"at winter opening", "2026-12-28T12:00:00Z", ""},
		{"last summer second", "2026-07-28T02:59:59Z", ""},
		{"at summer closing", "2026-07-28T03:00:00Z", "2026-07-28T07:00:00-04:00"},
		{"before spring transition", "2026-03-08T04:30:00Z", "2026-03-08T07:00:00-04:00"},
		{"before fall transition", "2026-11-01T03:30:00Z", "2026-11-01T07:00:00-05:00"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := meatballFixture(t, duetPolicy())
			bindDuetFixture(t, f)
			installDuetLedger(t, f)
			f.now = parse(tc.now).Truncate(time.Second)
			setDuetAllowance(t, f, "claude", "30", f.now.Add(-time.Hour), f.now.Add(time.Hour))
			if tc.opening == "" {
				createDuet(t, f, duetRequest())
				return
			}
			w := f.do(http.MethodPost, apiv1.SessionsPath, tokDuet, duetRequest())
			e := wantDuetStartReason(t, w, http.StatusTooManyRequests, apiv1.ReasonStartNotCharged)
			if !strings.Contains(e.Message, tc.opening) {
				t.Fatal(e.Message)
			}
		})
	}
}

func TestDuetWindowCrossingChangedClock(t *testing.T) {
	for _, tc := range []struct {
		name, now, opening string
		window             startWindow
	}{
		{"opening skipped then open", "2026-03-08T01:59:00-05:00", "2026-03-08T03:00:00-04:00", startWindow{150, 210}},
		{"whole window skipped", "2026-03-08T01:59:00-05:00", "2026-03-09T02:30:00-04:00", startWindow{150, 165}},
		{"repeated opening", "2026-11-01T01:50:00-04:00", "2026-11-01T01:30:00-05:00", startWindow{90, 105}},
		{"overnight after midnight", "2026-11-01T01:50:00-05:00", "2026-11-01T01:50:00-05:00", startWindow{1380, 120}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now, err := time.Parse(time.RFC3339, tc.now)
			if err != nil {
				t.Fatal(err)
			}
			if got := tc.window.nextOpening(now.In(duetLocation)).Format(time.RFC3339); got != tc.opening {
				t.Fatalf("next opening %s, want %s", got, tc.opening)
			}
		})
	}
}
