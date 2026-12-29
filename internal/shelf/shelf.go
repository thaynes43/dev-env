// Package shelf supplies rescue operations on the shared volume and command
// transport for explicitly configured archives; this does not claim mounts are installed.
package shelf

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
)

const (
	// AppName is the shelf pod's app.kubernetes.io/name label; haynes-ops'
	// Deployment sets it.
	AppName = "dev-env-shelf"
	// Container is the shelf pod's container that runs agentd.
	Container = "shelf"

	// maxOutput caps what an exec may print: a list of rescues is a few
	// hundred bytes a rescue.
	maxOutput = 8 << 20
	// defaultTimeout bounds one exec.
	defaultTimeout = time.Minute
)

// ErrNoShelf is the answer while no shelf pod runs and is ready.
var ErrNoShelf = errors.New("no shelf pod (app.kubernetes.io/name=" + AppName + ") is running and ready")

// ErrNoConfinedShelf means the ready shelf does not declare the dedicated mount.
var ErrNoConfinedShelf = errors.New("the shelf pod has no writable " + protocol.ConfinedRescueClaim + " mount")

// Executor runs a command in a pod's container (podexec.Executor).
type Executor interface {
	Run(ctx context.Context, namespace, pod, container string, cmd []string, stdin io.Reader, stdout, stderr io.Writer) error
}

// Shelf reaches the shelf pod.
type Shelf struct {
	// Reader lists pods from the API server: the operator's cache holds
	// session pods only.
	Reader client.Reader
	Exec   Executor
	// Namespace is the session namespace, where the shelf runs.
	Namespace string
	// Timeout bounds one exec; zero means a minute.
	Timeout time.Duration
}

// Pod is the shelf pod to exec into: Running, Ready, not being deleted, the
// newest if a rollout leaves two.
func (s *Shelf) Pod(ctx context.Context) (string, error) {
	pod, err := s.readyPod(ctx)
	if err != nil {
		return "", err
	}
	return pod.Name, nil
}

// ConfinedPod checks the selected shelf's pod spec before the command checks
// the actual mount. A different claim mounted at the setting's path is refused.
func (s *Shelf) ConfinedPod(ctx context.Context) (string, error) {
	pod, err := s.readyPod(ctx)
	if err != nil {
		return "", err
	}
	for _, volume := range pod.Spec.Volumes {
		pvc := volume.PersistentVolumeClaim
		if pvc == nil || pvc.ClaimName != protocol.ConfinedRescueClaim || pvc.ReadOnly {
			continue
		}
		for _, c := range pod.Spec.Containers {
			if c.Name == Container && hasConfinedMount(c, volume.Name) {
				return pod.Name, nil
			}
		}
	}
	return "", ErrNoConfinedShelf
}

func hasConfinedMount(c corev1.Container, volume string) bool {
	for _, mount := range c.VolumeMounts {
		if mount.Name != volume || mount.ReadOnly || mount.SubPath != "" || mount.SubPathExpr != "" {
			continue
		}
		for _, env := range c.Env {
			if env.Name == protocol.ConfinedRescueDirEnv && env.Value == mount.MountPath && env.Value != "" {
				return true
			}
		}
	}
	return false
}

func (s *Shelf) readyPod(ctx context.Context) (*corev1.Pod, error) {
	var pods corev1.PodList
	if err := s.Reader.List(ctx, &pods, client.InNamespace(s.Namespace),
		client.MatchingLabels{"app.kubernetes.io/name": AppName}); err != nil {
		return nil, fmt.Errorf("list the shelf pods: %w", err)
	}
	var best *corev1.Pod
	for i := range pods.Items {
		p := &pods.Items[i]
		// Session profiles may supply labels, but a Session executor never
		// serves the shared shelf, even if it has the shelf's label.
		owner := metav1.GetControllerOf(p)
		if owner != nil && owner.Kind == "AgentSession" {
			continue
		}
		if p.DeletionTimestamp != nil || p.Status.Phase != corev1.PodRunning || !ready(p) {
			continue
		}
		if best == nil || p.CreationTimestamp.After(best.CreationTimestamp.Time) {
			best = p
		}
	}
	if best == nil {
		return nil, ErrNoShelf
	}
	return best, nil
}

