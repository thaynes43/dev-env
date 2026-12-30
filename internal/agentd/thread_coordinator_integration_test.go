package agentd

import (
	"bytes"
	"context"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentrun"
	"github.com/thaynes43/dev-env/internal/apiserver"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/codexworkbench"
	"github.com/thaynes43/dev-env/internal/controller"
	"github.com/thaynes43/dev-env/internal/templates"
	"github.com/thaynes43/dev-env/internal/testsock"
	"github.com/thaynes43/dev-env/internal/threadlaunch"
)

// TestCoordinatorLaunchToNativeClient joins the CLI, TLS API, host adapter and
// packaged wrapper. Its executor substitutes the ctl argument decoding and pod
// transport. The kube client, daemon observations, tmux and Codex are fixtures.
func TestCoordinatorLaunchToNativeClient(t *testing.T) {
	for _, pair := range []struct{ model, effort string }{
		{"gpt-6.1-sol", "medium"},
		{"gpt-6.3-astra", "low"},
		{"gpt-6.3-astra", "medium"},
		{"gpt-6.3-astra", "high"},
		{"gpt-6.3-astra", "xhigh"},
		{"gpt-6.3-astra", "max"},
	} {
		t.Run(pair.model+"/"+pair.effort, func(t *testing.T) {
			s, sess, cwd := threadHost(t)
			meta, bound, req := coordinatorEntryFixture()
			s.WorkbenchPod, s.CodexCoordinatorHost, s.CodexCoordinatorUID, s.PodUID = meta.WorkbenchPod, meta.CodexCoordinatorHost, meta.CodexCoordinatorUID, meta.PodUID
			sess.Name, sess.SessionUID = bound.Name, bound.SessionUID
			// The Sol row keeps the default: no switch, the fixed title.
			s.CodexDefaultTitles = pair.model == "gpt-6.3-astra"
			f := newThreadFake(cwd)
			f.all[0].Preview = req.Handoff
			d := f.deps()
			titleCalls := 0
			explicitTitle := ""
			if pair.model == "gpt-6.3-astra" && pair.effort == "high" {
				explicitTitle = "Astra | Café task"
			}
			d.title = func(_ context.Context, _ Settings, _ int, id, dir, title string) error {
				titleCalls++
				want := "GPT | Dev-env coordinator 2"
				if s.CodexDefaultTitles {
					want = "Astra | dev-env " + req.Name
				}
				if explicitTitle != "" {
					want = explicitTitle
				}
				if id != newThread || dir != cwd || title != want {
					t.Errorf("launch title %q for %s, want %q for %s", title, id, want, newThread)
				}
				return nil
			}
			capture := configureCoordinatorNativeFixture(t, &s, &d, f)

			api := coordinatorIntegrationServer(t, s.CodexCoordinatorHost, s.CodexCoordinatorUID, s.PodUID)
			api.ThreadTitles = explicitTitle != ""
			api.Exec = coordinatorLocalExec(func(ctx context.Context, request CodexThreadRequest) apiv1.ThreadLaunchResult {
				return startCodexThread(ctx, s, sess, request, d)
			})
			server := httptest.NewTLSServer(api.Handler())
			t.Cleanup(server.Close)

			dir := t.TempDir()
			ca := filepath.Join(dir, "ca")
			token := filepath.Join(dir, "token")
			handoff := filepath.Join(dir, "handoff")
			writeCoordinatorFixture(t, ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600)
			writeCoordinatorFixture(t, token, []byte("synthetic-launch-token"), 0600)
			writeCoordinatorFixture(t, handoff, []byte(req.Handoff), 0600)

			var stdout, stderr bytes.Buffer
			env := agentrun.Env{
				Stdout: &stdout, Stderr: &stderr,
				Getenv:            func(string) string { return "" },
				Now:               time.Now,
				SessionTokenFile:  filepath.Join(dir, "absent-session-token"),
				ServiceAccountDir: filepath.Join(dir, "absent-service-account"),
				LookPath:          func(string) (string, error) { return "", errors.New("host commands disabled in fixture") },
			}
			args := []string{"thread", "start", "--agent", "codex", "--coordinator", "--host", sess.Name,
				"--model", pair.model, "--effort", pair.effort, "--name", req.Name, "--handoff", handoff,
				"--api-url", server.URL, "--token-file", token, "--ca-file", ca}
			if explicitTitle != "" {
				args = append(args, "--title", explicitTitle)
			}
			exit := agentrun.Run(context.Background(), args, env)
			server.Close()
			if exit != agentrun.ExitOK || len(f.launches) != 1 || titleCalls != 1 {
				t.Fatalf("exit=%d wrapper calls=%d title calls=%d stdout=%s stderr=%s", exit, len(f.launches), titleCalls, &stdout, &stderr)
			}

			got, err := os.ReadFile(capture)
			if err != nil {
				t.Fatal(err)
			}
			native := strings.Split(string(got), "\n")
			for flag, want := range map[string]string{"-m": pair.model, "-c": fmt.Sprintf("model_reasoning_effort=%q", pair.effort)} {
				index := slices.Index(native, flag)
				if index < 0 || index+1 == len(native) || native[index+1] != want {
					t.Fatalf("native client did not receive %s %s, got %q", flag, want, native)
				}
			}
		})
	}
}

