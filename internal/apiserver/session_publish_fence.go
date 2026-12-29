package apiserver

import (
	"context"
	"net/http"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

const (
	sessionPublishFenceAnnotation = "dev-env.haynesops.com/session-publish-fence"
	sessionPublishFenceLifetime   = 2 * time.Minute
)

// The operator serves requests on every replica. A Session resource-version
// check serializes publishes across replicas, including their PR text writes.
// The fence outlives the bounded GitHub operation and limits recovery time
// when a replica stops before it can release the fence.
type publishFence struct {
	key   types.NamespacedName
	value string
	run   string
	until time.Time
}

func (s *Server) takePublishFence(ctx context.Context, c *caller) (publishFence, error) {
	fence := publishFence{key: types.NamespacedName{Namespace: c.session.Namespace, Name: c.session.Name}}
	if s.Client == nil {
		return fence, newError(http.StatusServiceUnavailable, apiv1.CodePublishRefused, "the operator could not reserve the session's publish")
	}
	sess, err := s.confinedSession(ctx, fence.key, c, true)
	if err != nil || !confinedOwn(c, sess) || publishRun(sess) != publishRun(c.session) {
		return fence, confinedDenied()
	}
	now := s.now().UTC()
	if held := sess.Annotations[sessionPublishFenceAnnotation]; held != "" {
		_, expiry, ok := strings.Cut(held, "/")
		until, err := time.Parse(time.RFC3339Nano, expiry)
		if !ok || err != nil || now.Before(until) {
			return fence, publishFenceBusy()
		}
	}

	fence.run = publishRun(sess)
	fence.until = now.Add(sessionPublishFenceLifetime)
	fence.value = string(uuid.NewUUID()) + "/" + fence.until.Format(time.RFC3339Nano)
	original := sess.DeepCopy()
	if sess.Annotations == nil {
		sess.Annotations = map[string]string{}
	}
	sess.Annotations[sessionPublishFenceAnnotation] = fence.value
	err = s.Client.Patch(ctx, sess, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{}))
	if apierrors.IsConflict(err) {
		return fence, publishFenceBusy()
	}
	if err != nil {
		return fence, newError(http.StatusServiceUnavailable, apiv1.CodePublishRefused, "the operator could not reserve the session's publish")
	}
	return fence, nil
}

func publishFenceBusy() error {
	return newError(http.StatusConflict, apiv1.CodeConflict, "another publish is in progress or its result has not been confirmed. Wait for it to finish")
}

func (s *Server) authorizePublishWrite(ctx context.Context, c *caller, fence publishFence) error {
	sess, err := s.confinedSession(ctx, fence.key, c, true)
	if err != nil || !confinedOwn(c, sess) {
		return confinedDenied()
	}
	if sess.Annotations[sessionPublishFenceAnnotation] != fence.value || publishRun(sess) != fence.run || !s.now().Before(fence.until) {
		return publishFenceBusy()
	}
	return s.AuthorizeConfinedPublish(ctx, c)
}

func (s *Server) releasePublishFence(ctx context.Context, c *caller, fence publishFence) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	for range 3 {
		sess, err := s.confinedSession(ctx, fence.key, c, true)
		if err != nil || !confinedOwn(c, sess) || sess.Annotations[sessionPublishFenceAnnotation] != fence.value {
			return
		}
		original := sess.DeepCopy()
		delete(sess.Annotations, sessionPublishFenceAnnotation)
		err = s.Client.Patch(ctx, sess, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{}))
		if !apierrors.IsConflict(err) {
			return
		}
	}
}
