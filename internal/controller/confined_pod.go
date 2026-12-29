package controller

import (
	"errors"
	"path"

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
	duetGitHubSecret     = "dev-env-duet-gh-token"
)

func validateConfinedPodInputs(s *v1alpha1.AgentSession, t *templates.Templates, p templates.Profile) error {
	if p.KubernetesAccess != templates.KubernetesAccessNone || p.ServiceAccount != "" {
		return sessionInvalidError{errors.New("confined sessions require an ordinary profile with kubernetesAccess: none")}
	}
	if s.Spec.Mode != v1alpha1.ModeTask ||
		(s.Spec.Agent != v1alpha1.AgentClaude && s.Spec.Agent != v1alpha1.AgentCodex) ||
		s.Spec.Workspace != nil || s.Spec.ProjectCanary != nil || s.Spec.PrivatePilot != nil || s.Spec.CommonRules != nil ||
		s.Spec.Restore != "" || s.Spec.Caller != "" || s.Spec.CoordinatorInstructions || s.Spec.CoordinatorInstructionPublisher {
		return sessionInvalidError{errors.New("confined pods require an ordinary private Claude or Codex task")}
	}
	if staticTokenFor(s) && (t.Claude.StaticToken.Name != "dev-env-claude-secret" || t.Claude.StaticToken.Key != "CLAUDE_CODE_OAUTH_TOKEN") {
		return sessionInvalidError{errors.New("the confined Claude task needs the reviewed model credential")}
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
		operatorTokenVolume(),
	}
	mounts := []corev1.VolumeMount{
		{Name: "home", MountPath: templates.HomePath},
		{Name: "scratch", MountPath: templates.SharedPath},
		{Name: "rescue", MountPath: path.Join(templates.SharedPath, rescue), SubPath: rescue},
		{Name: "tmp", MountPath: templates.TmpPath},
		{Name: "api-token", MountPath: templates.APITokenDir, ReadOnly: true},
	}
	// The image reads these GitOps config directories for session setup.
	// ConfigMap name and destination must both match the reviewed inputs.
	for _, m := range t.Mounts {
		if confinedConfigMount(m) {
			volumes = append(volumes, templateVolume(m))
			mounts = append(mounts, corev1.VolumeMount{Name: m.Name, MountPath: m.Path, ReadOnly: true})
		}
	}
	for _, m := range p.Mounts {
		key := ""
		switch {
		case m.Name == "gh-token" && m.Path == rescueGitHubMountPath && m.Secret == duetGitHubSecret && m.ConfigMap == "":
			key = "gh_token"
		case !hold && s.Spec.Agent == v1alpha1.AgentCodex && confinedCodexMount(m):
			key = "access.json"
		}
		if key != "" {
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