func configureCoordinatorNativeFixture(t *testing.T, s *Settings, d *codexThreadDeps, f *threadFake) string {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	wrapper, err := filepath.Abs("../../scripts/codex-clean-session.py")
	if err != nil {
		t.Fatal(err)
	}
	s.CodexHome = testsock.ShortDir(t, "cc-")
	socket := filepath.Join(s.CodexHome, "app-server-control", "app-server-control.sock")
	if err := os.MkdirAll(filepath.Dir(socket), 0700); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	bin := t.TempDir()
	capture := filepath.Join(bin, "native-args")
	s.CodexBin = filepath.Join(bin, "codex")
	writeCoordinatorFixture(t, s.CodexBin, []byte(`#!/bin/sh
if [ "$1" = "--help" ]; then
    printf '%s\n' '--remote --no-alt-screen --dangerously-bypass-approvals-and-sandbox'
    exit
fi
printf '%s\n' "$@" > "$NATIVE_ARGS"
`), 0700)
	writeCoordinatorFixture(t, filepath.Join(bin, "tmux"), []byte(`#!/bin/sh
case "$1" in
    -V) printf '%s\n' 'tmux fixture' ;;
    new-session)
        shift 9
        /bin/sh -c "$1" || exit "$?"
        printf '%%7\n'
        ;;
    display-message) printf '0:123\n' ;;
    *) exit 1 ;;
esac
`), 0700)
	d.python = func() (string, error) { return python, nil }
	d.wrapper = func() (string, error) { return wrapper, nil }
	d.launch = func(ctx context.Context, call codexWrapperCall) ([]byte, error) {
		f.launches = append(f.launches, call)
		// Only local fixture paths reach the child, including its tmux and client.
		call.Env = []string{"PATH=" + bin, "XDG_STATE_HOME=" + filepath.Join(bin, "state"), "NATIVE_ARGS=" + capture}
		return runCodexThreadWrapper(ctx, call)
	}
	return capture
}

func writeCoordinatorFixture(t *testing.T, path string, content []byte, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, content, mode); err != nil {
		t.Fatal(err)
	}
}

func coordinatorIntegrationServer(t *testing.T, host, sessionUID, podUID string) *apiserver.Server {
	t.Helper()
	const ns = "coordinator-test"
	scheme := runtime.NewScheme()
	if err := errors.Join(corev1.AddToScheme(scheme), v1alpha1.AddToScheme(scheme)); err != nil {
		t.Fatal(err)
	}
	session := &v1alpha1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{Name: host, Namespace: ns, UID: types.UID(sessionUID),
			Labels: map[string]string{v1alpha1.LabelDepth: "0"}},
		Spec: v1alpha1.AgentSessionSpec{
			Repo: "dev-env", Agent: v1alpha1.AgentCodex, Mode: v1alpha1.ModeRemote, Model: "gpt-6-astra", Effort: "max",
			Profile: "workbench", Parent: "flux-system/kustomize-controller",
		},
		Status: v1alpha1.AgentSessionStatus{Phase: v1alpha1.PhaseRunning},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: host, Namespace: ns, UID: types.UID(podUID),
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(session, v1alpha1.GroupVersion.WithKind("AgentSession"))}},
		Spec: corev1.PodSpec{ServiceAccountName: templates.WorkbenchServiceAccount},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		},
	}
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(session, pod).Build()
	return &apiserver.Server{
		Client: kube, Live: kube, Log: logr.Discard(),
		Policy:              apiserver.Policy{Human: ns + "/human", SessionNamespace: ns},
		Auth:                coordinatorTestAuth{Namespace: ns, ServiceAccount: "human"},
		CodexWorkbenchHosts: codexworkbench.Policy{Name: host, Namespace: ns},
		Templates: func(context.Context) (*templates.Templates, error) {
			return &templates.Templates{Profiles: map[string]templates.Profile{
				"workbench": {ServiceAccount: templates.WorkbenchServiceAccount},
			}}, nil
		},
	}
}

type coordinatorTestAuth apiserver.Identity

func (id coordinatorTestAuth) Authenticate(_ context.Context, token string) (apiserver.Identity, error) {
	if token != "synthetic-launch-token" {
		return apiserver.Identity{}, errors.New("unexpected fixture token")
	}
	return apiserver.Identity(id), nil
}

type coordinatorLocalExec func(context.Context, CodexThreadRequest) apiv1.ThreadLaunchResult

func (launch coordinatorLocalExec) Run(ctx context.Context, _, pod, container string, argv []string, stdin io.Reader, stdout, _ io.Writer) error {
	if len(argv) < 3 || !slices.Equal(argv[:3], []string{"agentd", "ctl", "thread-start"}) || container != controller.ContainerName {
		return errors.New("unexpected coordinator exec command")
	}
	var req CodexThreadRequest
	fs := flag.NewFlagSet("coordinator-integration", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.BoolVar(&req.Coordinator, "coordinator", false, "")
	fs.StringVar(&req.Host, "host", "", "")
	fs.StringVar(&req.ExpectedSessionUID, "expected-session-uid", "", "")
	fs.StringVar(&req.ExpectedPodUID, "expected-pod-uid", "", "")
	fs.StringVar(&req.Model, "model", "", "")
	fs.StringVar(&req.Effort, "effort", "", "")
	fs.StringVar(&req.Name, "name", "", "")
	fs.Func("title", "", func(value string) error {
		req.Title = &value
		return nil
	})
	fs.DurationVar(&req.Wait, "wait", 5*time.Minute, "")
	if err := fs.Parse(argv[3:]); err != nil || fs.NArg() != 0 || req.Host != pod {
		return errors.New("invalid coordinator exec flags or target")
	}
	handoff, err := io.ReadAll(stdin)
	if err != nil {
		return err
	}
	req.Handoff = string(handoff)
	out, err := threadlaunch.Encode(launch(ctx, req))
	if err != nil {
		return err
	}
	_, err = stdout.Write(out)
	return err
}
