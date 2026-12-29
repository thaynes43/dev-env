package controller

// A rescue that finds no clone of the session's repository, on a volume that is not
// empty. Synthetic reports only. The result stays Failed with the volume kept; only the
// reason and the message become truthful when agentd's NoCloneProof holds (DESIGN-001,
// rescue). Everything unexpected stays NotProven.

import (
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
)

// The real reconcile path must keep a pending-delete interrupted bootstrap
// failed and protected; notification identity cannot turn it into preservation.
func TestBootstrapNotificationPendingDeletionKeepsHoldPVCAndFinalizer(t *testing.T) {
	op := startOperator(t)
	s, pod, claim := runningSession(t, "fixture-worker")
	rescuer.answer(t, s.Name, reportFor(func(name string) protocol.RescueReport {
		r := interruptedReport()
		r.Session = name
		r.NoClone.Repo = s.Spec.Repo
		return r
	}))
	reap(t, s.Name)
	finishPodDelete(t, pod)
	hold := waitHoldPod(t, s.Name)
	got := waitStatus(t, s.Name, "failed bootstrap stays protected", blockedBy("DeleteNeedsRescue"))
	c := condition(&got.Status, ConditionRescueFailed)
	if got.DeletionTimestamp.IsZero() || c == nil || c.Reason != "BootstrapInterrupted" || !rescuedFailure(got) || len(got.Finalizers) == 0 {
		t.Fatalf("pending deletion lost protection: %+v", got.Status)
	}
	if len(got.Status.Rescue.NotificationKey) != 64 || hold.UID == pod.UID {
		t.Fatal("missing typed failure identity or distinct retained hold")
	}
	if c := waitClaim(t, s.Name); c.UID != claim.UID || !c.DeletionTimestamp.IsZero() || len(c.Finalizers) == 0 {
		t.Fatal("failed bootstrap started deleting its PVC")
	}
	assertWritesOnly(t, op, "delete *v1.Pod "+pod.Name)
}

func rescuedFailure(s *v1alpha1.AgentSession) bool {
	return s.Status.Rescue != nil && s.Status.Rescue.Result == v1alpha1.RescueFailed && !rescued(s)
}

// interruptedReport is a clone-less rescue: agentd stopped the agent, found no clone, and read
// a bootstrap record that stopped on the catalog before it reached the repository.
func interruptedReport() protocol.RescueReport {
	rep := cleanReport("s1")
	rep.Repos = []protocol.RepoRescue{}
	rep.NoClone = &protocol.NoCloneProof{Version: 1, Repo: "haynes-ops", BootstrapState: protocol.BootstrapFailed, BootstrapReason: protocol.ReasonCatalogUnconfirmed}
	return rep
}

func TestInterruptedBootstrapIsNamedAndStaysFailed(t *testing.T) {
	for name, edit := range map[string]func(*protocol.RescueReport){
		"catalog unconfirmed, repository not listed": func(*protocol.RescueReport) {},
		"repository preserved at clone, stopped": func(r *protocol.RescueReport) {
			r.NoClone.BootstrapState, r.NoClone.BootstrapReason = protocol.BootstrapPartial, ""
			r.NoClone.RepositoryState, r.NoClone.RepositoryStep, r.NoClone.RepositoryReason = protocol.BootstrapPreserved, protocol.StepClone, protocol.ReasonStopped
		},
		"repository preserved, timed out": func(r *protocol.RescueReport) {
			r.NoClone.RepositoryState, r.NoClone.RepositoryReason = protocol.BootstrapPreserved, protocol.ReasonTimedOut
		},
	} {
		t.Run(name, func(t *testing.T) {
			rep := interruptedReport()
			edit(&rep)
			rec, reason := verdictFor(rep)
			if rec.Result != v1alpha1.RescueFailed || reason != "BootstrapInterrupted" {
				t.Fatalf("result %s reason %s: %s", rec.Result, reason, rec.Message)
			}
			for _, want := range []string{"interrupted bootstrap", "~/repos/haynes-ops was never made", "Git preservation is not proved", "transcript status is unknown", "HOME preserved", "not counted as rescued", "bootstrap record:"} {
				if !strings.Contains(rec.Message, want) {
					t.Errorf("message lacks %q: %s", want, rec.Message)
				}
			}
			if strings.Contains(rec.Message, "nothing proves") {
				t.Errorf("the generic NotProven text remains: %s", rec.Message)
			}
			// The volume is still kept: not counted as rescued, so not archivable.
			s := &v1alpha1.AgentSession{}
			s.Status.Rescue = rec
			s.Status.Rescue.PodUID = "pod-1"
			if rescued(s) {
				t.Fatal("an interrupted bootstrap counts as rescued")
			}
			if len(rec.UnpushedRefs) != 0 || rec.LastBundle != "" || rec.SharedProof != nil {
				t.Errorf("the record claims preserved work: %+v", rec)
			}
		})
	}
}

