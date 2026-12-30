package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"path"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	utilexec "k8s.io/client-go/util/exec"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/podexec"
)

// The operator's side of D-10's rescue (D-51). Before a suspend deletes a pod
// that ran, the operator runs `agentd ctl rescue --stop-agent` in it by exec
// (D-08: commands go operator to pod by exec), turns agentd's report into a
// verdict, and records it in status before anything is deleted.

// RescueCommand is what the operator runs in the session's container. It stops
// the agent first, so the rescue is the worktree's last state (D-48).
var RescueCommand = []string{"agentd", "ctl", "rescue", "--stop-agent"}

// StrictRescueCommand is the task clean-up's rescue in its hold pod
// (DESIGN-061 3.1): RescueCommand with --strict-home, which refuses a HOME
// holding a repository the rescue would not see.
var StrictRescueCommand = []string{"agentd", "ctl", "rescue", "--stop-agent", "--strict-home"}

// DropLogCommand removes the Session's own log copy from the shared volume,
// in the clean-up's hold pod, before it goes (DESIGN-061 3.1).
var DropLogCommand = []string{"agentd", "ctl", "drop-log"}

// dropLogTimeout bounds drop-log: one unlink on the shared volume.
const dropLogTimeout = time.Minute

// ReadRestartCommand is `agentd ctl prepare-restart --dry-run` (DESIGN-001 5.2).
// It prints the launch record and the live attach count. It does not stop the agent.
var ReadRestartCommand = []string{"agentd", "ctl", "prepare-restart", "--dry-run"}

// PrepareRestartCommand is `agentd ctl prepare-restart` (DESIGN-001 5.2).
// Drain runs it only after the dry-run's conversation is stored and the live
// attach count is zero. The command stops the agent the way the pod's SIGTERM
// would, so the CLI can flush first.
var PrepareRestartCommand = []string{"agentd", "ctl", "prepare-restart"}

// ReadRestartTimeout bounds the dry-run. It does not stop the agent.
const ReadRestartTimeout = 15 * time.Second

// PrepareRestartTimeout bounds one prepare-restart. agentd's stop grace is
// 30s; the rest is the report.
const PrepareRestartTimeout = 90 * time.Second

// RescueTimeout bounds one rescue: the agent's 30 s stop, a 60 s fetch per
// clone, and up to 5 minutes per bundle (D-43, D-48).
const RescueTimeout = 10 * time.Minute

// maxReport caps what the operator reads from the rescue's stdout.
const maxReport = 4 << 20

// maxRecordedRefs is how many unpushed refs status keeps (RescueStatus).
const maxRecordedRefs = 256

// Rescuer runs agentd's rescue in a session's pod and returns its report. An
// error means the rescue did not run, or its report could not be read; a
// report that is not OK is not an error.
type Rescuer interface {
	Rescue(ctx context.Context, pod *corev1.Pod) (protocol.RescueReport, error)
}

// WorkspaceRescuer accepts a newly verified proof on every shared attempt.
// A hold Pod's immutable env is a binding, never a substitute for these reads.
type WorkspaceRescuer interface {
	RescueWorkspace(context.Context, *corev1.Pod, *protocol.WorkspaceStopProof) (protocol.RescueReport, error)
}

// ExecRescuer runs the rescue through the API server's pods/exec subresource,
// which the operator's RBAC allows in dev-agents (DESIGN-001 6.11).
type ExecRescuer struct {
	exec interface {
		Run(context.Context, string, string, string, []string, io.Reader, io.Writer, io.Writer) error
	}
	timeout time.Duration
}

// NewExecRescuer returns a Rescuer that execs into pods with cfg.
func NewExecRescuer(cfg *rest.Config) (*ExecRescuer, error) {
	ex, err := podexec.New(cfg)
	if err != nil {
		return nil, err
	}
	return &ExecRescuer{exec: ex, timeout: RescueTimeout}, nil
}

