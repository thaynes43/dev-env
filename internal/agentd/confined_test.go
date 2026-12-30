package agentd

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
)

func TestTaskRescueAndResumeWithoutKubernetesProjection(t *testing.T) {
	r := newDaemonRig(t, map[string]string{
		protocol.KubernetesAccessEnv: "none", "CLAUDE_CODE_OAUTH_TOKEN": "fixture-model-login",
	})
	absent := filepath.Join(t.TempDir(), "serviceaccount")
	r.d.grants = func(func(string) string) Grants {
		t.Error("agentd tried to configure Kubernetes access")
		return Grants{OwnTokenFile: filepath.Join(absent, "token"), OwnCAFile: filepath.Join(absent, "ca.crt")}
	}
	start := func(r daemonRig) func() {
		t.Helper()
		stop := r.start(t)
		var once sync.Once
		finish := func() {
			once.Do(func() {
				if err := stop(); err != nil {
					t.Error(err)
				}
			})
		}
		t.Cleanup(finish)
		return finish
	}
	stop := start(r)
	waitFor(t, func() bool {
		st, _ := r.beats.last()
		return st.Boot == protocol.BootReady && st.Agent.State == protocol.AgentBusy
	})
	first := Launch{}
	if err := readJSONFile(r.d.S.statePath(launchFile), &first); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONFile(r.d.S.statePath(resultFile), taskResult{TaskResult: protocol.TaskResult{ExitCode: 0, Subtype: "success"}}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		st, _ := r.beats.last()
		return st.Agent.State == protocol.AgentExited
	})
	stop()
	rep, err := Rescue(t.Context(), r.d.R, r.d.S, r.d.Session.Name, time.Now(), RescueOptions{StopAgent: true})
	if err != nil || !rep.OK {
		t.Fatalf("rescue failed: %+v, %v", rep, err)
	}
	firstPod := r.d
	r.beats = &beats{}
	r.d = &Daemon{
		S: firstPod.S, R: firstPod.R, Log: firstPod.Log, Session: firstPod.Session,
		Self: firstPod.Self, Send: r.beats.send, Interval: firstPod.Interval, Poll: firstPod.Poll,
		StopGrace: firstPod.StopGrace, grants: firstPod.grants,
	}
	resume := start(r)
	waitFor(t, func() bool {
		st, _ := r.beats.last()
		return st.Boot == protocol.BootReady && st.Agent.ConversationID == first.ConversationID
	})
	resume()
	var launched Launch
	if err := readJSONFile(r.d.S.statePath(resumeFile), &launched); err != nil || !launched.Resume || launched.ConversationID != first.ConversationID {
		t.Fatalf("expected the original conversation to resume: %+v, %v", launched, err)
	}
	if _, err := os.Stat(absent); !errors.Is(err, os.ErrNotExist) || strings.Contains(r.logs.String(), "grant kubeconfig refresh failed") {
		t.Fatal("task needed the Kubernetes ServiceAccount projection")
	}
}

func TestConfinedRescueRefusesAPlantedStamp(t *testing.T) {
	for _, kind := range []string{"file", "symlink", "directory"} {
		t.Run(kind, func(t *testing.T) {
			rig := newRescueRig(t)
			const session = "duet-00000000000040008000000000000001"
			s := confinedFixtureSession(t, rig.s, session, "demo")
			parent := filepath.Join(s.SharedDir, protocol.RescueRoot, session)
			stamp := confinedRescueStamp(rescueNow, s.PodUID)
			planted := filepath.Join(parent, stamp)
			outside := t.TempDir()
			keep := planted
			switch kind {
			case "symlink":
				if err := os.Symlink(outside, planted); err != nil {
					t.Fatal(err)
				}
				keep = filepath.Join(outside, "manifest.json")
			case "directory":
				keep = filepath.Join(planted, "manifest.json")
			}
			writeFile(t, keep, "planted entry")
			writeFile(t, filepath.Join(rig.ws.Worktree, "work.txt"), "uncommitted work")
			runner := &confinedGitFixtureRunner{Runner: rig.r, t: t}
			rep, err := Rescue(t.Context(), runner, s, session, rescueNow, RescueOptions{})
			if err != nil || rep.OK || rep.Bundle == nil || rep.Bundle.Manifest != "" || !strings.Contains(rep.Bundle.Error, "cannot create stamp "+stamp) {
				t.Fatalf("rescue accepted a planted %s: %+v, %v", kind, rep, err)
			}
			if names, err := os.ReadDir(parent); err != nil || len(names) != 1 || names[0].Name() != stamp {
				t.Fatalf("rescue used a different stamp: %v, %v", names, err)
			}
			if got, err := os.ReadFile(keep); err != nil || string(got) != "planted entry" {
				t.Fatalf("rescue changed the planted entry: %q, %v", got, err)
			}
			if kind != "file" {
				requireAbsent(t, filepath.Join(planted, "demo.bundle"))
			}
		})
	}
}

