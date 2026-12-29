package templates

import (
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/thaynes43/dev-env/api/v1alpha1"
)

func example(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("testdata/templates.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func parse(t *testing.T, doc string) (*Templates, error) {
	t.Helper()
	return Parse(map[string]string{Key: doc})
}

func TestParseExample(t *testing.T) {
	tmpl, err := parse(t, example(t))
	if err != nil {
		t.Fatalf("the example does not parse: %v", err)
	}
	if got := tmpl.StorageClassFor(v1alpha1.SizeL); got != "gasha01-rbd" {
		t.Errorf("L's storage class = %q, want the home default gasha01-rbd", got)
	}
	m, err := tmpl.Size("")
	if err != nil {
		t.Fatal(err)
	}
	if got := m.Limits.Cpu().String(); got != "4" {
		t.Errorf("an empty size class is M, whose CPU limit is 4; got %s", got)
	}
	name, p, err := tmpl.Profile("")
	if err != nil || name != "full" || len(p.Mounts) != 1 {
		t.Errorf("an empty profile is the default full; got %q, %+v, %v", name, p, err)
	}
	if _, _, err := tmpl.Profile("nope"); err == nil {
		t.Error("an unknown profile resolved")
	}
	if got := *tmpl.Mounts[2].DefaultMode; got != 0o555 {
		t.Errorf("YAML 0555 is octal, as in Kubernetes manifests; got %o", got)
	}
	rev := tmpl.Revision()
	if !strings.HasPrefix(rev, "2.0.0-") || len(rev) != len("2.0.0-")+10 {
		t.Errorf("revision %q is not <tag>-<10 hex>", rev)
	}
	if msgs := validation.IsValidLabelValue(rev); len(msgs) > 0 {
		t.Errorf("revision %q is not a label value: %v", rev, msgs)
	}
}

func TestParseNeedsTheKey(t *testing.T) {
	if _, err := Parse(map[string]string{"other.yaml": example(t)}); err == nil || !strings.Contains(err.Error(), Key) {
		t.Fatalf("want an error naming %s, got %v", Key, err)
	}
}

func TestWorkspaceTemplateDisabledDefaultAndReservedBindings(t *testing.T) {
	tmpl, err := parse(t, example(t))
	if err != nil {
		t.Fatal(err)
	}
	if tmpl.Workspace != nil {
		t.Fatal("workspace enabled in existing templates")
	}
	for name, addition := range map[string]string{
		"enabled without claim": "\nworkspace:\n  enabled: true\n  id: projects-v2\n",
		"shelf reused":          "\nworkspace:\n  enabled: true\n  claim: dev-env-shared\n  id: projects-v2\n",
		"foreign id":            "\nworkspace:\n  enabled: true\n  claim: retained-projects\n  id: ../wrong\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parse(t, example(t)+addition); err == nil {
				t.Fatal("invalid workspace parsed")
			}
		})
	}
	if _, err := parse(t, example(t)+"\nworkspace:\n  enabled: false\n  claim: retained-projects\n  id: projects-v2\n"); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(ReservedEnv, WorkspaceIDEnv) || !slices.Contains(reservedVolumeNames, "workspace") {
		t.Fatal("workspace operator bindings are not reserved")
	}
}

// The revision hashes content, not text: a comment or a reordered key is not a
// new revision (it would mark every session outdated for nothing), and any
// change of a value is.
func TestRevisionFollowsContentOnly(t *testing.T) {
	base, err := parse(t, example(t))
	if err != nil {
		t.Fatal(err)
	}
	reformatted := "# a new comment\n" + strings.Replace(example(t),
		"home:\n  storageClassName: gasha01-rbd\n  size: 20Gi\n",
		"home: { size: 20Gi, storageClassName: gasha01-rbd }  # reordered\n", 1)
	same, err := parse(t, reformatted)
	if err != nil {
		t.Fatal(err)
	}
	if same.Revision() != base.Revision() {
		t.Errorf("a comment and a reordered key changed the revision: %s to %s", base.Revision(), same.Revision())
	}

	for name, edit := range map[string][2]string{
		"image":  {"0000000000000000000000000000000000000000000000000000000000000001", "0000000000000000000000000000000000000000000000000000000000000002"},
		"limit":  {`limits: { cpu: "4", memory: 8Gi }`, `limits: { cpu: "4", memory: 9Gi }`},
		"mount":  {"path: /creds }\n  dev:", "path: /creds2 }\n  dev:"},
		"envvar": {`value: claude-opus-5-5`, `value: claude-sonnet-5-5`},
	} {
		changed, err := parse(t, strings.Replace(example(t), edit[0], edit[1], 1))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if changed.Revision() == base.Revision() {
			t.Errorf("changing the %s kept revision %s", name, base.Revision())
		}
	}
}