// Rescue implements Rescuer.
func (e *ExecRescuer) Rescue(ctx context.Context, pod *corev1.Pod) (protocol.RescueReport, error) {
	owner := metav1.GetControllerOf(pod)
	if owner != nil && owner.APIVersion == v1alpha1.GroupVersion.String() && owner.Kind == "AgentSession" &&
		owner.Name == pod.Name && codexStopDecision(pod, string(owner.UID)) {
		return e.rescueCodexStop(ctx, pod, []string{codexStopAgentd, "ctl", "rescue", "--stop-agent"})
	}
	ctx, cancel := context.WithTimeout(ctx, e.timeout)
	defer cancel()
	stdout, stderr := &cappedBuffer{max: maxReport}, &cappedBuffer{max: 64 << 10}
	err := e.exec.Run(ctx, pod.Namespace, pod.Name, ContainerName, RescueCommand, nil, stdout, stderr)
	return parseRescueOutput(stdout, stderr.String(), err)
}

// RescueStrictHome implements TaskCleanupRescuer: the rescue with
// --strict-home, read as Rescue's report is.
func (e *ExecRescuer) RescueStrictHome(ctx context.Context, pod *corev1.Pod) (protocol.RescueReport, error) {
	ctx, cancel := context.WithTimeout(ctx, e.timeout)
	defer cancel()
	stdout, stderr := &cappedBuffer{max: maxReport}, &cappedBuffer{max: 64 << 10}
	err := e.exec.Run(ctx, pod.Namespace, pod.Name, ContainerName, StrictRescueCommand, nil, stdout, stderr)
	return parseRescueOutput(stdout, stderr.String(), err)
}

// DropLog implements TaskCleanupRescuer: exit 0 with its document, or an
// error; nothing was removed on an error.
func (e *ExecRescuer) DropLog(ctx context.Context, pod *corev1.Pod) (protocol.DropLogResult, error) {
	ctx, cancel := context.WithTimeout(ctx, dropLogTimeout)
	defer cancel()
	stdout, stderr := &cappedBuffer{max: 64 << 10}, &cappedBuffer{max: 4 << 10}
	var res protocol.DropLogResult
	if err := e.exec.Run(ctx, pod.Namespace, pod.Name, ContainerName, DropLogCommand, nil, stdout, stderr); err != nil {
		return res, fmt.Errorf("drop-log in %s: %w: %s", pod.Name, err, strings.TrimSpace(stderr.String()))
	}
	if stdout.err != nil {
		return res, stdout.err
	}
	if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
		return res, fmt.Errorf("drop-log in %s: the answer is not JSON: %w", pod.Name, err)
	}
	return res, nil
}

// ReadRestart implements Restarter. It execs the dry-run. A non-zero exit or
// an unreadable report is a failure. The command does not stop the agent.
func (e *ExecRescuer) ReadRestart(ctx context.Context, pod *corev1.Pod) (protocol.RestartReport, error) {
	return e.execRestart(ctx, pod, ReadRestartCommand, ReadRestartTimeout)
}

// PrepareRestart implements Restarter. It execs the existing stop. A non-zero
// exit or an unreadable report is a failure. Drain calls it only after the
// dry-run proof is stored and the pod delete is the next step.
func (e *ExecRescuer) PrepareRestart(ctx context.Context, pod *corev1.Pod) (protocol.RestartReport, error) {
	return e.execRestart(ctx, pod, PrepareRestartCommand, PrepareRestartTimeout)
}

func (e *ExecRescuer) execRestart(ctx context.Context, pod *corev1.Pod, command []string, timeout time.Duration) (protocol.RestartReport, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	stdout, stderr := &cappedBuffer{max: 1 << 20}, &cappedBuffer{max: 64 << 10}
	err := e.exec.Run(ctx, pod.Namespace, pod.Name, ContainerName, command, nil, stdout, stderr)
	return parseRestartOutput(stdout, stderr.String(), err)
}

