package apiserver

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/controller"
	"github.com/thaynes43/dev-env/internal/templates"
)

// fleet serves GET /v1/fleet: every session that holds or waits for a pod, the
// scheduler's reason for each that waits, the nodes they run on, the current
// template revision and the sessions behind it. It reports; it gates nothing
// (D-21). Dev-Env-Fleet: resources-v1 adds the bound Pod spec. The sizing query
// adds resource observations. Only these opt-ins list Pods.
func (s *Server) fleet(ctx context.Context, _ http.ResponseWriter, r *http.Request, c *caller) (int, any, error) {
	q := r.URL.Query()
	sizing := len(q) == 1 && len(q[apiv1.SessionResizeQuery]) == 1 && q.Get(apiv1.SessionResizeQuery) == apiv1.SessionResizeV1
	if len(q) > 0 && !sizing {
		return 0, nil, badRequest("GET /v1/fleet takes no query parameters")
	}
	sizing = sizing && mayReadSessionDiagnostics(c.kind)
	var list v1alpha1.AgentSessionList
	if err := s.Client.List(ctx, &list, client.InNamespace(s.Policy.SessionNamespace)); err != nil {
		return 0, nil, fromKubeError(err, "list sessions")
	}
	var resources map[string]*apiv1.FleetResources
	legacy := r.Header.Get(apiv1.FleetHeader) == apiv1.FleetResourcesV1
	var pods []corev1.Pod
	var podReason string
	var claims map[client.ObjectKey]*corev1.PersistentVolumeClaim
	if legacy || sizing {
		readCtx, cancel := context.WithTimeout(ctx, fleetPodListTimeout)
		pods, podReason = s.fleetPods(readCtx)
		if sizing && podReason == "" {
			claims = s.fleetHomeClaims(readCtx)
		}
		cancel()
		if err := ctx.Err(); err != nil {
			return 0, nil, err
		}
		if legacy {
			shown := make([]v1alpha1.AgentSession, 0, len(list.Items))
			for i := range list.Items {
				if fleetVisible(&list.Items[i]) {
					shown = append(shown, list.Items[i])
				}
			}
			if podReason == "" {
				resources = bindFleetResources(s.now(), s.Policy.SessionNamespace, shown, pods)
			} else {
				resources = unknownFleetResources(shown, podReason)
			}
		}
	}
	f := apiv1.Fleet{
		Phases:   map[string]int{},
		Sessions: []apiv1.FleetSession{},
		Nodes:    []apiv1.FleetNode{},
		Outdated: []string{},
	}
	var tmpl *templates.Templates
	if s.Templates != nil {
		if t, err := s.Templates(ctx); err != nil {
			f.RevisionError = err.Error()
		} else {
			tmpl = t
			f.Revision = t.Revision()
		}
	} else {
		f.RevisionError = "the operator reads no templates"
	}

	nodes := map[string]int{}
	var sizings []*apiv1.ResourceSizing
	for i := range list.Items {
		sess := &list.Items[i]
		phase := phaseOf(sess)
		f.Phases[phase]++
		if !fleetVisible(sess) {
			continue
		}
		v := view(sess, false)
		fs := apiv1.FleetSession{
			Name: v.Name, Repo: v.Repo, Mode: v.Mode, Phase: v.Phase, Pending: v.Pending,
			Node: v.Node, Revision: v.Revision, Outdated: v.Outdated, Parent: v.Parent,
			Reaping: v.Reaping, CreatedAt: v.CreatedAt,
		}
		s.attachRaise(ctx, sess, &v, false)
		fs.Raise = v.Raise
		if a := v.AgentStatus; a != nil {
			fs.AgentState, fs.LastHeartbeat = a.State, a.LastHeartbeat
		}
		fs.TaskResult = v.TaskVerdict()
		if resources != nil {
			obs, ok := resources[fleetSessionKey(sess)]
			if !ok || obs == nil {
				obs = unknownFleetResource(apiv1.FleetResourcesUnavailable)
			}
			fs.Resources = obs
		}
		if sizing {
			if podReason != "" {
				fs.ResourceSizing = &apiv1.ResourceSizing{Unavailable: true}
			} else {
				pod, _ := boundFleetPod(s.Policy.SessionNamespace, sess, pods)
				var claim *corev1.PersistentVolumeClaim
				var initial bool
				if claims != nil {
					claim, initial, _ = s.observedSessionHomeClaim(sess, claims[client.ObjectKey{Namespace: sess.Namespace, Name: controller.HomeClaimName(sess.Name)}])
				}
				fs.ResourceSizing, _ = projectResourceSizing(s.now(), sess, pod, claim, tmpl, initial)
			}
			sizings = append(sizings, fs.ResourceSizing)
		}
		f.Sessions = append(f.Sessions, fs)
		if fs.Node != "" {
			nodes[fs.Node]++
		}
		if fs.Outdated {
			f.Outdated = append(f.Outdated, fs.Name)
		}
	}
	if sizing {
		if ctx.Err() != nil {
			return 0, nil, ctx.Err()
		}
		if raw, err := json.Marshal(sizings); err != nil || len(raw) > fleetResourcesMaxBytes {
			for i := range f.Sessions {
				f.Sessions[i].ResourceSizing = &apiv1.ResourceSizing{Unavailable: true}
			}
		}
	}
	slices.SortFunc(f.Sessions, func(a, b apiv1.FleetSession) int {
		if c := strings.Compare(a.Phase, b.Phase); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	for n, c := range nodes {
		f.Nodes = append(f.Nodes, apiv1.FleetNode{Name: n, Sessions: c})
	}
	slices.SortFunc(f.Nodes, func(a, b apiv1.FleetNode) int { return strings.Compare(a.Name, b.Name) })
	slices.Sort(f.Outdated)
	return http.StatusOK, f, nil
}

func fleetVisible(sess *v1alpha1.AgentSession) bool {
	phase := phaseOf(sess)
	return phase != string(v1alpha1.PhaseSuspended) && phase != string(v1alpha1.PhaseArchived)
}