func TestImageTag(t *testing.T) {
	for image, want := range map[string]string{
		"ghcr.io/thaynes43/dev-env:2.0.3@sha256:ab":    "2.0.3",
		"ghcr.io/thaynes43/dev-env@sha256:ab":          "",
		"registry:5000/thaynes43/dev-env@sha256:ab":    "",
		"registry:5000/thaynes43/dev-env:v2@sha256:ab": "v2",
	} {
		if got := imageTag(image); got != want {
			t.Errorf("imageTag(%q) = %q, want %q", image, got, want)
		}
	}
}

// A tag that cannot start a label value leaves the revision as the bare hash.
func TestRevisionWithoutAUsableTag(t *testing.T) {
	for _, image := range []string{
		"ghcr.io/thaynes43/dev-env@sha256:0000000000000000000000000000000000000000000000000000000000000001",
		"ghcr.io/thaynes43/dev-env:_odd@sha256:0000000000000000000000000000000000000000000000000000000000000001",
	} {
		doc := strings.Replace(example(t), "ghcr.io/thaynes43/dev-env:2.0.0@sha256:0000000000000000000000000000000000000000000000000000000000000001", image, 1)
		tmpl, err := parse(t, doc)
		if err != nil {
			t.Fatal(err)
		}
		if rev := tmpl.Revision(); len(rev) != 10 {
			t.Errorf("image %s: revision %q, want 10 hex characters", image, rev)
		}
	}
}