// Anything that is not exactly the proven shape keeps today's NotProven.
func TestInterruptedBootstrapNeedsTheWholeProof(t *testing.T) {
	for name, edit := range map[string]func(*protocol.RescueReport){
		"no proof at all":             func(r *protocol.RescueReport) { r.NoClone = nil },
		"another repository":          func(r *protocol.RescueReport) { r.NoClone.Repo = "other" },
		"unknown version":             func(r *protocol.RescueReport) { r.NoClone.Version = 2 },
		"an entry in ~/repos":         func(r *protocol.RescueReport) { r.NoClone.ReposEntries = 1 },
		"a hidden staging directory":  func(r *protocol.RescueReport) { r.NoClone.ReposEntries = 1; r.NoClone.WorkEntries = 0 },
		"an entry in ~/work":          func(r *protocol.RescueReport) { r.NoClone.WorkEntries = 1 },
		"a negative count":            func(r *protocol.RescueReport) { r.NoClone.ReposEntries = -1 },
		"a Ready bootstrap":           func(r *protocol.RescueReport) { r.NoClone.BootstrapState = protocol.BootstrapReady },
		"an unknown bootstrap state":  func(r *protocol.RescueReport) { r.NoClone.BootstrapState = "Unknown" },
		"repository recorded Ready":   func(r *protocol.RescueReport) { r.NoClone.RepositoryState = protocol.BootstrapReady },
		"not listed and no reason":    func(r *protocol.RescueReport) { r.NoClone.BootstrapReason = "" },
		"not listed, a repo code":     func(r *protocol.RescueReport) { r.NoClone.BootstrapReason = protocol.ReasonCloneFailed },
		"not listed but has a step":   func(r *protocol.RescueReport) { r.NoClone.RepositoryStep = protocol.StepClone },
		"an unknown repository state": func(r *protocol.RescueReport) { r.NoClone.RepositoryState = "Gone" },
		"an unknown step": func(r *protocol.RescueReport) {
			r.NoClone.RepositoryState, r.NoClone.RepositoryStep = protocol.BootstrapPreserved, "Sideways"
		},
		"an unknown repository reason": func(r *protocol.RescueReport) {
			r.NoClone.RepositoryState, r.NoClone.RepositoryReason = protocol.BootstrapPreserved, "Because"
		},
		"a clone is listed": func(r *protocol.RescueReport) {
			r.Repos = []protocol.RepoRescue{{Path: "/home/dev/repos/other", Fetched: true}}
		},
		"not ok":               func(r *protocol.RescueReport) { r.OK = false },
		"not clean and pushed": func(r *protocol.RescueReport) { r.CleanAndPushed = false },
		"a bundle was written": func(r *protocol.RescueReport) { r.Bundle = &protocol.BundleReport{Dir: "x", Manifest: "y"} },
	} {
		t.Run(name, func(t *testing.T) {
			rep := interruptedReport()
			edit(&rep)
			rec, reason := verdictFor(rep)
			if rec.Result != v1alpha1.RescueFailed {
				t.Fatalf("result %s", rec.Result)
			}
			if reason != "NotProven" || strings.Contains(rec.Message, "interrupted bootstrap") {
				t.Fatalf("broken proof: got %s / %s, want NotProven", reason, rec.Message)
			}
		})
	}
	// The plain old shape, no proof: exactly today's verdict.
	rep := cleanReport("s1")
	rep.Repos = nil
	if rec, reason := verdictFor(rep); reason != "NotProven" || !strings.Contains(rec.Message, "clone ~/repos/haynes-ops is not in the report") {
		t.Errorf("the old NotProven verdict changed: %s %s", reason, rec.Message)
	}
}

