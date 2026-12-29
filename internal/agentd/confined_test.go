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