func TestValidateRefuses(t *testing.T) {
	cases := []struct {
		name, old, new, want string
	}{
		{"strict: an unknown field", "sharedClaim: dev-env-shared", "sharedClaim: dev-env-shared\nsharedClaims: x", "unknown field"},
		{"strict: a field in the wrong case", "  storageClassName: gasha01-rbd\n", "  storageclassName: gasha01-rbd\n", "unknown field"},
		{"strict: a field set twice", "sharedClaim: dev-env-shared", "sharedClaim: dev-env-shared\nsharedClaim: other", "already set"},
		{"an image without a digest", "dev-env:2.0.0@sha256:0000000000000000000000000000000000000000000000000000000000000001", "dev-env:2.0.0", "not pinned by digest"},
		{"a missing size class", "  L:\n    requests: { cpu: \"1\", memory: 6Gi }\n    limits: { cpu: \"8\", memory: 24Gi }\n", "", "sizes.L is missing"},
		{"a size class the CRD does not have", "  L:\n", "  XL:\n    requests: { cpu: \"1\", memory: 6Gi }\n    limits: { cpu: \"8\", memory: 24Gi }\n  L:\n", "sizes.XL is not a size class"},
		{"no CPU limit (7.2: mandatory)", `limits: { cpu: "4", memory: 8Gi }`, `limits: { memory: 8Gi }`, "sizes.M.limits.cpu must be set"},
		{"a request above its limit", `requests: { cpu: 250m, memory: 2Gi }`, `requests: { cpu: "5", memory: 2Gi }`, "above its limit"},
		{"a GPU in a size class", `limits: { cpu: "4", memory: 8Gi }`, `limits: { cpu: "4", memory: 8Gi, nvidia.com/gpu: "1" }`, "only cpu, memory and ephemeral-storage"},
		{"no home storage class", "  storageClassName: gasha01-rbd\n", "", "home.storageClassName is empty"},
		{"a zero home size", "size: 20Gi", "size: 0", "home.size must be positive"},
		{"no static token key", "key: CLAUDE_CODE_OAUTH_TOKEN }", "key: \"\" }", "claude.staticToken"},
		{"the static token as plain env", "  - { name: CODEX_HOME, value: /home/dev/.codex }", "  - { name: CLAUDE_CODE_OAUTH_TOKEN, value: x }", "CLAUDE_CODE_OAUTH_TOKEN is set by the operator"},
		{"AGENTD_API_URL, which the operator sets", "  - { name: CODEX_HOME, value: /home/dev/.codex }", "  - { name: AGENTD_API_URL, value: http://x }", "AGENTD_API_URL is set by the operator"},
		{"a mount over the API token", "path: /opt/dev-env/config/codex }", "path: /var/run/secrets/dev-env }", "overlaps /var/run/secrets/dev-env"},
		{"HOME, which the operator sets", "  - { name: CODEX_HOME, value: /home/dev/.codex }", "  - { name: HOME, value: /root }", "HOME is set by the operator"},
		{"a variable 6.2 forbids", "  - { name: CODEX_HOME, value: /home/dev/.codex }", "  - { name: DISABLE_TELEMETRY, value: \"1\" }", "DISABLE_TELEMETRY may not be set"},
		{"a variable set twice", "  - { name: CODEX_HOME, value: /home/dev/.codex }", "  - { name: CLAUDE_CONFIG_DIR, value: /x }", "CLAUDE_CONFIG_DIR is set twice"},
		{"a profile repeating a common variable", "    env:\n      - name: CIGAR_JOURNAL_TOKEN", "    env:\n      - name: DISABLE_AUTOUPDATER", "DISABLE_AUTOUPDATER is set twice"},
		{"a reserved volume name", "name: config-codex,", "name: home,", `volume name "home" is already used by the operator`},
		{"session input reserved volume", "name: config-codex,", "name: session-input,", `volume name "session-input" is already used by the operator`},
		{"common input reserved env", "  - { name: CODEX_HOME, value: /home/dev/.codex }", "  - { name: AGENTD_ENABLE_RETAINED_COMMON_RULES, value: \"true\" }", "AGENTD_ENABLE_RETAINED_COMMON_RULES is set by the operator"},
		{"original HOME binding in profile env", "      - name: CIGAR_JOURNAL_TOKEN", "      - name: AGENTD_ORIGINAL_HOME_BINDING", "AGENTD_ORIGINAL_HOME_BINDING is set by the operator"},
		{"the start deadline in template env", "  - { name: CODEX_HOME, value: /home/dev/.codex }", "  - { name: AGENTD_START_DEADLINE, value: \"2026-11-04T10:05:00Z\" }", "AGENTD_START_DEADLINE is set by the operator"},
		{"the start deadline in profile env", "      - name: CIGAR_JOURNAL_TOKEN", "      - name: AGENTD_START_DEADLINE", "AGENTD_START_DEADLINE is set by the operator"},
		// DESIGN-058: only the operator places the Cursor key, on cursor pods.
		{"the Cursor key in template env", "  - { name: CODEX_HOME, value: /home/dev/.codex }", "  - { name: CURSOR_API_KEY, value: x }", "CURSOR_API_KEY is set by the operator"},
		{"the Cursor key in profile env", "      - name: CIGAR_JOURNAL_TOKEN", "      - name: CURSOR_API_KEY", "CURSOR_API_KEY is set by the operator"},
		{"a Cursor key reference without a key", "sharedClaim: dev-env-shared", "sharedClaim: dev-env-shared\ncursor: { apiKey: { name: dev-env-cursor, key: \"\" } }", "cursor.apiKey needs a name and a key"},
		{"a Cursor key reference without a Secret", "sharedClaim: dev-env-shared", "sharedClaim: dev-env-shared\ncursor: { apiKey: { key: CURSOR_MEATBALL_KEY } }", "cursor.apiKey needs a name and a key"},
		{"session input mount path", "path: /opt/dev-env/config/codex }", "path: /opt/dev-env/session }", "overlaps /opt/dev-env/session"},
		{"session input mount ancestor", "path: /opt/dev-env/config/codex }", "path: /opt/dev-env }", "overlaps /opt/dev-env/session"},
		{"the grants volume name", "name: config-codex,", "name: grants,", `volume name "grants" is already used by the operator`},
		{"KUBECONFIG, which the operator sets", "  - { name: CODEX_HOME, value: /home/dev/.codex }", "  - { name: KUBECONFIG, value: /home/dev/grants }", "KUBECONFIG is set by the operator"},
		{"the grants directory, which the operator sets", "  - { name: CODEX_HOME, value: /home/dev/.codex }", "  - { name: DEV_ENV_GRANTS_DIR, value: /home/dev/grants }", "DEV_ENV_GRANTS_DIR is set by the operator"},
		{"the pod UID, which the operator sets", "  - { name: CODEX_HOME, value: /home/dev/.codex }", "  - { name: DEV_ENV_POD_UID, value: wrong }", "DEV_ENV_POD_UID is set by the operator"},
		{"the pod namespace, which the operator sets", "  - { name: CODEX_HOME, value: /home/dev/.codex }", "  - { name: POD_NAMESPACE, value: default }", "POD_NAMESPACE is set by the operator"},
		{"a mount over the grants directory", "path: /opt/dev-env/config/codex }", "path: /run/dev-env }", "overlaps /run/dev-env/grants"},
		{"a mount under the home volume", "path: /opt/dev-env/config/codex }", "path: /home/dev/.codex }", "overlaps /home/dev"},
		{"a mount above the home volume", "path: /opt/dev-env/config/codex }", "path: /home }", "overlaps /home/dev"},
		{"a mount at /tmp", "path: /opt/dev-env/config/codex }", "path: /tmp }", "overlaps /tmp"},
		{"a mount at the root", "path: /opt/dev-env/config/codex }", "path: / }", "overlaps"},
		{"a relative mount path", "path: /opt/dev-env/config/codex }", "path: opt/codex }", "not a clean absolute path"},
		{"a mount with two sources", "configMap: dev-env-config-codex,", "configMap: dev-env-config-codex, secret: x,", "exactly one of configMap and secret"},
		{"a profile mount at a common path", "path: /creds }\n  dev:", "path: /opt/dev-env/scripts }\n  dev:", "already mounted for every pod"},
		{"a profile reusing a common volume name", "name: gh-token, secret: dev-env-gh-token, path: /creds }\n  dev:", "name: scripts, secret: dev-env-gh-token, path: /creds }\n  dev:", `volume name "scripts" is already used`},
		{"envFrom with no source", "      - secretRef: { name: dev-env-mcp-secret }\n    mounts:\n      - { name: gh-token, secret: dev-env-gh-token, path: /creds }\n  dev:", "      - prefix: X_\n    mounts:\n      - { name: gh-token, secret: dev-env-gh-token, path: /creds }\n  dev:", "exactly one of secretRef and configMapRef"},
		{"a profile running as the operator's account", "  dev:\n    envFrom:", "  dev:\n    serviceAccount: dev-env-operator\n    envFrom:", `profiles.dev.serviceAccount: only "dev-env-workbench" may be named`},
		{"WorkbenchEnv, which the operator sets", "  - { name: CODEX_HOME, value: /home/dev/.codex }", "  - { name: DEV_ENV_WORKBENCH, value: \"1\" }", "DEV_ENV_WORKBENCH is set by the operator"},
		{"a default profile that is not there", "defaultProfile: full", "defaultProfile: nope", `defaultProfile "nope" is not in profiles`},
		{"a profile label the operator owns", "dev-env.haynesops.com/egress: ops", "dev-env.haynesops.com/profile: full", "is set by the operator"},
		{"an app.kubernetes.io label", "dev-env.haynesops.com/egress: ops", "app.kubernetes.io/name: x", "is set by the operator"},
		// The archives are the shelf's alone (DESIGN-025 7, DESIGN-024 3):
		// no session pod mounts one.
		{"the history archive as the shared claim", "sharedClaim: dev-env-shared", "sharedClaim: dev-env-history-archive", "is the shelf's archive"},
		{"the coordination archive as the shared claim", "sharedClaim: dev-env-shared", "sharedClaim: dev-env-coordination-archive", "is the shelf's archive"},
		{"the history archive as the workspace claim", "sharedClaim: dev-env-shared", "sharedClaim: dev-env-shared\nworkspace: { enabled: true, claim: dev-env-history-archive, id: ws1 }", "is the shelf's archive"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			doc := example(t)
			if !strings.Contains(doc, c.old) {
				t.Fatalf("the example lacks %q", c.old)
			}
			_, err := parse(t, strings.Replace(doc, c.old, c.new, 1))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("want an error containing %q, got %v", c.want, err)
			}
		})
	}
}

