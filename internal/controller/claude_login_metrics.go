package controller

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
)

var (
	claudeSubagentsDesc = prometheus.NewDesc(MetricClaudeSubagents,
		"Recorded Claude subagent incidents by observed state in a live session, while the observation is current.",
		[]string{"session", "state"}, nil)
	claudeRejectionAgeDesc = prometheus.NewDesc(MetricClaudeRejectionAge,
		"Seconds a Claude rejection has stood without recovery, while there is a current observation of the standing rejection.",
		[]string{"session"}, nil)
	claudeStoppedAgeDesc = prometheus.NewDesc(MetricClaudeStoppedAge,
		"Seconds since a newer login was available to a Claude subagent still observed stopped, using the oldest evidenced stop.",
		[]string{"session"}, nil)
)

func collectClaudeLoginMetrics(ch chan<- prometheus.Metric, s *v1alpha1.AgentSession, now time.Time) {
	state := s.Status.ClaudeLoginState
	if s.Spec.Agent != v1alpha1.AgentClaude || !s.DeletionTimestamp.IsZero() || !state.Valid() {
		return
	}
	switch s.Status.Phase {
	case v1alpha1.PhaseRunning, v1alpha1.PhaseIdle, v1alpha1.PhaseDraining:
	default:
		return
	}
	if a := s.Status.Agent; a != nil {
		switch a.Status {
		case protocol.AgentExited, protocol.AgentFailed, protocol.AgentInterrupted:
			return
		}
	}
	if counts := state.Subagents; counts != nil && protocol.ClaudeLoginObservationFresh(now, counts.ObservedAt) {
		ch <- prometheus.MustNewConstMetric(claudeSubagentsDesc, prometheus.GaugeValue, float64(counts.Stopped), s.Name, "stopped")
		ch <- prometheus.MustNewConstMetric(claudeSubagentsDesc, prometheus.GaugeValue, float64(counts.Answered), s.Name, "answered")
		ch <- prometheus.MustNewConstMetric(claudeSubagentsDesc, prometheus.GaugeValue, float64(counts.UnknownState), s.Name, "unknown")
		if at := counts.StoppedAfterNewerLoginSince.Time(); !at.IsZero() {
			ch <- prometheus.MustNewConstMetric(claudeStoppedAgeDesc, prometheus.GaugeValue, now.Sub(at).Seconds(), s.Name)
		}
	}
	if r := state.Rejection; r != nil && r.Since != "" && protocol.ClaudeLoginObservationFresh(now, r.ObservedAt) {
		ch <- prometheus.MustNewConstMetric(claudeRejectionAgeDesc, prometheus.GaugeValue, now.Sub(r.Since.Time()).Seconds(), s.Name)
	}
}
