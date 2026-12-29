package apiserver

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/controller"
)

const duetKeptHomeLimit = 4

func (s *Server) checkDuetKeptHomes(ctx context.Context, sessions duetSessions) error {
	var claims corev1.PersistentVolumeClaimList
	if err := s.Live.List(ctx, &claims, client.InNamespace(s.Policy.SessionNamespace), client.MatchingLabels{
		v1alpha1.LabelProfile: duetProfile,
	}); err != nil {
		return fromKubeError(err, "count Claude Duet HOME claims kept after a failed rescue")
	}
	kept := 0
	for i := range claims.Items {
		claim := &claims.Items[i]
		owner := metav1.GetControllerOf(claim)
		if owner == nil || owner.Kind != "AgentSession" || owner.APIVersion != v1alpha1.GroupVersion.String() ||
			claim.Name != controller.HomeClaimName(owner.Name) {
			continue
		}
		sess := sessions.sessions[owner.Name]
		if sess == nil || sess.UID == "" || sess.UID != owner.UID || !sess.Spec.Confined ||
			sess.Status.Rescue == nil || sess.Status.Rescue.Superseded || sess.Status.Rescue.Result != v1alpha1.RescueFailed {
			continue
		}
		kept++
		if kept >= duetKeptHomeLimit {
			return tooManyRequests("Claude Duet has %d or more HOME claims kept after failed rescue; follow the Clear a kept HOME step in docs/confined-rescue.md", duetKeptHomeLimit)
		}
	}
	return nil
}