// The cursor key reference is optional configuration (DESIGN-058): absent,
// the templates parse as before; present, it is read and is pod content.
func TestCursorKeyReference(t *testing.T) {
	without, err := parse(t, example(t))
	if err != nil || without.Cursor != nil {
		t.Fatal("the example names a Cursor key", err)
	}
	doc := strings.Replace(example(t), "sharedClaim: dev-env-shared", "sharedClaim: dev-env-shared\ncursor: { apiKey: { name: dev-env-cursor, key: CURSOR_MEATBALL_KEY } }", 1)
	with, err := parse(t, doc)
	if err != nil {
		t.Fatal(err)
	}
	if with.Cursor == nil || with.Cursor.APIKey != (SecretKey{Name: "dev-env-cursor", Key: "CURSOR_MEATBALL_KEY"}) {
		t.Fatalf("cursor %+v", with.Cursor)
	}
	if with.Revision() == without.Revision() {
		t.Error("the Cursor key reference is pod content, so it is part of the revision")
	}
	if !slices.Contains(ReservedEnv, CursorAPIKeyEnv) {
		t.Error("CURSOR_API_KEY is not reserved")
	}
}

func TestIsOperatorLabel(t *testing.T) {
	for key, want := range map[string]bool{
		v1alpha1.LabelSession:            true,
		v1alpha1.LabelRevision:           true,
		"app.kubernetes.io/managed-by":   true,
		"dev-env.haynesops.com/egress":   false,
		"dev-env.haynesops.com/standing": false,
	} {
		if got := IsOperatorLabel(key); got != want {
			t.Errorf("IsOperatorLabel(%q) = %v, want %v", key, got, want)
		}
	}
}

