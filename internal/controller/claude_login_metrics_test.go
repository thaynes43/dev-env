package controller

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
)

func TestClaudeLoginMetricsUseObservationAgeAndSessionLifetime(t *testing.T) {
	now := time.Date(2026, 12, 25, 3, 0, 0, 0, time.UTC)
	at := func(t time.Time) protocol.ClaudeAuthTimestamp {
		return protocol.ClaudeAuthTimestamp(t.Format(time.RFC3339Nano))
	}
	s := sessionWith("work", v1alpha1.PhaseRunning)
	s.Spec.Agent = v1alpha1.AgentClaude
	s.Status.Agent = &v1alpha1.AgentStatus{Status: protocol.AgentBusy}
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	k8s := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(s).WithObjects(s).Build()
	collector := &SessionCollector{Reader: k8s, Namespace: s.Namespace, Now: func() time.Time { return now }}
	read := func() []string {
		t.Helper()
		return slices.DeleteFunc(gather(t, collector), func(line string) bool {
			return !strings.HasPrefix(line, "dev_env_session_claude_")
		})
	}
	save := func() {
		t.Helper()
		heartbeat := metav1.NewTime(now)
		s.Status.Agent.LastHeartbeat = &heartbeat
		if err := k8s.Status().Update(t.Context(), s); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want ...string) {
		t.Helper()
		slices.Sort(want)
		if got := read(); !slices.Equal(got, want) {
			t.Fatalf("series = %v, want %v", got, want)
		}
	}
	series := func(metric string, value int) string {
		return metric + "{session=work} " + strconv.Itoa(value)
	}
	stateSeries := func(state string, value int) string {
		return MetricClaudeSubagents + "{session=work,state=" + state + "} " + strconv.Itoa(value)
	}

	check()
	rejected := now
	s.Status.ClaudeLoginState = &protocol.ClaudeLoginState{
		Rejection: &protocol.ClaudeLoginRejection{ObservedAt: at(now), Since: at(rejected)},
	}
	save()
	check(series(MetricClaudeRejectionAge, 0))

	now = rejected.Add(time.Minute)
	s.Status.ClaudeLoginState.Rejection = &protocol.ClaudeLoginRejection{ObservedAt: at(now)}
	save()
	check() // The ordinary refresh cleared before the warning threshold.

	rejected = now.Add(time.Minute)
	now = rejected
	s.Status.ClaudeLoginState.Rejection = &protocol.ClaudeLoginRejection{ObservedAt: at(now), Since: at(rejected)}
	save()
	now = rejected.Add(protocol.ClaudeLoginRejectionWarningAge - time.Second)
	check(series(MetricClaudeRejectionAge, 179))
	now = now.Add(time.Second)
	check(series(MetricClaudeRejectionAge, 180))
	now = rejected.Add(protocol.ClaudeLoginStateMaxAge)
	save()
	check() // A newer heartbeat does not keep the old series alive.

	written := now
	s.Status.ClaudeLoginState = &protocol.ClaudeLoginState{
		Rejection: &protocol.ClaudeLoginRejection{ObservedAt: at(now)},
		Subagents: &protocol.ClaudeLoginSubagents{
			ObservedAt: at(now), Stopped: 1, Interrupted: 1, UnknownState: 1, NoID: 1,
			RejectedRequests: 3, StoppedAfterNewerLoginSince: at(written),
		},
	}
	save()
	check(stateSeries("answered", 0), stateSeries("stopped", 1), stateSeries("unknown", 1), series(MetricClaudeStoppedAge, 0))

	now = written.Add(protocol.ClaudeLoginStoppedWarningAge - time.Second)
	s.Status.ClaudeLoginState.Subagents.ObservedAt = at(now)
	save()
	check(stateSeries("answered", 0), stateSeries("stopped", 1), stateSeries("unknown", 1), series(MetricClaudeStoppedAge, 1799))
	now = now.Add(time.Second)
	check(stateSeries("answered", 0), stateSeries("stopped", 1), stateSeries("unknown", 1), series(MetricClaudeStoppedAge, 1800))

	counts := s.Status.ClaudeLoginState.Subagents
	counts.Stopped, counts.Answered, counts.StoppedAfterNewerLoginSince = 0, 1, ""
	counts.ObservedAt = at(now)
	save()
	check(stateSeries("answered", 1), stateSeries("stopped", 0), stateSeries("unknown", 1))
	s.Status.Agent.Status = protocol.AgentExited
	save()
	check()

	s.Status.Agent.Status = protocol.AgentIdle
	save()
	check(stateSeries("answered", 1), stateSeries("stopped", 0), stateSeries("unknown", 1))
	if err := k8s.Delete(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	check()
}
