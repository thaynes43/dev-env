package controller

import (
	"errors"
	"path"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/ptr"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/projectcanary"
	"github.com/thaynes43/dev-env/internal/templates"
)

const (
	confinedScratchLimit = "128Mi"
	confinedClaudeSecret = "dev-env-duet-claude-secret"
	confinedHoldMargin   = 30 * time.Second
)

func validateConfinedPodInputs(s *v1alpha1.AgentSession, p templates.Profile, hold bool) error {
	if p.KubernetesAccess != templates.KubernetesAccessNone || p.ServiceAccount != "" {
		return sessionInvalidError{errors.New("confined sessions require an ordinary profile with kubernetesAccess: none")}
	}
	if s.Spec.Mode != v1alpha1.ModeTask ||
		(s.Spec.Agent != v1alpha1.AgentClaude && s.Spec.Agent != v1alpha1.AgentCodex) ||
		s.Spec.Workspace != nil || s.Spec.ProjectCanary != nil || s.Spec.PrivatePilot != nil || s.Spec.CommonRules != nil ||
		s.Spec.Restore != "" || s.Spec.Caller != "" || s.Spec.CoordinatorInstructions || s.Spec.CoordinatorInstructionPublisher {
		return sessionInvalidError{errors.New("confined pods require an ordinary private Claude or Codex task")}
	}
	if !hold {
		if err := CheckConfinedCredentials(p, s.Spec.Agent); err != nil {
			return sessionInvalidError{err}
		}
	}
	if s.Name == "" || s.Name != protocol.ConfinedSessionName(s.Annotations[v1alpha1.AnnotationDuetCreateAttempt]) {
		return sessionInvalidError{errors.New("confined sessions need their reserved rescue directory name")}
	}
	return nil
}

// confinedStorage builds only the volumes reviewed for confined executors and
// hold pods. The rescue shelf is available at the one directory assigned to
// this Session. Kubelet mounts its subPath underneath private scratch.
func confinedStorage(s *v1alpha1.AgentSession, t *templates.Templates, p templates.Profile, tmpLimit resource.Quantity, hold bool) ([]corev1.Volume, []corev1.VolumeMount) {
	rescue := path.Join(protocol.RescueRoot, s.Name)
	scratch := resource.MustParse(confinedScratchLimit)
	volumes := []corev1.Volume{
		{Name: "home", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: HomeClaimName(s.Name)}}},
		{Name: "scratch", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: &scratch}}},
		{Name: "rescue", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: protocol.ConfinedRescueClaim}}},
		{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: &tmpLimit}}},
	}
	mounts := []corev1.VolumeMount{
		{Name: "home", MountPath: templates.HomePath},
		{Name: "scratch", MountPath: templates.SharedPath},
		{Name: "rescue", MountPath: path.Join(templates.SharedPath, rescue), SubPath: rescue},
		{Name: "tmp", MountPath: templates.TmpPath},
	}
	if !hold {
		volumes = append(volumes, operatorTokenVolume())
		mounts = append(mounts, corev1.VolumeMount{Name: "api-token", MountPath: templates.APITokenDir, ReadOnly: true})
	}
	// The image reads these GitOps config directories for session setup.
	// ConfigMap name and destination must both match the reviewed inputs.
	for _, m := range t.Mounts {
		if confinedConfigMount(m) {
			volumes = append(volumes, templateVolume(m))
			mounts = append(mounts, corev1.VolumeMount{Name: m.Name, MountPath: m.Path, ReadOnly: true})
		}
	}
	if !hold && s.Spec.Agent == v1alpha1.AgentCodex {
		for _, m := range p.Mounts {
			if !confinedCodexMount(m) {
				continue
			}
			const key = "access.json"
			volumes = append(volumes, corev1.Volume{
				Name: m.Name, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
					SecretName: m.Secret, DefaultMode: m.DefaultMode,
					Items: []corev1.KeyToPath{{Key: key, Path: key}},
				}},
			})
			mounts = append(mounts, corev1.VolumeMount{Name: m.Name, MountPath: m.Path, ReadOnly: true})
		}
	}
	return volumes, mounts
}

func confinedConfigMount(m templates.Mount) bool {
	if m.Secret != "" {
		return false
	}
	switch m.Name {
	case "config-claude":
		return m.Path == "/opt/dev-env/config/claude" && m.ConfigMap == "dev-env-config-claude"
	case "config-codex":
		return m.Path == "/opt/dev-env/config/codex" && m.ConfigMap == "dev-env-config-codex"
	case "scripts":
		return m.Path == "/opt/dev-env/scripts" && m.ConfigMap == "dev-env-scripts"
	case "codex-requirements":
		return m.Path == "/etc/codex" && m.ConfigMap == "dev-env-codex-requirements"
	case "api-ca":
		return m.Path == "/opt/dev-env/api-ca" && m.ConfigMap == "dev-env-api-ca"
	default:
		return false
	}
}

func operatorTokenVolume() corev1.Volume {
	return corev1.Volume{Name: "api-token", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
		Sources: []corev1.VolumeProjection{{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{
			Audience: APITokenAudience, ExpirationSeconds: ptr.To[int64](apiTokenSeconds), Path: "token",
		}}},
	}}}
}

// CheckConfinedCredentials also runs at API admission, before any start charge.
func CheckConfinedCredentials(p templates.Profile, agent v1alpha1.AgentKind) error {
	for _, m := range p.Mounts {
		if m.Name == "gh-token" {
			return errors.New("the Claude Duet profile must omit the gh-token mount")
		}
	}
	if agent == v1alpha1.AgentCodex && !slices.ContainsFunc(p.Mounts, confinedCodexMount) {
		return errors.New("Claude Duet Codex starts require a codex-access mount in the duet profile")
	}
	return nil
}

func confinedCodexMount(m templates.Mount) bool {
	return m.Name == "codex-access" && m.Path == projectcanary.CodexAccessPath &&
		m.Secret == projectcanary.CodexAccessSecret && m.ConfigMap == ""
}

func confinedTemplateEnv(s *v1alpha1.AgentSession, t *templates.Templates, p templates.Profile, hold bool) []corev1.EnvVar {
	// Opaque imports and arbitrary Secret refs would introduce authority
	// outside the confined pod's inputs.
	settings := map[string]string{
		"CLAUDE_CONFIG_DIR":   "/home/dev/.claude",
		"CODEX_HOME":          "/home/dev/.codex",
		"DISABLE_AUTOUPDATER": "1",
		"AGENTD_API_CA_FILE":  "/opt/dev-env/api-ca/ca.crt",
	}
	var env []corev1.EnvVar
	for _, vars := range [][]corev1.EnvVar{t.Env, p.Env} {
		for _, e := range vars {
			if e.ValueFrom != nil || e.Value == "" {
				continue
			}
			if settings[e.Name] == e.Value {
				env = append(env, e)
			}
		}
	}
	if !hold && s.Spec.Agent == v1alpha1.AgentCodex {
		for _, m := range p.Mounts {
			if confinedCodexMount(m) {
				env = append(env, corev1.EnvVar{Name: "AGENTD_CODEX_ACCESS_FILE", Value: projectcanary.CodexAccessPath + "/access.json"})
				break
			}
		}
	}
	return env
}
