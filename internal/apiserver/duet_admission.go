package apiserver

import (
	"context"
	"net/http"
	"slices"
	"strconv"
	"time"
	_ "time/tzdata" // Keep the IANA time zone available in the operator image.

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

const duetTimezone = "America/New_York"

var duetLocation, duetLocationErr = time.LoadLocation(duetTimezone)

type startWindow struct{ from, to int }

func parseStartWindow(w *v1alpha1.CallerPolicyStartWindow) (startWindow, bool) {
	if w == nil || w.Timezone != duetTimezone || len(w.From) != 5 || len(w.To) != 5 || w.From == w.To {
		return startWindow{}, false
	}
	from, fromErr := time.Parse("15:04", w.From)
	to, toErr := time.Parse("15:04", w.To)
	return startWindow{from.Hour()*60 + from.Minute(), to.Hour()*60 + to.Minute()}, fromErr == nil && toErr == nil
}

func validStartLimits(p v1alpha1.CallerPolicySpec) bool {
	daily, workers, weekly := p.MaxStartsPerDay, p.MaxWorkerStartsPerDay, p.WeeklyAllowanceCutoffPercent
	if p.ServiceAccount != duetAccount {
		return daily == nil && workers == nil && weekly == nil && p.StartWindow == nil
	}
	_, windowOK := parseStartWindow(p.StartWindow)
	return windowOK && daily != nil && *daily >= 1 && *daily <= 24 &&
		workers != nil && *workers >= 1 && *workers <= 12 && weekly != nil && *weekly >= 1 && *weekly <= 95
}

func (w startWindow) contains(local time.Time) bool {
	minute := local.Hour()*60 + local.Minute()
	if w.from < w.to {
		return minute >= w.from && minute < w.to
	}
	return minute >= w.from || minute < w.to
}

// nextOpening searches successive UTC-offset intervals. When a clock jumps,
// it checks the new wall time before trying another scheduled opening. This
// handles skipped and repeated hours without guessing which offset to use.
func (w startWindow) nextOpening(local time.Time) time.Time {
	for !w.contains(local) {
		year, month, day := local.Date()
		_, offset := local.Zone()
		next := time.Date(year, month, day, w.from/60, w.from%60, 0, 0, time.UTC).Add(-time.Duration(offset) * time.Second)
		if !next.After(local) {
			next = next.Add(24 * time.Hour)
		}
		_, transition := local.ZoneBounds()
		if transition.IsZero() || next.Before(transition) {
			return next.In(local.Location())
		}
		local = transition
	}
	return local
}

// Only a new coordinator is subject to local start hours.
func checkDuetStartHours(p v1alpha1.CallerPolicySpec, now time.Time) error {
	window, ok := parseStartWindow(p.StartWindow)
	if !ok || duetLocationErr != nil {
		return newError(http.StatusServiceUnavailable, apiv1.CodeUnavailable, "Claude Duet start window cannot be verified")
	}
	local := now.In(duetLocation)
	if !window.contains(local) {
		return tooManyRequests("Claude Duet starts are outside the start window; next opening is %s (%s)", window.nextOpening(local).Format(time.RFC3339), duetTimezone)
	}
	return nil
}

func (s *Server) checkDuetAllowance(ctx context.Context, p v1alpha1.CallerPolicySpec, agent string, now time.Time) error {
	var cm corev1.ConfigMap
	err := s.Live.Get(ctx, client.ObjectKey{Namespace: SessionAllowanceNamespace, Name: SessionAllowanceName}, &cm)
	if err != nil && !apierrors.IsNotFound(err) {
		return newError(http.StatusServiceUnavailable, apiv1.CodeUnavailable, "Claude Duet cannot read the %s weekly allowance", agent)
	}
	entry, ok := decodeSessionAllowanceEntry(agent, cm.Data[sessionAllowanceKey(agent)])
	if !ok || !cm.DeletionTimestamp.IsZero() {
		return newError(http.StatusServiceUnavailable, apiv1.CodeUnavailable, "Claude Duet has no %s weekly allowance reading", agent)
	}
	reading := entry.Readings[0]
	weekly := slices.IndexFunc(reading.Windows, func(w protocol.AllowanceWindow) bool {
		return w.Minutes == protocol.WeeklyAllowanceMinutes
	})
	if weekly == -1 || reading.ReadAt.After(now) {
		return newError(http.StatusServiceUnavailable, apiv1.CodeUnavailable, "Claude Duet has no valid %s weekly allowance reading", agent)
	}
	if now.Sub(reading.ReadAt) > 24*time.Hour {
		return newError(http.StatusServiceUnavailable, apiv1.CodeUnavailable, "Claude Duet %s weekly allowance reading is older than 24 hours", agent)
	}
	w := reading.Windows[weekly]
	// The stored entry decoder validated the percentage's decimal syntax and bounds.
	used, _ := strconv.ParseFloat(w.UsedPercent, 64)
	if now.Before(w.ResetsAt) && used >= float64(*p.WeeklyAllowanceCutoffPercent) {
		return tooManyRequests("Claude Duet %s weekly allowance reached the %d percent cutoff", agent, *p.WeeklyAllowanceCutoffPercent)
	}
	return nil
}
