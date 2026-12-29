package controller

import (
	"context"
	"errors"
	"regexp"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/templates"
)

const codexStopHomeUIDAnnotation = v1alpha1.LabelPrefix + "codex-stop-home-uid"

var (
	codexStopDigest          = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	codexStopRepository      = regexp.MustCompile(`^(([A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?([.][A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?)*|\[[a-fA-F0-9:]+\])(:[0-9]+)?/)?[a-z0-9]+(([._]|__|-+)[a-z0-9]+)*(/[a-z0-9]+(([._]|__|-+)[a-z0-9]+)*)*$`)
	errCodexStopOriginalHome = errors.New("the pod's original HOME claim could not be confirmed")
)

// Record the original claim at pod creation. A claim first read at stop
// could be a same-name replacement.
func (r *Reconciler) bindCodexStopPodHome(ctx context.Context, s *v1alpha1.AgentSession, pod *corev1.Pod, claim *corev1.PersistentVolumeClaim) error {
	name, uid, recorded := codexStopRecordedHome(s)
	if !recorded && !CodexStopPodNamed(s, pod) {
		return nil
	}
	if r.APIReader == nil || claim == nil || claim.UID == "" {
		return errCodexStopOriginalHome
	}
	var current corev1.PersistentVolumeClaim
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(claim), &current); err != nil ||
		current.UID != claim.UID || !codexStopUsesHome(s, pod, &current) {
		return errCodexStopOriginalHome
	}
	// ensure and startHoldPod already fence active operations. Check again
	// here at construction before binding the recorded claim.
	if recorded && (codexStopPending(s) || !codexStopHomeMatches(s, &current, name, uid)) {
		return errCodexStopOriginalHome
	}
	annotateCodexStopHome(pod, string(current.UID))
	return nil
}

func annotateCodexStopHome(pod *corev1.Pod, uid string) {
	if pod.Annotations == nil {
		pod.Annotations = make(map[string]string)
	}
	pod.Annotations[codexStopHomeUIDAnnotation] = uid
}

func codexStopUsesHome(s *v1alpha1.AgentSession, pod *corev1.Pod, claim *corev1.PersistentVolumeClaim) bool {
	if claim.Name != HomeClaimName(s.Name) || claim.Namespace != s.Namespace || claim.UID == "" ||
		!claim.DeletionTimestamp.IsZero() || !controlledBySessionObject(claim, s) || !privateExecutorUsesHome(pod, claim.Name) {
		return false
	}
	container := codexStopAgentContainer(pod)
	if container == nil {
		return false
	}
	for _, mount := range container.VolumeMounts {
		if mount.MountPath == templates.HomePath {
			return mount.Name == "home" && !mount.ReadOnly && mount.SubPath == "" && mount.SubPathExpr == ""
		}
	}
	return false
}

// A pullable runtime image ID identifies a manifest. A bare runtime hash
// can be a config ID, so it can only corroborate an existing identical pin.
func codexStopPullableImage(specImage, imageID string) string {
	if len(specImage) > 512 || len(imageID) > 512 {
		return ""
	}
	specRepo, pin, pinned := strings.Cut(specImage, "@")
	// Drop a tag, leaving any registry port intact.
	if colon := strings.LastIndexByte(specRepo, ':'); colon > strings.LastIndexByte(specRepo, '/') {
		specRepo = specRepo[:colon]
	}
	if !codexStopRepository.MatchString(specRepo) || pinned && !codexStopDigest.MatchString(pin) {
		return ""
	}

	imageID = strings.TrimPrefix(imageID, "docker-pullable://")
	if pinned && imageID == pin {
		return specRepo + "@" + pin
	}
	repo, digest, ok := strings.Cut(imageID, "@")
	if ok && repo == specRepo && codexStopDigest.MatchString(digest) && (!pinned || pin == digest) {
		return imageID
	}
	return ""
}