func parseRestartOutput(stdout *cappedBuffer, stderr string, runErr error) (protocol.RestartReport, error) {
	var rep protocol.RestartReport
	parseErr := stdout.err
	if parseErr == nil {
		parseErr = json.NewDecoder(bytes.NewReader(stdout.Bytes())).Decode(&rep)
	}
	if runErr == nil && parseErr == nil {
		return rep, nil
	}
	detail := strings.TrimSpace(stderr)
	if len(detail) > 400 {
		detail = detail[:400] + "..."
	}
	switch {
	case runErr != nil && detail != "":
		return protocol.RestartReport{}, fmt.Errorf("%w: %s", runErr, detail)
	case runErr != nil:
		return protocol.RestartReport{}, runErr
	default:
		return protocol.RestartReport{}, fmt.Errorf("unreadable prepare-restart report: %w", parseErr)
	}
}

func (e *ExecRescuer) RescueWorkspace(ctx context.Context, pod *corev1.Pod, proof *protocol.WorkspaceStopProof) (protocol.RescueReport, error) {
	if proof == nil {
		return protocol.RescueReport{}, errors.New("shared rescue requires fresh controller proof")
	}
	data, err := json.Marshal(proof)
	if err != nil || len(data) > 16<<10 {
		return protocol.RescueReport{}, errors.New("shared stop proof cannot be encoded within its input bound")
	}
	ctx, cancel := context.WithTimeout(ctx, e.timeout)
	defer cancel()
	stdout, stderr := &cappedBuffer{max: maxReport}, &cappedBuffer{max: 64 << 10}
	command := []string{"agentd", "ctl", "rescue", "--stop-agent", "--workspace-stop-proof-stdin"}
	err = e.exec.Run(ctx, pod.Namespace, pod.Name, ContainerName, command, bytes.NewReader(data), stdout, stderr)
	return parseRescueOutput(stdout, stderr.String(), err)
}

func (e *ExecRescuer) StopWorkspace(ctx context.Context, pod *corev1.Pod) error {
	ctx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	stdout, stderr := &cappedBuffer{max: 64 << 10}, &cappedBuffer{max: 64 << 10}
	return e.exec.Run(ctx, pod.Namespace, pod.Name, ContainerName, []string{"agentd", "ctl", "stop-workspace"}, nil, stdout, stderr)
}

// parseRescueOutput reads agentd's report. agentd exits 1 when the rescue is
// not OK and prints the report all the same, so a readable report wins over
// exit code 1; any other failure means the rescue did not run.
func parseRescueOutput(stdout *cappedBuffer, stderr string, runErr error) (protocol.RescueReport, error) {
	var rep protocol.RescueReport
	parseErr := stdout.err
	if parseErr == nil {
		dec := json.NewDecoder(bytes.NewReader(stdout.Bytes()))
		parseErr = dec.Decode(&rep)
		if parseErr == nil && (rep.Session == "" || rep.Stamp == "") {
			parseErr = errors.New("the report names no session or stamp")
		}
	}
	var code utilexec.ExitError
	exitedOneOrZero := runErr == nil || (errors.As(runErr, &code) && code.ExitStatus() == 1)
	if parseErr == nil && exitedOneOrZero {
		return rep, nil
	}
	detail := strings.TrimSpace(stderr)
	if len(detail) > 400 {
		detail = detail[:400] + "..."
	}
	switch {
	case runErr != nil && detail != "":
		return protocol.RescueReport{}, fmt.Errorf("%w: %s", runErr, detail)
	case runErr != nil:
		return protocol.RescueReport{}, runErr
	default:
		return protocol.RescueReport{}, fmt.Errorf("unreadable rescue report: %w", parseErr)
	}
}

// cappedBuffer keeps at most max bytes and remembers that it overflowed. It
// holds its buffer in a field rather than embedding it: an embedded
// bytes.Buffer brings ReadFrom and WriteString, and io.Copy, which the exec
// stream uses, would call ReadFrom and pass the cap.
type cappedBuffer struct {
	buf bytes.Buffer
	max int
	err error
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > b.max {
		b.err = fmt.Errorf("more than %d bytes", b.max)
		// Keep reading, so the stream ends normally.
		return len(p), nil
	}
	return b.buf.Write(p)
}

func (b *cappedBuffer) Bytes() []byte  { return b.buf.Bytes() }
func (b *cappedBuffer) String() string { return b.buf.String() }

