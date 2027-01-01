package apiserver

import (
	"net/http"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

func TestSessionTmpShowBindsCurrentPodAndKeepsLegacyWire(t *testing.T) {
	now := newFixture(t).now
	for _, tc := range []struct {
		name string
		edit func(*v1alpha1.AgentSession, *corev1.Pod)
		want string
	}{
		{"partial", func(*v1alpha1.AgentSession, *corev1.Pod) {}, "/tmp in use: at least 7.0 GiB of 8.0 GiB (87%)"},
		{"complete", func(s *v1alpha1.AgentSession, _ *corev1.Pod) { s.Status.Agent.SessionTmp.Complete = true }, "/tmp in use: 7.0 GiB of 8.0 GiB (87%)"},
		{"absent", func(s *v1alpha1.AgentSession, _ *corev1.Pod) { s.Status.Agent.SessionTmp = nil }, "/tmp in use: Unknown"},
		{"expired", func(s *v1alpha1.AgentSession, _ *corev1.Pod) {
			s.Status.Agent.SessionTmp.ObservedAt = metav1.NewMicroTime(now.Add(-4 * time.Minute))
		}, "/tmp in use: Unknown"},
		{"previous pod", func(_ *v1alpha1.AgentSession, p *corev1.Pod) { p.UID = "other" }, "/tmp in use: Unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, p, claim := sizingObjects(now)
			s.Status.Agent.SessionTmp = &v1alpha1.SessionTmpStatus{
				UsedBytes: 7 << 30, LimitBytes: 8 << 30, ObservedAt: metav1.NewMicroTime(now),
			}
			tc.edit(s, p)
			f := newFixture(t, s, p, claim)
			legacy := f.do(http.MethodGet, apiv1.SessionPath(s.Name)+"?resize=v1", tokHuman, nil)
			if legacy.Code != http.StatusOK || strings.Contains(legacy.Body.String(), `"tmpUsage"`) {
				t.Fatalf("legacy show response changed: %d %s", legacy.Code, legacy.Body.String())
			}
			fleet := f.do(http.MethodGet, apiv1.FleetPath+"?resize=v1", tokHuman, nil)
			if fleet.Code != http.StatusOK || strings.Contains(fleet.Body.String(), `"tmpUsage"`) {
				t.Fatalf("fleet response changed: %d %s", fleet.Code, fleet.Body.String())
			}
			run := resourceSizingCLI(t, f.h, tokHuman, now)
			if got := run("show", s.Name); !strings.Contains(got, tc.want) {
				t.Fatalf("show missing %q: %s", tc.want, got)
			}
			if got := run("show", s.Name, "-o", "json"); strings.Contains(got, `"tmpUsage"`) {
				t.Fatalf("default JSON exposed tmp usage: %s", got)
			}
			// Compare the current client's negotiated JSON only. The old
			// client uses the legacy request checked above.
			t.Setenv("OP1547_LEGACY_AGENT_RUN", "")
			run = resourceSizingCLI(t, f.h, tokHuman, now)
			explicit := run("show", s.Name, "--resources", "-o", "json")
			if seen := strings.Contains(explicit, `"tmpUsage"`); seen == strings.HasSuffix(tc.want, "Unknown") {
				t.Fatalf("sizing JSON did not match text: %s", explicit)
			}
		})
	}
}