func TestOverlaps(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"/home/dev", "/home/dev", true},
		{"/home/dev/x", "/home/dev", true},
		{"/home", "/home/dev", true},
		{"/", "/tmp", true},
		{"/home/devx", "/home/dev", false},
		{"/opt/dev-env", "/tmp", false},
	} {
		if got := overlaps(c.a, c.b); got != c.want {
			t.Errorf("overlaps(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

// The quantities come back as Kubernetes parses them, so the pod gets exactly
// the class's numbers.
func TestSizeQuantities(t *testing.T) {
	tmpl, err := parse(t, example(t))
	if err != nil {
		t.Fatal(err)
	}
	l, _ := tmpl.Size(v1alpha1.SizeL)
	if l.Requests.Memory().Cmp(*l.Limits.Memory()) >= 0 {
		t.Error("L's memory request is not below its limit")
	}
	if got := l.Limits[corev1.ResourceMemory]; got.String() != "24Gi" {
		t.Errorf("L's memory limit = %s, want 24Gi", got.String())
	}
}

// D-60: the timers are optional, take D-09's defaults when missing, are
// checked, and are not part of the revision.
func TestLifecycle(t *testing.T) {
	plain, err := parse(t, example(t))
	if err != nil {
		t.Fatal(err)
	}
	if plain.IdleSuspendAfter(v1alpha1.ModeTask) != time.Hour || plain.IdleSuspendAfter(v1alpha1.ModeLocal) != 72*time.Hour ||
		plain.ArchiveAfter() != 168*time.Hour || plain.BundleRetention() != 720*time.Hour {
		t.Errorf("defaults: %v %v %v %v", plain.IdleSuspendAfter(v1alpha1.ModeTask), plain.IdleSuspendAfter(v1alpha1.ModeLocal), plain.ArchiveAfter(), plain.BundleRetention())
	}
	set, err := parse(t, example(t)+"\nlifecycle:\n  taskIdleSuspendAfter: 30m\n  idleSuspendAfter: 24h\n  archiveAfter: 72h\n")
	if err != nil {
		t.Fatal(err)
	}
	if set.IdleSuspendAfter(v1alpha1.ModeTask) != 30*time.Minute || set.IdleSuspendAfter(v1alpha1.ModeRemote) != 24*time.Hour ||
		set.ArchiveAfter() != 72*time.Hour || set.BundleRetention() != 720*time.Hour {
		t.Errorf("set: %+v", set.Lifecycle)
	}
	if set.Revision() != plain.Revision() {
		t.Errorf("a timer changed the revision: %s, was %s", set.Revision(), plain.Revision())
	}
	for _, bad := range []string{"\nlifecycle:\n  archiveAfter: -1h\n", "\nlifecycle:\n  idleSuspendAfter: 0s\n", "\nlifecycle:\n  sleepAfter: 1h\n"} {
		if _, err := parse(t, example(t)+bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

// A profile may also name a named coordinator identity (DESIGN-042 6.4, S4):
// dev-env-coordinator-<name>, <name> a DNS-1123 label short enough that the
// account is one too. Every other spelling is refused.
func TestProfileMayNameACoordinatorIdentity(t *testing.T) {
	longest := CoordinatorServiceAccountPrefix + strings.Repeat("a", MaxCoordinatorNameLength)
	if len(longest) != validation.DNS1123LabelMaxLength {
		t.Fatalf("the longest account is %d characters", len(longest))
	}
	for _, sa := range []string{"dev-env-coordinator-lead", "dev-env-coordinator-l", "dev-env-coordinator-lead-2", longest} {
		doc := strings.Replace(example(t), "  dev:\n    envFrom:", "  dev:\n    serviceAccount: "+sa+"\n    envFrom:", 1)
		tm, err := parse(t, doc)
		if err != nil {
			t.Fatalf("%s: %v", sa, err)
		}
		if _, p, err := tm.Profile("dev"); err != nil || p.ServiceAccount != sa {
			t.Errorf("dev: %+v %v", p, err)
		}
		if _, p, err := tm.Profile("full"); err != nil || p.ServiceAccount != "" {
			t.Errorf("full: %+v %v", p, err)
		}
	}
	for _, sa := range []string{
		"dev-env-coordinator-",
		"dev-env-coordinator",
		"dev-env-coordinatorlead",
		"dev-env-coordinator-Lead",
		"dev-env-coordinator--lead",
		"dev-env-coordinator-lead-",
		"dev-env-coordinator-lead.x",
		"dev-env-coordinator-lead_x",
		"x-dev-env-coordinator-lead",
		"dev-agents/dev-env-coordinator-lead",
		"dev-env-agent",
		longest + "a",
	} {
		doc := strings.Replace(example(t), "  dev:\n    envFrom:", "  dev:\n    serviceAccount: \""+sa+"\"\n    envFrom:", 1)
		_, err := parse(t, doc)
		if err == nil || !strings.Contains(err.Error(), "profiles.dev.serviceAccount: only") {
			t.Errorf("%q: want a refusal, got %v", sa, err)
		}
	}
}

// The default profile may not name a coordinator identity: a create that names no
// profile, a coordinator session's child among them, must never launch one.
func TestDefaultProfileMayNotNameACoordinatorIdentity(t *testing.T) {
	doc := strings.Replace(example(t), "  full:\n", "  full:\n    serviceAccount: dev-env-coordinator-lead\n", 1)
	if !strings.Contains(doc, "defaultProfile: full") || !strings.Contains(doc, "serviceAccount: dev-env-coordinator-lead") {
		t.Fatal("the example changed shape")
	}
	if _, err := parse(t, doc); err == nil || !strings.Contains(err.Error(), "profiles.full.serviceAccount: the default profile may not name a coordinator identity") {
		t.Fatalf("want a refusal, got %v", err)
	}
	// The workbench account stays allowed there, as before.
	doc = strings.Replace(example(t), "  full:\n", "  full:\n    serviceAccount: dev-env-workbench\n", 1)
	if _, err := parse(t, doc); err != nil {
		t.Fatal(err)
	}
}

func TestIsCoordinatorServiceAccount(t *testing.T) {
	for sa, want := range map[string]bool{
		"dev-env-coordinator-lead":            true,
		"dev-env-coordinator-a1":              true,
		"dev-env-coordinator-":                false,
		"dev-env-coordinator-1-":              false,
		"dev-env-coordinator-UP":              false,
		"Dev-env-coordinator-lead":            false,
		" dev-env-coordinator-lead":           false,
		"dev-env-coordinator-lead ":           false,
		"dev-env-coordinator-a.b":             false,
		"dev-env-workbench":                   false,
		"dev-agents:dev-env-coordinator-lead": false,
		"":                                    false,
		CoordinatorServiceAccountPrefix + strings.Repeat("b", MaxCoordinatorNameLength):   true,
		CoordinatorServiceAccountPrefix + strings.Repeat("b", MaxCoordinatorNameLength+1): false,
	} {
		if got := IsCoordinatorServiceAccount(sa); got != want {
			t.Errorf("IsCoordinatorServiceAccount(%q) = %v, want %v", sa, got, want)
		}
	}
}

// A profile may name the workbench account, and no other (D-46).
func TestProfileMayNameTheWorkbenchAccount(t *testing.T) {
	doc := strings.Replace(example(t), "  dev:\n    envFrom:", "  dev:\n    serviceAccount: dev-env-workbench\n    envFrom:", 1)
	tm, err := parse(t, doc)
	if err != nil {
		t.Fatal(err)
	}
	if _, p, err := tm.Profile("dev"); err != nil || p.ServiceAccount != WorkbenchServiceAccount {
		t.Errorf("dev: %+v %v", p, err)
	}
	if _, p, err := tm.Profile("full"); err != nil || p.ServiceAccount != "" {
		t.Errorf("full: %+v %v", p, err)
	}
}

// DESIGN-001 5.2, 2026-11-04 note: rollout.newSessionsOnlyImage holds
// automatic drain. It must equal the templates' own image and be digest
// pinned, and it is not part of the revision. A value that names any other
// image makes the templates invalid, so a set field never silently stops
// holding (OpenProject #385, round 3).
func TestRolloutNewSessionsOnlyImage(t *testing.T) {
	plain, err := parse(t, example(t))
	if err != nil {
		t.Fatal(err)
	}
	if plain.NewSessionsOnly() {
		t.Fatal("templates without a rollout hold drain")
	}
	held, err := parse(t, example(t)+"\nrollout:\n  newSessionsOnlyImage: "+plain.Image+"\n")
	if err != nil {
		t.Fatal(err)
	}
	if !held.NewSessionsOnly() {
		t.Fatal("a rollout naming the templates' image does not hold drain")
	}
	if held.Revision() != plain.Revision() {
		t.Errorf("the rollout changed the revision: %s, was %s", held.Revision(), plain.Revision())
	}
	hr, err1 := held.ReviewRevision()
	pr, err2 := plain.ReviewRevision()
	if err1 != nil || err2 != nil || hr != pr {
		t.Errorf("the rollout changed the review revision: %s, was %s (%v %v)", hr, pr, err1, err2)
	}
	other := strings.Replace(plain.Image, "0000000000000000000000000000000000000000000000000000000000000001", "0000000000000000000000000000000000000000000000000000000000000009", 1)
	if other == plain.Image {
		t.Fatal("the example image digest changed")
	}
	for _, mismatch := range []string{other, plain.Image + " ", strings.Replace(plain.Image, "2.0.0", "2.0.1", 1)} {
		_, err := parse(t, example(t)+"\nrollout:\n  newSessionsOnlyImage: \""+mismatch+"\"\n")
		if err == nil || !strings.Contains(err.Error(), "does not match image") || !strings.Contains(err.Error(), plain.Image) {
			t.Errorf("a hold for %q was not refused naming both images: %v", mismatch, err)
		}
	}
	for _, bad := range []string{
		"\nrollout:\n  newSessionsOnlyImage: ghcr.io/thaynes43/dev-env:2.0.0\n",
		"\nrollout:\n  newSessionsOnly: true\n",
		"\nrollout:\n  newSessionsOnlyImage: \"\"\n",
	} {
		if _, err := parse(t, example(t)+bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestProfileKubernetesAccessAndRevision(t *testing.T) {
	doc := example(t)
	const profile = "  dev:\n"
	original, err := parse(t, doc)
	if err != nil || original.Revision() != fixtureRevisionWithoutRemote {
		t.Fatalf("legacy revision changed: %v, %v", original, err)
	}
	empty, err := parse(t, strings.Replace(doc, profile, profile+"    kubernetesAccess: \"\"\n", 1))
	if err != nil || empty.Revision() != original.Revision() {
		t.Fatalf("explicit empty Kubernetes access changed the revision: %v", err)
	}
	noToken, err := parse(t, strings.Replace(doc, profile, profile+"    kubernetesAccess: none\n", 1))
	if err != nil {
		t.Fatal(err)
	}
	if noToken.Profiles["dev"].KubernetesAccess != KubernetesAccessNone || noToken.Revision() == original.Revision() {
		t.Fatal("no Kubernetes access did not change the pod revision")
	}
	if _, err := parse(t, strings.Replace(doc, profile, profile+"    kubernetesAccess: invalid\n", 1)); err == nil || !strings.Contains(err.Error(), "profiles.dev.kubernetesAccess") {
		t.Fatalf("invalid Kubernetes access was accepted: %v", err)
	}
}