// verdict turns agentd's report into the rescue record (D-51). agentd checked
// its own bundles (D-48); the operator checks that the report adds up: it is
// this session's, the agent was stopped, every clone fetched, and every ref
// origin lacked is in a verified bundle at the same commit. Any doubt is
// Failed, which keeps the volume.
func verdict(s *v1alpha1.AgentSession, pod *corev1.Pod, rep protocol.RescueReport, now metav1.Time) (*v1alpha1.RescueStatus, string) {
	rec := &v1alpha1.RescueStatus{
		Stamp: rep.Stamp, At: &now, PodUID: string(pod.UID), Generation: s.Generation,
	}
	if s.Status.Rescue != nil {
		rec.LastBundle = s.Status.Rescue.LastBundle
	}
	if rep.Bundle != nil && rep.Bundle.Manifest != "" {
		rec.LastBundle = rep.Bundle.Manifest
	}
	var problems []string
	add := func(format string, a ...any) { problems = append(problems, fmt.Sprintf(format, a...)) }
	// The reason is the first problem's, except that a permanent problem
	// replaces a transient one: a transient reason then means every problem
	// was transient, which the retry needs (scheduleTransientRetry), and the
	// condition names the problem a human must fix.
	reason := "RescueFailed"
	setReason := func(r string) {
		if reason == "RescueFailed" || transientRescueReason(reason) && !transientRescueReason(r) {
			reason = r
		}
	}

	if s.Spec.Confined && !confinedRescueReportPaths(s, rep) {
		rec.LastBundle = ""
		rec.Result = v1alpha1.RescueFailed
		rec.Message = "the confined rescue report named a path outside its assigned rescue directory"
		return rec, "ReportMismatch"
	}

	if rep.Session != s.Name {
		setReason("ReportMismatch")
		add("the report is for session %q", rep.Session)
	}
	noWork, ownedRefs := false, false
	if s.Spec.Workspace != nil {
		proof, err := workspaceHoldProof(pod)
		if err != nil || proof == nil || proof.SessionUID != string(s.UID) || proof.Workspace != s.Spec.Workspace.ID || rep.SourcePodUID != proof.PodUID {
			setReason("ReportMismatch")
			add("shared rescue does not match the distinct hold Pod's exact retained executor proof")
		} else {
			rec.SourcePodUID = proof.PodUID
		}
		if p := rep.WorkspacePreservation; p != nil {
			if proof == nil || p.Version != 1 || p.Workspace != s.Spec.Workspace.ID || p.Task != s.Name || p.SessionUID != string(s.UID) ||
				p.SourcePodUID != rep.SourcePodUID || p.SourcePodUID != proof.PodUID || rep.VolumeEmpty || p.Kind != "TaskWorkPreserved" && rep.CleanAndPushed {
				setReason("ReportMismatch")
				add("shared preparation result has contradictory identity or clean/empty claims")
			}
			noWork, ownedRefs = p.Kind == "NoWorkAdmitted", p.Kind == "OwnedRefsPreserved"
			if !noWork && !ownedRefs && p.Kind != "TaskWorkPreserved" ||
				p.OwnerGeneration > math.MaxInt64 || p.OwnerGeneration == 0 && (!noWork || !p.NoOwner) || p.NoOwner && (!noWork || p.OwnerGeneration != 0) {
				setReason("ReportMismatch")
				add("shared preservation has an unknown kind or contradictory writer admission")
			}
			if noWork || ownedRefs {
				rec.PreservationKind = p.Kind
			}
			rec.SharedProof = &v1alpha1.SharedRescueProof{Version: p.Version, Workspace: p.Workspace,
				Task: p.Task, Repo: s.Spec.Repo, SessionUID: p.SessionUID, SourcePodUID: p.SourcePodUID,
				PrivateHomeUID: pod.Annotations[privateHomeUIDAnnotation], WriterGeneration: int64(p.OwnerGeneration), NoOwner: p.NoOwner, Kind: p.Kind}
			if rep.Bundle != nil {
				rec.SharedProof.Manifest = rep.Bundle.Manifest
			}
			if rec.SharedProof.PrivateHomeUID == "" || rec.SharedProof.PrivateHomeUID != s.Status.SharedPrivateHomeUID {
				setReason("ReportMismatch")
				add("shared preservation lacks its hold's original private home UID")
			}
		}
		if rep.VolumeEmpty || len(rep.Repos) != 1 || rep.Repos[0].Path != "/home/dev/repos/"+s.Spec.Repo ||
			len(rep.Repos[0].Worktrees) != 1 || rep.Repos[0].Worktrees[0].Path != "/home/dev/work/"+s.Name {
			setReason("ReportMismatch")
			add("shared rescue must report only this task's owned clone and worktree")
		}
		ownedRef := func(ref string) bool {
			return ref == "refs/heads/agent/"+s.Name || strings.HasPrefix(ref, "refs/heads/rescue/"+s.Name+"/")
		}
		for _, repo := range rep.Repos {
			if noWork || ownedRefs {
				if len(repo.Worktrees) == 1 {
					w := repo.Worktrees[0]
					if !w.Absent || w.Branch != "" || w.Head != "" || w.Dirty || w.RescueBranch != "" || w.Refused != "" {
						setReason("ReportMismatch")
						add("absent preparation reports contradictory worktree data")
					}
				}
				if noWork && (len(repo.UnpushedRefs) != 0 || repo.Bundle != nil || repo.FullBundle || rep.Bundle != nil) ||
					ownedRefs && (repo.Absent || len(repo.UnpushedRefs) == 0 || !repo.FullBundle || repo.Bundle == nil || repo.Bundle.Base != "") {
					setReason("ReportMismatch")
					add("shared preparation must prove no refs or preserve every owned ref in a full bundle")
				}
			} else if repo.Absent || repo.FullBundle || slices.ContainsFunc(repo.Worktrees, func(w protocol.WorktreeRescue) bool { return w.Absent }) {
				setReason("ReportMismatch")
				add("absent task data requires a typed shared preservation result")
			}
			for _, ref := range repo.UnpushedRefs {
				if !ownedRef(ref.Name) {
					setReason("ReportMismatch")
					add("shared rescue reports a ref outside its task ownership")
				}
			}
			if repo.Bundle != nil {
				for _, ref := range repo.Bundle.Refs {
					if !ownedRef(ref.Source) {
						setReason("ReportMismatch")
						add("shared rescue bundles a ref outside its task ownership")
					}
				}
			}
		}
	} else if rep.WorkspacePreservation != nil || slices.ContainsFunc(rep.Repos, func(repo protocol.RepoRescue) bool {
		return repo.Absent || repo.FullBundle && !s.Spec.Confined || slices.ContainsFunc(repo.Worktrees, func(w protocol.WorktreeRescue) bool { return w.Absent })
	}) {
		setReason("ReportMismatch")
		add("private rescue cannot use shared preparation proof")
	}
	switch {
	case rep.Agent == nil && (!s.Spec.Confined || !isHoldPod(pod)):
		setReason("AgentNotStopped")
		add("the report does not say the agent was stopped")
	case rep.Agent != nil && rep.Agent.Running:
		setReason("AgentStillRunning")
		add("the agent still ran after the stop, so it may have written more")
	}
	if s.Spec.Confined && rep.StrictHome != nil && rep.StrictHome.Refused != "" {
		setReason("WorktreeRefused")
		add("%s", rep.StrictHome.Refused)
	}
	refs := 0
	switch {
	case rep.VolumeEmpty && (len(rep.Repos) > 0 || rep.Bundle != nil || !rep.OK || !rep.CleanAndPushed):
		setReason("ReportMismatch")
		add("the report says the volume is empty but also lists clones, a bundle or a failure")
	case rep.VolumeEmpty:
		// agentd proved the volume holds nothing: no pod ever wrote to it, so
		// there is no clone to look for (D-55).
	case !slices.ContainsFunc(rep.Repos, func(r protocol.RepoRescue) bool { return path.Base(r.Path) == s.Spec.Repo }):
		// The session's own clone must be on the report: agentd finds clones
		// by looking, so a missing ~/repos, a clone that failed, or a .git
		// that is not a directory would otherwise read as nothing to save.
		if msg, ok := interruptedBootstrap(s, rep); ok {
			setReason("BootstrapInterrupted")
			add("%s", msg)
		} else {
			setReason("NotProven")
			add("the session's clone ~/repos/%s is not in the report, so nothing proves the volume holds no work", s.Spec.Repo)
		}
	}
	for _, repo := range rep.Repos {
		if repo.Error != "" {
			setReason("RepoError")
			add("%s: %s", repo.Path, repo.Error)
		}
		offline := s.Spec.Confined && repo.FullBundle && path.Base(repo.Path) != s.Spec.Repo
		if offline && (len(repo.UnpushedRefs) == 0 || repo.Bundle == nil || repo.Bundle.Base != "") {
			setReason("BundleFailed")
			add("%s: no self-contained bundle for the offline clone", repo.Path)
		}
		if !repo.Fetched && !noWork && !ownedRefs && !offline {
			// With stale remote refs, a local branch that only a since-deleted
			// origin branch held is on no list and in no bundle.
			setReason("FetchFailed")
			add("%s: origin could not be fetched (%s)", repo.Path, repo.FetchError)
		}
		for _, w := range repo.Worktrees {
			if w.Refused != "" {
				setReason("WorktreeRefused")
				add("%s: %s", w.Path, w.Refused)
			}
		}
		var bundled []protocol.BundleRef
		file := ""
		if b := repo.Bundle; b != nil {
			file = b.File
			if b.Error != "" || !b.Verified {
				setReason("BundleFailed")
				add("%s: bundle: %s", repo.Path, firstNonEmpty(b.Error, "not verified"))
			} else {
				bundled = b.Refs
			}
		}
		for _, ref := range repo.UnpushedRefs {
			refs++
			if len(rec.UnpushedRefs) < maxRecordedRefs {
				rec.UnpushedRefs = append(rec.UnpushedRefs, v1alpha1.RescuedRef{Repo: repo.Path, Name: ref.Name, Commit: ref.Commit, Bundle: file})
			} else {
				rec.OmittedRefs++
			}
			if !slices.ContainsFunc(bundled, func(b protocol.BundleRef) bool { return b.Source == ref.Name && b.Commit == ref.Commit }) {
				setReason("BundleFailed")
				add("%s: %s (%s) is in no verified bundle", repo.Path, ref.Name, short(ref.Commit))
			}
		}
	}
	if refs > 0 && (rep.Bundle == nil || rep.Bundle.Manifest == "") {
		setReason("BundleFailed")
		msg := "no manifest was written"
		if rep.Bundle != nil && rep.Bundle.Error != "" {
			msg = rep.Bundle.Error
		}
		add("bundle: %s", msg)
	}
	if !rep.OK && (len(problems) == 0 || !s.Spec.Confined && transientRescueReason(reason)) {
		// agentd's not-ok has a cause this verdict does not name: no problem
		// above, or transient ones only on the ordinary path. A confined
		// report may explicitly flag a failed fetch as incomplete. An
		// unknown cause is permanent.
		setReason("RescueFailed")
		add("agentd reported the rescue not ok")
	}

	stopped := "the agent was not running"
	if rep.Agent != nil && rep.Agent.WasRunning {
		stopped = "the agent was stopped"
		if rep.Agent.Killed {
			stopped = "the agent was killed after the grace"
		}
	}
	switch {
	case len(problems) > 0:
		// Failed reports must not persist a schema-invalid or contradictory
		// typed proof. Their diagnostic verdict still keeps all storage.
		rec.SharedProof = nil
		rec.Result = v1alpha1.RescueFailed
		if len(problems) == 1 {
			rec.NotificationKey = missingCloneNotificationKey(s, rep, reason)
		}
		rec.Message = truncate("the rescue " + rep.Stamp + " failed: " + strings.Join(problems, "; "))
		return rec, reason
	case rep.VolumeEmpty:
		rec.Result = v1alpha1.RescueCleanAndPushed
		rec.Message = fmt.Sprintf("the rescue %s found the volume empty: nothing but lost+found, so no pod ever wrote to it", rep.Stamp)
		return rec, "VolumeEmpty"
	case noWork && refs == 0:
		rec.Result = v1alpha1.RescueNoWorkAdmitted
		rec.Message = "the rescue " + rep.Stamp + " proved no task worktree or owned refs were admitted; private home remains retained"
		return rec, string(v1alpha1.RescueNoWorkAdmitted)
	case refs == 0 && rep.CleanAndPushed:
		rec.Result = v1alpha1.RescueCleanAndPushed
		rec.Message = fmt.Sprintf("the rescue %s found every clone clean and pushed; %s", rep.Stamp, stopped)
		return rec, string(v1alpha1.RescueCleanAndPushed)
	case refs == 0:
		rec.Result = v1alpha1.RescueFailed
		rec.Message = "the rescue " + rep.Stamp + " found nothing to bundle but did not prove every clone clean and pushed"
		return rec, "NotProven"
	default:
		rec.Result = v1alpha1.RescueVerified
		rec.Message = fmt.Sprintf("the rescue %s bundled %d refs origin lacks into %s; %s", rep.Stamp, refs, rep.Bundle.Dir, stopped)
		if ownedRefs {
			rec.Message = fmt.Sprintf("the rescue %s preserved every owned ref (%d) in %s with an absent task worktree; private home remains retained", rep.Stamp, refs, rep.Bundle.Dir)
		}
		return rec, string(v1alpha1.RescueVerified)
	}
}