func ready(p *corev1.Pod) bool {
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// List is `agentd ctl rescues [--session S]` in the shelf.
func (s *Shelf) List(ctx context.Context, session string) (protocol.RescueList, error) {
	cmd := []string{"agentd", "ctl", "rescues"}
	if session != "" {
		cmd = append(cmd, "--session", session)
	}
	var list protocol.RescueList
	err := s.run(ctx, cmd, nil, &list)
	return list, err
}

// ListConfined reads one confined session without involving the ordinary list.
func (s *Shelf) ListConfined(ctx context.Context, session string) (protocol.RescueList, error) {
	var list protocol.RescueList
	err := s.runOn(ctx, s.ConfinedPod, []string{"agentd", "ctl", "rescues", "--confined", "--session", session}, nil, &list)
	return list, err
}

// Hold is `agentd ctl hold-rescue <id>` in the shelf: a restore's check,
// which also keeps the rescue from the next prune (D-67).
func (s *Shelf) Hold(ctx context.Context, id string) (protocol.HoldResult, error) {
	var res protocol.HoldResult
	err := s.run(ctx, []string{"agentd", "ctl", "hold-rescue", id}, nil, &res)
	return res, err
}

// ReserveRescueDirectory atomically claims a new confined Session's shelf
// subPath. The shelf creates it as the agent UID before any pod can mount it.
func (s *Shelf) ReserveRescueDirectory(ctx context.Context, name string) (bool, error) {
	if s == nil || s.Reader == nil || s.Exec == nil {
		return false, ErrNoShelf
	}
	if !protocol.IsConfinedSessionName(name) {
		return false, errors.New("invalid confined rescue session name")
	}
	var result protocol.RescueDirectoryReservation
	err := s.runOn(ctx, s.ConfinedPod, []string{"agentd", "ctl", "reserve-confined-rescue-dir", name}, nil, &result)
	if err == nil && result.Session != name {
		err = errors.New("the shelf answered for a different rescue directory")
	}
	return result.Created && err == nil, err
}

// CheckConfinedRescueMount proves the ready shelf still sees the claim before
// a resume reuses a reserved directory.
func (s *Shelf) CheckConfinedRescueMount(ctx context.Context) error {
	var result protocol.RescueVerifyResult
	err := s.runOn(ctx, s.ConfinedPod, []string{"agentd", "ctl", "rescue-verify", "--confined"}, nil, &result)
	if err != nil {
		return err
	}
	return checkVerifyResult(result, "", false)
}

// Prune is `agentd ctl prune` in the shelf, with the request on stdin.
func (s *Shelf) Prune(ctx context.Context, req protocol.PruneRequest) (protocol.PruneReport, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return protocol.PruneReport{}, err
	}
	var rep protocol.PruneReport
	err = s.run(ctx, []string{"agentd", "ctl", "prune"}, bytes.NewReader(body), &rep)
	return rep, err
}

// PruneConfined uses a separate exec and result for the dedicated claim.
func (s *Shelf) PruneConfined(ctx context.Context, req protocol.ConfinedPruneRequest) (protocol.ConfinedPruneReport, error) {
	var rep protocol.ConfinedPruneReport
	body, err := json.Marshal(req)
	if err != nil {
		return rep, err
	}
	err = s.runOn(ctx, s.ConfinedPod, []string{"agentd", "ctl", "prune-confined-rescues"}, bytes.NewReader(body), &rep)
	return rep, err
}

func (s *Shelf) run(ctx context.Context, cmd []string, stdin io.Reader, out any) error {
	return s.runOn(ctx, s.Pod, cmd, stdin, out)
}

func (s *Shelf) runOn(ctx context.Context, selectPod func(context.Context) (string, error), cmd []string, stdin io.Reader, out any) error {
	if s.Exec == nil {
		return errors.New("this operator cannot exec into pods")
	}
	pod, err := selectPod(ctx)
	if err != nil {
		return err
	}
	timeout := s.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	stdout, stderr := &capped{max: maxOutput}, &capped{max: 4 << 10}
	if err := s.Exec.Run(ctx, s.Namespace, pod, Container, cmd, stdin, stdout, stderr); err != nil {
		return fmt.Errorf("%s in the shelf pod %s: %w: %s", strings.Join(cmd[1:], " "), pod, err, strings.TrimSpace(stderr.String()))
	}
	if stdout.over {
		return fmt.Errorf("%s in the shelf pod %s printed more than %d bytes", strings.Join(cmd[1:], " "), pod, maxOutput)
	}
	if err := json.Unmarshal(stdout.Bytes(), out); err != nil {
		return fmt.Errorf("%s in the shelf pod %s: the output is not JSON: %w", strings.Join(cmd[1:], " "), pod, err)
	}
	return nil
}

// capped keeps the first max bytes written and notes that more came. It has
// no WriteString, so io.WriteString cannot pass the cap.
type capped struct {
	buf  bytes.Buffer
	max  int
	over bool
}

func (c *capped) Write(p []byte) (int, error) {
	if room := c.max - c.buf.Len(); room < len(p) {
		c.over = true
		if room > 0 {
			c.buf.Write(p[:room])
		}
		return len(p), nil
	}
	return c.buf.Write(p)
}

func (c *capped) Bytes() []byte  { return c.buf.Bytes() }
func (c *capped) String() string { return c.buf.String() }