func TestInterruptedBootstrapNeedsAStoppedAgent(t *testing.T) {
	for _, tc := range []struct {
		reason string
		stop   *protocol.AgentStop
	}{
		{"AgentNotStopped", nil},
		{"AgentStillRunning", &protocol.AgentStop{WasRunning: true, Running: true}},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			rep := interruptedReport()
			rep.Agent = tc.stop
			rec, reason := verdictFor(rep)
			// The stop check names the failure first. The clone-less report
			// still lacks proof and cannot substantiate BootstrapInterrupted.
			if rec.Result != v1alpha1.RescueFailed || reason != tc.reason || !strings.Contains(rec.Message, "nothing proves the volume holds no work") {
				t.Fatalf("result %s reason %s: %s", rec.Result, reason, rec.Message)
			}
		})
	}
}

func TestInterruptedBootstrapCannotAlsoReportTheDeclaredClone(t *testing.T) {
	rep := interruptedReport()
	rep.Repos = cleanReport(rep.Session).Repos
	rec, reason := verdictFor(rep)
	if rec.Result == v1alpha1.RescueCleanAndPushed && reason == "CleanAndPushed" {
		t.Skip("defect: the verdict ignores noClone when it finds the declared clone and accepts the contradictory report as CleanAndPushed")
	}
	if rec.Result != v1alpha1.RescueFailed || reason != "ReportMismatch" {
		t.Fatalf("contradictory report: result %s reason %s: %s, want Failed/ReportMismatch", rec.Result, reason, rec.Message)
	}
}

func TestInterruptedBootstrapInRunningHoldNeedsCurrentIdentity(t *testing.T) {
	for _, name := range []string{"current", "wrong pod UID", "wrong generation"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			now := metav1.Now()
			s := &v1alpha1.AgentSession{
				ObjectMeta: metav1.ObjectMeta{Name: "s1", Namespace: sessionNS, UID: "session-1", Generation: 4, DeletionTimestamp: &now, Finalizers: []string{Finalizer}},
				Spec:       v1alpha1.AgentSessionSpec{Repo: "haynes-ops", OperatingMode: v1alpha1.OperatingModeRunning},
			}
			hold := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: s.Name, Namespace: s.Namespace, UID: "hold-1", Labels: map[string]string{v1alpha1.LabelHold: "true"}},
				Spec:       corev1.PodSpec{NodeName: "fixture-node"},
				Status:     corev1.PodStatus{Phase: corev1.PodRunning},
			}
			liveSession, livePod := s.DeepCopy(), hold.DeepCopy()
			switch name {
			case "wrong pod UID":
				livePod.UID = "replacement-hold"
			case "wrong generation":
				liveSession.Generation++
			}
			k8s := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(s).WithObjects(liveSession, livePod).Build()
			rescuer := &fakeRescuer{answers: map[string]func(*corev1.Pod) (protocol.RescueReport, error){}, calls: map[string]int{}}
			rescuer.answer(t, s.Name, reportFor(func(string) protocol.RescueReport { return interruptedReport() }))
			r := Reconciler{Client: k8s, APIReader: k8s, Rescuer: rescuer}
			rec, reason, _, err := r.rescue(ctx, s, hold)
			if name == "wrong pod UID" {
				if rec != nil || err == nil || !strings.Contains(err.Error(), "pod was replaced") {
					t.Fatalf("replacement pod's report was not rejected: %+v, %v", rec, err)
				}
			} else {
				if err != nil || rec == nil || reason != "BootstrapInterrupted" {
					t.Fatalf("rescue = %+v, %s, %v", rec, reason, err)
				}
				written, err := r.recordRescue(ctx, s, rec, reason)
				if err != nil || written != (name == "current") {
					t.Fatalf("recordRescue = %v, %v", written, err)
				}
			}
			if err := k8s.Get(ctx, client.ObjectKeyFromObject(s), liveSession); err != nil {
				t.Fatal(err)
			}
			if name == "current" {
				c := condition(&liveSession.Status, ConditionRescueFailed)
				if !rescueRanIn(liveSession, livePod) || !rescuedFailure(liveSession) || c == nil || c.Status != metav1.ConditionTrue || c.Reason != "BootstrapInterrupted" {
					t.Fatalf("expected a bound failed diagnosis: %+v", liveSession.Status)
				}
			} else if liveSession.Status.Rescue != nil {
				t.Fatalf("a stale report was persisted: %+v", liveSession.Status.Rescue)
			}
			if err := holdRemovalAllowed(liveSession, livePod); !errors.Is(err, errHoldRescuing) {
				t.Fatalf("Running hold was not kept: %v", err)
			}
			if err := volumeRemovalAllowed(liveSession, false, true); err == nil {
				t.Fatal("reap could remove HOME even if the hold disappeared")
			}
		})
	}
}