func TestConfinedHoldUsesPrivateLockAndIgnoresEarlierAttemptInSameMinute(t *testing.T) {
	rig := newRescueRig(t)
	const session = "duet-00000000000040008000000000000001"
	s := confinedFixtureSession(t, rig.s, session, "demo")
	oldStamp := confinedRescueStamp(rescueNow, "old-hold")
	oldDir := filepath.Join(s.SharedDir, protocol.RescueDir(session, oldStamp))
	writeFile(t, filepath.Join(oldDir, "incomplete"), "earlier attempt")
	s.PodUID = "replacement-hold"
	if err := os.MkdirAll(s.StateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "untouched")
	if err := os.Symlink(outside, filepath.Join(s.StateDir, rescueLockFile)); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(rig.ws.Worktree, "work.txt"), "uncommitted work")
	runner := &confinedGitFixtureRunner{Runner: rig.r, t: t}
	opt := RescueOptions{StopAgent: true}
	unlock, err := lockFile(filepath.Join(s.RuntimeDir, rescueLockFile))
	if err != nil {
		t.Fatal(err)
	}
	_, lockedErr := Rescue(t.Context(), runner, s, session, rescueNow, opt)
	unlock()
	if lockedErr == nil || !strings.Contains(lockedErr.Error(), "another rescue is running") {
		t.Fatalf("rescue ignored the hold's lock: %v", lockedErr)
	}
	rep, err := Rescue(t.Context(), runner, s, session, rescueNow, opt)
	if err != nil || !rep.OK || rep.Agent != nil || rep.Stamp == oldStamp || rep.Bundle == nil || rep.Bundle.Manifest == "" {
		t.Fatalf("replacement hold did not rescue without a HOME lock or agent stop: %+v, %v", rep, err)
	}
	requireAbsent(t, outside)
	if got, err := os.ReadFile(filepath.Join(oldDir, "incomplete")); err != nil || string(got) != "earlier attempt" {
		t.Fatalf("rescue changed the earlier attempt: %q, %v", got, err)
	}
}

func TestConfinedRescueFileWriterRefusesExistingDestinations(t *testing.T) {
	for _, kind := range []string{"file", "symlink", "directory"} {
		t.Run(kind, func(t *testing.T) {
			root := t.TempDir()
			dst := filepath.Join(root, "stamp", "demo.bundle")
			if err := os.Mkdir(filepath.Dir(dst), 0o700); err != nil {
				t.Fatal(err)
			}
			keep := dst
			switch kind {
			case "symlink":
				keep = filepath.Join(t.TempDir(), "untouched")
				if err := os.Symlink(keep, dst); err != nil {
					t.Fatal(err)
				}
			case "directory":
				keep = filepath.Join(dst, "untouched")
			}
			writeFile(t, keep, "existing contents")
			if _, _, err := writeConfinedRescueFile(root, dst, strings.NewReader("new contents"), 100); !errors.Is(err, os.ErrExist) {
				t.Fatalf("rescue writer accepted an existing %s: %v", kind, err)
			}
			if got, err := os.ReadFile(keep); err != nil || string(got) != "existing contents" {
				t.Fatalf("rescue writer changed the existing entry: %q, %v", got, err)
			}
			if kind == "symlink" {
				if target, err := os.Readlink(dst); err != nil || target != keep {
					t.Fatalf("rescue writer replaced the symlink: %q, %v", target, err)
				}
			}
		})
	}
}