// A report's own name and bundle paths are claims from the executor. Even
// when the report is otherwise valid, it cannot refer to another rescue.
func confinedRescueReportPaths(s *v1alpha1.AgentSession, rep protocol.RescueReport) bool {
	if !protocol.ValidRescueName(rep.Stamp) || rep.Session != s.Name {
		return false
	}
	dir := ""
	if rep.Bundle != nil && rep.Bundle.Manifest != "" {
		dir = path.Dir(rep.Bundle.Manifest)
		id, ok := strings.CutPrefix(dir, protocol.RescueRoot+"/")
		session, stamp, err := protocol.ParseRescueID(id)
		if !ok || err != nil || session != s.Name || (stamp != rep.Stamp && !strings.HasPrefix(stamp, rep.Stamp+"-")) ||
			dir != protocol.RescueDir(session, stamp) || rep.Bundle.Dir != dir ||
			rep.Bundle.Manifest != path.Join(dir, protocol.ManifestFile) {
			return false
		}
	}
	for _, repo := range rep.Repos {
		if b := repo.Bundle; b != nil && b.File != "" &&
			(dir == "" || path.Dir(b.File) != dir || !protocol.ValidHistoryGitFileName(path.Base(b.File)) ||
				b.File != path.Join(dir, path.Base(b.File)) || path.Base(b.File) == protocol.ManifestFile) {
			return false
		}
	}
	return true
}

func firstNonEmpty(a ...string) string {
	for _, s := range a {
		if s != "" {
			return s
		}
	}
	return ""
}

func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// rescueRanIn reports whether the session's newest rescue ran in this pod, and
// the session has not changed since. Then the pod may go even if the rescue
// failed: D-10 suspends anyway and keeps the volume, and RescueFailed blocks
// archive.
func rescueRanIn(s *v1alpha1.AgentSession, pod *corev1.Pod) bool {
	r := s.Status.Rescue
	return r != nil && r.Result != "" && !r.Superseded && r.PodUID != "" &&
		r.PodUID == string(pod.UID) && r.Generation == s.Generation
}

// rescued reports whether the volume's work is safe off it (D-10): the newest
// rescue verified a bundle that covers every ref origin lacked, or proved there
// was none, and no pod has started on the volume since.
func rescued(s *v1alpha1.AgentSession) bool {
	r := s.Status.Rescue
	return r != nil && !r.Superseded && r.PodUID != "" &&
		(r.Result == v1alpha1.RescueVerified || r.Result == v1alpha1.RescueCleanAndPushed)
}