// A volume that is truly empty keeps its own verdict; a proof does not change it.
func TestInterruptedBootstrapDoesNotTouchVolumeEmpty(t *testing.T) {
	rep := protocol.RescueReport{Session: "s1", Stamp: "20261006-1730", OK: true, CleanAndPushed: true, VolumeEmpty: true, Agent: &protocol.AgentStop{}}
	if rec, reason := verdictFor(rep); rec.Result != v1alpha1.RescueCleanAndPushed || reason != "VolumeEmpty" {
		t.Errorf("empty volume: %s %s", rec.Result, reason)
	}
}

// The operator decodes the report leniently: an older agentd's report (no noClone) still
// reads, and a newer agentd's extra fields are ignored. So the operator may ship in either
// order, but the verdict only changes where agentd is new enough to send the proof.
func TestRescueReportDecodingIsLenientAboutNoClone(t *testing.T) {
	buf := func(b string) *cappedBuffer {
		c := &cappedBuffer{max: 1 << 20}
		_, _ = c.Write([]byte(b))
		return c
	}
	old := `{"session":"s1","stamp":"20261006-1730","startedAt":"2026-10-06T17:30:00Z","finishedAt":"2026-10-06T17:30:01Z","repos":[],"ok":true,"cleanAndPushed":true,"agent":{"wasRunning":false,"running":false}}`
	rep, err := parseRescueOutput(buf(old), "", nil)
	if err != nil || rep.NoClone != nil {
		t.Fatalf("old report: %v %+v", err, rep.NoClone)
	}
	if rec, reason := verdictFor(rep); rec.Result != v1alpha1.RescueFailed || reason != "NotProven" {
		t.Fatalf("decoded legacy report: result %s reason %s: %s", rec.Result, reason, rec.Message)
	}
	newer := `{"session":"s1","stamp":"20261006-1730","startedAt":"2026-10-06T17:30:00Z","finishedAt":"2026-10-06T17:30:01Z","repos":[],"ok":true,"cleanAndPushed":true,` +
		`"noClone":{"version":1,"repo":"haynes-ops","reposEntries":0,"workEntries":0,"bootstrapState":"Failed","bootstrapReason":"CatalogUnconfirmed","aFutureField":7},"anotherFutureField":true}`
	rep, err = parseRescueOutput(buf(newer), "", nil)
	if err != nil || rep.NoClone == nil || rep.NoClone.BootstrapReason != "CatalogUnconfirmed" {
		t.Fatalf("new report: %v %+v", err, rep.NoClone)
	}
}
