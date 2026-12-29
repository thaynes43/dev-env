package apiserver

import (
	"bytes"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentrun"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

// Captured with the agent-run client and operator on main d10baac9.
func TestResourceSizingKeepsLegacyCLIAndPortalWire(t *testing.T) {
	const (
		name = "resource-wire"
		uid  = "11111111-1111-1111-1111-111111111111"
	)
	f := newFixture(t)
	at := metav1.NewTime(f.now)
	s := &v1alpha1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: sessionNS, UID: uid, CreationTimestamp: at},
		Spec: v1alpha1.AgentSessionSpec{Agent: v1alpha1.AgentClaude, Mode: v1alpha1.ModeRemote, Repo: "dev-env", Size: v1alpha1.SizeM,
			Model: "claude-opus-5-5", Resources: &v1alpha1.SessionResources{Memory: "12Gi"}},
		Status: v1alpha1.AgentSessionStatus{Phase: v1alpha1.PhaseRunning, NodeName: "fixture-node",
			Agent: &v1alpha1.AgentStatus{Status: "busy", PodUID: "fixture-pod", LastHeartbeat: &at}},
	}
	s.Status.Agent.SessionMemory = &v1alpha1.SessionMemoryStatus{CurrentBytes: 3 << 30, LimitBytes: 24 << 30, ObservedAt: metav1.NewMicroTime(f.now)}
	pod := fleetPod(s.Name, s.Namespace, s.Status.Agent.PodUID, "250m", fleetOwner(s))
	pod.Spec.NodeName = "fixture-node"
	pod.Spec.Containers[0].Resources.Limits = corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("24Gi")}
	portal := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "portal-fixture", Namespace: sessionNS, UID: "portal-uid"},
		Spec: corev1.PodSpec{ServiceAccountName: portalReaderAccount}}
	f = newFixture(t, s, &pod, portal)
	f.srv.Policy.PortalReaderEnabled = true
	identity := saIdentity(portalReaderRef)
	identity.PodName, identity.PodUID = portal.Name, string(portal.UID)
	f.auth["portal-token"] = identity

	run := resourceSizingCLI(t, f.h, tokHuman, f.now)
	manifest := filepath.Join(t.TempDir(), "manifest.json")
	if err := os.WriteFile(manifest, []byte(`{"selections":[{"name":"resource-wire","expectedUID":"`+uid+`"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	export := filepath.Join(t.TempDir(), "export")
	wire := map[string]string{
		"show":                 run("show", name, "-o", "json"),
		"show once":            run("show", name, "--json", "--once"),
		"list":                 run("list", "-o", "json"),
		"fleet":                run("fleet", "-o", "json"),
		"fleet resources":      run("fleet", "--resources"),
		"fleet resources JSON": run("fleet", "--resources", "-o", "json"),
	}
	run("usage-export", "--manifest", manifest, "--output-dir", export)
	for _, path := range []string{"report.json", "summary.txt"} {
		raw, err := os.ReadFile(filepath.Join(export, path))
		if err != nil {
			t.Fatal(err)
		}
		wire["usage-export "+path] = string(raw)
	}
	for _, query := range []string{"?limit=50", "?limit=50&view=activity"} {
		w := f.do(http.MethodGet, apiv1.SessionsPath+query, "portal-token", nil)
		if w.Code != http.StatusOK {
			t.Fatal("portal legacy read failed", w.Code, w.Body.String())
		}
		wire["portal "+query] = w.Body.String()
	}
	const golden = "testdata/resource-sizing-legacy.json"
	raw, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	var want map[string]string
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	if len(want) != len(wire) {
		t.Fatal("legacy examples are incomplete")
	}
	for key, got := range wire {
		if got != want[key] {
			t.Errorf("%s changed from the fixed main example:\ngot: %s\nwant: %s", key, got, want[key])
		}
	}
}

func resourceSizingCLI(t *testing.T, handler http.Handler, token string, now time.Time) func(...string) string {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	dir := t.TempDir()
	caPath := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	return sizingCLIAt(t, server.URL, caPath, token, now, os.Getenv("OP1547_LEGACY_AGENT_RUN"))
}

func sizingCLIAt(t *testing.T, target, caPath, token string, now time.Time, legacyCLI string) func(...string) string {
	t.Helper()
	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "token")
	if err := os.WriteFile(tokenPath, []byte(token), 0o600); err != nil {
		t.Fatal(err)
	}
	return func(args ...string) string {
		t.Helper()
		var out, stderr bytes.Buffer
		env := agentrun.DefaultEnv()
		env.Stdout, env.Stderr = &out, &stderr
		env.Getenv = func(string) string { return "" }
		env.Now = func() time.Time { return now }
		env.Stdin = strings.NewReader("")
		env.SessionTokenFile, env.ServiceAccountDir = filepath.Join(dir, "unused-session"), filepath.Join(dir, "unused-sa")
		base := append([]string(nil), args...)
		full := append(base, "--api-url", target, "--token-file", tokenPath, "--ca-file", caPath)
		if code := agentrun.Run(t.Context(), full, env); code != agentrun.ExitOK {
			t.Fatalf("%s exited %d: %s", args[0], code, stderr.String())
		}
		if legacyCLI != "" && (slices.Contains(args, "json") || slices.Contains(args, "--json")) {
			cmd := exec.CommandContext(t.Context(), legacyCLI, full...)
			cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
			legacy, err := cmd.Output()
			if err != nil || !bytes.Equal(legacy, out.Bytes()) {
				t.Fatalf("old agent-run returned different %s JSON: %v", args[0], err)
			}
		}
		return out.String()
	}
}