func TestConfinedRescueNeedsTheDedicatedSubPath(t *testing.T) {
	rig := newRescueRig(t)
	const session = "duet-00000000000040008000000000000001"
	name := filepath.Join(rig.s.SharedDir, protocol.RescueRoot, session)
	if err := os.MkdirAll(name, 0o700); err != nil {
		t.Fatal(err)
	}
	rig.s = confinedRescueFixtureSettings(t, rig.s)
	runner := &confinedGitFixtureRunner{Runner: rig.r, t: t}
	writeFile(t, filepath.Join(rig.ws.Worktree, "work.txt"), "private fixture work\n")
	sharedIsMounted = func(dir, parent string) error {
		if dir == name && parent == rig.s.SharedDir {
			return errors.New("the rescue subPath is on scratch")
		}
		return nil
	}
	failed, err := Rescue(t.Context(), runner, rig.s, session, rescueNow, RescueOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if failed.OK || failed.Bundle == nil || !strings.Contains(failed.Bundle.Error, "rescue directory is not mounted") {
		t.Fatalf("rescue did not refuse scratch as durable storage: %+v", failed.Bundle)
	}
	if entries, err := os.ReadDir(name); err != nil || len(entries) != 0 {
		t.Fatalf("rescue wrote work to scratch: %+v, %v", entries, err)
	}
	checked := false
	sharedIsMounted = func(dir, parent string) error {
		checked = checked || (dir == name && parent == rig.s.SharedDir)
		return nil
	}
	saved, err := Rescue(t.Context(), runner, rig.s, session, rescueNow, RescueOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !checked || !saved.OK || saved.Bundle == nil || !strings.HasPrefix(saved.Bundle.Manifest, "rescue/"+session+"/") {
		t.Fatalf("rescue failed on the dedicated mount: %+v", saved.Bundle)
	}
	shelf := shelfDir(t)
	fakeConfinedClaim(t, &shelf)
	shelf.ConfinedRescueDir = rig.s.SharedDir
	list, err := ListConfinedRescues(shelf, session)
	if err != nil || len(list.Rescues) != 1 || list.Rescues[0].Error != "" {
		t.Fatalf("existing shelf format did not read the confined rescue: %+v, %v", list, err)
	}
}

func TestShelfReservesOnlyANewRescueDirectory(t *testing.T) {
	s := shelfDir(t)
	fakeConfinedClaim(t, &s)
	const session = "duet-00000000000040008000000000000001"
	claim, err := ReserveRescueDirectory(s, session)
	if err != nil || !claim.Created || claim.Session != session {
		t.Fatalf("reserve: %+v, %v", claim, err)
	}
	dir := filepath.Join(s.ConfinedRescueDir, protocol.RescueRoot, session)
	fi, err := os.Lstat(dir)
	if err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
		t.Fatalf("reservation did not create a private directory: %v, %v", fi, err)
	}
	again, err := ReserveRescueDirectory(s, session)
	if err != nil || again.Created {
		t.Fatalf("a previously reserved empty directory was reused: %+v, %v", again, err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(s.ConfinedRescueDir, protocol.RescueRoot, "duet-00000000000040008000000000000002")); err != nil {
		t.Fatal(err)
	}
	link, err := ReserveRescueDirectory(s, "duet-00000000000040008000000000000002")
	if err != nil || link.Created {
		t.Fatalf("a symlink counted as a free path: %+v, %v", link, err)
	}
	s.Getenv = envOf(map[string]string{protocol.ConfinedEnv: "true"})
	if _, err := ReserveRescueDirectory(s, "duet-00000000000040008000000000000003"); err == nil {
		t.Fatal("confined container accepted a shelf reservation")
	}
}
