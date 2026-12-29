package v1alpha1_test

// The envtest suite for the AgentSession CRD: a real kube-apiserver with
// config/crd/ installed proves that the schema accepts what DESIGN-001 3.3 and
// 3.7 allow, rejects what they forbid (D-39), applies the defaults, and keeps
// spec and status apart. It runs through `make test` (KUBEBUILDER_ASSETS).

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	canaryfixture "github.com/thaynes43/dev-env/internal/projectcanary/testutil"
	"github.com/thaynes43/dev-env/internal/testenv"
)

const ns = "default"

var (
	k8s     client.Client
	restCfg *rest.Config
	seq     atomic.Int64
)

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	env, err := testenv.Start()
	if err != nil {
		fmt.Fprintln(os.Stderr, "envtest:", err)
		return 1
	}
	defer func() {
		if err := env.Stop(); err != nil {
			fmt.Fprintln(os.Stderr, "envtest stop:", err)
		}
	}()

	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		fmt.Fprintln(os.Stderr, "scheme:", err)
		return 1
	}
	k8s, err = client.New(env.Config, client.Options{Scheme: scheme})
	if err != nil {
		fmt.Fprintln(os.Stderr, "client:", err)
		return 1
	}
	restCfg = env.Config
	return m.Run()
}

func ctx(t *testing.T) context.Context {
	t.Helper()
	c, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return c
}

// name returns a fresh session name, so the cases never collide.
func name() string {
	return fmt.Sprintf("s-%d", seq.Add(1))
}

func validCallerPolicy() *v1alpha1.CallerPolicy {
	return &v1alpha1.CallerPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: name(), Namespace: ns},
		Spec: v1alpha1.CallerPolicySpec{
			ServiceAccount: "dev-env-system/dev-env-meatball", Mode: "task", Profile: "dev",
			Models:        []string{"claude-opus-5-5", "gpt-6-astra", "claude-fable-5-2"},
			MaxConcurrent: 2, MaxTimeout: "4h", MaxWorkers: 4,
		},
	}
}

func TestCallerPolicyValidation(t *testing.T) {
	for _, model := range []string{"claude-opus-5-5", "gpt-6-astra", "claude-fable-5-2"} {
		t.Run("accept "+model, func(t *testing.T) {
			p := validCallerPolicy()
			p.Spec.Models = []string{model}
			p.Spec.MaxWorkers, p.Spec.MaxConcurrent = 1, 1
			p.Spec.MaxTimeout = strings.Repeat("0", 30) + "1s" // 32-character bound, positive.
			if err := k8s.Create(ctx(t), p); err != nil {
				t.Fatal(err)
			}
		})
	}
	if err := k8s.Create(ctx(t), validCallerPolicy()); err != nil {
		t.Fatalf("accept all models and upper bounds: %v", err)
	}
	cases := []struct {
		name, field string
		mutate      func(*v1alpha1.CallerPolicySpec)
	}{
		{"other account", "serviceAccount", func(s *v1alpha1.CallerPolicySpec) { s.ServiceAccount = "dev-env-system/other" }},
		{"long account", "serviceAccount", func(s *v1alpha1.CallerPolicySpec) { s.ServiceAccount = strings.Repeat("a", 129) }},
		{"non-task", "mode", func(s *v1alpha1.CallerPolicySpec) { s.Mode = "local" }},
		{"wrong profile", "profile", func(s *v1alpha1.CallerPolicySpec) { s.Profile = "ops" }},
		{"long profile", "profile", func(s *v1alpha1.CallerPolicySpec) { s.Profile = "workbench" }},
		{"no models", "models", func(s *v1alpha1.CallerPolicySpec) { s.Models = []string{} }},
		{"wrong model", "models", func(s *v1alpha1.CallerPolicySpec) { s.Models = []string{"claude-sonnet-5-5"} }},
		{"long model", "models", func(s *v1alpha1.CallerPolicySpec) { s.Models = []string{strings.Repeat("a", 65)} }},
		{"too many models", "models", func(s *v1alpha1.CallerPolicySpec) { s.Models = append(s.Models, "claude-sonnet-5-5") }},
		{"duplicate models", "models", func(s *v1alpha1.CallerPolicySpec) { s.Models = []string{"gpt-6-astra", "gpt-6-astra"} }},
		{"zero concurrent", "maxConcurrent", func(s *v1alpha1.CallerPolicySpec) { s.MaxConcurrent = 0 }},
		{"three concurrent", "maxConcurrent", func(s *v1alpha1.CallerPolicySpec) { s.MaxConcurrent = 3 }},
		{"zero workers", "maxWorkers", func(s *v1alpha1.CallerPolicySpec) { s.MaxWorkers = 0 }},
		{"five workers", "maxWorkers", func(s *v1alpha1.CallerPolicySpec) { s.MaxWorkers = 5 }},
		{"too long timeout", "maxTimeout", func(s *v1alpha1.CallerPolicySpec) { s.MaxTimeout = "4h1ns" }},
		{"zero timeout", "maxTimeout", func(s *v1alpha1.CallerPolicySpec) { s.MaxTimeout = "0s" }},
		{"negative timeout", "maxTimeout", func(s *v1alpha1.CallerPolicySpec) { s.MaxTimeout = "-1s" }},
		{"invalid timeout", "maxTimeout", func(s *v1alpha1.CallerPolicySpec) { s.MaxTimeout = "four hours" }},
		{"long timeout string", "maxTimeout", func(s *v1alpha1.CallerPolicySpec) { s.MaxTimeout = strings.Repeat("0", 31) + "1s" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := validCallerPolicy()
			tc.mutate(&p.Spec)
			wantInvalid(t, k8s.Create(ctx(t), p), tc.field)
		})
	}
	for _, field := range []string{"serviceAccount", "mode", "profile", "models", "maxConcurrent", "maxTimeout", "maxWorkers"} {
		t.Run("required "+field, func(t *testing.T) {
			p := validCallerPolicy()
			p.APIVersion, p.Kind = v1alpha1.GroupVersion.String(), "CallerPolicy"
			u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(p)
			if err != nil {
				t.Fatal(err)
			}
			unstructured.RemoveNestedField(u, "spec", field)
			wantInvalid(t, k8s.Create(ctx(t), &unstructured.Unstructured{Object: u}), field)
		})
	}
	t.Run("required spec", func(t *testing.T) {
		p := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": v1alpha1.GroupVersion.String(), "kind": "CallerPolicy",
			"metadata": map[string]any{"name": name(), "namespace": ns},
		}}
		wantInvalid(t, k8s.Create(ctx(t), p), "spec")
	})
}

func TestCallerPolicyWorkerLimitValidation(t *testing.T) {
	for _, workers := range []int32{1, 4, 0, 5} {
		s := taskSession()
		s.Spec.Limits = &v1alpha1.SessionLimits{MaxWorkers: &workers}
		err := k8s.Create(ctx(t), s)
		if workers == 0 || workers == 5 {
			wantInvalid(t, err, "maxWorkers")
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		original := s.DeepCopy()
		if err := k8s.Update(ctx(t), s); err != nil {
			t.Fatalf("unchanged cap: %v", err)
		}
		*original.Spec.Limits.MaxWorkers = 2
		original.ResourceVersion = s.ResourceVersion
		wantInvalid(t, k8s.Update(ctx(t), original), "immutable after create")
	}
}

func dur(d time.Duration) *metav1.Duration { return &metav1.Duration{Duration: d} }

// taskSession is the smallest valid session: Tom's own task, on Claude.
func taskSession() *v1alpha1.AgentSession {
	return &v1alpha1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{Name: name(), Namespace: ns},
		Spec: v1alpha1.AgentSessionSpec{
			Repo:   "haynes-ops",
			Agent:  v1alpha1.AgentClaude,
			Mode:   v1alpha1.ModeTask,
			Model:  "claude-opus-5-5",
			Prompt: "fix the typo in README.md",
		},
	}
}

// remoteSession is Tom's own remote session, driven from the phone.
func remoteSession() *v1alpha1.AgentSession {
	s := taskSession()
	s.Spec.Mode = v1alpha1.ModeRemote
	s.Spec.Prompt = ""
	return s
}

// summonedTask is alert-responder's remediation session (DESIGN-001 3.7).
func summonedTask() *v1alpha1.AgentSession {
	s := taskSession()
	s.Name = "rem-responder-" + name()
	s.Spec.Caller = "alert-responder"
	s.Spec.Lane = v1alpha1.LaneRemediation
	s.Spec.IdempotencyKey = "b7baaf6c"
	s.Spec.Profile = "ops"
	s.Spec.Parent = "upgrade-agent/alert-responder"
	s.Spec.Effort = "xhigh"
	s.Spec.Limits = &v1alpha1.SessionLimits{Timeout: dur(40 * time.Minute), MaxTurns: 120}
	s.Spec.Summon = remediationSummon()
	return s
}

// summonedRemote is an escalation that Tom joins from the phone.
func summonedRemote() *v1alpha1.AgentSession {
	s := summonedTask()
	s.Name = "esc-responder-" + name()
	s.Spec.Mode = v1alpha1.ModeRemote
	s.Spec.Lane = v1alpha1.LaneEscalation
	s.Spec.Prompt = ""
	s.Spec.Limits = nil
	s.Spec.Model = "claude-fable-5-1"
	s.Spec.Summon = escalationSummon()
	return s
}

// remediationSummon is the snapshot a remediation carries (DESIGN-064 6.4).
func remediationSummon() *v1alpha1.SessionSummon {
	return &v1alpha1.SessionSummon{
		DispatchID:    "dispatch-rem",
		Priority:      v1alpha1.SummonPriorityUrgent,
		FallbackModel: "claude-opus-5",
		OnUnreported:  v1alpha1.SummonOnUnreportedEscalated,
		MaxHold:       "20m",
		Escalation: &v1alpha1.SessionSummonEscalation{
			Kind:         v1alpha1.SummonKindRemote,
			Lane:         v1alpha1.LaneEscalation,
			Repo:         "haynes-ops",
			Profile:      "ops",
			Model:        "claude-sonnet-5-5",
			Fallback:     "claude-opus-5",
			Effort:       "xhigh",
			OnUnreported: v1alpha1.SummonOnUnreportedFailed,
		},
	}
}

// escalationSummon is the snapshot an escalation carries. It has no maxHold
// and no nested escalation entry.
func escalationSummon() *v1alpha1.SessionSummon {
	return &v1alpha1.SessionSummon{
		DispatchID:    "dispatch-esc",
		Priority:      v1alpha1.SummonPriorityUrgent,
		FallbackModel: "claude-opus-5",
		OnUnreported:  v1alpha1.SummonOnUnreportedFailed,
	}
}

// cursorSession is a cursor task (DESIGN-058): a Cursor model id, no effort.
func cursorSession() *v1alpha1.AgentSession {
	s := taskSession()
	s.Spec.Agent = v1alpha1.AgentCursor
	s.Spec.Model = "grok-code-fast-1"
	s.Spec.Profile = "dev"
	return s
}

func opencodeSession() *v1alpha1.AgentSession {
	s := taskSession()
	s.Spec.Agent = v1alpha1.AgentOpencode
	s.Spec.Model = "qwen3-coder-30b-a3b-instruct-q4_k_m"
	s.Spec.LLM = &v1alpha1.LLMSpec{Pool: "llm-coder"}
	s.Spec.Profile = "dev"
	return s
}

// wantInvalid fails unless err is the API server's 422 Invalid and its message
// contains want.
func wantInvalid(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("accepted, want rejected with %q", want)
	}
	if !apierrors.IsInvalid(err) {
		t.Fatalf("got %v, want an Invalid error containing %q", err, want)
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("got %q, want it to contain %q", err.Error(), want)
	}
}

func TestCreateAppliesDefaults(t *testing.T) {
	s := taskSession()
	if err := k8s.Create(ctx(t), s); err != nil {
		t.Fatalf("create: %v", err)
	}

	got := &v1alpha1.AgentSession{}
	if err := k8s.Get(ctx(t), client.ObjectKeyFromObject(s), got); err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Spec.Base != "origin/main" {
		t.Errorf("base = %q, want the default origin/main", got.Spec.Base)
	}
	if got.Spec.Size != v1alpha1.SizeM {
		t.Errorf("size = %q, want the default M (DESIGN-001 7.2)", got.Spec.Size)
	}
	if got.Spec.OperatingMode != v1alpha1.OperatingModeRunning {
		t.Errorf("operatingMode = %q, want the default Running", got.Spec.OperatingMode)
	}
	// The operator resolves these per mode and from the templates; the schema
	// leaves them empty (DESIGN-001 4.3, D-04).
	if got.Spec.Lifecycle != nil || got.Spec.Profile != "" || got.Spec.Tools != nil {
		t.Errorf("lifecycle, profile and tools should stay unset, got %+v, %q, %v",
			got.Spec.Lifecycle, got.Spec.Profile, got.Spec.Tools)
	}
	if got.Generation != 1 {
		t.Errorf("generation = %d, want 1", got.Generation)
	}
}

func TestCreateAccepts(t *testing.T) {
	cases := map[string]*v1alpha1.AgentSession{
		"Tom's task": taskSession(),
		"Tom's remote session with every optional field": func() *v1alpha1.AgentSession {
			s := remoteSession()
			s.Spec.Base = "origin/feature-x"
			s.Spec.Effort = "xhigh"
			s.Spec.Size = v1alpha1.SizeL
			s.Spec.Profile = "full"
			s.Spec.Tools = []string{"blender", "audio"}
			s.Spec.Parent = "haynes-ops-1005-195501"
			s.Spec.OperatingMode = v1alpha1.OperatingModeSuspended
			s.Spec.Lifecycle = &v1alpha1.Lifecycle{IdleSuspendAfter: dur(72 * time.Hour), ArchiveAfter: dur(168 * time.Hour)}
			s.Spec.Restore = "haynes-ops-1005-195501/20261005-2010-2"
			return s
		}(),
		"a local Codex session": func() *v1alpha1.AgentSession {
			s := remoteSession()
			s.Spec.Agent = v1alpha1.AgentCodex
			s.Spec.Mode = v1alpha1.ModeLocal
			s.Spec.Model = "gpt-6-astra"
			s.Spec.Effort = "max"
			s.Spec.Size = v1alpha1.SizeS
			return s
		}(),
		"an opencode task on an LLM pool": opencodeSession(),
		"a cursor task":                   cursorSession(),
		"a summoned remediation task":     summonedTask(),
		"a summoned escalation":           summonedRemote(),
		"a summoned remote session with a prompt": func() *v1alpha1.AgentSession {
			s := summonedRemote()
			s.Spec.Prompt = "Escalation: Tom will join this session."
			return s
		}(),
		"a summoned upgrade without an idempotency key": func() *v1alpha1.AgentSession {
			s := summonedRemote()
			s.Name = "wo-" + name()
			s.Spec.Caller = "upgrade-shepherd"
			s.Spec.Lane = v1alpha1.LaneUpgrade
			s.Spec.IdempotencyKey = ""
			return s
		}(),
		"a 63-character name": func() *v1alpha1.AgentSession {
			s := taskSession()
			s.Name = s.Name + "-" + strings.Repeat("a", 62-len(s.Name))
			return s
		}(),
		"a base that is a commit": func() *v1alpha1.AgentSession {
			s := taskSession()
			s.Spec.Base = "5e7ca8e"
			return s
		}(),
		"a repo whose name starts with a dot": func() *v1alpha1.AgentSession {
			s := taskSession()
			s.Spec.Repo = ".github"
			return s
		}(),
		"a task with a zero turn cap and a timeout": func() *v1alpha1.AgentSession {
			s := taskSession()
			s.Spec.Limits = &v1alpha1.SessionLimits{Timeout: dur(3 * time.Hour)}
			return s
		}(),
	}
	for title, s := range cases {
		t.Run(title, func(t *testing.T) {
			if len(s.Name) > 63 {
				t.Fatalf("test bug: name %q is %d characters", s.Name, len(s.Name))
			}
			if err := k8s.Create(ctx(t), s); err != nil {
				t.Fatalf("create %s: %v", s.Name, err)
			}
		})
	}
}

func TestCreateRejects(t *testing.T) {
	cases := []struct {
		title  string
		mutate func(*v1alpha1.AgentSession)
		want   string
	}{
		// metadata.name (it is the pod's hostname).
		{"a 64-character name", func(s *v1alpha1.AgentSession) { s.Name = strings.Repeat("a", 64) }, "at most 63 characters"},
		{"a name with a dot", func(s *v1alpha1.AgentSession) { s.Name = "haynes.ops" }, "must be a DNS label"},

		// repo and base.
		{"an empty repo", func(s *v1alpha1.AgentSession) { s.Spec.Repo = "" }, "spec.repo"},
		{"a repo with an owner", func(s *v1alpha1.AgentSession) { s.Spec.Repo = "thaynes43/haynes-ops" }, "spec.repo"},
		{"a repo that is a path", func(s *v1alpha1.AgentSession) { s.Spec.Repo = ".." }, "repo is a repository name, not a path"},
		{"a base that git would read as an option", func(s *v1alpha1.AgentSession) { s.Spec.Base = "--upload-pack=touch /tmp/x" }, "spec.base"},
		{"a base with a space", func(s *v1alpha1.AgentSession) { s.Spec.Base = "origin/main extra" }, "spec.base"},
		{"a restore that is a path", func(s *v1alpha1.AgentSession) { s.Spec.Restore = "../20261008-0024" }, "spec.restore"},
		{"a restore without a stamp", func(s *v1alpha1.AgentSession) { s.Spec.Restore = "dev-env-1008-001530" }, "spec.restore"},
		{"a restore with a third part", func(s *v1alpha1.AgentSession) { s.Spec.Restore = "a/20261008-0024/x" }, "spec.restore"},

		// Enums.
		{"an unknown agent", func(s *v1alpha1.AgentSession) { s.Spec.Agent = "gemini" }, "spec.agent: Unsupported value"},
		{"v1's both mode", func(s *v1alpha1.AgentSession) { s.Spec.Mode = "both" }, "spec.mode: Unsupported value"},
		{"an unknown size", func(s *v1alpha1.AgentSession) { s.Spec.Size = "XL" }, "spec.size: Unsupported value"},
		{"an unknown operating mode", func(s *v1alpha1.AgentSession) { s.Spec.OperatingMode = "Stopped" }, "spec.operatingMode: Unsupported value"},

		// Models and effort.
		{"a Claude alias", func(s *v1alpha1.AgentSession) { s.Spec.Model = "opus" }, "never an alias"},
		{"a Claude model of another vendor's form", func(s *v1alpha1.AgentSession) { s.Spec.Model = "gpt-6-astra" }, "never an alias"},
		{"a model with a space", func(s *v1alpha1.AgentSession) { s.Spec.Model = "claude opus" }, "spec.model"},
		{"an empty model", func(s *v1alpha1.AgentSession) { s.Spec.Model = "" }, "spec.model"},
		{"an effort in capitals", func(s *v1alpha1.AgentSession) { s.Spec.Effort = "XHigh" }, "spec.effort"},

		// Mode-bound fields.
		{"a task without a prompt", func(s *v1alpha1.AgentSession) { s.Spec.Prompt = "" }, "prompt is required in task mode"},
		{"a prompt in remote mode", func(s *v1alpha1.AgentSession) { s.Spec.Mode = v1alpha1.ModeRemote }, "only for a summoned session"},
		{"a prompt in local mode", func(s *v1alpha1.AgentSession) { s.Spec.Mode = v1alpha1.ModeLocal }, "not allowed in local mode"},
		{"summon without a caller", func(s *v1alpha1.AgentSession) { s.Spec.Summon = escalationSummon() }, "exactly when caller is"},
		{"limits on a remote session", func(s *v1alpha1.AgentSession) {
			s.Spec.Mode, s.Spec.Prompt = v1alpha1.ModeRemote, ""
			s.Spec.Limits = &v1alpha1.SessionLimits{MaxTurns: 10}
		}, "limits apply to task mode only"},
		{"a negative turn cap", func(s *v1alpha1.AgentSession) { s.Spec.Limits = &v1alpha1.SessionLimits{MaxTurns: -1} }, "spec.limits.maxTurns"},
		{"a zero timeout", func(s *v1alpha1.AgentSession) { s.Spec.Limits = &v1alpha1.SessionLimits{Timeout: dur(0)} }, "must be a positive Go duration"},
		{"a negative timeout", func(s *v1alpha1.AgentSession) {
			s.Spec.Limits = &v1alpha1.SessionLimits{Timeout: dur(-5 * time.Minute)}
		}, "must be a positive Go duration"},
		{"a zero idle window", func(s *v1alpha1.AgentSession) {
			s.Spec.Lifecycle = &v1alpha1.Lifecycle{IdleSuspendAfter: dur(0)}
		}, "spec.lifecycle.idleSuspendAfter"},
		{"a negative archive window", func(s *v1alpha1.AgentSession) {
			s.Spec.Lifecycle = &v1alpha1.Lifecycle{ArchiveAfter: dur(-time.Hour)}
		}, "spec.lifecycle.archiveAfter"},

		// Agent-bound fields.
		{"an LLM pool for Claude", func(s *v1alpha1.AgentSession) { s.Spec.LLM = &v1alpha1.LLMSpec{Pool: "llm-coder"} }, "llm is required for agent opencode and not allowed"},
		{"opencode without an LLM pool", func(s *v1alpha1.AgentSession) {
			s.Spec.Agent, s.Spec.Model = v1alpha1.AgentOpencode, "qwen3-coder-30b-a3b-instruct-q4_k_m"
		}, "llm is required for agent opencode"},
		{"a cursor session in local mode", func(s *v1alpha1.AgentSession) {
			s.Spec.Agent, s.Spec.Model, s.Spec.Mode, s.Spec.Prompt = v1alpha1.AgentCursor, "grok-code-fast-1", v1alpha1.ModeLocal, ""
		}, "a cursor session runs in task mode only"},
		{"a cursor session in remote mode", func(s *v1alpha1.AgentSession) {
			s.Spec.Agent, s.Spec.Model, s.Spec.Mode, s.Spec.Prompt = v1alpha1.AgentCursor, "grok-code-fast-1", v1alpha1.ModeRemote, ""
		}, "a cursor session runs in task mode only"},
		{"a cursor task with an effort", func(s *v1alpha1.AgentSession) {
			s.Spec.Agent, s.Spec.Model, s.Spec.Effort = v1alpha1.AgentCursor, "grok-code-fast-1", "high"
		}, "Cursor encodes effort in the model id"},
		{"an LLM pool with an empty name", func(s *v1alpha1.AgentSession) {
			s.Spec.Agent, s.Spec.Model = v1alpha1.AgentOpencode, "qwen3-coder-30b-a3b-instruct-q4_k_m"
			s.Spec.LLM = &v1alpha1.LLMSpec{}
		}, "spec.llm.pool"},

		// Summoned-only fields (DESIGN-001 3.7).
		{"a lane without a caller", func(s *v1alpha1.AgentSession) { s.Spec.Lane = v1alpha1.LaneRemediation }, "caller and lane go together"},
		{"a caller without a lane", func(s *v1alpha1.AgentSession) {
			s.Spec.Caller, s.Spec.Profile = "alert-responder", "ops"
		}, "caller and lane go together"},
		{"an idempotency key on Tom's own session", func(s *v1alpha1.AgentSession) { s.Spec.IdempotencyKey = "b7baaf6c" }, "idempotencyKey is for summoned sessions only"},
		{"an unknown lane", func(s *v1alpha1.AgentSession) {
			s.Spec.Caller, s.Spec.Lane, s.Spec.Profile = "alert-responder", "triage", "ops"
		}, "spec.lane: Unsupported value"},

		// Lists.
		{"a tool name in capitals", func(s *v1alpha1.AgentSession) { s.Spec.Tools = []string{"Blender"} }, "spec.tools[0]"},
		{"a tool listed twice", func(s *v1alpha1.AgentSession) { s.Spec.Tools = []string{"audio", "audio"} }, "Duplicate value"},
		{"a profile in capitals", func(s *v1alpha1.AgentSession) { s.Spec.Profile = "Full" }, "spec.profile"},
	}
	for _, c := range cases {
		t.Run(c.title, func(t *testing.T) {
			s := taskSession()
			c.mutate(s)
			wantInvalid(t, k8s.Create(ctx(t), s), c.want)
		})
	}
}

func TestCreateRejectsSummoned(t *testing.T) {
	cases := []struct {
		title  string
		mutate func(*v1alpha1.AgentSession)
		want   string
	}{
		{"a summoned local session", func(s *v1alpha1.AgentSession) {
			s.Spec.Mode, s.Spec.Prompt, s.Spec.Limits = v1alpha1.ModeLocal, "", nil
		}, "never local"},
		{"a summoned session on profile full", func(s *v1alpha1.AgentSession) { s.Spec.Profile = "full" }, "never full"},
		{"a summoned session on profile workbench", func(s *v1alpha1.AgentSession) { s.Spec.Profile = "workbench" }, "never workbench"},
		{"a summoned session on codex", func(s *v1alpha1.AgentSession) { s.Spec.Agent = v1alpha1.AgentCodex }, "agent claude only"},
		{"a caller without summon", func(s *v1alpha1.AgentSession) { s.Spec.Summon = nil }, "exactly when caller is"},
		{"a summoned session with no profile", func(s *v1alpha1.AgentSession) { s.Spec.Profile = "" }, "names its profile"},
		{"an idempotency key with a slash", func(s *v1alpha1.AgentSession) { s.Spec.IdempotencyKey = "alert/b7baaf6c" }, "spec.idempotencyKey"},
		{"an idempotency key longer than a label value", func(s *v1alpha1.AgentSession) {
			s.Spec.IdempotencyKey = strings.Repeat("a", 64)
		}, "spec.idempotencyKey"},
		{"a caller that is not an object name", func(s *v1alpha1.AgentSession) { s.Spec.Caller = "Alert Responder" }, "spec.caller"},
	}
	for _, c := range cases {
		t.Run(c.title, func(t *testing.T) {
			s := summonedTask()
			c.mutate(s)
			wantInvalid(t, k8s.Create(ctx(t), s), c.want)
		})
	}
}

// TestSummonSnapshotRules proves the spec.summon field rules from DESIGN-064 6.4.
func TestSummonSnapshotRules(t *testing.T) {
	upgrade := func() *v1alpha1.AgentSession {
		s := summonedRemote()
		s.Name = "wo-" + name()
		s.Spec.Caller = "upgrade-shepherd"
		s.Spec.Lane = v1alpha1.LaneUpgrade
		s.Spec.IdempotencyKey = ""
		s.Spec.Summon = &v1alpha1.SessionSummon{
			DispatchID:    "dispatch-upgrade",
			Priority:      v1alpha1.SummonPriorityNormal,
			FallbackModel: "claude-opus-5",
			OnUnreported:  v1alpha1.SummonOnUnreportedFailed,
			StaleAfter:    "180m",
		}
		return s
	}
	curation := func() *v1alpha1.AgentSession {
		s := summonedTask()
		s.Name = "wo-cigar-curate-" + name()
		s.Spec.Lane = v1alpha1.LaneCuration
		s.Spec.Summon = &v1alpha1.SessionSummon{
			DispatchID:    "dispatch-curation",
			Priority:      v1alpha1.SummonPriorityBulk,
			FallbackModel: "claude-opus-5",
			OnUnreported:  v1alpha1.SummonOnUnreportedFailed,
			MaxHold:       "12h",
		}
		return s
	}

	accepts := []struct {
		title string
		build func() *v1alpha1.AgentSession
	}{
		{"upgrade with staleAfter", upgrade},
		{"upgrade without staleAfter", func() *v1alpha1.AgentSession {
			s := upgrade()
			s.Spec.Summon.StaleAfter = ""
			return s
		}},
		{"upgrade staleAfter at 24h", func() *v1alpha1.AgentSession {
			s := upgrade()
			s.Spec.Summon.StaleAfter = "24h"
			return s
		}},
		{"curation with maxHold", curation},
		{"remediation maxHold at 24h", func() *v1alpha1.AgentSession {
			s := summonedTask()
			s.Spec.Summon.MaxHold = "24h"
			return s
		}},
		{"filing dispatch id", func() *v1alpha1.AgentSession {
			s := summonedRemote()
			s.Spec.IdempotencyKey = ""
			s.Spec.Summon.FiledFor = &v1alpha1.SummonFiledFor{Name: "rem-test", UID: "01234567-89ab-cdef-0123-456789abcdef"}
			s.Spec.Summon.DispatchID = "filing:01234567-89ab-cdef-0123-456789abcdef"
			return s
		}},
		{"hex dispatch id", func() *v1alpha1.AgentSession {
			s := summonedTask()
			s.Spec.Summon.DispatchID = strings.Repeat("ab", 32)
			return s
		}},
	}
	for _, c := range accepts {
		t.Run("accept "+c.title, func(t *testing.T) {
			if err := k8s.Create(ctx(t), c.build()); err != nil {
				t.Fatal(err)
			}
		})
	}

	refuses := []struct {
		title string
		build func() *v1alpha1.AgentSession
		want  string
	}{
		{"staleAfter on a remediation", func() *v1alpha1.AgentSession {
			s := summonedTask()
			s.Spec.Summon.StaleAfter = "180m"
			return s
		}, "remote upgrade session only"},
		{"staleAfter on an escalation", func() *v1alpha1.AgentSession {
			s := summonedRemote()
			s.Spec.Summon.StaleAfter = "180m"
			return s
		}, "remote upgrade session only"},
		{"staleAfter on a task upgrade", func() *v1alpha1.AgentSession {
			s := upgrade()
			s.Spec.Mode = v1alpha1.ModeTask
			s.Spec.Prompt = "bump the chart"
			s.Spec.Limits = &v1alpha1.SessionLimits{Timeout: dur(time.Hour)}
			return s
		}, "remote upgrade session only"},
		{"staleAfter of zero", func() *v1alpha1.AgentSession {
			s := upgrade()
			s.Spec.Summon.StaleAfter = "0s"
			return s
		}, "positive Go duration"},
		{"staleAfter over 24h", func() *v1alpha1.AgentSession {
			s := upgrade()
			s.Spec.Summon.StaleAfter = "24h1s"
			return s
		}, "at most 24h"},
		{"maxHold on an upgrade", func() *v1alpha1.AgentSession {
			s := upgrade()
			s.Spec.Summon.MaxHold = "20m"
			return s
		}, "not allowed for upgrade or escalation"},
		{"remediation without maxHold", func() *v1alpha1.AgentSession {
			s := summonedTask()
			s.Spec.Summon.MaxHold = ""
			return s
		}, "required for remediation and curation"},
		{"curation without maxHold", func() *v1alpha1.AgentSession {
			s := curation()
			s.Spec.Summon.MaxHold = ""
			return s
		}, "required for remediation and curation"},
		{"maxHold over 24h", func() *v1alpha1.AgentSession {
			s := summonedTask()
			s.Spec.Summon.MaxHold = "24h1s"
			return s
		}, "at most 24h"},
		{"escalation copy on an escalation", func() *v1alpha1.AgentSession {
			s := summonedRemote()
			s.Spec.Summon.Escalation = remediationSummon().Escalation
			return s
		}, "present exactly for a remediation"},
		{"remediation without an escalation copy", func() *v1alpha1.AgentSession {
			s := summonedTask()
			s.Spec.Summon.Escalation = nil
			return s
		}, "present exactly for a remediation"},
		{"onUnreported failed on a remediation", func() *v1alpha1.AgentSession {
			s := summonedTask()
			s.Spec.Summon.OnUnreported = v1alpha1.SummonOnUnreportedFailed
			return s
		}, "escalated for remediation"},
		{"onUnreported escalated on an upgrade", func() *v1alpha1.AgentSession {
			s := upgrade()
			s.Spec.Summon.OnUnreported = v1alpha1.SummonOnUnreportedEscalated
			return s
		}, "failed for every other lane"},
		{"priority normal on a remediation", func() *v1alpha1.AgentSession {
			s := summonedTask()
			s.Spec.Summon.Priority = v1alpha1.SummonPriorityNormal
			return s
		}, "urgent for lanes remediation and escalation"},
		{"escalation fallback equal to the model", func() *v1alpha1.AgentSession {
			s := summonedTask()
			s.Spec.Summon.Escalation.Fallback = s.Spec.Summon.Escalation.Model
			return s
		}, "fallback that differs"},
		{"escalation copy with kind task", func() *v1alpha1.AgentSession {
			s := summonedTask()
			s.Spec.Summon.Escalation.Kind = v1alpha1.SummonKindTask
			return s
		}, "kind remote"},
		{"escalation copy with lane upgrade", func() *v1alpha1.AgentSession {
			s := summonedTask()
			s.Spec.Summon.Escalation.Lane = v1alpha1.LaneUpgrade
			return s
		}, "lane escalation"},
		{"escalation profile dev", func() *v1alpha1.AgentSession {
			s := summonedTask()
			s.Spec.Summon.Escalation.Profile = "dev"
			return s
		}, "profile"},
		{"escalation onUnreported escalated", func() *v1alpha1.AgentSession {
			s := summonedTask()
			s.Spec.Summon.Escalation.OnUnreported = v1alpha1.SummonOnUnreportedEscalated
			return s
		}, "onUnreported failed"},
		{"fallback model alias", func() *v1alpha1.AgentSession {
			s := summonedTask()
			s.Spec.Summon.FallbackModel = "opus"
			return s
		}, "fallbackModel"},
		{"empty dispatch id", func() *v1alpha1.AgentSession {
			s := summonedTask()
			s.Spec.Summon.DispatchID = ""
			return s
		}, "dispatchID"},
		{"dispatch id with a slash", func() *v1alpha1.AgentSession {
			s := summonedTask()
			s.Spec.Summon.DispatchID = "abc/def"
			return s
		}, "dispatchID"},
		{"dispatch id over 128 characters", func() *v1alpha1.AgentSession {
			s := summonedTask()
			s.Spec.Summon.DispatchID = strings.Repeat("a", 129)
			return s
		}, "dispatchID"},
	}
	for _, c := range refuses {
		t.Run("refuse "+c.title, func(t *testing.T) {
			wantInvalid(t, k8s.Create(ctx(t), c.build()), c.want)
		})
	}
}

// TestCreateRejectsMissingFields sends objects a typed client cannot build: no
// spec, required fields left out, and a duration Go would not parse.
func TestCreateRejectsMissingFields(t *testing.T) {
	spec := func() map[string]any {
		return map[string]any{
			"repo":   "haynes-ops",
			"agent":  "claude",
			"mode":   "task",
			"model":  "claude-opus-5-5",
			"prompt": "fix the typo",
		}
	}
	cases := []struct {
		title string
		spec  map[string]any
		want  string
	}{
		{"no spec", nil, "spec: Required value"},
		{"no repo", func() map[string]any { s := spec(); delete(s, "repo"); return s }(), "spec.repo: Required value"},
		{"no agent", func() map[string]any { s := spec(); delete(s, "agent"); return s }(), "spec.agent: Required value"},
		{"no mode", func() map[string]any { s := spec(); delete(s, "mode"); return s }(), "spec.mode: Required value"},
		{"no model", func() map[string]any { s := spec(); delete(s, "model"); return s }(), "spec.model: Required value"},
		{"a timeout in days", func() map[string]any {
			s := spec()
			s["limits"] = map[string]any{"timeout": "3d"}
			return s
		}(), "spec.limits.timeout"},
	}
	for _, c := range cases {
		t.Run(c.title, func(t *testing.T) {
			u := &unstructured.Unstructured{Object: map[string]any{}}
			u.SetGroupVersionKind(v1alpha1.GroupVersion.WithKind("AgentSession"))
			u.SetName(name())
			u.SetNamespace(ns)
			if c.spec != nil {
				u.Object["spec"] = c.spec
			}
			wantInvalid(t, k8s.Create(ctx(t), u), c.want)
		})
	}
}

// TestSpecImmutableExceptOperatingModeAndLifecycle: suspend, resume and timer
// changes are updates; everything else the caller asked for is fixed at create.
func TestSpecImmutableExceptOperatingModeAndLifecycle(t *testing.T) {
	// A changed value is refused at the field; an added or removed field by the
	// presence rule on spec. Both messages say "immutable after create".
	const (
		immutable = "immutable after create"
		presence  = "no spec field may be added or removed"
	)

	cases := []struct {
		title  string
		create func() *v1alpha1.AgentSession
		mutate func(*v1alpha1.AgentSessionSpec)
		want   string // empty: the update is accepted
	}{
		{"suspend", remoteSession, func(s *v1alpha1.AgentSessionSpec) { s.OperatingMode = v1alpha1.OperatingModeSuspended }, ""},
		{"suspend a summoned session", summonedTask, func(s *v1alpha1.AgentSessionSpec) { s.OperatingMode = v1alpha1.OperatingModeSuspended }, ""},
		{"change the summon dispatch id", summonedTask, func(s *v1alpha1.AgentSessionSpec) { s.Summon.DispatchID = "other-id" }, "spec.summon"},
		{"remove summon", summonedTask, func(s *v1alpha1.AgentSessionSpec) { s.Summon = nil }, presence},
		{"add summon", taskSession, func(s *v1alpha1.AgentSessionSpec) { s.Summon = escalationSummon() }, presence},
		{"set the timers", remoteSession, func(s *v1alpha1.AgentSessionSpec) {
			s.Lifecycle = &v1alpha1.Lifecycle{IdleSuspendAfter: dur(24 * time.Hour)}
		}, ""},
		{"change repo", remoteSession, func(s *v1alpha1.AgentSessionSpec) { s.Repo = "haynesnetwork" }, "spec.repo"},
		{"add a workspace", remoteSession, func(s *v1alpha1.AgentSessionSpec) { s.Workspace = &v1alpha1.WorkspaceSpec{ID: "projects-v2"} }, presence},
		{"change workspace", func() *v1alpha1.AgentSession {
			s := remoteSession()
			s.Spec.Workspace = &v1alpha1.WorkspaceSpec{ID: "projects-v2"}
			return s
		}, func(s *v1alpha1.AgentSessionSpec) { s.Workspace.ID = "foreign" }, "spec.workspace"},
		{"remove workspace", func() *v1alpha1.AgentSession {
			s := remoteSession()
			s.Spec.Workspace = &v1alpha1.WorkspaceSpec{ID: "projects-v2"}
			return s
		}, func(s *v1alpha1.AgentSessionSpec) { s.Workspace = nil }, presence},
		{"change agent", remoteSession, func(s *v1alpha1.AgentSessionSpec) {
			s.Agent, s.Model = v1alpha1.AgentCodex, "gpt-6-astra"
		}, "spec.agent"},
		{"change mode", remoteSession, func(s *v1alpha1.AgentSessionSpec) { s.Mode = v1alpha1.ModeLocal }, "spec.mode"},
		{"change model", remoteSession, func(s *v1alpha1.AgentSessionSpec) { s.Model = "claude-opus-5" }, "spec.model"},
		{"change title", func() *v1alpha1.AgentSession {
			s := remoteSession()
			s.Spec.Title = "Main coordinator"
			return s
		}, func(s *v1alpha1.AgentSessionSpec) { s.Title = "Ops migration" }, immutable},
		{"add title", remoteSession, func(s *v1alpha1.AgentSessionSpec) { s.Title = "Main coordinator" }, presence},
		{"remove title", func() *v1alpha1.AgentSession {
			s := remoteSession()
			s.Spec.Title = "Main coordinator"
			return s
		}, func(s *v1alpha1.AgentSessionSpec) { s.Title = "" }, presence},
		{"change base", remoteSession, func(s *v1alpha1.AgentSessionSpec) { s.Base = "origin/dev" }, "spec.base"},
		{"change size", remoteSession, func(s *v1alpha1.AgentSessionSpec) { s.Size = v1alpha1.SizeL }, "spec.size"},
		{"change the prompt", taskSession, func(s *v1alpha1.AgentSessionSpec) { s.Prompt = "something else" }, "spec.prompt"},
		{"change the LLM pool", opencodeSession, func(s *v1alpha1.AgentSessionSpec) { s.LLM.Pool = "llm-big" }, "spec.llm"},
		{"change the profile", opencodeSession, func(s *v1alpha1.AgentSessionSpec) { s.Profile = "full" }, "spec.profile"},
		{"change the effort", summonedTask, func(s *v1alpha1.AgentSessionSpec) { s.Effort = "low" }, "spec.effort"},
		{"change the parent", summonedTask, func(s *v1alpha1.AgentSessionSpec) { s.Parent = "someone-else" }, "spec.parent"},
		{"change the caller", summonedTask, func(s *v1alpha1.AgentSessionSpec) { s.Caller = "upgrade-shepherd" }, "spec.caller"},
		{"change the lane", summonedTask, func(s *v1alpha1.AgentSessionSpec) { s.Lane = v1alpha1.LaneCuration }, "spec.lane"},
		{"change the idempotency key", summonedTask, func(s *v1alpha1.AgentSessionSpec) { s.IdempotencyKey = "c0ffee" }, "spec.idempotencyKey"},
		{"raise the turn cap", summonedTask, func(s *v1alpha1.AgentSessionSpec) { s.Limits.MaxTurns = 500 }, "spec.limits"},
		{"change the tools", func() *v1alpha1.AgentSession {
			s := remoteSession()
			s.Spec.Tools = []string{"blender"}
			return s
		}, func(s *v1alpha1.AgentSessionSpec) { s.Tools = []string{"audio"} }, "spec.tools"},
		{"reorder the tools", func() *v1alpha1.AgentSession {
			s := remoteSession()
			s.Spec.Tools = []string{"blender", "audio"}
			return s
		}, func(s *v1alpha1.AgentSessionSpec) { s.Tools = []string{"audio", "blender"} }, ""},
		{"change the restore", func() *v1alpha1.AgentSession {
			s := remoteSession()
			s.Spec.Restore = "dev-env-1008-001530/20261008-0024"
			return s
		}, func(s *v1alpha1.AgentSessionSpec) { s.Restore = "dev-env-1008-001530/20261008-0025" }, "spec.restore"},
		{"add a restore", remoteSession, func(s *v1alpha1.AgentSessionSpec) { s.Restore = "dev-env-1008-001530/20261008-0024" }, presence},
		{"add an effort", remoteSession, func(s *v1alpha1.AgentSessionSpec) { s.Effort = "high" }, presence},
		{"add a profile", remoteSession, func(s *v1alpha1.AgentSessionSpec) { s.Profile = "dev" }, presence},
		{"add a tool", remoteSession, func(s *v1alpha1.AgentSessionSpec) { s.Tools = []string{"blender"} }, presence},
		{"set a parent", remoteSession, func(s *v1alpha1.AgentSessionSpec) { s.Parent = "someone-else" }, presence},
		{"change coordinator instruction parent", func() *v1alpha1.AgentSession {
			s := summonedTask()
			s.Spec.CoordinatorInstructionParentUID = "parent-uid"
			return s
		}, func(s *v1alpha1.AgentSessionSpec) { s.CoordinatorInstructionParentUID = "other-uid" }, "coordinator instruction parent UID"},
		{"drop coordinator instruction parent", func() *v1alpha1.AgentSession {
			s := summonedTask()
			s.Spec.CoordinatorInstructionParentUID = "parent-uid"
			return s
		}, func(s *v1alpha1.AgentSessionSpec) { s.CoordinatorInstructionParentUID = "" }, presence},
		{"add coordinator instruction parent", summonedTask, func(s *v1alpha1.AgentSessionSpec) {
			s.CoordinatorInstructionParentUID = "parent-uid"
		}, presence},
		{"drop the idempotency key", summonedTask, func(s *v1alpha1.AgentSessionSpec) { s.IdempotencyKey = "" }, presence},
		{"drop the limits", summonedTask, func(s *v1alpha1.AgentSessionSpec) { s.Limits = nil }, presence},
		{"make Tom's session summoned", remoteSession, func(s *v1alpha1.AgentSessionSpec) {
			s.Caller, s.Lane, s.Profile = "alert-responder", v1alpha1.LaneEscalation, "ops"
		}, presence},
	}
	for _, c := range cases {
		t.Run(c.title, func(t *testing.T) {
			s := c.create()
			if err := k8s.Create(ctx(t), s); err != nil {
				t.Fatalf("create: %v", err)
			}
			c.mutate(&s.Spec)
			err := k8s.Update(ctx(t), s)
			if c.want == "" {
				if err != nil {
					t.Fatalf("update refused: %v", err)
				}
				return
			}
			wantInvalid(t, err, immutable)
			wantInvalid(t, err, c.want)
		})
	}

	t.Run("a spec change bumps the generation", func(t *testing.T) {
		s := remoteSession()
		if err := k8s.Create(ctx(t), s); err != nil {
			t.Fatalf("create: %v", err)
		}
		s.Spec.OperatingMode = v1alpha1.OperatingModeSuspended
		if err := k8s.Update(ctx(t), s); err != nil {
			t.Fatalf("update: %v", err)
		}
		if s.Generation != 2 {
			t.Errorf("generation = %d after a spec change, want 2", s.Generation)
		}
	})
}

// TestAgentPodUIDLength is the schema rule for status.agent.podUID: 64
// characters are accepted and 65 are refused.
func TestAgentPodUIDLength(t *testing.T) {
	s := remoteSession()
	if err := k8s.Create(ctx(t), s); err != nil {
		t.Fatal(err)
	}
	s.Status.Phase = v1alpha1.PhaseRunning
	s.Status.Agent = &v1alpha1.AgentStatus{PodUID: strings.Repeat("a", 64)}
	if err := k8s.Status().Update(ctx(t), s); err != nil {
		t.Fatalf("64 characters: %v", err)
	}
	if got := get(t, s).Status.Agent; got == nil || got.PodUID != strings.Repeat("a", 64) {
		t.Fatalf("podUID %+v", got)
	}
	got := get(t, s)
	got.Status.Agent.PodUID = strings.Repeat("b", 65)
	wantInvalid(t, k8s.Status().Update(ctx(t), got), "status.agent.podUID")
}

// TestStatusSubresource: status is written only through /status, spec only
// through the object, and the status schema holds too.
func TestStatusSubresource(t *testing.T) {
	s := remoteSession()
	if err := k8s.Create(ctx(t), s); err != nil {
		t.Fatalf("create: %v", err)
	}
	now := metav1.NewTime(time.Now().Truncate(time.Second))

	s.Status = v1alpha1.AgentSessionStatus{
		Phase:    v1alpha1.PhaseRunning,
		Revision: "2.0.3-7f3a9c",
		PodName:  s.Name,
		NodeName: "talosw02",
		Agent:    &v1alpha1.AgentStatus{Status: "busy", LastActivity: &now},
		RemoteControl: &v1alpha1.RemoteControlStatus{
			Name: s.Name, SessionID: "session_test", URL: "https://claude.ai/code/test", State: "registered",
		},
		Outcome: &v1alpha1.OutcomeStatus{State: v1alpha1.OutcomeRunning, At: &now},
		Usage:   &v1alpha1.UsageStatus{CostUSD: "0.42", InputTokens: 1200, OutputTokens: 300},
		Rescue: &v1alpha1.RescueStatus{LastBundle: "rescue/" + s.Name + "/20261006-0130.bundle",
			Result: v1alpha1.RescueFailed, TransientFailures: 2, NextRetryAt: &now},
		Conditions: []metav1.Condition{{
			Type: "Ready", Status: metav1.ConditionTrue, Reason: "PodReady", Message: "agent started",
			LastTransitionTime: now, ObservedGeneration: 1,
		}},
	}
	if err := k8s.Status().Update(ctx(t), s); err != nil {
		t.Fatalf("status update: %v", err)
	}
	if s.Generation != 1 {
		t.Errorf("generation = %d after a status update, want 1", s.Generation)
	}
	// The transient retry's fields are kept, not pruned (#486).
	if r := get(t, s).Status.Rescue; r.TransientFailures != 2 || r.NextRetryAt == nil || !r.NextRetryAt.Equal(&now) {
		t.Errorf("rescue %+v, want the transient retry's fields kept", r)
	}

	t.Run("an object update ignores status", func(t *testing.T) {
		got := get(t, s)
		got.Status.Phase = v1alpha1.PhaseFailed
		got.Spec.OperatingMode = v1alpha1.OperatingModeSuspended
		if err := k8s.Update(ctx(t), got); err != nil {
			t.Fatalf("update: %v", err)
		}
		got = get(t, s)
		if got.Status.Phase != v1alpha1.PhaseRunning {
			t.Errorf("phase = %q, want Running: the object endpoint must not write status", got.Status.Phase)
		}
		if got.Spec.OperatingMode != v1alpha1.OperatingModeSuspended || got.Generation != 2 {
			t.Errorf("operatingMode = %q, generation = %d, want Suspended and 2", got.Spec.OperatingMode, got.Generation)
		}
	})

	t.Run("a status update ignores spec", func(t *testing.T) {
		got := get(t, s)
		got.Spec.Repo = "haynesnetwork"
		got.Status.Phase = v1alpha1.PhaseSuspended
		if err := k8s.Status().Update(ctx(t), got); err != nil {
			t.Fatalf("status update: %v", err)
		}
		got = get(t, s)
		if got.Spec.Repo != "haynes-ops" {
			t.Errorf("repo = %q, want haynes-ops: the status endpoint must not write spec", got.Spec.Repo)
		}
		if got.Status.Phase != v1alpha1.PhaseSuspended {
			t.Errorf("phase = %q, want Suspended", got.Status.Phase)
		}
	})

	rejects := []struct {
		title  string
		mutate func(*v1alpha1.AgentSessionStatus)
		want   string
	}{
		{"an unknown phase", func(st *v1alpha1.AgentSessionStatus) { st.Phase = "Sleeping" }, "status.phase: Unsupported value"},
		{"an unknown outcome", func(st *v1alpha1.AgentSessionStatus) { st.Outcome.State = "maybe" }, "status.outcome.state: Unsupported value"},
		{"negative tokens", func(st *v1alpha1.AgentSessionStatus) { st.Usage.InputTokens = -1 }, "status.usage.inputTokens"},
		{"a negative transient failure count", func(st *v1alpha1.AgentSessionStatus) { st.Rescue.TransientFailures = -1 }, "status.rescue.transientFailures"},
		{"a cost in exponent form", func(st *v1alpha1.AgentSessionStatus) { st.Usage.CostUSD = "1e3" }, "status.usage.costUSD"},
		{"a condition without a reason", func(st *v1alpha1.AgentSessionStatus) { st.Conditions[0].Reason = "" }, "status.conditions[0].reason"},
		{"a condition status that is not True, False or Unknown", func(st *v1alpha1.AgentSessionStatus) {
			st.Conditions[0].Status = "Yes"
		}, "status.conditions[0].status: Unsupported value"},
		{"two conditions of one type", func(st *v1alpha1.AgentSessionStatus) {
			st.Conditions = append(st.Conditions, st.Conditions[0])
		}, "Duplicate value"},
	}
	for _, c := range rejects {
		t.Run("rejects "+c.title, func(t *testing.T) {
			got := get(t, s)
			c.mutate(&got.Status)
			wantInvalid(t, k8s.Status().Update(ctx(t), got), c.want)
		})
	}
}

func TestSharedAdmissionEvidenceIsDurableAndOneWay(t *testing.T) {
	s := taskSession()
	s.Spec.Workspace = &v1alpha1.WorkspaceSpec{ID: "projects-v2"}
	if err := k8s.Create(ctx(t), s); err != nil {
		t.Fatal(err)
	}
	s.Status.SharedAdmission = &v1alpha1.SharedAdmissionStatus{Version: 1, SessionUID: string(s.UID), State: "NeverStarted"}
	if err := k8s.Status().Update(ctx(t), s); err != nil {
		t.Fatal(err)
	}
	got := get(t, s)
	if got.Status.SharedAdmission == nil || *got.Status.SharedAdmission != *s.Status.SharedAdmission {
		t.Fatal("admission evidence was pruned")
	}
	got.Status.SharedAdmission.State = "Started"
	if err := k8s.Status().Update(ctx(t), got); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		edit func(*v1alpha1.AgentSessionStatus)
	}{
		{"remove marker", func(st *v1alpha1.AgentSessionStatus) { st.SharedAdmission = nil }},
		{"reverse Started", func(st *v1alpha1.AgentSessionStatus) { st.SharedAdmission.State = "NeverStarted" }},
		{"change Session UID", func(st *v1alpha1.AgentSessionStatus) { st.SharedAdmission.SessionUID = "other-session" }},
		{"unknown version", func(st *v1alpha1.AgentSessionStatus) { st.SharedAdmission.Version = 2 }},
		{"unknown state", func(st *v1alpha1.AgentSessionStatus) { st.SharedAdmission.State = "EmptyHome" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := get(t, s)
			tc.edit(&bad.Status)
			if err := k8s.Status().Update(ctx(t), bad); !apierrors.IsInvalid(err) {
				t.Fatalf("invalid admission transition accepted: %v", err)
			}
		})
	}
	got = get(t, s)
	if err := k8s.Status().Patch(ctx(t), got, client.RawPatch(types.JSONPatchType, []byte(`[{"op":"remove","path":"/status"}]`))); !apierrors.IsInvalid(err) {
		t.Fatalf("dropping the entire status erased recorded admission: %v", err)
	}
}

func TestSharedRetentionEvidenceSurvivesTheStatusSchema(t *testing.T) {
	s := taskSession()
	s.Spec.Workspace = &v1alpha1.WorkspaceSpec{ID: "projects-v2"}
	if err := k8s.Create(ctx(t), s); err != nil {
		t.Fatal(err)
	}
	now := metav1.NewTime(time.Now().Truncate(time.Second))
	p := &v1alpha1.SharedRescueProof{Version: 1, Workspace: s.Spec.Workspace.ID, Task: s.Name, Repo: s.Spec.Repo,
		SessionUID: string(s.UID), SourcePodUID: "executor", PrivateHomeUID: "original-home", WriterGeneration: 7, Kind: "TaskWorkPreserved",
		Manifest: "rescue/" + s.Name + "/20261009-1200/manifest.json"}
	s.Status.SharedPrivateHomeUID = p.PrivateHomeUID
	s.Status.Rescue = &v1alpha1.RescueStatus{SharedProof: p, Generation: s.Generation, SourcePodUID: p.SourcePodUID, PodUID: "hold",
		Result: v1alpha1.RescueVerified, Stamp: "20261009-1200", At: &now, LastBundle: p.Manifest}
	if err := k8s.Status().Update(ctx(t), s); err != nil {
		t.Fatal(err)
	}
	got := get(t, s)
	if got.Status.SharedPrivateHomeUID != p.PrivateHomeUID || got.Status.Rescue.SharedProof == nil || *got.Status.Rescue.SharedProof != *p {
		t.Fatalf("retention evidence was pruned: %+v", got.Status)
	}
	for _, tc := range []struct {
		name string
		edit func(*v1alpha1.SharedRescueProof)
	}{
		{"unknown proof version", func(p *v1alpha1.SharedRescueProof) { p.Version = 2 }},
		{"unknown preservation result", func(p *v1alpha1.SharedRescueProof) { p.Kind = "EmptyHome" }},
		{"negative writer generation", func(p *v1alpha1.SharedRescueProof) { p.WriterGeneration = -1 }},
		{"unbounded manifest", func(p *v1alpha1.SharedRescueProof) { p.Manifest = strings.Repeat("a", 513) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := get(t, s)
			tc.edit(bad.Status.Rescue.SharedProof)
			if err := k8s.Status().Update(ctx(t), bad); !apierrors.IsInvalid(err) {
				t.Fatalf("unsupported evidence accepted: %v", err)
			}
		})
	}
}

// TestPrinterColumns reads the object the way `kubectl get` does, as a Table.
func TestPrinterColumns(t *testing.T) {
	s := summonedRemote()
	if err := k8s.Create(ctx(t), s); err != nil {
		t.Fatalf("create: %v", err)
	}
	s.Status.Phase = v1alpha1.PhaseRunning
	s.Status.NodeName = "talosw03"
	s.Status.Outcome = &v1alpha1.OutcomeStatus{State: v1alpha1.OutcomeRunning}
	if err := k8s.Status().Update(ctx(t), s); err != nil {
		t.Fatalf("status update: %v", err)
	}

	hc, err := rest.HTTPClientFor(restCfg)
	if err != nil {
		t.Fatalf("http client: %v", err)
	}
	url := fmt.Sprintf("%s/apis/%s/%s/namespaces/%s/agentsessions/%s",
		strings.TrimSuffix(restCfg.Host, "/"), v1alpha1.GroupVersion.Group, v1alpha1.GroupVersion.Version, ns, s.Name)
	req, err := http.NewRequestWithContext(ctx(t), http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	req.Header.Set("Accept", "application/json;as=Table;v=v1;g=meta.k8s.io")
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatalf("get table: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get table: HTTP %d", resp.StatusCode)
	}
	var table metav1.Table
	if err := json.NewDecoder(resp.Body).Decode(&table); err != nil {
		t.Fatalf("decode table: %v", err)
	}

	type col struct {
		name     string
		priority int32
		value    any
	}
	want := []col{
		{"Name", 0, s.Name},
		{"Repo", 0, "haynes-ops"},
		{"Agent", 0, "claude"},
		{"Mode", 0, "remote"},
		{"Phase", 0, "Running"},
		{"Task", 0, nil}, // a remote session has no task result (DESIGN-021)
		{"Node", 0, "talosw03"},
		{"Model", 1, "claude-fable-5-1"},
		{"Lane", 1, "escalation"},
		{"Outcome", 1, "running"},
		{"Age", 0, nil}, // a duration that depends on the clock
	}
	if len(table.ColumnDefinitions) != len(want) || len(table.Rows) != 1 || len(table.Rows[0].Cells) != len(want) {
		t.Fatalf("table has %d columns and %d rows, want %d columns and 1 row: %+v",
			len(table.ColumnDefinitions), len(table.Rows), len(want), table.ColumnDefinitions)
	}
	for i, w := range want {
		def := table.ColumnDefinitions[i]
		if def.Name != w.name || def.Priority != w.priority {
			t.Errorf("column %d = %s (priority %d), want %s (priority %d)", i, def.Name, def.Priority, w.name, w.priority)
		}
		if w.value != nil && table.Rows[0].Cells[i] != w.value {
			t.Errorf("column %s = %v, want %v", w.name, table.Rows[0].Cells[i], w.value)
		}
	}
}

func get(t *testing.T, s *v1alpha1.AgentSession) *v1alpha1.AgentSession {
	t.Helper()
	got := &v1alpha1.AgentSession{}
	if err := k8s.Get(ctx(t), client.ObjectKeyFromObject(s), got); err != nil {
		t.Fatalf("get: %v", err)
	}
	return got
}

// status.agent.projectBootstrap accepts every closed-set code agentd sends
// and refuses anything outside them, so names and codes are all it can hold
// (DESIGN-006, reason codes).
func TestProjectBootstrapStatusSchemaAcceptsOnlyNamesAndCodes(t *testing.T) {
	s := taskSession()
	if err := k8s.Create(ctx(t), s); err != nil {
		t.Fatal(err)
	}
	pb := &v1alpha1.ProjectBootstrapStatus{State: "Failed", Reason: "TimedOut", CatalogRevision: strings.Repeat("a", 64)}
	for i, reason := range protocol.RepositoryReasons {
		step := protocol.BootstrapSteps[i%len(protocol.BootstrapSteps)]
		pb.Repositories = append(pb.Repositories, v1alpha1.ProjectBootstrapRepositoryStatus{Name: fmt.Sprintf("repo-%d", i), State: "Preserved", Step: step, Reason: reason})
	}
	pb.Repositories = append(pb.Repositories, v1alpha1.ProjectBootstrapRepositoryStatus{Name: strings.Repeat("r", protocol.MaxBootstrapNameLength), State: "Ready"})
	for i, reason := range protocol.RootReasons {
		cause := protocol.RepositoryReasons[i%len(protocol.RepositoryReasons)]
		pb.Projects = append(pb.Projects, v1alpha1.ProjectBootstrapProjectStatus{Name: fmt.Sprintf("project-%d", i), State: "Failed", Reason: reason, Repository: "repo-0", Cause: cause})
	}
	pb.Projects = append(pb.Projects, v1alpha1.ProjectBootstrapProjectStatus{Name: "ready", State: "Ready"})
	s.Status.Agent = &v1alpha1.AgentStatus{Status: "busy", ProjectBootstrap: pb}
	if err := k8s.Status().Update(ctx(t), s); err != nil {
		t.Fatal("every closed-set code refused: ", err)
	}
	for _, state := range protocol.BootstrapStates {
		got := get(t, s)
		got.Status.Agent.ProjectBootstrap.State = state
		if err := k8s.Status().Update(ctx(t), got); err != nil {
			t.Fatalf("state %s refused: %v", state, err)
		}
	}
	for _, reason := range protocol.CatalogReasons {
		got := get(t, s)
		got.Status.Agent.ProjectBootstrap.Reason = reason
		if err := k8s.Status().Update(ctx(t), got); err != nil {
			t.Fatalf("catalog reason %s refused: %v", reason, err)
		}
	}
	saved := get(t, s)
	if saved.Status.Agent.ProjectBootstrap == nil || len(saved.Status.Agent.ProjectBootstrap.Repositories) != len(pb.Repositories) || saved.Status.Agent.ProjectBootstrap.Projects[0] != pb.Projects[0] {
		t.Fatal("schema pruned the bootstrap report")
	}
	// A full catalog's report fits: the lists hold exactly the protocol's
	// bounds, which the API server's tests hold to the catalog's limits.
	full := get(t, s)
	repositories, projects := full.Status.Agent.ProjectBootstrap.Repositories, full.Status.Agent.ProjectBootstrap.Projects
	for i := len(repositories); i < protocol.MaxBootstrapRepositories; i++ {
		repositories = append(repositories, v1alpha1.ProjectBootstrapRepositoryStatus{Name: fmt.Sprintf("full-%d", i), State: "Ready"})
	}
	for i := len(projects); i < protocol.MaxBootstrapProjects; i++ {
		projects = append(projects, v1alpha1.ProjectBootstrapProjectStatus{Name: fmt.Sprintf("full-%d", i), State: "Ready"})
	}
	full.Status.Agent.ProjectBootstrap.Repositories, full.Status.Agent.ProjectBootstrap.Projects = repositories, projects
	if err := k8s.Status().Update(ctx(t), full); err != nil {
		t.Fatal("a report at the bounds refused: ", err)
	}
	rejects := []struct {
		title  string
		mutate func(*v1alpha1.ProjectBootstrapStatus)
		want   string
	}{
		{"an unknown state", func(p *v1alpha1.ProjectBootstrapStatus) { p.State = "Started" }, "projectBootstrap.state: Unsupported value"},
		{"no state", func(p *v1alpha1.ProjectBootstrapStatus) { p.State = "" }, "projectBootstrap.state"},
		{"an unknown catalog reason", func(p *v1alpha1.ProjectBootstrapStatus) { p.Reason = "fetch failed: /home/dev" }, "projectBootstrap.reason: Unsupported value"},
		{"a commit for a revision", func(p *v1alpha1.ProjectBootstrapStatus) { p.CatalogRevision = strings.Repeat("a", 40) }, "projectBootstrap.catalogRevision"},
		{"an uppercase revision", func(p *v1alpha1.ProjectBootstrapStatus) { p.CatalogRevision = strings.Repeat("A", 64) }, "projectBootstrap.catalogRevision"},
		{"a path for a repository name", func(p *v1alpha1.ProjectBootstrapStatus) { p.Repositories[0].Name = "owner/demo" }, "projectBootstrap.repositories[0].name"},
		{"a repository name past the bound", func(p *v1alpha1.ProjectBootstrapStatus) {
			p.Repositories[0].Name = strings.Repeat("r", protocol.MaxBootstrapNameLength+1)
		}, "projectBootstrap.repositories[0].name"},
		{"no repository name", func(p *v1alpha1.ProjectBootstrapStatus) { p.Repositories[0].Name = "" }, "projectBootstrap.repositories[0].name"},
		{"an unknown repository state", func(p *v1alpha1.ProjectBootstrapStatus) { p.Repositories[0].State = "Failed" }, "projectBootstrap.repositories[0].state: Unsupported value"},
		{"an unknown step", func(p *v1alpha1.ProjectBootstrapStatus) { p.Repositories[0].Step = "Checkout" }, "projectBootstrap.repositories[0].step: Unsupported value"},
		{"detail text for a reason", func(p *v1alpha1.ProjectBootstrapStatus) {
			p.Repositories[0].Reason = "tracked files differ from the index; preserved"
		}, "projectBootstrap.repositories[0].reason: Unsupported value"},
		{"a root reason on a repository", func(p *v1alpha1.ProjectBootstrapStatus) { p.Repositories[0].Reason = "AnchorUnproven" }, "projectBootstrap.repositories[0].reason: Unsupported value"},
		{"repositories past the bound", func(p *v1alpha1.ProjectBootstrapStatus) {
			p.Repositories = nil
			for i := 0; i <= protocol.MaxBootstrapRepositories; i++ {
				p.Repositories = append(p.Repositories, v1alpha1.ProjectBootstrapRepositoryStatus{Name: fmt.Sprintf("r-%d", i), State: "Ready"})
			}
		}, "projectBootstrap.repositories: Too many"},
		{"an unknown project state", func(p *v1alpha1.ProjectBootstrapStatus) { p.Projects[0].State = "Preserved" }, "projectBootstrap.projects[0].state: Unsupported value"},
		{"a repository reason on a project", func(p *v1alpha1.ProjectBootstrapStatus) { p.Projects[0].Reason = "UntrackedFiles" }, "projectBootstrap.projects[0].reason: Unsupported value"},
		{"an unknown cause", func(p *v1alpha1.ProjectBootstrapStatus) { p.Projects[0].Cause = "RootUnproven" }, "projectBootstrap.projects[0].cause: Unsupported value"},
		{"a path for a member repository", func(p *v1alpha1.ProjectBootstrapStatus) { p.Projects[0].Repository = "../demo" }, "projectBootstrap.projects[0].repository"},
		{"projects past the bound", func(p *v1alpha1.ProjectBootstrapStatus) {
			p.Projects = nil
			for i := 0; i <= protocol.MaxBootstrapProjects; i++ {
				p.Projects = append(p.Projects, v1alpha1.ProjectBootstrapProjectStatus{Name: fmt.Sprintf("p-%d", i), State: "Ready"})
			}
		}, "projectBootstrap.projects: Too many"},
	}
	for _, c := range rejects {
		t.Run("rejects "+c.title, func(t *testing.T) {
			got := get(t, s)
			c.mutate(got.Status.Agent.ProjectBootstrap)
			wantInvalid(t, k8s.Status().Update(ctx(t), got), c.want)
		})
	}
}

func TestDecisionAuthorityStatusSchemaIsBoundedAndRetainsProvenance(t *testing.T) {
	s := taskSession()
	if err := k8s.Create(ctx(t), s); err != nil {
		t.Fatal(err)
	}
	valid := v1alpha1.DecisionAnswerStatus{Version: 1, Session: s.Name, SessionUID: string(s.UID), PodUID: "synthetic-pod-uid", DecisionID: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", ThreadID: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", WriterGeneration: 3, Digest: strings.Repeat("a", 64), Phase: "Reserved"}
	s.Status.DecisionAnswer = &valid
	if err := k8s.Status().Update(ctx(t), s); err != nil {
		t.Fatal("bounded reservation refused", err)
	}
	s.Status.DecisionAnswer.Phase = "Confirmed"
	if err := k8s.Status().Update(ctx(t), s); err != nil {
		t.Fatal("bounded confirmation refused", err)
	}
	var saved v1alpha1.AgentSession
	if err := k8s.Get(ctx(t), client.ObjectKeyFromObject(s), &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Status.DecisionAnswer == nil || *saved.Status.DecisionAnswer != *s.Status.DecisionAnswer {
		t.Fatal("schema pruned authoritative identity/digest")
	}
	for _, change := range []string{"version", "session", "session-uid", "pod-uid", "decision", "thread", "generation", "digest", "phase"} {
		t.Run(change, func(t *testing.T) {
			bad := saved.DeepCopy()
			switch change {
			case "version":
				bad.Status.DecisionAnswer.Version = 2
			case "session":
				bad.Status.DecisionAnswer.Session = strings.Repeat("s", 64)
			case "session-uid":
				bad.Status.DecisionAnswer.SessionUID = strings.Repeat("s", 129)
			case "pod-uid":
				bad.Status.DecisionAnswer.PodUID = ""
			case "decision":
				bad.Status.DecisionAnswer.DecisionID = "malformed"
			case "thread":
				bad.Status.DecisionAnswer.ThreadID = "malformed"
			case "generation":
				bad.Status.DecisionAnswer.WriterGeneration = 0
			case "digest":
				bad.Status.DecisionAnswer.Digest = strings.Repeat("x", 64)
			case "phase":
				bad.Status.DecisionAnswer.Phase = "LocallyApproved"
			}
			if err := k8s.Status().Update(ctx(t), bad); !apierrors.IsInvalid(err) {
				t.Fatal("schema accepted invalid provenance", change, err)
			}
		})
	}
}

func TestPrivateHistoryRetentionIsDurableBoundedAndCannotAssertPrivateStop(t *testing.T) {
	s := taskSession()
	if err := k8s.Create(ctx(t), s); err != nil {
		t.Fatal(err)
	}
	s.Status.PrivateHistory = &v1alpha1.PrivateHistoryStatus{Version: 1, SessionUID: string(s.UID), HomeClaim: "original-home", HomeUID: "original-home-uid", BindingGeneration: s.Generation, Admission: "Started", ExecutorAttempted: true, ExecutorIntent: "synthetic-intent", Provider: string(s.Spec.Agent), StopState: "Unknown", LastExecutor: &v1alpha1.PrivateExecutorStatus{PodUID: "original-executor", PodName: s.Name, NodeName: "worker-a", Revision: "original-template", Generation: s.Generation, ConversationID: "synthetic-conversation"}}
	if err := k8s.Status().Update(ctx(t), s); err != nil {
		t.Fatal(err)
	}
	got := get(t, s)
	if got.Status.PrivateHistory == nil || got.Status.PrivateHistory.LastExecutor.ConversationID != "synthetic-conversation" {
		t.Fatal("retention metadata pruned")
	}
	for _, tc := range []struct {
		name string
		edit func(*v1alpha1.AgentSessionStatus)
	}{
		{"erase latch", func(st *v1alpha1.AgentSessionStatus) { st.PrivateHistory = nil }},
		{"erase executor", func(st *v1alpha1.AgentSessionStatus) { st.PrivateHistory.LastExecutor = nil }},
		{"replace executor", func(st *v1alpha1.AgentSessionStatus) { st.PrivateHistory.LastExecutor.PodUID = "replacement" }},
		{"replace home", func(st *v1alpha1.AgentSessionStatus) { st.PrivateHistory.HomeUID = "replacement" }},
		{"erase home", func(st *v1alpha1.AgentSessionStatus) { st.PrivateHistory.HomeUID = "" }},
		{"change session", func(st *v1alpha1.AgentSessionStatus) { st.PrivateHistory.SessionUID = "replacement" }},
		{"reverse admission", func(st *v1alpha1.AgentSessionStatus) { st.PrivateHistory.Admission = "NeverStarted" }},
		{"replace executor intent", func(st *v1alpha1.AgentSessionStatus) { st.PrivateHistory.ExecutorIntent = "replacement" }},
		{"reverse executor attempt", func(st *v1alpha1.AgentSessionStatus) { st.PrivateHistory.ExecutorAttempted = false }},
		{"claim private stop", func(st *v1alpha1.AgentSessionStatus) { st.PrivateHistory.StopState = "Confirmed" }},
		{"mark an observed executor not created", func(st *v1alpha1.AgentSessionStatus) { st.PrivateHistory.ExecutorNotCreated = true }},
		{"unbounded conversation", func(st *v1alpha1.AgentSessionStatus) {
			st.PrivateHistory.LastExecutor.ConversationID = strings.Repeat("x", 257)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := get(t, s)
			tc.edit(&bad.Status)
			if err := k8s.Status().Update(ctx(t), bad); !apierrors.IsInvalid(err) {
				t.Fatalf("invalid retention change accepted: %v", err)
			}
		})
	}
	if err := k8s.Status().Patch(ctx(t), get(t, s), client.RawPatch(types.JSONPatchType, []byte(`[{"op":"remove","path":"/status"}]`))); !apierrors.IsInvalid(err) {
		t.Fatal("dropping status erased retention latch")
	}
}

func TestPrivateHistoryUnknownOriginalHomeCannotBeBackfilled(t *testing.T) {
	s := taskSession()
	if err := k8s.Create(ctx(t), s); err != nil {
		t.Fatal(err)
	}
	s.Status.PrivateHistory = &v1alpha1.PrivateHistoryStatus{Version: 1, SessionUID: string(s.UID), HomeClaim: "original-home", BindingGeneration: s.Generation, Admission: "Unknown", Provider: string(s.Spec.Agent), StopState: "Unknown"}
	if err := k8s.Status().Update(ctx(t), s); err != nil {
		t.Fatal(err)
	}
	got := get(t, s)
	got.Status.PrivateHistory.HomeUID = "guessed-home"
	if err := k8s.Status().Update(ctx(t), got); !apierrors.IsInvalid(err) {
		t.Fatal("historical Unknown binding was silently backfilled")
	}
}

// history-04 (DESIGN-021): the operator's task result is a bounded enum beside
// the phase, never a free-form state.
func TestTaskResultSchema(t *testing.T) {
	s := taskSession()
	if err := k8s.Create(ctx(t), s); err != nil {
		t.Fatal(err)
	}
	s.Status.Phase = v1alpha1.PhaseFailed
	s.Status.TaskResult = &v1alpha1.TaskResultStatus{State: v1alpha1.TaskResultSucceeded, Reason: "TaskSucceeded", Message: "the task exited 0 (success) after 2 turns"}
	if err := k8s.Status().Update(ctx(t), s); err != nil {
		t.Fatal(err)
	}
	if got := get(t, s); got.Status.TaskResult == nil || got.Status.TaskResult.State != v1alpha1.TaskResultSucceeded || got.Status.Phase != v1alpha1.PhaseFailed {
		t.Fatal("task result pruned or phase changed", got.Status.TaskResult)
	}
	for name, edit := range map[string]func(*v1alpha1.TaskResultStatus){
		"unknown state":   func(r *v1alpha1.TaskResultStatus) { r.State = "Completed" },
		"empty state":     func(r *v1alpha1.TaskResultStatus) { r.State = "" },
		"long reason":     func(r *v1alpha1.TaskResultStatus) { r.Reason = strings.Repeat("R", 129) },
		"unbounded words": func(r *v1alpha1.TaskResultStatus) { r.Message = strings.Repeat("x", 1025) },
	} {
		t.Run(name, func(t *testing.T) {
			bad := get(t, s)
			edit(bad.Status.TaskResult)
			if err := k8s.Status().Update(ctx(t), bad); !apierrors.IsInvalid(err) {
				t.Fatalf("invalid task result accepted: %v", err)
			}
		})
	}
}

// history-01 (DESIGN-019): a known non-attempt mark needs a recorded attempt
// and no observed executor; it may be cleared to re-arm the same intent.
func TestPrivateHistoryExecutorNotCreatedMark(t *testing.T) {
	s := taskSession()
	if err := k8s.Create(ctx(t), s); err != nil {
		t.Fatal(err)
	}
	s.Status.PrivateHistory = &v1alpha1.PrivateHistoryStatus{Version: 1, SessionUID: string(s.UID), HomeClaim: "original-home", HomeUID: "original-home-uid",
		BindingGeneration: s.Generation, Admission: "Started", ExecutorNotCreated: true, Provider: string(s.Spec.Agent), StopState: "Unknown"}
	if err := k8s.Status().Update(ctx(t), s); !apierrors.IsInvalid(err) {
		t.Fatalf("non-attempt mark without an attempt accepted: %v", err)
	}
	s = get(t, s)
	s.Status.PrivateHistory = &v1alpha1.PrivateHistoryStatus{Version: 1, SessionUID: string(s.UID), HomeClaim: "original-home", HomeUID: "original-home-uid",
		BindingGeneration: s.Generation, Admission: "Started", ExecutorAttempted: true, ExecutorIntent: "original-intent", ExecutorNotCreated: true, Provider: string(s.Spec.Agent), StopState: "Unknown"}
	if err := k8s.Status().Update(ctx(t), s); err != nil {
		t.Fatal("known non-attempt refused:", err)
	}
	if got := get(t, s); !got.Status.PrivateHistory.ExecutorNotCreated {
		t.Fatal("non-attempt mark pruned")
	}
	rearm := get(t, s)
	rearm.Status.PrivateHistory.ExecutorNotCreated = false
	if err := k8s.Status().Update(ctx(t), rearm); err != nil {
		t.Fatal("re-arming the same intent refused:", err)
	}
	if got := get(t, s); got.Status.PrivateHistory.ExecutorNotCreated || !got.Status.PrivateHistory.ExecutorAttempted || got.Status.PrivateHistory.ExecutorIntent != "original-intent" {
		t.Fatal("re-arm changed the latch", got.Status.PrivateHistory)
	}
	newIntent := get(t, s)
	newIntent.Status.PrivateHistory.ExecutorIntent = "replacement"
	newIntent.Status.PrivateHistory.ExecutorNotCreated = true
	if err := k8s.Status().Update(ctx(t), newIntent); !apierrors.IsInvalid(err) {
		t.Fatalf("a non-attempt mark replaced the intent: %v", err)
	}
}

// DESIGN-025 T16 (record part): the terminal record names the recorded
// executor, never changes or goes, never coexists with the missed marker, and
// survives a rebuild of lastExecutor.
func TestPrivateHistoryExecutorTerminalRecordIsImmutableAndBound(t *testing.T) {
	at := metav1.NewTime(time.Date(2026, 10, 12, 12, 0, 0, 0, time.UTC))
	retained := func(s *v1alpha1.AgentSession) *v1alpha1.PrivateHistoryStatus {
		return &v1alpha1.PrivateHistoryStatus{Version: 1, SessionUID: string(s.UID), HomeClaim: "original-home", HomeUID: "original-home-uid",
			BindingGeneration: s.Generation, Admission: "Started", ExecutorAttempted: true, ExecutorIntent: "synthetic-intent", Provider: string(s.Spec.Agent), StopState: "Unknown",
			LastExecutor: &v1alpha1.PrivateExecutorStatus{PodUID: "original-executor", PodName: s.Name, NodeName: "worker-a", Revision: "original-template", Generation: s.Generation}}
	}
	terminal := func() *v1alpha1.PrivateExecutorTerminalStatus {
		return &v1alpha1.PrivateExecutorTerminalStatus{Version: 1, PodUID: "original-executor", Phase: "Failed", Reason: "DeadlineExceeded", PodResourceVersion: "42",
			NodeName: "worker-a", NodeUID: "node-uid", LeaseRenewedAt: at, ObservedAt: at, ClaudeConfigDir: ".claude", CodexHome: ".codex",
			Containers: []v1alpha1.PrivateExecutorContainerTermination{{Name: "agent", ExitCode: 0, Reason: "Completed", FinishedAt: at}}}
	}
	missed := func() *v1alpha1.PrivateExecutorMissedStatus {
		return &v1alpha1.PrivateExecutorMissedStatus{Version: 1, PodUID: "original-executor", ObservedAt: at}
	}

	t.Run("refused at creation", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			edit func(*v1alpha1.PrivateHistoryStatus)
		}{
			{"terminal without an executor", func(h *v1alpha1.PrivateHistoryStatus) { h.LastExecutor = nil; h.ExecutorTerminal = terminal() }},
			{"terminal for another UID", func(h *v1alpha1.PrivateHistoryStatus) {
				h.ExecutorTerminal = terminal()
				h.ExecutorTerminal.PodUID = "forged"
			}},
			{"missed without an executor", func(h *v1alpha1.PrivateHistoryStatus) { h.LastExecutor = nil; h.ExecutorMissed = missed() }},
			{"missed for another UID", func(h *v1alpha1.PrivateHistoryStatus) {
				h.ExecutorMissed = missed()
				h.ExecutorMissed.PodUID = "forged"
			}},
			{"both", func(h *v1alpha1.PrivateHistoryStatus) { h.ExecutorTerminal, h.ExecutorMissed = terminal(), missed() }},
			{"running phase", func(h *v1alpha1.PrivateHistoryStatus) {
				h.ExecutorTerminal = terminal()
				h.ExecutorTerminal.Phase = "Running"
			}},
			{"version 2", func(h *v1alpha1.PrivateHistoryStatus) {
				h.ExecutorTerminal = terminal()
				h.ExecutorTerminal.Version = 2
			}},
			{"no containers", func(h *v1alpha1.PrivateHistoryStatus) {
				h.ExecutorTerminal = terminal()
				h.ExecutorTerminal.Containers = nil
			}},
			{"too many containers", func(h *v1alpha1.PrivateHistoryStatus) {
				h.ExecutorTerminal = terminal()
				for i := 0; i < 16; i++ {
					h.ExecutorTerminal.Containers = append(h.ExecutorTerminal.Containers, v1alpha1.PrivateExecutorContainerTermination{Name: fmt.Sprintf("c%d", i), FinishedAt: at})
				}
			}},
			{"unbounded reason", func(h *v1alpha1.PrivateHistoryStatus) {
				h.ExecutorTerminal = terminal()
				h.ExecutorTerminal.Reason = strings.Repeat("R", 129)
			}},
			{"unbounded provider dir", func(h *v1alpha1.PrivateHistoryStatus) {
				h.ExecutorTerminal = terminal()
				h.ExecutorTerminal.CodexHome = strings.Repeat("d", 257)
			}},
			// DESIGN-025 25.6: only the kubelet's ContainerStatusUnknown
			// may go without a finish time.
			{"no finish time with another reason", func(h *v1alpha1.PrivateHistoryStatus) {
				h.ExecutorTerminal = terminal()
				h.ExecutorTerminal.Containers[0] = v1alpha1.PrivateExecutorContainerTermination{Name: "agent", ExitCode: 137, Reason: "Error"}
			}},
			{"no finish time and no reason", func(h *v1alpha1.PrivateHistoryStatus) {
				h.ExecutorTerminal = terminal()
				h.ExecutorTerminal.Containers[0] = v1alpha1.PrivateExecutorContainerTermination{Name: "agent", ExitCode: 137}
			}},
			{"no finish time with the reason in another case", func(h *v1alpha1.PrivateHistoryStatus) {
				h.ExecutorTerminal = terminal()
				h.ExecutorTerminal.Containers[0] = v1alpha1.PrivateExecutorContainerTermination{Name: "agent", ExitCode: 137, Reason: "containerstatusunknown"}
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s := taskSession()
				if err := k8s.Create(ctx(t), s); err != nil {
					t.Fatal(err)
				}
				s.Status.PrivateHistory = retained(s)
				tc.edit(s.Status.PrivateHistory)
				if err := k8s.Status().Update(ctx(t), s); !apierrors.IsInvalid(err) {
					t.Fatalf("invalid record accepted: %v", err)
				}
			})
		}
	})

	t.Run("terminal", func(t *testing.T) {
		s := taskSession()
		if err := k8s.Create(ctx(t), s); err != nil {
			t.Fatal(err)
		}
		s.Status.PrivateHistory = retained(s)
		if err := k8s.Status().Update(ctx(t), s); err != nil {
			t.Fatal(err)
		}
		withRecord := get(t, s)
		withRecord.Status.PrivateHistory.ExecutorTerminal = terminal()
		if err := k8s.Status().Update(ctx(t), withRecord); err != nil {
			t.Fatal("a valid terminal record refused:", err)
		}
		if got := get(t, s); !apiequality.Semantic.DeepEqual(got.Status.PrivateHistory.ExecutorTerminal, terminal()) {
			t.Fatalf("terminal record pruned or changed: %+v", got.Status.PrivateHistory.ExecutorTerminal)
		}
		// A rebuild of lastExecutor (a new node name, a later generation, a
		// conversation id) keeps the terminal record, and the write succeeds.
		rebuilt := get(t, s)
		rebuilt.Status.PrivateHistory.LastExecutor = &v1alpha1.PrivateExecutorStatus{PodUID: "original-executor", PodName: s.Name, NodeName: "worker-b", Revision: "original-template", Generation: s.Generation + 1, ConversationID: "later"}
		if err := k8s.Status().Update(ctx(t), rebuilt); err != nil {
			t.Fatal("a lastExecutor rebuild beside the terminal record refused:", err)
		}
		for _, tc := range []struct {
			name string
			edit func(*v1alpha1.PrivateHistoryStatus)
		}{
			{"remove", func(h *v1alpha1.PrivateHistoryStatus) { h.ExecutorTerminal = nil }},
			{"change phase", func(h *v1alpha1.PrivateHistoryStatus) { h.ExecutorTerminal.Phase = "Succeeded" }},
			{"change observedAt", func(h *v1alpha1.PrivateHistoryStatus) {
				h.ExecutorTerminal.ObservedAt = metav1.NewTime(at.Add(time.Hour))
			}},
			{"change a container", func(h *v1alpha1.PrivateHistoryStatus) { h.ExecutorTerminal.Containers[0].ExitCode = 1 }},
			{"change the UID", func(h *v1alpha1.PrivateHistoryStatus) { h.ExecutorTerminal.PodUID = "replacement" }},
			{"add missed", func(h *v1alpha1.PrivateHistoryStatus) { h.ExecutorMissed = missed() }},
			{"drop with status", func(h *v1alpha1.PrivateHistoryStatus) { *h = *retained(s) }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				bad := get(t, s)
				tc.edit(bad.Status.PrivateHistory)
				if err := k8s.Status().Update(ctx(t), bad); !apierrors.IsInvalid(err) {
					t.Fatalf("terminal record change accepted: %v", err)
				}
			})
		}
	})

	// DESIGN-025 25.6: a container the kubelet reported terminated as
	// ContainerStatusUnknown has no finish time, and the record keeps none.
	t.Run("container status unknown without a finish time", func(t *testing.T) {
		unknown := func() *v1alpha1.PrivateExecutorTerminalStatus {
			rec := terminal()
			rec.Containers = []v1alpha1.PrivateExecutorContainerTermination{{Name: "agent", ExitCode: 137, Reason: "ContainerStatusUnknown"},
				{Name: "sidecar", ExitCode: 0, Reason: "ContainerStatusUnknown", FinishedAt: at}}
			return rec
		}
		s := taskSession()
		if err := k8s.Create(ctx(t), s); err != nil {
			t.Fatal(err)
		}
		s.Status.PrivateHistory = retained(s)
		s.Status.PrivateHistory.ExecutorTerminal = unknown()
		if err := k8s.Status().Update(ctx(t), s); err != nil {
			t.Fatal("a ContainerStatusUnknown record without a finish time refused:", err)
		}
		got := get(t, s)
		if !apiequality.Semantic.DeepEqual(got.Status.PrivateHistory.ExecutorTerminal, unknown()) || !got.Status.PrivateHistory.ExecutorTerminal.Containers[0].FinishedAt.IsZero() {
			t.Fatalf("record pruned, changed or given a finish time: %+v", got.Status.PrivateHistory.ExecutorTerminal)
		}
		for _, tc := range []struct {
			name string
			edit func(*v1alpha1.PrivateHistoryStatus)
		}{
			{"add a finish time", func(h *v1alpha1.PrivateHistoryStatus) { h.ExecutorTerminal.Containers[0].FinishedAt = at }},
			{"change the reason", func(h *v1alpha1.PrivateHistoryStatus) { h.ExecutorTerminal.Containers[0].Reason = "Error" }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				bad := get(t, s)
				tc.edit(bad.Status.PrivateHistory)
				if err := k8s.Status().Update(ctx(t), bad); !apierrors.IsInvalid(err) {
					t.Fatalf("terminal record change accepted: %v", err)
				}
			})
		}
	})

	t.Run("missed", func(t *testing.T) {
		s := taskSession()
		if err := k8s.Create(ctx(t), s); err != nil {
			t.Fatal(err)
		}
		s.Status.PrivateHistory = retained(s)
		s.Status.PrivateHistory.ExecutorMissed = missed()
		if err := k8s.Status().Update(ctx(t), s); err != nil {
			t.Fatal("a valid missed marker refused:", err)
		}
		if got := get(t, s); !apiequality.Semantic.DeepEqual(got.Status.PrivateHistory.ExecutorMissed, missed()) {
			t.Fatalf("missed marker pruned or changed: %+v", got.Status.PrivateHistory.ExecutorMissed)
		}
		for _, tc := range []struct {
			name string
			edit func(*v1alpha1.PrivateHistoryStatus)
		}{
			{"remove", func(h *v1alpha1.PrivateHistoryStatus) { h.ExecutorMissed = nil }},
			{"change observedAt", func(h *v1alpha1.PrivateHistoryStatus) {
				h.ExecutorMissed.ObservedAt = metav1.NewTime(at.Add(time.Hour))
			}},
			{"add terminal", func(h *v1alpha1.PrivateHistoryStatus) { h.ExecutorTerminal = terminal() }},
			{"replace with terminal", func(h *v1alpha1.PrivateHistoryStatus) { h.ExecutorMissed, h.ExecutorTerminal = nil, terminal() }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				bad := get(t, s)
				tc.edit(bad.Status.PrivateHistory)
				if err := k8s.Status().Update(ctx(t), bad); !apierrors.IsInvalid(err) {
					t.Fatalf("missed marker change accepted: %v", err)
				}
			})
		}
	})
}

// DESIGN-025 section 4, T16's stop part: the stop intent names the recorded
// executor, and once set it never changes and is never removed. It sits
// beside the terminal record, which follows it.
func TestPrivateHistoryStopRequestIsImmutableAndBound(t *testing.T) {
	at := metav1.NewTime(time.Date(2026, 10, 12, 12, 0, 0, 0, time.UTC))
	retained := func(s *v1alpha1.AgentSession) *v1alpha1.PrivateHistoryStatus {
		return &v1alpha1.PrivateHistoryStatus{Version: 1, SessionUID: string(s.UID), HomeClaim: "original-home", HomeUID: "original-home-uid",
			BindingGeneration: s.Generation, Admission: "Started", ExecutorAttempted: true, ExecutorIntent: "synthetic-intent", Provider: string(s.Spec.Agent), StopState: "Unknown",
			LastExecutor: &v1alpha1.PrivateExecutorStatus{PodUID: "original-executor", PodName: s.Name, NodeName: "worker-a", Revision: "original-template", Generation: s.Generation}}
	}
	request := func() *v1alpha1.PrivateExecutorStopRequestStatus {
		return &v1alpha1.PrivateExecutorStopRequestStatus{Version: 1, PodUID: "original-executor", RequestedAt: at}
	}

	t.Run("refused at creation", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			edit func(*v1alpha1.PrivateHistoryStatus)
		}{
			{"without an executor", func(h *v1alpha1.PrivateHistoryStatus) { h.LastExecutor = nil; h.StopRequest = request() }},
			{"for another UID", func(h *v1alpha1.PrivateHistoryStatus) {
				h.StopRequest = request()
				h.StopRequest.PodUID = "forged"
			}},
			{"version 2", func(h *v1alpha1.PrivateHistoryStatus) {
				h.StopRequest = request()
				h.StopRequest.Version = 2
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s := taskSession()
				if err := k8s.Create(ctx(t), s); err != nil {
					t.Fatal(err)
				}
				s.Status.PrivateHistory = retained(s)
				tc.edit(s.Status.PrivateHistory)
				if err := k8s.Status().Update(ctx(t), s); !apierrors.IsInvalid(err) {
					t.Fatalf("invalid stop request accepted: %v", err)
				}
			})
		}
		// The bound on the intent's own UID: the API server names that
		// field, beside lastExecutor's.
		s := taskSession()
		if err := k8s.Create(ctx(t), s); err != nil {
			t.Fatal(err)
		}
		s.Status.PrivateHistory = retained(s)
		s.Status.PrivateHistory.LastExecutor.PodUID = strings.Repeat("u", 129)
		s.Status.PrivateHistory.StopRequest = request()
		s.Status.PrivateHistory.StopRequest.PodUID = s.Status.PrivateHistory.LastExecutor.PodUID
		if err := k8s.Status().Update(ctx(t), s); !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "stopRequest.podUID") {
			t.Fatalf("an unbounded stop request UID is not refused by its own bound: %v", err)
		}
	})

	t.Run("recorded, then the terminal record beside it", func(t *testing.T) {
		s := taskSession()
		if err := k8s.Create(ctx(t), s); err != nil {
			t.Fatal(err)
		}
		s.Status.PrivateHistory = retained(s)
		if err := k8s.Status().Update(ctx(t), s); err != nil {
			t.Fatal(err)
		}
		withIntent := get(t, s)
		withIntent.Status.PrivateHistory.StopRequest = request()
		if err := k8s.Status().Update(ctx(t), withIntent); err != nil {
			t.Fatal("a valid stop request refused:", err)
		}
		if got := get(t, s); !apiequality.Semantic.DeepEqual(got.Status.PrivateHistory.StopRequest, request()) {
			t.Fatalf("stop request pruned or changed: %+v", got.Status.PrivateHistory.StopRequest)
		}
		for _, tc := range []struct {
			name string
			edit func(*v1alpha1.PrivateHistoryStatus)
		}{
			{"remove", func(h *v1alpha1.PrivateHistoryStatus) { h.StopRequest = nil }},
			{"change requestedAt", func(h *v1alpha1.PrivateHistoryStatus) {
				h.StopRequest.RequestedAt = metav1.NewTime(at.Add(time.Hour))
			}},
			{"change the UID", func(h *v1alpha1.PrivateHistoryStatus) { h.StopRequest.PodUID = "replacement" }},
			{"drop with status", func(h *v1alpha1.PrivateHistoryStatus) { *h = *retained(s) }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				bad := get(t, s)
				tc.edit(bad.Status.PrivateHistory)
				if err := k8s.Status().Update(ctx(t), bad); !apierrors.IsInvalid(err) {
					t.Fatalf("stop request change accepted: %v", err)
				}
			})
		}
		// The kubelet ends the Pod; the terminal record follows the intent,
		// and a lastExecutor rebuild keeps both.
		ended := get(t, s)
		ended.Status.PrivateHistory.ExecutorTerminal = &v1alpha1.PrivateExecutorTerminalStatus{Version: 1, PodUID: "original-executor", Phase: "Failed", Reason: "DeadlineExceeded", PodResourceVersion: "42",
			NodeName: "worker-a", NodeUID: "node-uid", LeaseRenewedAt: at, ObservedAt: at,
			Containers: []v1alpha1.PrivateExecutorContainerTermination{{Name: "agent", ExitCode: 143, Reason: "Error", FinishedAt: at}}}
		ended.Status.PrivateHistory.LastExecutor.Generation = s.Generation + 1
		if err := k8s.Status().Update(ctx(t), ended); err != nil {
			t.Fatal("the terminal record beside a stop request refused:", err)
		}
		if got := get(t, s); !apiequality.Semantic.DeepEqual(got.Status.PrivateHistory.StopRequest, request()) || got.Status.PrivateHistory.ExecutorTerminal == nil {
			t.Fatalf("stop request or terminal record lost: %+v", got.Status.PrivateHistory)
		}
	})
}

// T16, the expiry part (DESIGN-025 5.1): the HOME expiry record rests on the
// terminal record and the bound HOME, its phase moves only forward, its
// archive, executor, HOME and grace never change, and it can be removed (a
// cancel) only before Deleting.
func TestPrivateHomeExpiryRecordIsBoundAndForwardOnly(t *testing.T) {
	at := metav1.NewTime(time.Date(2026, 10, 12, 12, 0, 0, 0, time.UTC))
	due := metav1.NewTime(at.Add(720 * time.Hour))
	retained := func(s *v1alpha1.AgentSession) *v1alpha1.PrivateHistoryStatus {
		return &v1alpha1.PrivateHistoryStatus{Version: 1, SessionUID: string(s.UID), HomeClaim: "original-home", HomeUID: "original-home-uid",
			BindingGeneration: s.Generation, Admission: "Started", ExecutorAttempted: true, ExecutorIntent: "synthetic-intent", Provider: string(s.Spec.Agent), StopState: "Unknown",
			LastExecutor: &v1alpha1.PrivateExecutorStatus{PodUID: "original-executor", PodName: s.Name, NodeName: "worker-a", Revision: "original-template", Generation: s.Generation},
			ExecutorTerminal: &v1alpha1.PrivateExecutorTerminalStatus{Version: 1, PodUID: "original-executor", Phase: "Failed", Reason: "DeadlineExceeded", PodResourceVersion: "42",
				NodeName: "worker-a", NodeUID: "node-uid", LeaseRenewedAt: at, ObservedAt: at,
				Containers: []v1alpha1.PrivateExecutorContainerTermination{{Name: "agent", ExitCode: 143, Reason: "Error", FinishedAt: at}}}}
	}
	record := func() *v1alpha1.PrivateHomeExpiryStatus {
		return &v1alpha1.PrivateHomeExpiryStatus{Version: 1, ExecutorUID: "original-executor", HomeUID: "original-home-uid", GraceStart: at, DueAt: due, Phase: v1alpha1.HomeExpiryWaiting}
	}
	archive := func() *v1alpha1.PrivateHomeArchiveStatus {
		return &v1alpha1.PrivateHomeArchiveStatus{Entry: "v1/_none/uid/0123456789abcdef", ContentSHA256: strings.Repeat("ab", 32), Bytes: 42, Files: 3, GitFiles: 2, ArchivedAt: at}
	}
	stored := func(t *testing.T, h *v1alpha1.PrivateHistoryStatus) *v1alpha1.AgentSession {
		t.Helper()
		s := taskSession()
		if err := k8s.Create(ctx(t), s); err != nil {
			t.Fatal(err)
		}
		s.Status.PrivateHistory = retained(s)
		if h != nil {
			s.Status.PrivateHistory.Expiry = h.Expiry
			s.Status.PrivateHistory.ExpiryClearedAt = h.ExpiryClearedAt
		}
		if err := k8s.Status().Update(ctx(t), s); err != nil {
			t.Fatal("a valid expiry record refused:", err)
		}
		return get(t, s)
	}

	t.Run("refused at creation", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			edit func(*v1alpha1.PrivateHistoryStatus)
		}{
			{"without a terminal record", func(h *v1alpha1.PrivateHistoryStatus) { h.ExecutorTerminal = nil; h.Expiry = record() }},
			{"for another executor", func(h *v1alpha1.PrivateHistoryStatus) { h.Expiry = record(); h.Expiry.ExecutorUID = "forged" }},
			{"for another HOME", func(h *v1alpha1.PrivateHistoryStatus) { h.Expiry = record(); h.Expiry.HomeUID = "replacement-home" }},
			{"version 2", func(h *v1alpha1.PrivateHistoryStatus) { h.Expiry = record(); h.Expiry.Version = 2 }},
			{"an unknown phase", func(h *v1alpha1.PrivateHistoryStatus) { h.Expiry = record(); h.Expiry.Phase = "Done" }},
			{"exporting without a rescue", func(h *v1alpha1.PrivateHistoryStatus) {
				h.Expiry = record()
				h.Expiry.Phase = v1alpha1.HomeExpiryExporting
			}},
			{"archived without an archive", func(h *v1alpha1.PrivateHistoryStatus) {
				h.Expiry = record()
				h.Expiry.Phase, h.Expiry.RescueStamp = v1alpha1.HomeExpiryArchived, "20261111-1200"
			}},
			{"a digest that is not one", func(h *v1alpha1.PrivateHistoryStatus) {
				h.Expiry = record()
				h.Expiry.Phase, h.Expiry.RescueStamp, h.Expiry.Archive = v1alpha1.HomeExpiryArchived, "20261111-1200", archive()
				h.Expiry.Archive.ContentSHA256 = "not-a-digest"
			}},
			{"deleting without deletingAt", func(h *v1alpha1.PrivateHistoryStatus) {
				h.Expiry = record()
				h.Expiry.Phase, h.Expiry.RescueStamp, h.Expiry.Archive = v1alpha1.HomeExpiryDeleting, "20261111-1200", archive()
			}},
			{"an unbounded refusal", func(h *v1alpha1.PrivateHistoryStatus) {
				h.Expiry = record()
				h.Expiry.Refusal, h.Expiry.RefusalAt = strings.Repeat("r", 65), &at
			}},
			{"a refusal without refusalAt", func(h *v1alpha1.PrivateHistoryStatus) { h.Expiry = record(); h.Expiry.Refusal = "unknown" }},
			{"refusalAt without a refusal", func(h *v1alpha1.PrivateHistoryStatus) { h.Expiry = record(); h.Expiry.RefusalAt = &at }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s := taskSession()
				if err := k8s.Create(ctx(t), s); err != nil {
					t.Fatal(err)
				}
				s.Status.PrivateHistory = retained(s)
				tc.edit(s.Status.PrivateHistory)
				if err := k8s.Status().Update(ctx(t), s); !apierrors.IsInvalid(err) {
					t.Fatalf("invalid expiry record accepted: %v", err)
				}
			})
		}
	})

	t.Run("moves forward to Archived, then the archive is fixed", func(t *testing.T) {
		s := stored(t, &v1alpha1.PrivateHistoryStatus{Expiry: record()})
		steps := []func(*v1alpha1.PrivateHomeExpiryStatus){
			func(e *v1alpha1.PrivateHomeExpiryStatus) {
				e.Phase, e.ReleaseNowAt, e.Refusal, e.RefusalAt = v1alpha1.HomeExpiryRescuing, &at, "shelf_unavailable", &at
			},
			func(e *v1alpha1.PrivateHomeExpiryStatus) { e.HoldIntent, e.Refusal, e.RefusalAt = "intent-1", "", nil },
			func(e *v1alpha1.PrivateHomeExpiryStatus) { e.HoldPodUID = "hold-1" },
			// A hold pod made again: a new intent, and its UID cleared.
			func(e *v1alpha1.PrivateHomeExpiryStatus) { e.HoldIntent, e.HoldPodUID = "intent-2", "" },
			func(e *v1alpha1.PrivateHomeExpiryStatus) { e.HoldPodUID = "hold-2" },
			func(e *v1alpha1.PrivateHomeExpiryStatus) {
				e.Phase, e.RescueStamp = v1alpha1.HomeExpiryExporting, "20261111-1200"
			},
			func(e *v1alpha1.PrivateHomeExpiryStatus) { e.Phase, e.Archive = v1alpha1.HomeExpiryArchived, archive() },
		}
		for i, step := range steps {
			next := get(t, s)
			step(next.Status.PrivateHistory.Expiry)
			if err := k8s.Status().Update(ctx(t), next); err != nil {
				t.Fatalf("step %d refused: %v", i, err)
			}
		}
		if got := get(t, s).Status.PrivateHistory.Expiry; got.Phase != v1alpha1.HomeExpiryArchived || got.Archive == nil || got.HoldPodUID != "hold-2" {
			t.Fatalf("the record was pruned or changed: %+v", got)
		}
		for _, tc := range []struct {
			name string
			edit func(*v1alpha1.PrivateHomeExpiryStatus)
		}{
			{"back to Exporting", func(e *v1alpha1.PrivateHomeExpiryStatus) { e.Phase = v1alpha1.HomeExpiryExporting }},
			{"back to Waiting", func(e *v1alpha1.PrivateHomeExpiryStatus) { e.Phase = v1alpha1.HomeExpiryWaiting }},
			{"another digest", func(e *v1alpha1.PrivateHomeExpiryStatus) { e.Archive.ContentSHA256 = strings.Repeat("cd", 32) }},
			{"the archive dropped", func(e *v1alpha1.PrivateHomeExpiryStatus) { e.Archive = nil }},
			{"another grace", func(e *v1alpha1.PrivateHomeExpiryStatus) { e.DueAt = metav1.NewTime(due.Add(time.Hour)) }},
			{"another start", func(e *v1alpha1.PrivateHomeExpiryStatus) { e.GraceStart = metav1.NewTime(at.Add(time.Hour)) }},
			{"releaseNowAt changed", func(e *v1alpha1.PrivateHomeExpiryStatus) { e.ReleaseNowAt = &due }},
			{"releaseNowAt dropped", func(e *v1alpha1.PrivateHomeExpiryStatus) { e.ReleaseNowAt = nil }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				bad := get(t, s)
				tc.edit(bad.Status.PrivateHistory.Expiry)
				if err := k8s.Status().Update(ctx(t), bad); !apierrors.IsInvalid(err) {
					t.Fatalf("expiry record change accepted: %v", err)
				}
			})
		}
		// A cancel before Deleting removes the record and records when.
		cancelled := get(t, s)
		cancelled.Status.PrivateHistory.Expiry, cancelled.Status.PrivateHistory.ExpiryClearedAt = nil, &due
		if err := k8s.Status().Update(ctx(t), cancelled); err != nil {
			t.Fatal("a cancel at Archived refused:", err)
		}
		// A record made after the cancel starts its own grace, at Waiting.
		again := get(t, s)
		again.Status.PrivateHistory.Expiry = record()
		again.Status.PrivateHistory.Expiry.GraceStart, again.Status.PrivateHistory.Expiry.DueAt = due, metav1.NewTime(due.Add(720*time.Hour))
		if err := k8s.Status().Update(ctx(t), again); err != nil {
			t.Fatal("a new record after a cancel refused:", err)
		}
		// Dropping the whole retention record drops the expiry with it: refused.
		dropped := get(t, s)
		dropped.Status.PrivateHistory = nil
		if err := k8s.Status().Update(ctx(t), dropped); !apierrors.IsInvalid(err) {
			t.Fatalf("the retention record and its expiry dropped: %v", err)
		}
	})

	// Section 14: an operator below H5 drops the record and expiryClearedAt
	// from its status writes. Removing a record needs a newer expiryClearedAt
	// in the same write, and expiryClearedAt never goes or moves back, so such
	// a write is refused, as for the terminal record, and a later record can
	// never take its grace from an old terminal observation.
	t.Run("a cancel records a newer expiryClearedAt, which never goes or moves back", func(t *testing.T) {
		later := metav1.NewTime(due.Add(time.Hour))
		s := stored(t, &v1alpha1.PrivateHistoryStatus{Expiry: record()})
		for _, tc := range []struct {
			name string
			edit func(*v1alpha1.PrivateHistoryStatus)
		}{
			{"the first record dropped without expiryClearedAt", func(h *v1alpha1.PrivateHistoryStatus) { h.Expiry = nil }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				bad := get(t, s)
				tc.edit(bad.Status.PrivateHistory)
				if err := k8s.Status().Update(ctx(t), bad); !apierrors.IsInvalid(err) {
					t.Fatalf("accepted: %v", err)
				}
			})
		}
		cancelled := get(t, s)
		cancelled.Status.PrivateHistory.Expiry, cancelled.Status.PrivateHistory.ExpiryClearedAt = nil, &due
		if err := k8s.Status().Update(ctx(t), cancelled); err != nil {
			t.Fatal("a cancel with expiryClearedAt refused:", err)
		}
		again := get(t, s)
		again.Status.PrivateHistory.Expiry = record()
		again.Status.PrivateHistory.Expiry.GraceStart, again.Status.PrivateHistory.Expiry.DueAt = due, metav1.NewTime(due.Add(720*time.Hour))
		if err := k8s.Status().Update(ctx(t), again); err != nil {
			t.Fatal("a new record after a cancel refused:", err)
		}
		for _, tc := range []struct {
			name string
			edit func(*v1alpha1.PrivateHistoryStatus)
		}{
			{"expiryClearedAt dropped", func(h *v1alpha1.PrivateHistoryStatus) { h.ExpiryClearedAt = nil }},
			{"expiryClearedAt moved back", func(h *v1alpha1.PrivateHistoryStatus) { h.ExpiryClearedAt = &at }},
			{"both dropped, as an older operator writes", func(h *v1alpha1.PrivateHistoryStatus) { h.Expiry, h.ExpiryClearedAt = nil, nil }},
			{"the record dropped, expiryClearedAt kept", func(h *v1alpha1.PrivateHistoryStatus) { h.Expiry = nil }},
			{"the record dropped, expiryClearedAt older", func(h *v1alpha1.PrivateHistoryStatus) { h.Expiry, h.ExpiryClearedAt = nil, &at }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				bad := get(t, s)
				tc.edit(bad.Status.PrivateHistory)
				if err := k8s.Status().Update(ctx(t), bad); !apierrors.IsInvalid(err) {
					t.Fatalf("accepted: %v", err)
				}
			})
		}
		// A heartbeat-like write that keeps both is accepted, and so is a
		// second cancel with a newer time.
		kept := get(t, s)
		kept.Status.PrivateHistory.Expiry.HoldIntent = "intent-1"
		if err := k8s.Status().Update(ctx(t), kept); err != nil {
			t.Fatal("a write that keeps the record and expiryClearedAt refused:", err)
		}
		second := get(t, s)
		second.Status.PrivateHistory.Expiry, second.Status.PrivateHistory.ExpiryClearedAt = nil, &later
		if err := k8s.Status().Update(ctx(t), second); err != nil {
			t.Fatal("a second cancel with a newer expiryClearedAt refused:", err)
		}
		if got := get(t, s).Status.PrivateHistory; got.Expiry != nil || got.ExpiryClearedAt == nil || !got.ExpiryClearedAt.Equal(&later) {
			t.Fatalf("the second cancel was not stored: %+v", got)
		}
	})

	t.Run("from Deleting on it is never removed and only becomes Expired", func(t *testing.T) {
		deleting := record()
		deleting.Phase, deleting.RescueStamp, deleting.Archive, deleting.DeletingAt = v1alpha1.HomeExpiryDeleting, "20261111-1200", archive(), &due
		s := stored(t, &v1alpha1.PrivateHistoryStatus{Expiry: deleting})
		for _, tc := range []struct {
			name string
			edit func(*v1alpha1.PrivateHistoryStatus)
		}{
			{"removed", func(h *v1alpha1.PrivateHistoryStatus) { h.Expiry = nil }},
			{"back to Archived", func(h *v1alpha1.PrivateHistoryStatus) { h.Expiry.Phase = v1alpha1.HomeExpiryArchived }},
			{"expired without homeDeletedAt", func(h *v1alpha1.PrivateHistoryStatus) { h.Expiry.Phase = v1alpha1.HomeExpiryExpired }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				bad := get(t, s)
				tc.edit(bad.Status.PrivateHistory)
				if err := k8s.Status().Update(ctx(t), bad); !apierrors.IsInvalid(err) {
					t.Fatalf("a Deleting record change accepted: %v", err)
				}
			})
		}
		expired := get(t, s)
		expired.Status.PrivateHistory.Expiry.Phase, expired.Status.PrivateHistory.Expiry.HomeDeletedAt = v1alpha1.HomeExpiryExpired, &due
		if err := k8s.Status().Update(ctx(t), expired); err != nil {
			t.Fatal("Deleting to Expired refused:", err)
		}
		for _, tc := range []struct {
			name string
			edit func(*v1alpha1.PrivateHistoryStatus)
		}{
			{"removed", func(h *v1alpha1.PrivateHistoryStatus) { h.Expiry = nil }},
			{"a refusal added", func(h *v1alpha1.PrivateHistoryStatus) { h.Expiry.Refusal, h.Expiry.RefusalAt = "unknown", &at }},
		} {
			t.Run("expired "+tc.name, func(t *testing.T) {
				bad := get(t, s)
				tc.edit(bad.Status.PrivateHistory)
				if err := k8s.Status().Update(ctx(t), bad); !apierrors.IsInvalid(err) {
					t.Fatalf("an Expired record change accepted: %v", err)
				}
			})
		}
	})
}

// DESIGN-061 section 2 item 1: a task Session's clean-up keeps its verified
// unpushed-work bundle in place of a history archive. The bundle is set once,
// at Archived, names the record's rescue, and never changes; a record holds an
// archive or a bundle, never both; and Archived, Deleting and Expired accept
// either.
func TestPrivateHomeExpiryTaskBundle(t *testing.T) {
	at := metav1.NewTime(time.Date(2026, 11, 3, 17, 31, 21, 0, time.UTC))
	later := metav1.NewTime(at.Add(168 * time.Hour))
	const stamp = "20261110-1731"
	retained := func(s *v1alpha1.AgentSession) *v1alpha1.PrivateHistoryStatus {
		return &v1alpha1.PrivateHistoryStatus{Version: 1, SessionUID: string(s.UID), HomeClaim: "original-home", HomeUID: "original-home-uid",
			BindingGeneration: s.Generation, Admission: "Started", ExecutorAttempted: true, ExecutorIntent: "synthetic-intent", Provider: string(s.Spec.Agent), StopState: "Unknown",
			LastExecutor: &v1alpha1.PrivateExecutorStatus{PodUID: "original-executor", PodName: s.Name, NodeName: "worker-a", Revision: "original-template", Generation: s.Generation},
			ExecutorTerminal: &v1alpha1.PrivateExecutorTerminalStatus{Version: 1, PodUID: "original-executor", Phase: "Succeeded", Reason: "Completed", PodResourceVersion: "42",
				NodeName: "worker-a", NodeUID: "node-uid", LeaseRenewedAt: at, ObservedAt: at,
				Containers: []v1alpha1.PrivateExecutorContainerTermination{{Name: "agent", ExitCode: 0, Reason: "Completed", FinishedAt: at}}}}
	}
	rescuing := func() *v1alpha1.PrivateHomeExpiryStatus {
		return &v1alpha1.PrivateHomeExpiryStatus{Version: 1, ExecutorUID: "original-executor", HomeUID: "original-home-uid", GraceStart: at, DueAt: at,
			Phase: v1alpha1.HomeExpiryRescuing, HoldIntent: "intent-1", HoldPodUID: "hold-1"}
	}
	verified := func(name string) *v1alpha1.PrivateHomeBundleStatus {
		return &v1alpha1.PrivateHomeBundleStatus{Stamp: stamp, Result: string(v1alpha1.RescueVerified),
			Manifest: "rescue/" + name + "/" + stamp + "/manifest.json", ManifestSHA256: strings.Repeat("ab", 32), Bundles: 2, Bytes: 41 << 10, VerifiedAt: later}
	}
	clean := func() *v1alpha1.PrivateHomeBundleStatus {
		return &v1alpha1.PrivateHomeBundleStatus{Stamp: stamp, Result: string(v1alpha1.RescueCleanAndPushed), VerifiedAt: later}
	}
	archive := func() *v1alpha1.PrivateHomeArchiveStatus {
		return &v1alpha1.PrivateHomeArchiveStatus{Entry: "v1/_none/uid/0123456789abcdef", ContentSHA256: strings.Repeat("ab", 32), Bytes: 42, Files: 3, GitFiles: 2, ArchivedAt: at}
	}
	// stored creates a task Session whose record stands at Rescuing.
	stored := func(t *testing.T) *v1alpha1.AgentSession {
		t.Helper()
		s := taskSession()
		if err := k8s.Create(ctx(t), s); err != nil {
			t.Fatal(err)
		}
		s.Status.PrivateHistory = retained(s)
		s.Status.PrivateHistory.Expiry = rescuing()
		if err := k8s.Status().Update(ctx(t), s); err != nil {
			t.Fatal("a Rescuing record refused:", err)
		}
		return get(t, s)
	}
	saved := func(e *v1alpha1.PrivateHomeExpiryStatus, b *v1alpha1.PrivateHomeBundleStatus) {
		e.Phase, e.RescueStamp, e.Bundle = v1alpha1.HomeExpiryArchived, stamp, b
	}

	t.Run("a Verified bundle carries the record from Rescuing to Expired", func(t *testing.T) {
		s := stored(t)
		steps := []func(*v1alpha1.PrivateHomeExpiryStatus){
			// A task record skips Exporting: Rescuing to Archived in one write.
			func(e *v1alpha1.PrivateHomeExpiryStatus) { saved(e, verified(s.Name)) },
			// The hold pod goes; a refusal comes and goes beside the bundle.
			func(e *v1alpha1.PrivateHomeExpiryStatus) { e.Refusal, e.RefusalAt = "bundle_missing", &later },
			func(e *v1alpha1.PrivateHomeExpiryStatus) { e.Refusal, e.RefusalAt = "", nil },
			func(e *v1alpha1.PrivateHomeExpiryStatus) { e.Phase, e.DeletingAt = v1alpha1.HomeExpiryDeleting, &later },
			func(e *v1alpha1.PrivateHomeExpiryStatus) {
				e.Phase, e.HomeDeletedAt = v1alpha1.HomeExpiryExpired, &later
			},
		}
		for i, step := range steps {
			next := get(t, s)
			step(next.Status.PrivateHistory.Expiry)
			if err := k8s.Status().Update(ctx(t), next); err != nil {
				t.Fatalf("step %d refused: %v", i, err)
			}
		}
		got := get(t, s).Status.PrivateHistory.Expiry
		if got.Phase != v1alpha1.HomeExpiryExpired || got.Archive != nil || !apiequality.Semantic.DeepEqual(got.Bundle, verified(s.Name)) {
			t.Fatalf("the record was pruned or changed: %+v", got)
		}
	})

	t.Run("a CleanAndPushed bundle names no manifest and carries the record to Deleting", func(t *testing.T) {
		s := stored(t)
		next := get(t, s)
		saved(next.Status.PrivateHistory.Expiry, clean())
		if err := k8s.Status().Update(ctx(t), next); err != nil {
			t.Fatal("a CleanAndPushed bundle refused:", err)
		}
		deleting := get(t, s)
		deleting.Status.PrivateHistory.Expiry.Phase, deleting.Status.PrivateHistory.Expiry.DeletingAt = v1alpha1.HomeExpiryDeleting, &later
		if err := k8s.Status().Update(ctx(t), deleting); err != nil {
			t.Fatal("Deleting on a CleanAndPushed bundle refused:", err)
		}
	})

	t.Run("refused when written", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			edit func(e *v1alpha1.PrivateHomeExpiryStatus, name string)
		}{
			{"Archived with neither archive nor bundle", func(e *v1alpha1.PrivateHomeExpiryStatus, _ string) {
				e.Phase, e.RescueStamp = v1alpha1.HomeExpiryArchived, stamp
			}},
			{"both an archive and a bundle", func(e *v1alpha1.PrivateHomeExpiryStatus, name string) {
				saved(e, verified(name))
				e.Archive = archive()
			}},
			{"a bundle at Rescuing", func(e *v1alpha1.PrivateHomeExpiryStatus, name string) {
				e.RescueStamp, e.Bundle = stamp, verified(name)
			}},
			{"a bundle at Exporting", func(e *v1alpha1.PrivateHomeExpiryStatus, name string) {
				saved(e, verified(name))
				e.Phase = v1alpha1.HomeExpiryExporting
			}},
			{"a bundle of another rescue", func(e *v1alpha1.PrivateHomeExpiryStatus, name string) {
				saved(e, verified(name))
				e.RescueStamp = "20261110-1732"
			}},
			{"Verified without a manifest", func(e *v1alpha1.PrivateHomeExpiryStatus, name string) {
				saved(e, verified(name))
				e.Bundle.Manifest = ""
			}},
			{"Verified without a digest", func(e *v1alpha1.PrivateHomeExpiryStatus, name string) {
				saved(e, verified(name))
				e.Bundle.ManifestSHA256 = ""
			}},
			{"Verified without a bundle", func(e *v1alpha1.PrivateHomeExpiryStatus, name string) {
				saved(e, verified(name))
				e.Bundle.Bundles = 0
			}},
			{"CleanAndPushed with a manifest", func(e *v1alpha1.PrivateHomeExpiryStatus, name string) {
				saved(e, clean())
				e.Bundle.Manifest = verified(name).Manifest
			}},
			{"CleanAndPushed with a digest", func(e *v1alpha1.PrivateHomeExpiryStatus, _ string) {
				saved(e, clean())
				e.Bundle.ManifestSHA256 = strings.Repeat("ab", 32)
			}},
			{"CleanAndPushed with bundles", func(e *v1alpha1.PrivateHomeExpiryStatus, _ string) {
				saved(e, clean())
				e.Bundle.Bundles = 1
			}},
			{"CleanAndPushed with bytes", func(e *v1alpha1.PrivateHomeExpiryStatus, _ string) {
				saved(e, clean())
				e.Bundle.Bytes = 1
			}},
			{"a Failed result", func(e *v1alpha1.PrivateHomeExpiryStatus, name string) {
				saved(e, verified(name))
				e.Bundle.Result = string(v1alpha1.RescueFailed)
			}},
			{"a manifest outside rescue/", func(e *v1alpha1.PrivateHomeExpiryStatus, name string) {
				saved(e, verified(name))
				e.Bundle.Manifest = "logs/" + name + ".log"
			}},
			{"a manifest path that climbs out", func(e *v1alpha1.PrivateHomeExpiryStatus, _ string) {
				saved(e, verified(""))
				e.Bundle.Manifest = "rescue/../" + stamp + "/manifest.json"
			}},
			{"a digest that is not one", func(e *v1alpha1.PrivateHomeExpiryStatus, name string) {
				saved(e, verified(name))
				e.Bundle.ManifestSHA256 = strings.Repeat("AB", 32)
			}},
			{"no stamp", func(e *v1alpha1.PrivateHomeExpiryStatus, name string) {
				saved(e, verified(name))
				e.RescueStamp, e.Bundle.Stamp = stamp, ""
			}},
			// The bundle's stamp equals rescueStamp, which has its own
			// bound; a longer one fails either rule.
			{"a stamp over 64 characters", func(e *v1alpha1.PrivateHomeExpiryStatus, name string) {
				saved(e, verified(name))
				e.RescueStamp, e.Bundle.Stamp = strings.Repeat("1", 64), strings.Repeat("1", 65)
			}},
			{"a manifest of another rescue", func(e *v1alpha1.PrivateHomeExpiryStatus, name string) {
				saved(e, verified(name))
				e.Bundle.Manifest = "rescue/" + name + "/20261110-1800/manifest.json"
			}},
			{"negative bytes", func(e *v1alpha1.PrivateHomeExpiryStatus, name string) {
				saved(e, verified(name))
				e.Bundle.Bytes = -1
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s := stored(t)
				bad := get(t, s)
				tc.edit(bad.Status.PrivateHistory.Expiry, s.Name)
				if err := k8s.Status().Update(ctx(t), bad); !apierrors.IsInvalid(err) {
					t.Fatalf("invalid bundle accepted: %v", err)
				}
			})
		}
	})

	t.Run("never changes once set", func(t *testing.T) {
		s := stored(t)
		next := get(t, s)
		saved(next.Status.PrivateHistory.Expiry, verified(s.Name))
		if err := k8s.Status().Update(ctx(t), next); err != nil {
			t.Fatal("a Verified bundle refused:", err)
		}
		for _, tc := range []struct {
			name string
			edit func(*v1alpha1.PrivateHomeExpiryStatus)
		}{
			{"another digest", func(e *v1alpha1.PrivateHomeExpiryStatus) { e.Bundle.ManifestSHA256 = strings.Repeat("cd", 32) }},
			{"another count", func(e *v1alpha1.PrivateHomeExpiryStatus) { e.Bundle.Bundles = 3 }},
			{"other bytes", func(e *v1alpha1.PrivateHomeExpiryStatus) { e.Bundle.Bytes++ }},
			{"verified again", func(e *v1alpha1.PrivateHomeExpiryStatus) {
				e.Bundle.VerifiedAt = metav1.NewTime(later.Add(time.Minute))
			}},
			{"another manifest", func(e *v1alpha1.PrivateHomeExpiryStatus) {
				e.Bundle.Manifest = "rescue/" + s.Name + "/" + stamp + "-2/manifest.json"
			}},
			{"dropped", func(e *v1alpha1.PrivateHomeExpiryStatus) { e.Bundle = nil }},
			{"traded for an archive", func(e *v1alpha1.PrivateHomeExpiryStatus) { e.Bundle, e.Archive = nil, archive() }},
			{"traded for CleanAndPushed", func(e *v1alpha1.PrivateHomeExpiryStatus) { e.Bundle = clean() }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				bad := get(t, s)
				tc.edit(bad.Status.PrivateHistory.Expiry)
				if err := k8s.Status().Update(ctx(t), bad); !apierrors.IsInvalid(err) {
					t.Fatalf("bundle change accepted: %v", err)
				}
			})
		}
	})

	t.Run("an archive record never takes a bundle", func(t *testing.T) {
		s := stored(t)
		next := get(t, s)
		next.Status.PrivateHistory.Expiry.Phase, next.Status.PrivateHistory.Expiry.RescueStamp = v1alpha1.HomeExpiryExporting, stamp
		if err := k8s.Status().Update(ctx(t), next); err != nil {
			t.Fatal("Exporting refused:", err)
		}
		// A record that exported history goes on to its archive only.
		swapped := get(t, s)
		saved(swapped.Status.PrivateHistory.Expiry, verified(s.Name))
		if err := k8s.Status().Update(ctx(t), swapped); !apierrors.IsInvalid(err) {
			t.Fatalf("Exporting to Archived with a bundle accepted: %v", err)
		}
		archived := get(t, s)
		archived.Status.PrivateHistory.Expiry.Phase, archived.Status.PrivateHistory.Expiry.Archive = v1alpha1.HomeExpiryArchived, archive()
		if err := k8s.Status().Update(ctx(t), archived); err != nil {
			t.Fatal("an archive record refused:", err)
		}
		bad := get(t, s)
		bad.Status.PrivateHistory.Expiry.Bundle = verified(s.Name)
		if err := k8s.Status().Update(ctx(t), bad); !apierrors.IsInvalid(err) {
			t.Fatalf("a bundle beside an archive accepted: %v", err)
		}
	})
}

func schemaInstruction(key, mark string) v1alpha1.CoordinatorInstructionStatus {
	return v1alpha1.CoordinatorInstructionStatus{
		Key:              key,
		MessageName:      "message." + strings.Repeat(mark, 32) + "." + strings.Repeat("e", 32),
		MessageUID:       "message-" + key,
		SenderUID:        "sender-uid",
		SenderPodUID:     "sender-pod",
		TargetSessionUID: "target-session",
		TargetPodUID:     "target-pod",
		AttemptID:        "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa",
		Project:          "sample",
		Repository:       "alias",
		TaskKey:          "task:coord-instruction",
		TextSHA256:       strings.Repeat(mark, 64),
		Nonce:            strings.Repeat("c", 64),
		DeliveredAt:      metav1.NewTime(time.Date(2026, 11, 2, 2, 0, 0, 0, time.UTC)),
	}
}

func TestCoordinatorInstructionMapListTransitions(t *testing.T) {
	c := ctx(t)
	s := taskSession()
	if err := k8s.Create(c, s); err != nil {
		t.Fatal(err)
	}
	first := schemaInstruction("correction-1", "a")
	s.Status.CoordinatorInstructions = []v1alpha1.CoordinatorInstructionStatus{first}
	if err := k8s.Status().Update(c, s); err != nil {
		t.Fatalf("create delivery: %v", err)
	}
	got := get(t, s)
	second := schemaInstruction("correction-2", "b")
	got.Status.CoordinatorInstructions = append(got.Status.CoordinatorInstructions, second)
	if err := k8s.Status().Update(c, got); err != nil {
		t.Fatalf("append delivery: %v", err)
	}
	got = get(t, s)
	if len(got.Status.CoordinatorInstructions) != 2 || got.Status.CoordinatorInstructions[0].Key != "correction-1" || got.Status.CoordinatorInstructions[1].Key != "correction-2" {
		t.Fatalf("stored keys %+v", got.Status.CoordinatorInstructions)
	}
	consumed := got.Status.CoordinatorInstructions[0]
	consumed.Consumed = &v1alpha1.CoordinatorInstructionConsumptionStatus{
		AttemptID: consumed.AttemptID, SessionUID: consumed.TargetSessionUID, PodUID: consumed.TargetPodUID,
		MessageUID: consumed.MessageUID, Nonce: consumed.Nonce, TextSHA256: consumed.TextSHA256, At: consumed.DeliveredAt,
	}
	got.Status.CoordinatorInstructions[0] = consumed
	if err := k8s.Status().Update(c, got); err != nil {
		t.Fatalf("first consume: %v", err)
	}
	stored := get(t, s)
	if stored.Status.CoordinatorInstructions[0].Consumed == nil || stored.Status.CoordinatorInstructions[1].Consumed != nil {
		t.Fatalf("consumption was not one record: %+v", stored.Status.CoordinatorInstructions)
	}
	for _, tc := range []struct {
		name, want string
		edit       func(*v1alpha1.AgentSession)
	}{
		{"immutable delivery change", "immutable", func(s *v1alpha1.AgentSession) {
			s.Status.CoordinatorInstructions[1].TextSHA256 = strings.Repeat("d", 64)
		}},
		{"consumed mutation", "immutable", func(s *v1alpha1.AgentSession) {
			s.Status.CoordinatorInstructions[0].Consumed.Nonce = strings.Repeat("d", 64)
		}},
		{"consumed removal", "immutable", func(s *v1alpha1.AgentSession) {
			s.Status.CoordinatorInstructions[0].Consumed = nil
		}},
		{"old key removal", "removed or replaced", func(s *v1alpha1.AgentSession) {
			s.Status.CoordinatorInstructions = s.Status.CoordinatorInstructions[1:]
		}},
		{"old key replacement", "removed or replaced", func(s *v1alpha1.AgentSession) {
			s.Status.CoordinatorInstructions[0].Key = "correction-9"
		}},
		{"whole list deletion", "removed or replaced", func(s *v1alpha1.AgentSession) {
			s.Status.CoordinatorInstructions = nil
		}},
		{"duplicate key", "uplicate", func(s *v1alpha1.AgentSession) {
			s.Status.CoordinatorInstructions = append(s.Status.CoordinatorInstructions, s.Status.CoordinatorInstructions[0])
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := get(t, s)
			tc.edit(bad)
			wantInvalid(t, k8s.Status().Update(c, bad), tc.want)
		})
	}
	fresh := taskSession()
	if err := k8s.Create(c, fresh); err != nil {
		t.Fatal(err)
	}
	dup := schemaInstruction("correction-1", "a")
	fresh.Status.CoordinatorInstructions = []v1alpha1.CoordinatorInstructionStatus{dup, dup}
	wantInvalid(t, k8s.Status().Update(c, fresh), "uplicate")
	full := get(t, s)
	full.Status.CoordinatorInstructions = append(full.Status.CoordinatorInstructions, schemaInstruction("correction-3", "c"), schemaInstruction("correction-4", "d"))
	if err := k8s.Status().Update(c, full); err != nil {
		t.Fatalf("append to the bound: %v", err)
	}
	over := get(t, s)
	over.Status.CoordinatorInstructions = append(over.Status.CoordinatorInstructions, schemaInstruction("correction-5", "f"))
	wantInvalid(t, k8s.Status().Update(c, over), "4")
}

func TestCoordinatorInstructionEndedAttemptLedger(t *testing.T) {
	c := ctx(t)
	s := taskSession()
	if err := k8s.Create(c, s); err != nil {
		t.Fatal(err)
	}
	hexAttempt := strings.Repeat("ab", 32)
	s.Status.CoordinatorInstructionAttempt = &v1alpha1.CoordinatorInstructionAttemptStatus{
		SessionUID: "target-session", PodUID: "target-pod", AttemptID: hexAttempt, Phase: "active",
	}
	if err := k8s.Status().Update(c, s); err != nil {
		t.Fatalf("64-hex attempt: %v", err)
	}
	got := get(t, s)
	got.Status.CoordinatorInstructionAttempt.Phase = "ended"
	got.Status.CoordinatorInstructionEndedAttempts = []v1alpha1.CoordinatorInstructionEndedAttemptStatus{{
		AttemptID: hexAttempt, SessionUID: "target-session", PodUID: "target-pod",
	}}
	if err := k8s.Status().Update(c, got); err != nil {
		t.Fatalf("retain ended attempt: %v", err)
	}
	for _, tc := range []struct {
		name, want string
		edit       func(*v1alpha1.AgentSession)
	}{
		{"ledger removal", "removed or rewritten", func(s *v1alpha1.AgentSession) {
			s.Status.CoordinatorInstructionEndedAttempts = nil
		}},
		{"ledger item removal", "removed or rewritten", func(s *v1alpha1.AgentSession) {
			s.Status.CoordinatorInstructionEndedAttempts = s.Status.CoordinatorInstructionEndedAttempts[:0]
		}},
		{"ledger rewrite", "rewritten", func(s *v1alpha1.AgentSession) {
			s.Status.CoordinatorInstructionEndedAttempts[0].PodUID = "other-pod"
		}},
		{"attempt id rewrite", "rewritten", func(s *v1alpha1.AgentSession) {
			s.Status.CoordinatorInstructionEndedAttempts[0].AttemptID = strings.Repeat("cd", 32)
		}},
		{"session uid rewrite", "immutable", func(s *v1alpha1.AgentSession) {
			s.Status.CoordinatorInstructionEndedAttempts[0].SessionUID = "other-session"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := get(t, s)
			tc.edit(bad)
			wantInvalid(t, k8s.Status().Update(c, bad), tc.want)
		})
	}
	stored := get(t, s)
	for i := 0; i < 3; i++ {
		id := strings.Repeat(string(rune('c'+i)), 64)
		stored.Status.CoordinatorInstructionEndedAttempts = append(stored.Status.CoordinatorInstructionEndedAttempts, v1alpha1.CoordinatorInstructionEndedAttemptStatus{
			AttemptID: id, SessionUID: "target-session", PodUID: "target-pod",
		})
	}
	if err := k8s.Status().Update(c, stored); err != nil {
		t.Fatalf("fill ledger: %v", err)
	}
	over := get(t, s)
	over.Status.CoordinatorInstructionEndedAttempts = append(over.Status.CoordinatorInstructionEndedAttempts, v1alpha1.CoordinatorInstructionEndedAttemptStatus{
		AttemptID: strings.Repeat("f", 64), SessionUID: "target-session", PodUID: "target-pod",
	})
	wantInvalid(t, k8s.Status().Update(c, over), "4")
	dup := get(t, s)
	dup.Status.CoordinatorInstructionEndedAttempts = append(dup.Status.CoordinatorInstructionEndedAttempts, dup.Status.CoordinatorInstructionEndedAttempts[0])
	wantInvalid(t, k8s.Status().Update(c, dup), "uplicate")
	badID := get(t, s)
	badID.Status.CoordinatorInstructionAttempt.AttemptID = "not-an-attempt"
	wantInvalid(t, k8s.Status().Update(c, badID), "attemptID")
}

// TestCoordinatorInstructionOptInImmutableAndDefaultOff exercises the generated
// CRD's default-off storage and immutable enrollment through the API server.
func TestCoordinatorInstructionOptInImmutableAndDefaultOff(t *testing.T) {
	created := taskSession()
	if err := k8s.Create(ctx(t), created); err != nil {
		t.Fatal(err)
	}
	if get(t, created).Spec.CoordinatorInstructions {
		t.Fatal("omitted opt-in was stored as enabled")
	}
	legacy := get(t, created)
	legacy.Spec.OperatingMode = v1alpha1.OperatingModeSuspended
	if err := k8s.Update(ctx(t), legacy); err != nil {
		t.Fatal(err)
	}
	if got := get(t, created); got.Spec.CoordinatorInstructions || got.Spec.OperatingMode != v1alpha1.OperatingModeSuspended {
		t.Fatalf("legacy update changed opt-in or mode: %+v", got.Spec)
	}
	enabled := get(t, created)
	enabled.Spec.CoordinatorInstructions = true
	wantInvalid(t, k8s.Update(ctx(t), enabled), "coordinator instruction opt-in is immutable")

	opted := taskSession()
	opted.Spec.CoordinatorInstructions = true
	if err := k8s.Create(ctx(t), opted); err != nil {
		t.Fatal(err)
	}
	if !get(t, opted).Spec.CoordinatorInstructions {
		t.Fatal("explicit opt-in was not stored")
	}
	cleared := get(t, opted)
	cleared.Spec.CoordinatorInstructions = false
	wantInvalid(t, k8s.Update(ctx(t), cleared), "coordinator instruction opt-in is immutable")
	kept := get(t, opted)
	kept.Spec.OperatingMode = v1alpha1.OperatingModeSuspended
	if err := k8s.Update(ctx(t), kept); err != nil {
		t.Fatal(err)
	}
	if got := get(t, opted); !got.Spec.CoordinatorInstructions || got.Spec.OperatingMode != v1alpha1.OperatingModeSuspended {
		t.Fatalf("allowed update did not keep the opt-in: %+v", got.Spec)
	}
}

func TestInstructionPublisherImmutableAndDefaultOff(t *testing.T) {
	s := taskSession()
	if err := k8s.Create(ctx(t), s); err != nil {
		t.Fatal(err)
	}
	if get(t, s).Spec.CoordinatorInstructionPublisher {
		t.Fatal("publisher default enabled")
	}
	changed := get(t, s)
	changed.Spec.CoordinatorInstructionPublisher = true
	wantInvalid(t, k8s.Update(ctx(t), changed), "coordinator instruction publisher selection is immutable")
	fresh := taskSession()
	fresh.Spec.CoordinatorInstructionPublisher = true
	if err := k8s.Create(ctx(t), fresh); err != nil {
		t.Fatal(err)
	}
	changed = get(t, fresh)
	changed.Spec.CoordinatorInstructionPublisher = false
	wantInvalid(t, k8s.Update(ctx(t), changed), "coordinator instruction publisher selection is immutable")
	kept := get(t, fresh)
	kept.Spec.OperatingMode = v1alpha1.OperatingModeSuspended
	if err := k8s.Update(ctx(t), kept); err != nil {
		t.Fatal(err)
	}
	if !get(t, fresh).Spec.CoordinatorInstructionPublisher {
		t.Fatal("lifecycle update lost publisher selection")
	}
}

// DESIGN-064 6.6: MaxLength bounds the CEL input; bytes() also bounds UTF-8
// storage, since OpenAPI maxLength alone counts Unicode code points.
func TestSummonOutcomeNoteByteValidation(t *testing.T) {
	for _, tc := range []struct {
		name, note string
		valid      bool
	}{
		{"ascii-limit", strings.Repeat("a", 1024), true},
		{"ascii-over", strings.Repeat("a", 1025), false},
		{"utf8-limit", strings.Repeat("é", 512), true},
		{"utf8-over", strings.Repeat("é", 512) + "a", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := taskSession()
			if err := k8s.Create(ctx(t), s); err != nil {
				t.Fatal(err)
			}
			s.Status.Outcome = &v1alpha1.OutcomeStatus{State: v1alpha1.OutcomeDone, Note: tc.note}
			err := k8s.Status().Update(ctx(t), s)
			if tc.valid {
				if err != nil {
					t.Fatal(err)
				}
				if got := get(t, s).Status.Outcome; got == nil || got.Note != tc.note {
					t.Fatal("note did not round trip")
				}
			} else {
				wantInvalid(t, err, "note")
			}
		})
	}
}

// OP801: the complete filing schema, including OP802's later transition.
// Each CEL rule has an accepting and refusing write against the installed CRD.
func TestSummonFiledForRules(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*v1alpha1.AgentSession)
		want   string
	}{
		{"platform-filing", func(*v1alpha1.AgentSession) {}, ""},
		{"ordinary-escalation", func(s *v1alpha1.AgentSession) { s.Spec.Summon.FiledFor = nil; s.Spec.Summon.DispatchID = "caller-id" }, ""},
		{"wrong-lane", func(s *v1alpha1.AgentSession) { s.Spec.Lane = v1alpha1.LaneUpgrade }, "filedFor is a keyless remote escalation"},
		{"task", func(s *v1alpha1.AgentSession) { s.Spec.Mode = v1alpha1.ModeTask; s.Spec.Prompt = "task" }, "filedFor is a keyless remote escalation"},
		{"caller-key", func(s *v1alpha1.AgentSession) { s.Spec.IdempotencyKey = "alert-key" }, "filedFor is a keyless remote escalation"},
		{"wrong-id", func(s *v1alpha1.AgentSession) { s.Spec.Summon.DispatchID = "filing:other" }, "filedFor is a keyless remote escalation"},
		{"no-filed-for", func(s *v1alpha1.AgentSession) { s.Spec.Summon.FiledFor = nil }, "a filing dispatchID requires filedFor"},
		{"name-bound", func(s *v1alpha1.AgentSession) { s.Spec.Summon.FiledFor.Name = strings.Repeat("a", 63) }, ""},
		{"name-too-long", func(s *v1alpha1.AgentSession) { s.Spec.Summon.FiledFor.Name = strings.Repeat("a", 64) }, "Too long"},
		{"name-empty", func(s *v1alpha1.AgentSession) { s.Spec.Summon.FiledFor.Name = "" }, "filedFor.name"},
		{"name-invalid", func(s *v1alpha1.AgentSession) { s.Spec.Summon.FiledFor.Name = "bad.name" }, "filedFor.name"},
		{"uid-too-long", func(s *v1alpha1.AgentSession) {
			s.Spec.Summon.FiledFor.UID = strings.Repeat("u", 37)
			s.Spec.Summon.DispatchID = "filing:" + s.Spec.Summon.FiledFor.UID
		}, "Too long"},
		{"uid-empty", func(s *v1alpha1.AgentSession) { s.Spec.Summon.FiledFor.UID = ""; s.Spec.Summon.DispatchID = "filing:" }, "filedFor.uid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := summonedRemote()
			s.Spec.IdempotencyKey = ""
			s.Spec.Summon.FiledFor = &v1alpha1.SummonFiledFor{Name: "rem-test", UID: "00000000-0000-0000-0000-000000000001"}
			s.Spec.Summon.DispatchID = "filing:" + s.Spec.Summon.FiledFor.UID
			tc.change(s)
			want := s.Spec.Summon.DeepCopy()
			err := k8s.Create(ctx(t), s)
			if tc.want != "" {
				wantInvalid(t, err, tc.want)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !apiequality.Semantic.DeepEqual(get(t, s).Spec.Summon, want) {
				t.Fatal("CRD pruned the filing identity")
			}
		})
	}
}

func TestSummonFilingStatusRules(t *testing.T) {
	at := metav1.NewTime(time.Date(2026, 11, 14, 5, 0, 0, 0, time.UTC))
	later := metav1.NewTime(at.Add(time.Minute))
	none := func(*v1alpha1.SummonStatus) {}
	pending := func(st *v1alpha1.SummonStatus) {
		st.Escalation = &v1alpha1.SummonEscalationStatus{State: v1alpha1.SummonEscalationPending, Name: "esc-rem-test"}
	}
	charged := func(st *v1alpha1.SummonStatus) { pending(st); st.Escalation.ChargedAt = &at }
	filed := func(st *v1alpha1.SummonStatus) {
		charged(st)
		st.Escalation.State = v1alpha1.SummonEscalationFiled
		st.Escalation.UID = "00000000-0000-0000-0000-000000000002"
	}
	abandoned := func(st *v1alpha1.SummonStatus) {
		pending(st)
		st.Escalation.State = v1alpha1.SummonEscalationAbandoned
		st.Escalation.Reason = "not-filed"
		st.Pages = []v1alpha1.SummonPage{{Event: v1alpha1.PageEscalationAbandoned, At: at}}
	}
	for _, tc := range []struct {
		name          string
		first, second func(*v1alpha1.SummonStatus)
		want          string
	}{
		{"pending-with-close", none, pending, ""},
		{"pending-without-close", none, func(st *v1alpha1.SummonStatus) { pending(st); st.Closed = nil }, "an escalation filing requires a closed record"},
		{"record-kept", pending, none, ""},
		{"record-removed", pending, func(st *v1alpha1.SummonStatus) { st.Escalation = nil }, "the escalation filing cannot be removed"},
		{"charge-recorded", pending, charged, ""},
		{"charge-kept", charged, none, ""},
		{"charge-removed", charged, func(st *v1alpha1.SummonStatus) { st.Escalation.ChargedAt = nil }, "chargedAt is set once and never changes"},
		{"charge-changed", charged, func(st *v1alpha1.SummonStatus) { st.Escalation.ChargedAt = &later }, "chargedAt is set once and never changes"},
		{"filed", charged, filed, ""},
		{"filed-kept", filed, none, ""},
		{"filed-changed", filed, func(st *v1alpha1.SummonStatus) { st.Escalation.Name = "another-child" }, "a filing never changes once it is not Pending"},
		{"filed-back-to-pending", filed, charged, "a filing never changes once it is not Pending"},
		{"filed-no-uid", pending, func(st *v1alpha1.SummonStatus) { filed(st); st.Escalation.UID = "" }, "a filing UID is present exactly when Filed"},
		{"pending-uid", pending, func(st *v1alpha1.SummonStatus) { st.Escalation.UID = "child" }, "a filing UID is present exactly when Filed"},
		{"filed-no-charge", pending, func(st *v1alpha1.SummonStatus) { filed(st); st.Escalation.ChargedAt = nil }, "a Filed escalation requires chargedAt"},
		{"abandoned", pending, abandoned, ""},
		{"abandoned-kept", abandoned, none, ""},
		{"abandoned-changed", abandoned, func(st *v1alpha1.SummonStatus) { st.Escalation.Reason = "entry-full" }, "a filing never changes once it is not Pending"},
		{"abandoned-no-reason", pending, func(st *v1alpha1.SummonStatus) { abandoned(st); st.Escalation.Reason = "" }, "an Abandoned filing requires a reason"},
		{"pending-reason", pending, func(st *v1alpha1.SummonStatus) { st.Escalation.Reason = "entry-full" }, ""},
		{"pending-child-invalid", pending, func(st *v1alpha1.SummonStatus) { st.Escalation.Reason = "child-invalid" }, ""},
		{"pending-create-refused", pending, func(st *v1alpha1.SummonStatus) { st.Escalation.Reason = "create-refused" }, ""},
		{"pending-unknown-reason", pending, func(st *v1alpha1.SummonStatus) { st.Escalation.Reason = "unknown" }, "Unsupported value"},
		{"pending-not-filed", pending, func(st *v1alpha1.SummonStatus) { st.Escalation.Reason = "not-filed" }, "a Pending filing's reason is never not-filed"},
		{"filed-reason", pending, func(st *v1alpha1.SummonStatus) { filed(st); st.Escalation.Reason = "entry-full" }, "a Filed filing has no reason"},
		{"abandoned-no-page", pending, func(st *v1alpha1.SummonStatus) { abandoned(st); st.Pages = nil }, "pages hold escalation-abandoned exactly when the filing is Abandoned"},
		{"page-not-abandoned", pending, func(st *v1alpha1.SummonStatus) {
			st.Pages = []v1alpha1.SummonPage{{Event: v1alpha1.PageEscalationAbandoned, At: at}}
		}, "pages hold escalation-abandoned exactly when the filing is Abandoned"},
		{"pending-page", pending, func(st *v1alpha1.SummonStatus) {
			st.Pages = []v1alpha1.SummonPage{{Event: v1alpha1.PageEscalationPending, At: at}}
		}, ""},
		{"pending-page-duplicate", pending, func(st *v1alpha1.SummonStatus) {
			st.Pages = []v1alpha1.SummonPage{{Event: v1alpha1.PageEscalationPending, At: at}, {Event: v1alpha1.PageEscalationPending, At: later}}
		}, "pages hold at most one escalation-pending"},
		{"abandoned-page-duplicate", pending, func(st *v1alpha1.SummonStatus) {
			abandoned(st)
			st.Pages = append(st.Pages, v1alpha1.SummonPage{Event: v1alpha1.PageEscalationAbandoned, At: later})
		}, "pages hold at most one escalation-abandoned"},
		{"unknown-state", pending, func(st *v1alpha1.SummonStatus) { st.Escalation.State = "Blocked" }, "Unsupported value"},
		{"long-state", pending, func(st *v1alpha1.SummonStatus) {
			st.Escalation.State = v1alpha1.SummonEscalationState(strings.Repeat("s", 17))
		}, "Too long"},
		{"unknown-reason", pending, func(st *v1alpha1.SummonStatus) { abandoned(st); st.Escalation.Reason = "secret-text" }, "Unsupported value"},
		{"long-reason", pending, func(st *v1alpha1.SummonStatus) {
			abandoned(st)
			st.Escalation.Reason = v1alpha1.SummonFilingReason(strings.Repeat("r", 33))
		}, "Too long"},
		{"long-uid", pending, func(st *v1alpha1.SummonStatus) { filed(st); st.Escalation.UID = strings.Repeat("u", 37) }, "Too long"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := summonedTask()
			if err := k8s.Create(ctx(t), s); err != nil {
				t.Fatal(err)
			}
			s.Status.Summon = &v1alpha1.SummonStatus{Closed: &v1alpha1.SummonClosedStatus{At: at, Source: "report", Reason: "escalate"}}
			tc.first(s.Status.Summon)
			// The no-close negative starts without a close so the existing close
			// immutability rule does not hide the filing rule under test.
			if tc.name == "pending-without-close" {
				s.Status.Summon.Closed = nil
			}
			if err := k8s.Status().Update(ctx(t), s); err != nil {
				t.Fatal(err)
			}
			s = get(t, s)
			tc.second(s.Status.Summon)
			want := s.Status.Summon.DeepCopy()
			err := k8s.Status().Update(ctx(t), s)
			if tc.want != "" {
				wantInvalid(t, err, tc.want)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !apiequality.Semantic.DeepEqual(get(t, s).Status.Summon, want) {
				t.Fatal("CRD pruned the filing status")
			}
		})
	}
}

func TestSummonOutcomeStatusRoundTrip(t *testing.T) {
	s := summonedTask()
	if err := k8s.Create(ctx(t), s); err != nil {
		t.Fatal(err)
	}
	at := metav1.NewTime(time.Date(2026, 11, 12, 5, 30, 0, 0, time.UTC))
	s.Status.Outcome = &v1alpha1.OutcomeStatus{State: v1alpha1.OutcomeEscalated, Note: "unreported: agent-failed", At: &at}
	s.Status.Summon = &v1alpha1.SummonStatus{
		Closed:     &v1alpha1.SummonClosedStatus{At: at, Source: "unreported", Reason: "agent-failed"},
		Escalation: &v1alpha1.SummonEscalationStatus{State: "Pending", Name: "esc-" + s.Name},
	}
	if err := k8s.Status().Update(ctx(t), s); err != nil {
		t.Fatal(err)
	}
	got := get(t, s)
	if !apiequality.Semantic.DeepEqual(got.Status.Summon, s.Status.Summon) || !apiequality.Semantic.DeepEqual(got.Status.Outcome, s.Status.Outcome) {
		t.Fatal("CRD pruned the atomic terminal record")
	}
}

// OP777 (DESIGN-064 5.9): status.summon.admittedAt is set once and never
// changes, and the summon record that holds it cannot be removed. Each case
// is one status write on a session whose admittedAt is already set.
func TestSummonAdmittedAtIsSetOnce(t *testing.T) {
	admitted := metav1.NewTime(time.Date(2026, 11, 12, 15, 0, 0, 0, time.UTC))
	later := metav1.NewTime(admitted.Add(time.Minute))
	for _, tc := range []struct {
		name  string
		edit  func(*v1alpha1.AgentSessionStatus)
		valid bool
	}{
		{"unchanged", func(st *v1alpha1.AgentSessionStatus) {
			st.Outcome = &v1alpha1.OutcomeStatus{State: v1alpha1.OutcomeRunning}
		}, true},
		{"changed", func(st *v1alpha1.AgentSessionStatus) { st.Summon.AdmittedAt = &later }, false},
		{"removed", func(st *v1alpha1.AgentSessionStatus) { st.Summon.AdmittedAt = nil }, false},
		{"summon-removed", func(st *v1alpha1.AgentSessionStatus) { st.Summon = nil }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := summonedTask()
			if err := k8s.Create(ctx(t), s); err != nil {
				t.Fatal(err)
			}
			// The first write sets it: an absent admittedAt may be set.
			s.Status.Summon = &v1alpha1.SummonStatus{AdmittedAt: &admitted}
			if err := k8s.Status().Update(ctx(t), s); err != nil {
				t.Fatalf("setting admittedAt the first time: %v", err)
			}
			s = get(t, s)
			tc.edit(&s.Status)
			err := k8s.Status().Update(ctx(t), s)
			switch {
			case tc.valid && err != nil:
				t.Fatal(err)
			case tc.valid:
				if got := get(t, s).Status.Summon; got == nil || got.AdmittedAt == nil || !got.AdmittedAt.Equal(&admitted) {
					t.Fatalf("admittedAt did not round trip: %+v", got)
				}
			case tc.name == "summon-removed":
				wantInvalid(t, err, "the summon record cannot be removed")
			default:
				wantInvalid(t, err, "admittedAt is set once and never changes")
			}
		})
	}
}

// OP798 (DESIGN-064 5.9): a close record's at, source and reason are set once.
// Each refusal changes only one field; the API must retain the original record.
func TestSummonClosedRecordIsSetOnce(t *testing.T) {
	at := metav1.NewTime(time.Date(2026, 11, 14, 4, 0, 0, 0, time.UTC))
	initial := &v1alpha1.SummonClosedStatus{At: at, Source: "unreported", Reason: "never-started"}
	closed := func(st *v1alpha1.SummonStatus) { st.Closed = initial.DeepCopy() }
	none := func(*v1alpha1.SummonStatus) {}
	for _, tc := range []struct {
		name          string
		first, second func(*v1alpha1.SummonStatus)
		want          string
	}{
		{"first-set", none, closed, ""},
		{"unchanged", closed, none, ""},
		{"released-to-true", closed, func(st *v1alpha1.SummonStatus) { st.Closed.Released = true }, ""},
		{"at-changed", closed, func(st *v1alpha1.SummonStatus) { st.Closed.At = metav1.NewTime(at.Add(time.Minute)) }, "the close time never changes"},
		{"source-changed", closed, func(st *v1alpha1.SummonStatus) { st.Closed.Source = "report" }, "the close source never changes"},
		{"reason-changed", closed, func(st *v1alpha1.SummonStatus) { st.Closed.Reason = "agent-failed" }, "the close reason never changes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := summonedTask()
			if err := k8s.Create(ctx(t), s); err != nil {
				t.Fatal(err)
			}
			s.Status.Summon = &v1alpha1.SummonStatus{}
			tc.first(s.Status.Summon)
			if err := k8s.Status().Update(ctx(t), s); err != nil {
				t.Fatalf("first write: %v", err)
			}
			s = get(t, s)
			tc.second(s.Status.Summon)
			want := s.Status.Summon.Closed.DeepCopy()
			err := k8s.Status().Update(ctx(t), s)
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else {
				wantInvalid(t, err, tc.want)
				want = initial
			}
			if got := get(t, s).Status.Summon; got == nil || !apiequality.Semantic.DeepEqual(got.Closed, want) {
				t.Fatalf("stored close record = %+v, want %+v", got, want)
			}
		})
	}
}

// A typed false is omitted from JSON. Also prove an explicitly stored false
// can become true while the rest of the close record stays unchanged.
func TestSummonClosedExplicitFalseCanBeReleased(t *testing.T) {
	s := summonedTask()
	if err := k8s.Create(ctx(t), s); err != nil {
		t.Fatal(err)
	}
	patch := []byte(`{"status":{"summon":{"closed":{"at":"2026-11-14T04:00:00Z","source":"unreported","reason":"never-started","released":false}}}}`)
	if err := k8s.Status().Patch(ctx(t), s, client.RawPatch(types.MergePatchType, patch)); err != nil {
		t.Fatalf("first close with explicit false: %v", err)
	}
	s = get(t, s)
	s.Status.Summon.Closed.Released = true
	want := s.Status.Summon.Closed.DeepCopy()
	if err := k8s.Status().Update(ctx(t), s); err != nil {
		t.Fatalf("release: %v", err)
	}
	if got := get(t, s).Status.Summon; got == nil || !apiequality.Semantic.DeepEqual(got.Closed, want) {
		t.Fatalf("released close record = %+v, want %+v", got, want)
	}
}

// OP777: status.summon.closed.released may go from absent or false to true,
// never back, and the closed record that holds it cannot be removed.
func TestSummonClosedReleasedIsNeverReversed(t *testing.T) {
	at := metav1.NewTime(time.Date(2026, 11, 12, 15, 0, 0, 0, time.UTC))
	for _, tc := range []struct {
		name          string
		first, second func(*v1alpha1.SummonStatus)
		want          string
	}{
		{"absent-to-true", func(*v1alpha1.SummonStatus) {}, func(st *v1alpha1.SummonStatus) { st.Closed.Released = true }, ""},
		{"true-to-false", func(st *v1alpha1.SummonStatus) { st.Closed.Released = true }, func(st *v1alpha1.SummonStatus) { st.Closed.Released = false }, "released is never reversed"},
		{"true-closed-removed", func(st *v1alpha1.SummonStatus) { st.Closed.Released = true }, func(st *v1alpha1.SummonStatus) { st.Closed = nil }, "the closed record cannot be removed"},
		{"true-stays-true", func(st *v1alpha1.SummonStatus) { st.Closed.Released = true }, func(*v1alpha1.SummonStatus) {}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := summonedTask()
			if err := k8s.Create(ctx(t), s); err != nil {
				t.Fatal(err)
			}
			s.Status.Outcome = &v1alpha1.OutcomeStatus{State: v1alpha1.OutcomeFailed, Note: "unreported: never-started", At: &at}
			s.Status.Summon = &v1alpha1.SummonStatus{Closed: &v1alpha1.SummonClosedStatus{At: at, Source: "unreported", Reason: "never-started"}}
			tc.first(s.Status.Summon)
			if err := k8s.Status().Update(ctx(t), s); err != nil {
				t.Fatalf("first write: %v", err)
			}
			s = get(t, s)
			tc.second(s.Status.Summon)
			err := k8s.Status().Update(ctx(t), s)
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				if got := get(t, s).Status.Summon; got == nil || got.Closed == nil || !got.Closed.Released {
					t.Fatalf("released did not round trip: %+v", got)
				}
				return
			}
			wantInvalid(t, err, tc.want)
		})
	}
}

// S1: nested transition rules must also survive removal of the optional
// status object. Deliberately omit privateHistory and every other root guard.
func TestSummonCannotEraseWholeStatus(t *testing.T) {
	for _, record := range []string{"admitted-only", "released-only"} {
		for _, patch := range []struct {
			name string
			kind types.PatchType
			body string
		}{
			{"remove", types.JSONPatchType, `[{"op":"remove","path":"/status"}]`},
			{"null", types.MergePatchType, `{"status":null}`},
		} {
			t.Run(record+"/"+patch.name, func(t *testing.T) {
				s := summonedTask()
				if err := k8s.Create(ctx(t), s); err != nil {
					t.Fatal(err)
				}
				at := metav1.NewTime(time.Date(2026, 11, 12, 16, 0, 0, 0, time.UTC))
				s.Status.Summon = &v1alpha1.SummonStatus{}
				if record == "admitted-only" {
					s.Status.Summon.AdmittedAt = &at
				} else {
					s.Status.Summon.Closed = &v1alpha1.SummonClosedStatus{At: at, Source: "unreported", Reason: "not-charged", Released: true}
				}
				if err := k8s.Status().Update(ctx(t), s); err != nil {
					t.Fatal(err)
				}
				before := get(t, s)
				err := k8s.Status().Patch(ctx(t), s, client.RawPatch(patch.kind, []byte(patch.body)))
				if !apierrors.IsInvalid(err) {
					t.Errorf("whole-status %s accepted: %v", patch.name, err)
				}
				after := get(t, s)
				if !apiequality.Semantic.DeepEqual(before.Status, after.Status) {
					t.Fatal("refused write changed stored summon state")
				}
			})
		}
	}
}

// OP780 (DESIGN-064 5.9, F3): the remote executor latch. Each rule accepts
// the write it allows and refuses the one it forbids; the record itself and
// every field a rule reads stay under their bounds.
func TestSummonExecutorLatchRules(t *testing.T) {
	attempt := func(st *v1alpha1.SummonStatus) {
		st.Executor = &v1alpha1.SummonExecutorStatus{Attempted: true, Intent: "intent-1"}
	}
	for _, tc := range []struct {
		name          string
		first, second func(*v1alpha1.SummonStatus)
		want          string
	}{
		// An attempt is never reversed.
		{"attempt-recorded", func(*v1alpha1.SummonStatus) {}, attempt, ""},
		{"attempt-kept", attempt, func(st *v1alpha1.SummonStatus) { st.Executor.PodUID = "pod-uid-1" }, ""},
		{"attempt-reversed", attempt, func(st *v1alpha1.SummonStatus) { st.Executor.Attempted = false }, "an executor attempt is never reversed"},
		// The intent never changes.
		{"intent-changed", attempt, func(st *v1alpha1.SummonStatus) { st.Executor.Intent = "intent-2" }, "the executor intent never changes"},
		// An attempt has one intent.
		{"attempt-without-intent", func(*v1alpha1.SummonStatus) {}, func(st *v1alpha1.SummonStatus) {
			st.Executor = &v1alpha1.SummonExecutorStatus{Attempted: true}
		}, "an executor attempt has one intent"},
		// podUID once set never changes or goes.
		{"pod-uid-changed", func(st *v1alpha1.SummonStatus) { attempt(st); st.Executor.PodUID = "pod-uid-1" },
			func(st *v1alpha1.SummonStatus) { st.Executor.PodUID = "pod-uid-2" }, "the recorded executor pod UID never changes or goes"},
		{"pod-uid-removed", func(st *v1alpha1.SummonStatus) { attempt(st); st.Executor.PodUID = "pod-uid-1" },
			func(st *v1alpha1.SummonStatus) { st.Executor.PodUID = "" }, "the recorded executor pod UID never changes or goes"},
		{"pod-uid-without-attempt", func(*v1alpha1.SummonStatus) {}, func(st *v1alpha1.SummonStatus) {
			st.Executor = &v1alpha1.SummonExecutorStatus{Intent: "intent-1", PodUID: "pod-uid-1"}
		}, "an executor pod is recorded only for an attempt"},
		// The known non-attempt: only an attempt with no recorded pod, and it
		// may be cleared again (the one re-arm).
		{"not-created-marked", attempt, func(st *v1alpha1.SummonStatus) { st.Executor.NotCreated = true }, ""},
		{"not-created-cleared", func(st *v1alpha1.SummonStatus) { attempt(st); st.Executor.NotCreated = true },
			func(st *v1alpha1.SummonStatus) { st.Executor.NotCreated = false }, ""},
		{"not-created-with-pod", func(st *v1alpha1.SummonStatus) { attempt(st); st.Executor.PodUID = "pod-uid-1" },
			func(st *v1alpha1.SummonStatus) { st.Executor.NotCreated = true }, "only an attempt with no recorded pod can be marked not created"},
		{"not-created-without-attempt", func(*v1alpha1.SummonStatus) {}, func(st *v1alpha1.SummonStatus) {
			st.Executor = &v1alpha1.SummonExecutorStatus{NotCreated: true}
		}, "only an attempt with no recorded pod can be marked not created"},
		// The latch is never removed.
		{"latch-removed", attempt, func(st *v1alpha1.SummonStatus) { st.Executor = nil }, "the executor latch cannot be removed"},
		// Bounds: every string a rule reads has a MaxLength.
		{"intent-too-long", func(*v1alpha1.SummonStatus) {}, func(st *v1alpha1.SummonStatus) {
			st.Executor = &v1alpha1.SummonExecutorStatus{Attempted: true, Intent: strings.Repeat("i", 129)}
		}, "Too long"},
		{"pod-uid-too-long", attempt, func(st *v1alpha1.SummonStatus) { st.Executor.PodUID = strings.Repeat("p", 129) }, "Too long"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := summonedRemote()
			if err := k8s.Create(ctx(t), s); err != nil {
				t.Fatal(err)
			}
			at := metav1.NewTime(time.Date(2026, 11, 12, 15, 0, 0, 0, time.UTC))
			s.Status.Summon = &v1alpha1.SummonStatus{AdmittedAt: &at}
			tc.first(s.Status.Summon)
			if err := k8s.Status().Update(ctx(t), s); err != nil {
				t.Fatalf("first write: %v", err)
			}
			s = get(t, s)
			tc.second(s.Status.Summon)
			want := s.Status.Summon.Executor.DeepCopy()
			err := k8s.Status().Update(ctx(t), s)
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				if got := get(t, s).Status.Summon; got == nil || !apiequality.Semantic.DeepEqual(got.Executor, want) {
					t.Fatalf("the executor latch did not round trip: %+v, want %+v", got, want)
				}
				return
			}
			wantInvalid(t, err, tc.want)
		})
	}
}

// Story 794 (DESIGN-064 6.10; coordinator rulings O2 and O3 on item 745,
// not rulings by Tom): status.summon.registration. Each field is set once
// and never changes or goes; the record is never removed; the result and its
// time come together; a reason comes exactly with unavailable; and pages[]
// holds escalation-started exactly when the result is set, both ways. Each
// rule accepts the write it allows and refuses the one it forbids.
func TestSummonRegistrationRules(t *testing.T) {
	t0 := time.Date(2026, 11, 13, 9, 0, 0, 0, time.UTC)
	seenAt, settledAt := metav1.NewTime(t0.Add(time.Minute)), metav1.NewTime(t0.Add(6*time.Minute))
	otherAt := metav1.NewTime(t0.Add(7 * time.Minute))
	started := v1alpha1.SummonPage{Event: v1alpha1.PageEscalationStarted, At: settledAt}
	seen := func(st *v1alpha1.SummonStatus) {
		st.Registration = &v1alpha1.SummonRegistrationStatus{AgentSeenAt: &seenAt}
	}
	registered := func(st *v1alpha1.SummonStatus) {
		st.Registration = &v1alpha1.SummonRegistrationStatus{Result: v1alpha1.RegistrationRegistered, At: &settledAt}
		st.Pages = append(st.Pages, started)
	}
	unavailable := func(st *v1alpha1.SummonStatus) {
		seen(st)
		st.Registration.Result, st.Registration.Reason, st.Registration.At = v1alpha1.RegistrationUnavailable, v1alpha1.RegistrationReasonOffline, &settledAt
		st.Pages = append(st.Pages, started)
	}
	none := func(*v1alpha1.SummonStatus) {}
	const (
		removed  = "the registration record cannot be removed"
		seenOnce = "agentSeenAt is set once and never changes"
		result   = "the registration result is set once and never changes"
		reason   = "the registration reason is set once and never changes"
		atOnce   = "the registration time is set once and never changes"
		together = "the registration result and its time are set together"
		exactly  = "a registration reason is set exactly when the result is unavailable"
		pages    = "pages hold escalation-started exactly when the registration has a result"
		oneEvent = "pages hold at most one escalation-started"
	)
	for _, tc := range []struct {
		name          string
		first, second func(*v1alpha1.SummonStatus)
		want          string
	}{
		// agentSeenAt: set once, never changes or goes.
		{"seen-recorded", none, seen, ""},
		{"seen-changed", seen, func(st *v1alpha1.SummonStatus) { st.Registration.AgentSeenAt = &otherAt }, seenOnce},
		{"seen-removed", seen, func(st *v1alpha1.SummonStatus) { st.Registration.AgentSeenAt = nil }, seenOnce},
		// The record is never removed.
		{"record-kept", seen, func(st *v1alpha1.SummonStatus) {
			st.Pages = append(st.Pages, v1alpha1.SummonPage{Event: v1alpha1.PageEscalationReminder, At: otherAt})
		}, ""},
		{"record-removed", seen, func(st *v1alpha1.SummonStatus) { st.Registration = nil }, removed},
		// A settlement, with its event, in one write.
		{"registered-recorded", none, registered, ""},
		{"registered-after-seen", seen, func(st *v1alpha1.SummonStatus) {
			st.Registration.Result, st.Registration.At = v1alpha1.RegistrationRegistered, &settledAt
			st.Pages = append(st.Pages, started)
		}, ""},
		{"unavailable-recorded", none, unavailable, ""},
		{"settled-record-removed", registered, func(st *v1alpha1.SummonStatus) { st.Registration = nil }, removed},
		// result and at: each set once, never changes or goes.
		{"result-changed", registered, func(st *v1alpha1.SummonStatus) {
			st.Registration.Result, st.Registration.Reason = v1alpha1.RegistrationUnavailable, v1alpha1.RegistrationReasonOffline
		}, result},
		{"result-removed", registered, func(st *v1alpha1.SummonStatus) { st.Registration.Result = "" }, result},
		{"at-changed", registered, func(st *v1alpha1.SummonStatus) { st.Registration.At = &otherAt }, atOnce},
		{"at-removed", registered, func(st *v1alpha1.SummonStatus) { st.Registration.At = nil }, atOnce},
		// reason: set once, never changes or goes.
		{"reason-changed", unavailable, func(st *v1alpha1.SummonStatus) { st.Registration.Reason = v1alpha1.RegistrationReasonStarting }, reason},
		{"reason-removed", unavailable, func(st *v1alpha1.SummonStatus) { st.Registration.Reason = "" }, reason},
		// result and at are set together.
		{"result-without-at", none, func(st *v1alpha1.SummonStatus) {
			registered(st)
			st.Registration.At = nil
		}, together},
		{"at-without-result", none, func(st *v1alpha1.SummonStatus) {
			st.Registration = &v1alpha1.SummonRegistrationStatus{At: &settledAt}
		}, together},
		// reason is set exactly when the result is unavailable.
		{"unavailable-without-reason", none, func(st *v1alpha1.SummonStatus) {
			unavailable(st)
			st.Registration.Reason = ""
		}, exactly},
		{"registered-with-reason", none, func(st *v1alpha1.SummonStatus) {
			registered(st)
			st.Registration.Reason = v1alpha1.RegistrationReasonOffline
		}, exactly},
		{"reason-without-result", seen, func(st *v1alpha1.SummonStatus) { st.Registration.Reason = v1alpha1.RegistrationReasonOffline }, exactly},
		// escalation-started exactly when the result is set, both ways.
		{"result-without-event", none, func(st *v1alpha1.SummonStatus) {
			st.Registration = &v1alpha1.SummonRegistrationStatus{Result: v1alpha1.RegistrationRegistered, At: &settledAt}
		}, pages},
		{"event-without-result", seen, func(st *v1alpha1.SummonStatus) { st.Pages = append(st.Pages, started) }, pages},
		{"event-without-record", none, func(st *v1alpha1.SummonStatus) { st.Pages = append(st.Pages, started) }, pages},
		{"event-removed", registered, func(st *v1alpha1.SummonStatus) { st.Pages = nil }, pages},
		{"other-events-without-result", none, func(st *v1alpha1.SummonStatus) {
			st.Pages = append(st.Pages, v1alpha1.SummonPage{Event: v1alpha1.PageEscalationHeld, At: seenAt})
		}, ""},
		// One escalation-started, never two (story 794 fix round 1, ruling 4,
		// PR 1132 comment 6856616130; not a ruling by Tom).
		{"one-event-beside-others", none, func(st *v1alpha1.SummonStatus) {
			st.Pages = append(st.Pages, v1alpha1.SummonPage{Event: v1alpha1.PageEscalationHeld, At: seenAt})
			registered(st)
			st.Pages = append(st.Pages, v1alpha1.SummonPage{Event: v1alpha1.PageEscalationReminder, At: otherAt})
		}, ""},
		{"second-event-appended", registered, func(st *v1alpha1.SummonStatus) {
			st.Pages = append(st.Pages, v1alpha1.SummonPage{Event: v1alpha1.PageEscalationStarted, At: otherAt})
		}, oneEvent},
		{"two-events-at-once", none, func(st *v1alpha1.SummonStatus) {
			registered(st)
			st.Pages = append(st.Pages, v1alpha1.SummonPage{Event: v1alpha1.PageEscalationStarted, At: otherAt})
		}, oneEvent},
		// The enums and their bounds.
		{"result-unknown", none, func(st *v1alpha1.SummonStatus) {
			registered(st)
			st.Registration.Result = "joined"
		}, "Unsupported value"},
		{"reason-unknown", none, func(st *v1alpha1.SummonStatus) {
			unavailable(st)
			st.Registration.Reason = "bridge-said-so"
		}, "Unsupported value"},
		{"reason-too-long", none, func(st *v1alpha1.SummonStatus) {
			unavailable(st)
			st.Registration.Reason = v1alpha1.SummonRegistrationReason(strings.Repeat("r", 33))
		}, "Too long"},
		{"result-too-long", none, func(st *v1alpha1.SummonStatus) {
			registered(st)
			st.Registration.Result = v1alpha1.SummonRegistrationResult(strings.Repeat("r", 17))
		}, "Too long"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := summonedRemote()
			if err := k8s.Create(ctx(t), s); err != nil {
				t.Fatal(err)
			}
			at := metav1.NewTime(t0)
			s.Status.Summon = &v1alpha1.SummonStatus{AdmittedAt: &at}
			tc.first(s.Status.Summon)
			if err := k8s.Status().Update(ctx(t), s); err != nil {
				t.Fatalf("first write: %v", err)
			}
			s = get(t, s)
			tc.second(s.Status.Summon)
			want := s.Status.Summon.DeepCopy()
			err := k8s.Status().Update(ctx(t), s)
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				if got := get(t, s).Status.Summon; !apiequality.Semantic.DeepEqual(got, want) {
					t.Fatalf("the registration did not round trip: %+v, want %+v", got, want)
				}
				return
			}
			wantInvalid(t, err, tc.want)
		})
	}
}

// TestTitleBounds is DESIGN-065 ruling 1: each bound accepts and refuses.
// spec.title does not change after create (ADR-027). Adding, changing and
// removing it are refused by TestSpecImmutableExceptOperatingModeAndLifecycle.
// The bounds on an update are TestTitleBoundsOnUpdate.
func TestTitleBounds(t *testing.T) {
	title96 := strings.Repeat("é", 48)
	title97 := strings.Repeat("é", 47) + "€"
	if len(title96) != 96 || utf8.RuneCountInString(title96) != 48 {
		t.Fatalf("96-byte fixture is %d bytes and %d runes", len(title96), utf8.RuneCountInString(title96))
	}
	if len(title97) != 97 || utf8.RuneCountInString(title97) != 48 {
		t.Fatalf("97-byte fixture is %d bytes and %d runes", len(title97), utf8.RuneCountInString(title97))
	}
	accept := []struct{ name, title string }{
		{"absent", ""},
		{"role text", "Main coordinator"},
		{"accented letter", "Café"},
		{"leading digit", "1a"},
		{"hyphen later", "Main-coordinator"},
		{"semicolon in the middle", "a;b"},
		{"48 characters", strings.Repeat("a", 48)},
		{"96 bytes", title96},
	}
	for _, c := range accept {
		t.Run("accept "+c.name, func(t *testing.T) {
			var sent any
			if c.name != "absent" {
				sent = c.title
			}
			got := createTitle(t, sent)
			if got.Spec.Title != c.title {
				t.Fatalf("stored %q", got.Spec.Title)
			}
		})
	}
	cjk144 := strings.Repeat("\u4e00", 48)
	euro48 := strings.Repeat("€", 48)
	if len(cjk144) != 144 || utf8.RuneCountInString(cjk144) != 48 || len(euro48) != 144 {
		t.Fatalf("144-byte fixtures are %d and %d bytes", len(cjk144), len(euro48))
	}
	refuse := []struct{ name, title, want string }{
		{"empty", "", "spec.title"},
		{"49 characters", strings.Repeat("a", 49), "spec.title"},
		{"97 bytes", title97, "at most 96 bytes"},
		{"144 bytes", cjk144, "at most 96 bytes"},
		{"48 euros", euro48, "at most 96 bytes"},
		{"letter then combining mark", "e\u0301", "U+00A1"},
		{"wide character", "a测b", "U+00A1"},
		{"soft hyphen", "a\u00adb", "U+00AD"},
		{"bar", "|", "no bar"},
		{"bar in text", "a|b", "no bar"},
		{"trailing semicolon", "ab;", "semicolon"},
		{"backslash", "a\\b", "backslash"},
		{"control character", "a\u0007b", "no control"},
		{"tab", "a\tb", "letter or a digit"},
		{"newline", "a\nb", "letter or a digit"},
		{"no-break space", "a\u00a0b", "letter or a digit"},
		{"format character", "a\u200bb", "letter or a digit"},
		{"above U+FFFF", "a\U00010000", "nothing above U+FFFF"},
		{"leading hyphen", "-Main", "letter or a digit"},
		{"leading full stop", ".Main", "letter or a digit"},
		{"leading punctuation", "!Main", "letter or a digit"},
		{"leading symbol", "€Main", "letter or a digit"},
		{"leading space", " Main", "no leading or trailing space"},
		{"trailing space", "Main ", "no leading or trailing space"},
		{"double space", "Main  coordinator", "no leading or trailing space"},
	}
	for _, c := range refuse {
		t.Run("refuse "+c.name, func(t *testing.T) {
			wantInvalid(t, createTitleErr(t, c.title), c.want)
		})
	}

	s := remoteSession()
	if err := k8s.Create(ctx(t), s); err != nil {
		t.Fatal(err)
	}
	s.Status.RemoteControl = &v1alpha1.RemoteControlStatus{Title: "Opus | Main coordinator"}
	if err := k8s.Status().Update(ctx(t), s); err != nil {
		t.Fatal(err)
	}
	if got := get(t, s).Status.RemoteControl; got == nil || got.Title != "Opus | Main coordinator" {
		t.Fatalf("status title %+v", got)
	}
	got := get(t, s)
	got.Status.RemoteControl.Title = strings.Repeat("a", 128)
	if err := k8s.Status().Update(ctx(t), got); err != nil {
		t.Fatal(err)
	}
	got = get(t, s)
	got.Status.RemoteControl.Title = strings.Repeat("b", 129)
	wantInvalid(t, k8s.Status().Update(ctx(t), got), "status.remoteControl.title")
	got = get(t, s)
	got.Status.RemoteControl.Title = strings.Repeat("€", 43)
	if len(got.Status.RemoteControl.Title) != 129 {
		t.Fatalf("status byte fixture is %d bytes", len(got.Status.RemoteControl.Title))
	}
	wantInvalid(t, k8s.Status().Update(ctx(t), got), "at most 128 bytes")
}

// TestTitleBoundsOnUpdate refuses a title that breaks a bound. spec.title is
// also immutable, so the refusal may name that. Adding, changing and removing
// a valid title are TestSpecImmutableExceptOperatingModeAndLifecycle.
func TestTitleBoundsOnUpdate(t *testing.T) {
	title97 := strings.Repeat("é", 47) + "€"
	refuse := []struct {
		name string
		edit func(*v1alpha1.AgentSessionSpec)
		want string
	}{
		{"49 characters", func(s *v1alpha1.AgentSessionSpec) { s.Title = strings.Repeat("a", 49) }, "spec.title"},
		{"97 bytes", func(s *v1alpha1.AgentSessionSpec) { s.Title = title97 }, "at most 96 bytes"},
		{"bar", func(s *v1alpha1.AgentSessionSpec) { s.Title = "a|b" }, "no bar"},
		{"trailing semicolon", func(s *v1alpha1.AgentSessionSpec) { s.Title = "ab;" }, "semicolon"},
		{"backslash", func(s *v1alpha1.AgentSessionSpec) { s.Title = "a\\b" }, "backslash"},
		{"control character", func(s *v1alpha1.AgentSessionSpec) { s.Title = "a\u0007b" }, "no control"},
		{"leading space", func(s *v1alpha1.AgentSessionSpec) { s.Title = " Main" }, "no leading or trailing space"},
		{"change repo", func(s *v1alpha1.AgentSessionSpec) { s.Repo = "haynesnetwork" }, "spec.repo"},
		{"change model", func(s *v1alpha1.AgentSessionSpec) { s.Model = "claude-opus-5" }, "spec.model"},
	}
	for _, c := range refuse {
		t.Run(c.name, func(t *testing.T) {
			s := remoteSession()
			s.Spec.Title = "Main coordinator"
			if err := k8s.Create(ctx(t), s); err != nil {
				t.Fatal(err)
			}
			c.edit(&s.Spec)
			wantInvalid(t, k8s.Update(ctx(t), s), c.want)
		})
	}
}

// TestRemoteRenameStatusBounds is DESIGN-065 rule 8.8: providerTitle and
// rename accept their bounds and refuse past them, including the held
// reason quiet.
func TestRemoteRenameStatusBounds(t *testing.T) {
	s := remoteSession()
	if err := k8s.Create(ctx(t), s); err != nil {
		t.Fatal(err)
	}
	at := metav1.NewTime(time.Date(2026, 11, 13, 14, 2, 0, 0, time.UTC))
	set := func(rc v1alpha1.RemoteControlStatus) error {
		t.Helper()
		got := get(t, s)
		got.Status.RemoteControl = rc.DeepCopy()
		return k8s.Status().Update(ctx(t), got)
	}
	ok := v1alpha1.RemoteControlStatus{
		ProviderTitle: strings.Repeat("a", 128),
		Rename:        &v1alpha1.RemoteRenameStatus{State: "Held", Reason: "quiet", Since: &at, Attempts: 0},
	}
	if err := set(ok); err != nil {
		t.Fatal(err)
	}
	for _, reason := range []string{"state", "command-shadowed", "interrupted"} {
		rc := ok
		rc.Rename = &v1alpha1.RemoteRenameStatus{State: "Held", Reason: reason, Since: &at}
		if err := set(rc); err != nil {
			t.Fatalf("reason %s: %v", reason, err)
		}
	}
	for _, attempts := range []int32{0, 1, 2} {
		rc := ok
		rc.Rename = &v1alpha1.RemoteRenameStatus{State: "Applied", Reason: "confirmed", Attempts: attempts}
		if err := set(rc); err != nil {
			t.Fatalf("attempts %d: %v", attempts, err)
		}
	}
	long := ok
	long.ProviderTitle = strings.Repeat("a", 129)
	wantInvalid(t, set(long), "status.remoteControl.providerTitle")
	bytes129 := ok
	bytes129.ProviderTitle = strings.Repeat("€", 43)
	if len(bytes129.ProviderTitle) != 129 {
		t.Fatalf("byte fixture is %d", len(bytes129.ProviderTitle))
	}
	wantInvalid(t, set(bytes129), "at most 128 bytes")
	badState := ok
	badState.Rename = &v1alpha1.RemoteRenameStatus{State: "held", Reason: "quiet"}
	wantInvalid(t, set(badState), "status.remoteControl.rename.state")
	badReason := ok
	badReason.Rename = &v1alpha1.RemoteRenameStatus{State: "Held", Reason: "nope"}
	wantInvalid(t, set(badReason), "status.remoteControl.rename.reason")
	badAttempts := ok
	badAttempts.Rename = &v1alpha1.RemoteRenameStatus{State: "Held", Reason: "paced", Attempts: 3}
	wantInvalid(t, set(badAttempts), "status.remoteControl.rename.attempts")
}

func createTitle(t *testing.T, title any) *v1alpha1.AgentSession {
	t.Helper()
	n := name()
	if err := createTitleErrNamed(t, n, title); err != nil {
		t.Fatal(err)
	}
	got := &v1alpha1.AgentSession{}
	if err := k8s.Get(ctx(t), client.ObjectKey{Namespace: ns, Name: n}, got); err != nil {
		t.Fatal(err)
	}
	return got
}

func createTitleErr(t *testing.T, title any) error {
	t.Helper()
	return createTitleErrNamed(t, name(), title)
}

func createTitleErrNamed(t *testing.T, n string, title any) error {
	t.Helper()
	spec := map[string]any{
		"repo": "haynes-ops", "agent": "claude", "mode": "task",
		"model": "claude-opus-5-5", "prompt": "fix the typo",
	}
	if title != nil {
		spec["title"] = title
	}
	u := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
	u.SetGroupVersionKind(v1alpha1.GroupVersion.WithKind("AgentSession"))
	u.SetName(n)
	u.SetNamespace(ns)
	return k8s.Create(ctx(t), u)
}

// Story 795: optional, bounded pod evidence. No transition or cross-spec rule:
// an older heartbeat may omit it, and an operator may replace status.agent.
func TestAgentBriefDeliveryState(t *testing.T) {
	for _, tc := range []struct {
		name, raw, want string
		valid           bool
	}{
		{"pending", `"pending"`, "pending", true},
		{"launched", `"launched"`, "launched", true},
		{"unconfirmed", `"unconfirmed"`, "unconfirmed", true},
		{"not-launched", `"not-launched"`, "not-launched", true},
		{"absent", "", "", true},
		{"unknown", `"delivered"`, "", false},
		{"empty", `""`, "", false},
		{"too-long", `"unconfirmed-x"`, "", false},
		{"wrong-type", `7`, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := summonedRemote()
			s.Spec.Prompt = "Follow the runbook."
			if err := k8s.Create(ctx(t), s); err != nil {
				t.Fatal(err)
			}
			got := get(t, s)
			patch := `{"status":{"agent":{"status":"busy"`
			if tc.raw != "" {
				patch += `,"brief":` + tc.raw
			}
			patch += `}}}`
			err := k8s.Status().Patch(ctx(t), got, client.RawPatch(types.MergePatchType, []byte(patch)))
			if !tc.valid {
				wantInvalid(t, err, "status.agent.brief")
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(get(t, s).Status.Agent)
			if err != nil {
				t.Fatal(err)
			}
			var agent struct {
				Brief string `json:"brief"`
			}
			if err := json.Unmarshal(raw, &agent); err != nil {
				t.Fatal(err)
			}
			if agent.Brief != tc.want {
				t.Fatalf("stored brief=%q, want %q", agent.Brief, tc.want)
			}
			// Today's older agentd and operator updates may omit/remove the field.
			got = get(t, s)
			got.Status.Agent = &v1alpha1.AgentStatus{Status: "idle"}
			if err := k8s.Status().Update(ctx(t), got); err != nil {
				t.Fatalf("legacy heartbeat refused: %v", err)
			}
			got = get(t, s)
			got.Status.Agent = nil
			if err := k8s.Status().Update(ctx(t), got); err != nil {
				t.Fatalf("operator update refused: %v", err)
			}
		})
	}
}

func TestCodexHostMemorySchema(t *testing.T) {
	for _, tc := range []struct {
		name           string
		current, limit int64
		valid          bool
	}{
		{"known", 3 << 30, 4 << 30, true}, {"over budget", 5 << 30, 4 << 30, true}, {"negative use", -1, 4 << 30, false}, {"unlimited", 3, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := remoteSession()
			if err := k8s.Create(ctx(t), s); err != nil {
				t.Fatal(err)
			}
			s.Status.Agent = &v1alpha1.AgentStatus{CodexHostMemory: &v1alpha1.CodexHostMemoryStatus{CurrentBytes: tc.current, LimitBytes: tc.limit, ObservedAt: metav1.Now()}}
			err := k8s.Status().Update(ctx(t), s)
			if tc.valid {
				if err != nil {
					t.Fatal(err)
				}
				if get(t, s).Status.Agent.CodexHostMemory == nil {
					t.Fatal("sample pruned")
				}
			} else {
				wantInvalid(t, err, "codexHostMemory")
			}
		})
	}
}

func TestClaudeAuthHistorySchema(t *testing.T) {
	const at protocol.ClaudeAuthTimestamp = "2026-11-19T20:00:00.123456789Z"
	const maxGeneration = "18446744073709551615"
	valid := func() *protocol.ClaudeAuthHistory {
		keys := make([]protocol.ClaudeAuthRejectionKey, 63)
		for i := range keys {
			at := time.Date(2026, 11, 19, 20, 0, i, 123456789, time.UTC)
			keys[i] = protocol.ClaudeAuthRejectionKey{At: protocol.ClaudeAuthTimestamp(at.Format(time.RFC3339Nano)), Count: 1}
		}
		return &protocol.ClaudeAuthHistory{
			Version: 1, ObservationTiming: protocol.ClaudeAuthObservationTiming, ClockSkewUnknown: true,
			Launch: &protocol.ClaudeAuthLaunch{BootID: "012345abcdef", Source: "static-environment", CreatedAt: at},
			Generations: []protocol.ClaudeAuthGeneration{
				{AppliedGeneration: "9", ConfirmedAt: at},
				{AppliedGeneration: "18446744073709551614", ConfirmedAt: at, RejectionCount: 64},
				{AppliedGeneration: maxGeneration, ConfirmedAt: at, RejectionCount: 63, SeenRejections: keys,
					ErrorClass: protocol.ClaudeAuthErrorClass, FirstRejection: &protocol.ClaudeAuthTime{At: at, PrecisionNanos: 1}},
			},
		}
	}
	for _, tc := range []struct {
		name string
		edit func(*protocol.ClaudeAuthHistory)
		want string
	}{
		{"bounds", nil, ""},
		{"empty generations", func(h *protocol.ClaudeAuthHistory) { h.Generations = nil }, ""},
		{"version", func(h *protocol.ClaudeAuthHistory) { h.Version = 2 }, "version"},
		{"clock skew", func(h *protocol.ClaudeAuthHistory) { h.ClockSkewUnknown = false }, "clock skew must be unknown"},
		{"timing", func(h *protocol.ClaudeAuthHistory) { h.ObservationTiming = "wall-clock" }, "observationTiming"},
		{"source", func(h *protocol.ClaudeAuthHistory) { h.Launch.Source = "shell" }, "launch.source"},
		{"launch ID size", func(h *protocol.ClaudeAuthHistory) { h.Launch.BootID += "a" }, "launch.bootId"},
		{"launch ID format", func(h *protocol.ClaudeAuthHistory) { h.Launch.BootID = "012345abcdeg" }, "launch.bootId"},
		{"timestamp format", func(h *protocol.ClaudeAuthHistory) { h.Generations[0].ConfirmedAt = "2026-13-19T20:00:00Z" }, "confirmedAt"},
		{"timestamp size", func(h *protocol.ClaudeAuthHistory) { h.Generations[0].ConfirmedAt = "2026-11-19T20:00:00.1234567890Z" }, "confirmedAt"},
		{"generation cap", func(h *protocol.ClaudeAuthHistory) { h.Generations = append(h.Generations, h.Generations[2]) }, "generations"},
		{"generation order", func(h *protocol.ClaudeAuthHistory) { h.Generations[1].AppliedGeneration = "8" }, "applied generations must increase"},
		{"duplicate generation", func(h *protocol.ClaudeAuthHistory) { h.Generations[1].AppliedGeneration = "9" }, "applied generations must increase"},
		{"generation overflow", func(h *protocol.ClaudeAuthHistory) { h.Generations[2].AppliedGeneration = "18446744073709551616" }, "appliedGeneration"},
		{"generation zero", func(h *protocol.ClaudeAuthHistory) { h.Generations[0].AppliedGeneration = "0" }, "appliedGeneration"},
		{"error class", func(h *protocol.ClaudeAuthHistory) { h.Generations[2].ErrorClass = "raw-error" }, "errorClass"},
		{"precision below range", func(h *protocol.ClaudeAuthHistory) { h.Generations[2].FirstRejection.PrecisionNanos = 0 }, "precisionNanos"},
		{"precision above range", func(h *protocol.ClaudeAuthHistory) { h.Generations[2].FirstRejection.PrecisionNanos = 1000000001 }, "precisionNanos"},
		{"rejection count", func(h *protocol.ClaudeAuthHistory) { h.Generations[2].RejectionCount = 65 }, "rejectionCount"},
		{"key count too small", func(h *protocol.ClaudeAuthHistory) { h.Generations[2].SeenRejections[0].Count = 0 }, "seenRejections[0].count"},
		{"key count too large", func(h *protocol.ClaudeAuthHistory) { h.Generations[2].SeenRejections[0].Count = 64 }, "seenRejections[0].count"},
		{"key cap", func(h *protocol.ClaudeAuthHistory) {
			g := &h.Generations[2]
			g.SeenRejections = append(g.SeenRejections, g.SeenRejections[0])
		}, "seenRejections"},
		{"key total", func(h *protocol.ClaudeAuthHistory) { h.Generations[2].RejectionCount = 62 }, "rejection keys must account for the count until saturation"},
		{"saturation", func(h *protocol.ClaudeAuthHistory) { h.Generations[2].RejectionCount = 64 }, "rejection keys must account for the count until saturation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := taskSession()
			if err := k8s.Create(ctx(t), s); err != nil {
				t.Fatal(err)
			}
			h := valid()
			if tc.edit != nil {
				tc.edit(h)
			}
			s.Status.ClaudeAuthHistory = h
			err := k8s.Status().Update(ctx(t), s)
			if tc.want != "" {
				wantInvalid(t, err, tc.want)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if stored := get(t, s).Status.ClaudeAuthHistory; !apiequality.Semantic.DeepEqual(stored, h) {
				t.Fatal("history changed through the API round trip")
			}
		})
	}
}

func TestClaudeAuthHistoryReportedAtSchema(t *testing.T) {
	s := taskSession()
	if err := k8s.Create(ctx(t), s); err != nil {
		t.Fatal(err)
	}
	if stored := get(t, s).Status.ClaudeAuthHistoryReportedAt; stored != nil {
		t.Fatal("an unreported snapshot has a receipt time")
	}
	at := metav1.NewTime(time.Date(2026, 11, 19, 20, 0, 0, 0, time.UTC))
	s.Status.ClaudeAuthHistoryReportedAt = &at
	if err := k8s.Status().Update(ctx(t), s); err != nil {
		t.Fatal(err)
	}
	if stored := get(t, s).Status.ClaudeAuthHistoryReportedAt; !at.Equal(stored) {
		t.Fatal("snapshot receipt time did not round trip")
	}
	patch := client.RawPatch(types.MergePatchType, []byte(`{"status":{"claudeAuthHistoryReportedAt":"2026-13-19T20:00:00Z"}}`))
	wantInvalid(t, k8s.Status().Patch(ctx(t), s, patch), "claudeAuthHistoryReportedAt")
}

func TestClaudeLoginStateSchema(t *testing.T) {
	const at protocol.ClaudeAuthTimestamp = "2026-12-25T02:00:00.123456789Z"
	const later protocol.ClaudeAuthTimestamp = "2026-12-25T02:00:00.123456790Z"
	for _, tc := range []struct {
		name string
		edit func(*protocol.ClaudeLoginState) *protocol.ClaudeLoginState
		want string
	}{
		{"bounds", nil, ""},
		{"omitted", func(_ *protocol.ClaudeLoginState) *protocol.ClaudeLoginState { return nil }, ""},
		{"cleared rejection only", func(_ *protocol.ClaudeLoginState) *protocol.ClaudeLoginState {
			return &protocol.ClaudeLoginState{Rejection: &protocol.ClaudeLoginRejection{ObservedAt: at}}
		}, ""},
		{"empty", func(_ *protocol.ClaudeLoginState) *protocol.ClaudeLoginState {
			return &protocol.ClaudeLoginState{}
		}, "at least one login observation"},
		{"negative count", func(h *protocol.ClaudeLoginState) *protocol.ClaudeLoginState {
			h.Subagents.Answered = -1
			return h
		}, "answered"},
		{"count above cap", func(h *protocol.ClaudeLoginState) *protocol.ClaudeLoginState {
			h.Subagents.Stopped = 65
			return h
		}, "stopped"},
		{"requests above cap", func(h *protocol.ClaudeLoginState) *protocol.ClaudeLoginState {
			h.Subagents.RejectedRequests = 2049
			return h
		}, "rejectedRequests"},
		{"requests below incident count", func(h *protocol.ClaudeLoginState) *protocol.ClaudeLoginState {
			h.Subagents.RejectedRequests = 63
			return h
		}, "request counts must fit the record"},
		{"different state and kind totals", func(h *protocol.ClaudeLoginState) *protocol.ClaudeLoginState {
			h.Subagents.BeforeStart++
			return h
		}, "same bounded set"},
		{"no-id reported with known state", func(h *protocol.ClaudeLoginState) *protocol.ClaudeLoginState {
			h.Subagents.Interrupted--
			h.Subagents.NoID++
			return h
		}, "no-id results must be unknown"},
		{"new login time without stopped agents", func(h *protocol.ClaudeLoginState) *protocol.ClaudeLoginState {
			h.Subagents.Answered = h.Subagents.Stopped
			h.Subagents.Stopped = 0
			return h
		}, "a newer-login stop needs a stopped subagent"},
		{"new login beyond observation", func(h *protocol.ClaudeLoginState) *protocol.ClaudeLoginState {
			h.Subagents.StoppedAfterNewerLoginSince = later
			return h
		}, "a newer-login stop needs a stopped subagent"},
		{"rejection beyond observation", func(h *protocol.ClaudeLoginState) *protocol.ClaudeLoginState {
			h.Rejection.Since = later
			return h
		}, "rejection must precede or coincide"},
		{"unknown wake state", func(h *protocol.ClaudeLoginState) *protocol.ClaudeLoginState {
			h.Wake.State = "arbitrary data"
			return h
		}, "wake.state"},
		{"unknown hold outcome", func(h *protocol.ClaudeLoginState) *protocol.ClaudeLoginState {
			h.LastHold.Outcome = "arbitrary data"
			return h
		}, "lastHold.outcome"},
		{"missing observation time", func(h *protocol.ClaudeLoginState) *protocol.ClaudeLoginState {
			h.Wake.ObservedAt = ""
			return h
		}, "wake.observedAt"},
		{"timestamp outside calendar", func(h *protocol.ClaudeLoginState) *protocol.ClaudeLoginState {
			h.LastHold.ObservedAt = "2026-13-25T02:00:00Z"
			return h
		}, "lastHold.observedAt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := remoteSession()
			if err := k8s.Create(ctx(t), s); err != nil {
				t.Fatal(err)
			}
			h := &protocol.ClaudeLoginState{
				Subagents: &protocol.ClaudeLoginSubagents{
					ObservedAt: at, CoverageComplete: true, Stopped: 62, UnknownState: 2,
					Interrupted: 62, NoID: 2, RejectedRequests: 2048, StoppedAfterNewerLoginSince: at,
				},
				Rejection: &protocol.ClaudeLoginRejection{ObservedAt: at, Since: "2026-12-25T02:00:00Z"},
				Wake:      &protocol.ClaudeLoginWake{ObservedAt: at, State: protocol.ClaudeWakeUncertain},
				LastHold:  &protocol.ClaudeLoginHold{ObservedAt: at, Outcome: "window-ended-before-publication"},
			}
			if tc.edit != nil {
				h = tc.edit(h)
			}
			s.Status.ClaudeLoginState = h
			err := k8s.Status().Update(ctx(t), s)
			if tc.want != "" {
				wantInvalid(t, err, tc.want)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if stored := get(t, s).Status.ClaudeLoginState; !apiequality.Semantic.DeepEqual(stored, h) {
				t.Fatal("login state changed through the API round trip")
			}
		})
	}
}

const (
	codexStopOperationID = "62cd2664-1c33-4c7f-9d3a-048a5cdc25ae"
	nextCodexStopID      = "361ed2b6-808d-4e5f-9688-a99aba8316ef"
)

func codexStopFixture(t *testing.T) (*v1alpha1.AgentSession, *v1alpha1.CodexRemoteStopCapability, *v1alpha1.CodexRemoteStopStatus) {
	t.Helper()
	s := remoteSession()
	s.Spec.Agent, s.Spec.Model = v1alpha1.AgentCodex, "gpt-6.3-astra"
	return createCodexStopFixture(t, s)
}

func createCodexStopFixture(t *testing.T, s *v1alpha1.AgentSession) (*v1alpha1.AgentSession, *v1alpha1.CodexRemoteStopCapability, *v1alpha1.CodexRemoteStopStatus) {
	t.Helper()
	if err := k8s.Create(ctx(t), s); err != nil {
		t.Fatal(err)
	}
	at := metav1.NewTime(time.Date(2026, 12, 13, 1, 0, 0, 0, time.UTC))
	capability := &v1alpha1.CodexRemoteStopCapability{
		Version: 1, SessionUID: string(s.UID), PodUID: "executor-uid",
		HomeClaimName: "fixture.home", HomeClaimUID: "home-uid", NodeName: "fixture.node", NodeUID: "node-uid",
		AgentVersion: "dev", ImageID: "containerd://observed", ImageDigest: "registry.example:5000/team/agent@sha256:" + strings.Repeat("a", 64),
		VerifiedAt: at,
	}
	stop := &v1alpha1.CodexRemoteStopStatus{
		Version: 1, OperationID: codexStopOperationID, SessionUID: capability.SessionUID, PodUID: capability.PodUID,
		PodRole: v1alpha1.CodexRemoteStopExecutor, HomeClaimName: capability.HomeClaimName, HomeClaimUID: capability.HomeClaimUID,
		NodeName: capability.NodeName, NodeUID: capability.NodeUID, RecoveryImageDigest: capability.ImageDigest,
		StartedAt: at, LastAttemptAt: at, Phase: v1alpha1.CodexRemoteStopPending,
	}
	return s, capability, stop
}

func writeCodexStopStatus(t *testing.T, s *v1alpha1.AgentSession) {
	t.Helper()
	update := s.DeepCopy()
	if err := k8s.Status().Update(ctx(t), update); err != nil {
		t.Fatal(err)
	}
	s.ResourceVersion = update.ResourceVersion
	got := get(t, s)
	if !apiequality.Semantic.DeepEqual(s.Status, got.Status) {
		t.Fatalf("status differs after round trip: wrote %+v, read %+v", s.Status, got.Status)
	}
}

func commitCodexStop(stop *v1alpha1.CodexRemoteStopStatus, podUID string, result v1alpha1.RescueResult) {
	stop.Receipt = &v1alpha1.CodexRemoteStopReceipt{
		Version: 1, OperationID: stop.OperationID, SessionUID: stop.SessionUID, PodUID: podUID,
	}
	stop.Rescue = &v1alpha1.CodexRemoteStopRescue{PodUID: podUID, Generation: 1, Stamp: "20261213-0100", Result: string(result)}
	stop.RemovalCommittedAt = stop.LastAttemptAt.DeepCopy()
	stop.Phase = v1alpha1.CodexRemoteStopRemovalCommitted
}

func acknowledgeCodexStop(stop *v1alpha1.CodexRemoteStopStatus, podUID, nodeUID string) *v1alpha1.CodexRemoteStopAck {
	return &v1alpha1.CodexRemoteStopAck{
		OperationID: stop.OperationID, SessionUID: stop.SessionUID, PodUID: podUID,
		HomeClaimUID: stop.HomeClaimUID, NodeUID: nodeUID, At: stop.LastAttemptAt,
		Actor: "fixture-actor", EvidenceRef: "fixture-incident", WriterExit: true,
	}
}

func terminateCodexStop(stop *v1alpha1.CodexRemoteStopStatus, podUID, nodeUID string) *v1alpha1.CodexRemoteStopTermination {
	return &v1alpha1.CodexRemoteStopTermination{
		Version: 1, PodUID: podUID, NodeUID: nodeUID, PodResourceVersion: "10", NodeResourceVersion: "20", LeaseResourceVersion: "30",
		LeaseRenewedAt: stop.LastAttemptAt, ObservedAt: stop.LastAttemptAt, NodeReady: true, AllContainersTerminated: true,
	}
}

// J25 uses a legacy-shaped status Update and both patch encodings. Each
// record is installed alone so the other record cannot mask a removed latch.
func TestCodexStopRemovalLatchesRejectOldWriterAndStatusErase(t *testing.T) {
	for _, field := range []struct {
		key, record string
		completed   bool
	}{
		{"codexRemoteStop", "evidence", false},
		{"codexRemoteStop", "evidence", true},
		{"codexRemoteStopCapability", "capability", false},
	} {
		t.Run(fmt.Sprintf("%s/complete=%t", field.key, field.completed), func(t *testing.T) {
			s, capability, stop := codexStopFixture(t)
			if field.key == "codexRemoteStop" {
				s.Status.CodexRemoteStop = stop
				writeCodexStopStatus(t, s)
				if field.completed {
					commitCodexStop(stop, stop.PodUID, v1alpha1.RescueVerified)
					writeCodexStopStatus(t, s)
					stop.Phase = v1alpha1.CodexRemoteStopComplete
					writeCodexStopStatus(t, s)
				}
			} else {
				s.Status.CodexRemoteStopCapability = capability
				writeCodexStopStatus(t, s)
			}

			// An old decoder drops the unknown JSON member and the writer sends
			// its whole status back. Preserve another field to keep status present.
			old := get(t, s)
			old.Status = v1alpha1.AgentSessionStatus{Phase: v1alpha1.PhaseRunning}
			wantInvalid(t, k8s.Status().Update(ctx(t), old), "Codex stop "+field.record+" cannot be removed")
			for _, tc := range []struct {
				kind types.PatchType
				body string
				want string
			}{
				{types.MergePatchType, fmt.Sprintf(`{"status":{"phase":"Running","%s":null}}`, field.key), "cannot be removed"},
				{types.JSONPatchType, fmt.Sprintf(`[{"op":"add","path":"/status/phase","value":"Running"},{"op":"remove","path":"/status/%s"}]`, field.key), "cannot be removed"},
				{types.MergePatchType, `{"status":null}`, "cannot be erased with status"},
				{types.JSONPatchType, `[{"op":"remove","path":"/status"}]`, "cannot be erased with status"},
			} {
				fresh := get(t, s)
				err := k8s.Status().Patch(ctx(t), fresh, client.RawPatch(tc.kind, []byte(tc.body)))
				wantInvalid(t, err, "Codex stop "+field.record+" "+tc.want)
			}
			before := get(t, s)
			preserving := client.RawPatch(types.MergePatchType, []byte(`{"status":{"phase":"Running"}}`))
			if err := k8s.Status().Patch(ctx(t), s, preserving); err != nil {
				t.Fatal(err)
			}
			before.Status.Phase = v1alpha1.PhaseRunning
			if got := get(t, s); !apiequality.Semantic.DeepEqual(before.Status, got.Status) {
				t.Fatalf("merge patch lost stop records: %+v", got.Status)
			}
		})
	}
}

func TestCodexStopOperatorCanRemoveStrayRecordsFromIneligibleSession(t *testing.T) {
	for _, name := range []string{"other agent", "task", "shared workspace"} {
		t.Run(name, func(t *testing.T) {
			s := remoteSession()
			if name != "other agent" {
				s.Spec.Agent, s.Spec.Model = v1alpha1.AgentCodex, "gpt-6.3-astra"
			}
			switch name {
			case "task":
				s.Spec.Mode, s.Spec.Prompt = v1alpha1.ModeTask, "fixture"
			case "shared workspace":
				s.Spec.Workspace = &v1alpha1.WorkspaceSpec{ID: "projects-v2"}
			}
			s, capability, stop := createCodexStopFixture(t, s)
			s.Status.CodexRemoteStopCapability, s.Status.CodexRemoteStop = capability, stop
			s.Status.Phase = v1alpha1.PhaseRunning
			writeCodexStopStatus(t, s)
			s.Status.CodexRemoteStopCapability, s.Status.CodexRemoteStop = nil, nil
			writeCodexStopStatus(t, s)
			if get(t, s).Status.Phase != v1alpha1.PhaseRunning {
				t.Fatal("stray record cleanup changed the session phase")
			}
		})
	}
}

func TestCodexStopCapabilitySchema(t *testing.T) {
	s, capability, _ := codexStopFixture(t)
	for _, tc := range []struct {
		field string
		edit  func(*v1alpha1.CodexRemoteStopCapability)
	}{
		{"version", func(c *v1alpha1.CodexRemoteStopCapability) { c.Version = 2 }},
		{"sessionUID", func(c *v1alpha1.CodexRemoteStopCapability) { c.SessionUID = "" }},
		{"podUID", func(c *v1alpha1.CodexRemoteStopCapability) { c.PodUID = strings.Repeat("a", 129) }},
		{"homeClaimName", func(c *v1alpha1.CodexRemoteStopCapability) { c.HomeClaimName = "A.not-dns" }},
		{"homeClaimUID", func(c *v1alpha1.CodexRemoteStopCapability) { c.HomeClaimUID = "" }},
		{"nodeName", func(c *v1alpha1.CodexRemoteStopCapability) { c.NodeName = strings.Repeat("a", 254) }},
		{"nodeUID", func(c *v1alpha1.CodexRemoteStopCapability) { c.NodeUID = "" }},
		{"agentVersion", func(c *v1alpha1.CodexRemoteStopCapability) { c.AgentVersion = "two tokens" }},
		{"agentVersion", func(c *v1alpha1.CodexRemoteStopCapability) { c.AgentVersion = strings.Repeat("v", 65) }},
		{"imageID", func(c *v1alpha1.CodexRemoteStopCapability) { c.ImageID = strings.Repeat("i", 513) }},
		{"imageDigest", func(c *v1alpha1.CodexRemoteStopCapability) {
			c.ImageDigest = "registry.example/team/agent:tag@sha256:" + strings.Repeat("a", 64)
		}},
		{"imageDigest", func(c *v1alpha1.CodexRemoteStopCapability) {
			c.ImageDigest = "team/agent@sha256:" + strings.Repeat("A", 64)
		}},
		{"imageDigest", func(c *v1alpha1.CodexRemoteStopCapability) { c.ImageDigest = "sha256:" + strings.Repeat("a", 64) }},
		{"containerRestartCount", func(c *v1alpha1.CodexRemoteStopCapability) { c.ContainerRestartCount = -1 }},
		{"verifiedAt", func(c *v1alpha1.CodexRemoteStopCapability) { c.VerifiedAt = metav1.Time{} }},
	} {
		t.Run(tc.field, func(t *testing.T) {
			bad := get(t, s)
			bad.Status.CodexRemoteStopCapability = capability.DeepCopy()
			tc.edit(bad.Status.CodexRemoteStopCapability)
			wantInvalid(t, k8s.Status().Update(ctx(t), bad), tc.field)
		})
	}
	s.Status.CodexRemoteStopCapability = capability
	writeCodexStopStatus(t, s)
	bad := s.DeepCopy()
	bad.Status.CodexRemoteStopCapability.ImageDigest = "agent@sha256:" + strings.Repeat("b", 64)
	wantInvalid(t, k8s.Status().Update(ctx(t), bad), "capability is immutable for this pod")
	bad.Status.CodexRemoteStopCapability.PodUID = "later-owned-pod"
	for _, change := range []func(*v1alpha1.CodexRemoteStopCapability){
		func(c *v1alpha1.CodexRemoteStopCapability) { c.SessionUID = "other-session" },
		func(c *v1alpha1.CodexRemoteStopCapability) { c.HomeClaimUID = "other-home-uid" },
		func(c *v1alpha1.CodexRemoteStopCapability) { c.HomeClaimName = "other-home" },
	} {
		rebound := bad.DeepCopy()
		change(rebound.Status.CodexRemoteStopCapability)
		wantInvalid(t, k8s.Status().Update(ctx(t), rebound), "capability replacement must keep the same Session and HOME")
	}
	writeCodexStopStatus(t, bad)
}

func TestCodexStopOperationSchema(t *testing.T) {
	s, _, stop := codexStopFixture(t)
	s.Status.CodexRemoteStop = stop
	writeCodexStopStatus(t, s)
	for _, tc := range []struct {
		name string
		want string
		edit func(*v1alpha1.CodexRemoteStopStatus)
	}{
		{"protocol", "version", func(o *v1alpha1.CodexRemoteStopStatus) { o.Version = 2 }},
		{"UUID", "operationID", func(o *v1alpha1.CodexRemoteStopStatus) { o.OperationID = "missing" }},
		{"role", "podRole", func(o *v1alpha1.CodexRemoteStopStatus) { o.PodRole = "Other" }},
		{"phase", "phase", func(o *v1alpha1.CodexRemoteStopStatus) { o.Phase = "Other" }},
		{"image", "recoveryImageDigest", func(o *v1alpha1.CodexRemoteStopStatus) { o.RecoveryImageDigest = "agent:latest" }},
		{"commit without receipt", "complete removal decision", func(o *v1alpha1.CodexRemoteStopStatus) {
			commitCodexStop(o, o.PodUID, v1alpha1.RescueVerified)
			o.Receipt = nil
		}},
		{"commit without rescue", "complete removal decision", func(o *v1alpha1.CodexRemoteStopStatus) {
			commitCodexStop(o, o.PodUID, v1alpha1.RescueVerified)
			o.Rescue = nil
		}},
		{"commit without timestamp", "complete removal decision", func(o *v1alpha1.CodexRemoteStopStatus) {
			commitCodexStop(o, o.PodUID, v1alpha1.RescueVerified)
			o.RemovalCommittedAt = nil
		}},
		{"pending with removal evidence", "complete removal decision", func(o *v1alpha1.CodexRemoteStopStatus) {
			commitCodexStop(o, o.PodUID, v1alpha1.RescueVerified)
			o.Phase = v1alpha1.CodexRemoteStopPending
		}},
		{"receipt operation", "receipt must match", func(o *v1alpha1.CodexRemoteStopStatus) {
			commitCodexStop(o, o.PodUID, v1alpha1.RescueVerified)
			o.Receipt.OperationID = nextCodexStopID
		}},
		{"receipt Session", "receipt must match", func(o *v1alpha1.CodexRemoteStopStatus) {
			commitCodexStop(o, o.PodUID, v1alpha1.RescueVerified)
			o.Receipt.SessionUID = "other"
		}},
		{"receipt pod", "receipt must match", func(o *v1alpha1.CodexRemoteStopStatus) {
			commitCodexStop(o, "other-pod", v1alpha1.RescueVerified)
		}},
		{"rescue pod", "rescue must match", func(o *v1alpha1.CodexRemoteStopStatus) {
			commitCodexStop(o, o.PodUID, v1alpha1.RescueVerified)
			o.Rescue.PodUID = "other-pod"
		}},
		{"rescue generation", "generation", func(o *v1alpha1.CodexRemoteStopStatus) {
			commitCodexStop(o, o.PodUID, v1alpha1.RescueVerified)
			o.Rescue.Generation = 0
		}},
		{"shared rescue result", "result", func(o *v1alpha1.CodexRemoteStopStatus) {
			commitCodexStop(o, o.PodUID, v1alpha1.RescueNoWorkAdmitted)
		}},
		{"unsafe acknowledgement", "writerExit must be true", func(o *v1alpha1.CodexRemoteStopStatus) {
			o.RecoveryAck = acknowledgeCodexStop(o, o.PodUID, o.NodeUID)
			o.RecoveryAck.WriterExit = false
		}},
		{"unbound acknowledgement", "acknowledgement must match the operation, Session and HOME", func(o *v1alpha1.CodexRemoteStopStatus) {
			o.RecoveryAck = acknowledgeCodexStop(o, o.PodUID, o.NodeUID)
			o.RecoveryAck.HomeClaimUID = "other-home"
		}},
		{"acknowledgement wrong target", "acknowledgement must match the original pod and node", func(o *v1alpha1.CodexRemoteStopStatus) {
			o.RecoveryAck = acknowledgeCodexStop(o, "other-pod", o.NodeUID)
		}},
		{"termination wrong target", "termination evidence must match", func(o *v1alpha1.CodexRemoteStopStatus) {
			o.Terminated = terminateCodexStop(o, o.PodUID, "wrong-node")
		}},
		{"termination unready node", "nodeReady must be true", func(o *v1alpha1.CodexRemoteStopStatus) {
			o.Terminated = terminateCodexStop(o, o.PodUID, o.NodeUID)
			o.Terminated.NodeReady = false
		}},
		{"termination incomplete", "allContainersTerminated must be true", func(o *v1alpha1.CodexRemoteStopStatus) {
			o.Terminated = terminateCodexStop(o, o.PodUID, o.NodeUID)
			o.Terminated.AllContainersTerminated = false
		}},
		{"hold without source exit", "RecoveryHold requires source exit", func(o *v1alpha1.CodexRemoteStopStatus) {
			o.Phase = v1alpha1.CodexRemoteStopRecoveryHold
			o.RecoveryHoldRescueAttempted = new(false)
		}},
		{"hold without admission bit", "explicit rescue admission decision", func(o *v1alpha1.CodexRemoteStopStatus) {
			o.Phase = v1alpha1.CodexRemoteStopRecoveryHold
			o.Terminated = terminateCodexStop(o, o.PodUID, o.NodeUID)
		}},
		{"hold aliases source", "hold must differ", func(o *v1alpha1.CodexRemoteStopStatus) {
			o.RecoveryHoldUID = o.PodUID
		}},
		{"hold rescue not bound to node", "requires the hold pod and node bindings", func(o *v1alpha1.CodexRemoteStopStatus) {
			o.RecoveryHoldUID = "hold"
			o.RecoveryHoldRescueAttempted = new(true)
		}},
		{"hold termination wrong target", "hold termination evidence must match", func(o *v1alpha1.CodexRemoteStopStatus) {
			o.RecoveryHoldUID, o.RecoveryHoldNodeUID = "hold", "hold-node"
			o.RecoveryHoldTerminated = terminateCodexStop(o, o.PodUID, o.NodeUID)
		}},
		{"hold termination unready node", "nodeReady must be true", func(o *v1alpha1.CodexRemoteStopStatus) {
			o.RecoveryHoldUID, o.RecoveryHoldNodeUID = "hold", "hold-node"
			o.RecoveryHoldTerminated = terminateCodexStop(o, o.RecoveryHoldUID, o.RecoveryHoldNodeUID)
			o.RecoveryHoldTerminated.NodeReady = false
		}},
		{"hold termination incomplete", "allContainersTerminated must be true", func(o *v1alpha1.CodexRemoteStopStatus) {
			o.RecoveryHoldUID, o.RecoveryHoldNodeUID = "hold", "hold-node"
			o.RecoveryHoldTerminated = terminateCodexStop(o, o.RecoveryHoldUID, o.RecoveryHoldNodeUID)
			o.RecoveryHoldTerminated.AllContainersTerminated = false
		}},
		{"unsafe hold acknowledgement", "writerExit must be true", func(o *v1alpha1.CodexRemoteStopStatus) {
			o.RecoveryHoldUID, o.RecoveryHoldNodeUID = "hold", "hold-node"
			o.RecoveryHoldAck = acknowledgeCodexStop(o, o.RecoveryHoldUID, o.RecoveryHoldNodeUID)
			o.RecoveryHoldAck.WriterExit = false
		}},
		{"hold acknowledgement wrong target", "hold acknowledgement must match the recovery hold pod and node", func(o *v1alpha1.CodexRemoteStopStatus) {
			o.RecoveryHoldUID, o.RecoveryHoldNodeUID = "hold", "hold-node"
			o.RecoveryHoldAck = acknowledgeCodexStop(o, o.PodUID, o.NodeUID)
		}},
		{"hold acknowledgement wrong operation", "hold acknowledgement must match the operation, Session and HOME", func(o *v1alpha1.CodexRemoteStopStatus) {
			o.RecoveryHoldUID, o.RecoveryHoldNodeUID = "hold", "hold-node"
			o.RecoveryHoldAck = acknowledgeCodexStop(o, o.RecoveryHoldUID, o.RecoveryHoldNodeUID)
			o.RecoveryHoldAck.OperationID = nextCodexStopID
		}},
		{"hold rescue failed", "requires a successful rescue in the recovery hold", func(o *v1alpha1.CodexRemoteStopStatus) {
			o.RecoveryHoldUID, o.RecoveryHoldNodeName, o.RecoveryHoldNodeUID = "hold", "hold.node", "hold-node"
			o.Terminated = terminateCodexStop(o, o.PodUID, o.NodeUID)
			o.RecoveryHoldRescueAttempted = new(true)
			commitCodexStop(o, o.RecoveryHoldUID, v1alpha1.RescueFailed)
		}},
		{"hold rescue unadmitted", "requires a successful rescue in the recovery hold", func(o *v1alpha1.CodexRemoteStopStatus) {
			o.RecoveryHoldUID, o.RecoveryHoldNodeName, o.RecoveryHoldNodeUID = "hold", "hold.node", "hold-node"
			o.Terminated = terminateCodexStop(o, o.PodUID, o.NodeUID)
			o.RecoveryHoldRescueAttempted = new(false)
			commitCodexStop(o, o.RecoveryHoldUID, v1alpha1.RescueVerified)
		}},
		{"hold commit without source exit", "requires a successful rescue in the recovery hold", func(o *v1alpha1.CodexRemoteStopStatus) {
			o.RecoveryHoldUID, o.RecoveryHoldNodeName, o.RecoveryHoldNodeUID = "hold", "hold.node", "hold-node"
			o.RecoveryHoldRescueAttempted = new(true)
			commitCodexStop(o, o.RecoveryHoldUID, v1alpha1.RescueVerified)
		}},
		{"recovery committed with source receipt", "requires a successful rescue in the recovery hold", func(o *v1alpha1.CodexRemoteStopStatus) {
			o.Terminated = terminateCodexStop(o, o.PodUID, o.NodeUID)
			commitCodexStop(o, o.PodUID, v1alpha1.RescueVerified)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := get(t, s)
			bad.Status.CodexRemoteStop = stop.DeepCopy()
			tc.edit(bad.Status.CodexRemoteStop)
			wantInvalid(t, k8s.Status().Update(ctx(t), bad), tc.want)
		})
	}
	s.Status.CodexRemoteStop = stop
	writeCodexStopStatus(t, s)
}

func TestCodexStopOperationTransitions(t *testing.T) {
	s, capability, stop := codexStopFixture(t)
	s.Status.CodexRemoteStop = stop
	s.Status.CodexRemoteStopCapability = capability
	writeCodexStopStatus(t, s)
	refuse := func(want string, edit func(*v1alpha1.CodexRemoteStopStatus)) {
		t.Helper()
		bad := s.DeepCopy()
		edit(bad.Status.CodexRemoteStop)
		wantInvalid(t, k8s.Status().Update(ctx(t), bad), want)
	}
	refuse("source binding is immutable", func(o *v1alpha1.CodexRemoteStopStatus) { o.HomeClaimUID = "recreated-home" })
	refuse("source binding is immutable", func(o *v1alpha1.CodexRemoteStopStatus) {
		o.RecoveryImageDigest = "agent@sha256:" + strings.Repeat("b", 64)
	})
	refuse("a new Codex stop requires Complete", func(o *v1alpha1.CodexRemoteStopStatus) { o.OperationID = nextCodexStopID })
	stop.LastAttemptAt = metav1.NewTime(stop.StartedAt.Add(time.Minute))
	writeCodexStopStatus(t, s)
	refuse("lastAttemptAt cannot move backwards", func(o *v1alpha1.CodexRemoteStopStatus) { o.LastAttemptAt = o.StartedAt })
	refuse("Complete requires a prior removal decision", func(o *v1alpha1.CodexRemoteStopStatus) {
		commitCodexStop(o, o.PodUID, v1alpha1.RescueVerified)
		o.Phase = v1alpha1.CodexRemoteStopComplete
	})
	// D-10 permits completed, failed Git rescue for the original executor.
	commitCodexStop(stop, stop.PodUID, v1alpha1.RescueFailed)
	writeCodexStopStatus(t, s)
	refuse("committed Codex stop removal evidence cannot change", func(o *v1alpha1.CodexRemoteStopStatus) { o.Rescue.Generation++ })
	stop.Phase = v1alpha1.CodexRemoteStopComplete
	writeCodexStopStatus(t, s)
	refuse("completed Codex stop evidence is immutable", func(o *v1alpha1.CodexRemoteStopStatus) { o.LastAttemptAt = metav1.Now() })

	next := stop.DeepCopy()
	next.OperationID = nextCodexStopID
	next.Phase = v1alpha1.CodexRemoteStopPending
	next.PodUID = "replacement-pod"
	next.Receipt, next.Rescue, next.RemovalCommittedAt = nil, nil, nil
	refuse("a new Codex stop requires Complete", func(o *v1alpha1.CodexRemoteStopStatus) {
		*o = *next
		o.PodUID = stop.PodUID
	})
	refuse("the same HOME and Session", func(o *v1alpha1.CodexRemoteStopStatus) {
		*o = *next
		o.HomeClaimUID = "new-home"
	})
	s.Status.CodexRemoteStop = next
	writeCodexStopStatus(t, s)
}

func TestCodexStopRecoveryHoldTransitions(t *testing.T) {
	s, _, stop := codexStopFixture(t)
	s.Status.CodexRemoteStop = stop
	writeCodexStopStatus(t, s)
	stop.Phase = v1alpha1.CodexRemoteStopRecoveryRequired
	stop.RecoveryAck = acknowledgeCodexStop(stop, stop.PodUID, stop.NodeUID)
	stop.Terminated = terminateCodexStop(stop, stop.PodUID, stop.NodeUID)
	writeCodexStopStatus(t, s)
	refuse := func(want string, edit func(*v1alpha1.CodexRemoteStopStatus)) {
		t.Helper()
		bad := s.DeepCopy()
		edit(bad.Status.CodexRemoteStop)
		wantInvalid(t, k8s.Status().Update(ctx(t), bad), want)
	}
	refuse("original Codex stop acknowledgement must be retained", func(o *v1alpha1.CodexRemoteStopStatus) { o.RecoveryAck = nil })
	refuse("original Codex stop termination evidence must be retained", func(o *v1alpha1.CodexRemoteStopStatus) { o.Terminated = nil })
	stop.Phase = v1alpha1.CodexRemoteStopRecoveryHold
	stop.RecoveryHoldRescueAttempted = new(false)
	writeCodexStopStatus(t, s) // Before Create there is no hold UID or node.
	stop.RecoveryHoldUID = "unscheduled-hold"
	writeCodexStopStatus(t, s)
	stop.RecoveryHoldUID = "new-before-rescue"
	writeCodexStopStatus(t, s) // Explicit false allowed for an unadmitted hold.
	stop.RecoveryHoldNodeName, stop.RecoveryHoldNodeUID = "hold.node", "hold-node-uid"
	stop.RecoveryHoldRescueAttempted = new(true)
	writeCodexStopStatus(t, s)
	refuse("admission cannot be undone", func(o *v1alpha1.CodexRemoteStopStatus) { o.RecoveryHoldRescueAttempted = new(false) })
	refuse("hold node binding is immutable", func(o *v1alpha1.CodexRemoteStopStatus) { o.RecoveryHoldNodeUID = "other" })
	refuse("replacing a Codex recovery hold requires prior exit evidence", func(o *v1alpha1.CodexRemoteStopStatus) {
		o.RecoveryHoldUID = "replacement-hold"
		o.RecoveryHoldRescueAttempted = new(false)
	})
	stop.Phase = v1alpha1.CodexRemoteStopRecoveryRequired
	stop.RecoveryHoldAck = acknowledgeCodexStop(stop, stop.RecoveryHoldUID, stop.RecoveryHoldNodeUID)
	stop.RecoveryHoldTerminated = terminateCodexStop(stop, stop.RecoveryHoldUID, stop.RecoveryHoldNodeUID)
	writeCodexStopStatus(t, s)
	refuse("hold acknowledgement must be retained for this pod", func(o *v1alpha1.CodexRemoteStopStatus) { o.RecoveryHoldAck = nil })
	refuse("hold termination evidence must be retained for this pod", func(o *v1alpha1.CodexRemoteStopStatus) { o.RecoveryHoldTerminated = nil })
	stop.Phase = v1alpha1.CodexRemoteStopRecoveryHold
	stop.RecoveryHoldUID, stop.RecoveryHoldNodeName, stop.RecoveryHoldNodeUID = "replacement-hold", "", ""
	stop.RecoveryHoldAck, stop.RecoveryHoldTerminated = nil, nil
	stop.RecoveryHoldRescueAttempted = new(false)
	writeCodexStopStatus(t, s)
	stop.RecoveryHoldNodeName, stop.RecoveryHoldNodeUID = "hold.node", "replacement-node"
	stop.RecoveryHoldRescueAttempted = new(true)
	writeCodexStopStatus(t, s)
	commitCodexStop(stop, stop.RecoveryHoldUID, v1alpha1.RescueCleanAndPushed)
	writeCodexStopStatus(t, s)
	stop.Phase = v1alpha1.CodexRemoteStopComplete
	writeCodexStopStatus(t, s)
}

func TestCodexStopRecoveryHoldRemovalDecisionExcludesAdmission(t *testing.T) {
	s, _, stop := codexStopFixture(t)
	s.Status.CodexRemoteStop = stop
	writeCodexStopStatus(t, s)
	stop.Phase = v1alpha1.CodexRemoteStopRecoveryRequired
	stop.Terminated = terminateCodexStop(stop, stop.PodUID, stop.NodeUID)
	writeCodexStopStatus(t, s)
	stop.Phase = v1alpha1.CodexRemoteStopRecoveryHold
	stop.RecoveryHoldRescueAttempted = new(false)
	writeCodexStopStatus(t, s)
	bad := s.DeepCopy()
	bad.Status.CodexRemoteStop.RecoveryHoldRemovalPending = true
	wantInvalid(t, k8s.Status().Update(ctx(t), bad), "ordinary Codex recovery hold removal requires an exact hold with explicit non-admission")

	stop.RecoveryHoldUID, stop.RecoveryHoldNodeName, stop.RecoveryHoldNodeUID = "unadmitted-hold", "hold.node", "hold-node-uid"
	writeCodexStopStatus(t, s)
	stop.RecoveryHoldRemovalPending = true
	writeCodexStopStatus(t, s)
	bad = s.DeepCopy()
	bad.Status.CodexRemoteStop.RecoveryHoldRescueAttempted = new(true)
	wantInvalid(t, k8s.Status().Update(ctx(t), bad), "ordinary Codex recovery hold removal requires an exact hold with explicit non-admission")
	bad = s.DeepCopy()
	bad.Status.CodexRemoteStop.RecoveryHoldRemovalPending = false
	wantInvalid(t, k8s.Status().Update(ctx(t), bad), "Codex recovery hold removal must stay recorded for the bound pod")
	bad = s.DeepCopy()
	bad.Status.CodexRemoteStop.RecoveryHoldUID = "different-hold"
	wantInvalid(t, k8s.Status().Update(ctx(t), bad), "Codex recovery hold removal requires a previously bound pod")
	stop.RecoveryHoldUID, stop.RecoveryHoldNodeName, stop.RecoveryHoldNodeUID = "", "", ""
	stop.RecoveryHoldRemovalPending = false
	writeCodexStopStatus(t, s)
}

func TestRescueStatusBoundsPodUIDAndStamp(t *testing.T) {
	s := taskSession()
	if err := k8s.Create(ctx(t), s); err != nil {
		t.Fatal(err)
	}
	s.Status.Rescue = &v1alpha1.RescueStatus{PodUID: strings.Repeat("p", 128), Stamp: strings.Repeat("s", 128)}
	writeCodexStopStatus(t, s)
	bad := s.DeepCopy()
	bad.Status.Rescue.PodUID += "p"
	wantInvalid(t, k8s.Status().Update(ctx(t), bad), "status.rescue.podUID: Too long")
	bad = s.DeepCopy()
	bad.Status.Rescue.Stamp += "s"
	wantInvalid(t, k8s.Status().Update(ctx(t), bad), "status.rescue.stamp: Too long")
}

// API insertion cannot skip the acknowledged stop intent (J1).
func TestCodexStopInitialRecordMustBeStopPending(t *testing.T) {
	s, _, stop := codexStopFixture(t)
	for _, phase := range []v1alpha1.CodexRemoteStopPhase{
		v1alpha1.CodexRemoteStopComplete, v1alpha1.CodexRemoteStopRemovalCommitted, v1alpha1.CodexRemoteStopRecoveryRequired,
	} {
		t.Run(string(phase), func(t *testing.T) {
			bad := get(t, s)
			bad.Status.CodexRemoteStop = stop.DeepCopy()
			if phase != v1alpha1.CodexRemoteStopRecoveryRequired {
				commitCodexStop(bad.Status.CodexRemoteStop, stop.PodUID, v1alpha1.RescueVerified)
			}
			bad.Status.CodexRemoteStop.Phase = phase
			wantInvalid(t, k8s.Status().Update(ctx(t), bad), "the first Codex stop record must be StopPending")
		})
	}
	s.Status.CodexRemoteStop = stop
	writeCodexStopStatus(t, s)
}

// J11 retains the source bindings when live evidence contradicts an earlier
// removal decision. The later controller is responsible for proving the
// inconsistency before writing the fallback.
func TestCodexStopInconsistentRemovalCanRequireRecovery(t *testing.T) {
	s, _, stop := codexStopFixture(t)
	s.Status.CodexRemoteStop = stop
	writeCodexStopStatus(t, s)
	commitCodexStop(stop, stop.PodUID, v1alpha1.RescueVerified)
	s.Status.Rescue = &v1alpha1.RescueStatus{
		PodUID: stop.Rescue.PodUID, Generation: stop.Rescue.Generation, Stamp: stop.Rescue.Stamp,
		Result: v1alpha1.RescueResult(stop.Rescue.Result), At: stop.RemovalCommittedAt,
	}
	writeCodexStopStatus(t, s)
	bad := s.DeepCopy()
	badStop := bad.Status.CodexRemoteStop
	badStop.Phase = v1alpha1.CodexRemoteStopRecoveryRequired
	badStop.Receipt, badStop.Rescue, badStop.RemovalCommittedAt = nil, nil, nil
	wantInvalid(t, k8s.Status().Update(ctx(t), bad), "a consistent committed Codex stop removal cannot return to recovery")
	s.Status.Rescue.Stamp = "unrelated-rescue"
	writeCodexStopStatus(t, s)
	stop.Phase = v1alpha1.CodexRemoteStopRecoveryRequired
	stop.Receipt, stop.Rescue, stop.RemovalCommittedAt = nil, nil, nil
	writeCodexStopStatus(t, s)
}

func TestCodexStopLostSourceMustEnterRecoveryHoldBeforeRemoval(t *testing.T) {
	s, _, stop := codexStopFixture(t)
	s.Status.CodexRemoteStop = stop
	writeCodexStopStatus(t, s)
	stop.Phase = v1alpha1.CodexRemoteStopRecoveryRequired
	writeCodexStopStatus(t, s)
	for _, phase := range []v1alpha1.CodexRemoteStopPhase{
		v1alpha1.CodexRemoteStopPending, v1alpha1.CodexRemoteStopRemovalCommitted, v1alpha1.CodexRemoteStopComplete,
	} {
		t.Run(string(phase), func(t *testing.T) {
			bad := s.DeepCopy()
			candidate := bad.Status.CodexRemoteStop
			if phase != v1alpha1.CodexRemoteStopPending {
				commitCodexStop(candidate, stop.PodUID, v1alpha1.RescueFailed)
			}
			candidate.Phase = phase
			wantInvalid(t, k8s.Status().Update(ctx(t), bad), "RecoveryRequired may only stay in recovery or enter RecoveryHold")
		})
	}
	stop.RecoveryAck = acknowledgeCodexStop(stop, stop.PodUID, stop.NodeUID)
	writeCodexStopStatus(t, s)

	stop.Phase = v1alpha1.CodexRemoteStopRecoveryHold
	stop.RecoveryHoldRescueAttempted = new(false)
	writeCodexStopStatus(t, s)
	bad := s.DeepCopy()
	bad.Status.CodexRemoteStop.Phase = v1alpha1.CodexRemoteStopPending
	wantInvalid(t, k8s.Status().Update(ctx(t), bad), "RecoveryHold may only stay in recovery or commit removal")

	stop.RecoveryHoldUID, stop.RecoveryHoldNodeName, stop.RecoveryHoldNodeUID = "hold", stop.NodeName, stop.NodeUID
	stop.RecoveryHoldRescueAttempted = new(true)
	writeCodexStopStatus(t, s)
	commitCodexStop(stop, stop.RecoveryHoldUID, v1alpha1.RescueVerified)
	writeCodexStopStatus(t, s)
	stop.Phase = v1alpha1.CodexRemoteStopComplete
	writeCodexStopStatus(t, s)

	next := s.DeepCopy()
	nextStop := next.Status.CodexRemoteStop
	nextStop.OperationID, nextStop.PodUID = nextCodexStopID, "next-pod"
	nextStop.Phase = v1alpha1.CodexRemoteStopPending
	nextStop.Receipt, nextStop.Rescue, nextStop.RemovalCommittedAt, nextStop.RecoveryAck = nil, nil, nil, nil
	wantInvalid(t, k8s.Status().Update(ctx(t), next), "a new Codex stop cannot carry previous recovery evidence")
	nextStop.RecoveryHoldUID, nextStop.RecoveryHoldNodeName, nextStop.RecoveryHoldNodeUID = "", "", ""
	nextStop.RecoveryHoldRescueAttempted = nil
	writeCodexStopStatus(t, next)
}

func TestSizeResizeRequiresVerifiedSuspendedState(t *testing.T) {
	c := ctx(t)
	s := remoteSession()
	s.Spec.Size = v1alpha1.SizeS
	if err := k8s.Create(c, s); err != nil {
		t.Fatal(err)
	}
	const change = `{"spec":{"sizeResize":{"previous":"S","size":"M","homeUID":"claim-a","caller":"client/test","at":"2026-12-24T14:00:00Z"}}}`
	patch := client.RawPatch(types.MergePatchType, []byte(change))
	wantInvalid(t, k8s.Patch(c, s, patch), "the next pod size may only increase on a suspended session with no pod")

	s.Spec.OperatingMode = v1alpha1.OperatingModeSuspended
	if err := k8s.Update(c, s); err != nil {
		t.Fatal(err)
	}
	s.Status.Phase, s.Status.PodName = v1alpha1.PhaseSuspended, s.Name
	if err := k8s.Status().Update(c, s); err != nil {
		t.Fatal(err)
	}
	wantInvalid(t, k8s.Patch(c, s, patch), "the next pod size may only increase on a suspended session with no pod")

	s.Status.PodName = ""
	if err := k8s.Status().Update(c, s); err != nil {
		t.Fatal(err)
	}
	wantInvalid(t, k8s.Patch(c, s, client.RawPatch(types.MergePatchType, []byte(`{"spec":{"size":"L"}}`))), "spec.size")
	// Status-only writers cannot author spec.
	if err := k8s.Status().Patch(c, s, patch); err != nil || s.Spec.SizeResize != nil {
		t.Fatalf("status subresource wrote resize spec: %+v, %v", s.Spec.SizeResize, err)
	}

	generation := s.Generation
	if err := k8s.Patch(c, s, patch); err != nil {
		t.Fatal(err)
	}
	if s.Spec.SizeResize == nil || s.NextPodSize() != v1alpha1.SizeM || s.Spec.Size != v1alpha1.SizeS || s.Generation != generation+1 {
		t.Fatalf("unexpected resize spec or generation: %+v", s)
	}
	skippedHistory := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"sizeResize":{"previous":"S","size":"L"}}}`))
	wantInvalid(t, k8s.Patch(c, s, skippedHistory), "the next pod size may only increase on a suspended session with no pod")
	next := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"sizeResize":{"previous":"M","size":"L"}}}`))
	if err := k8s.Patch(c, s, next); err != nil || s.NextPodSize() != v1alpha1.SizeL {
		t.Fatalf("second resize to L: next=%s, %v", s.NextPodSize(), err)
	}
	wantInvalid(t, k8s.Patch(c, s, client.RawPatch(types.MergePatchType, []byte(`{"spec":{"sizeResize":null}}`))), "a recorded size resize cannot be cleared or moved")

	s.Spec.OperatingMode = v1alpha1.OperatingModeRunning
	if err := k8s.Update(c, s); err != nil {
		t.Fatalf("unchanged resize record blocked a resume: %v", err)
	}
	newSession := remoteSession()
	newSession.Spec.SizeResize = s.Spec.SizeResize.DeepCopy()
	newSession.Status.Phase = v1alpha1.PhaseSuspended
	wantInvalid(t, k8s.Create(c, newSession), "resize records require an existing session")
}

func TestHomeResizeFencesResume(t *testing.T) {
	c := ctx(t)
	s := remoteSession()
	if err := k8s.Create(c, s); err != nil {
		t.Fatal(err)
	}
	record := &v1alpha1.SessionHomeResize{
		ClaimUID: "claim-a", Previous: "20Gi", Storage: "40Gi", At: metav1.Now(), Caller: "client/test", State: v1alpha1.HomeResizePending,
	}
	s.Spec.HomeResize = record
	wantInvalid(t, k8s.Update(c, s), "a pending HOME resize requires a suspended session with no pod")
	s.Spec.HomeResize = nil
	s.Spec.OperatingMode = v1alpha1.OperatingModeSuspended
	if err := k8s.Update(c, s); err != nil {
		t.Fatal(err)
	}
	s.Status.Phase = v1alpha1.PhaseSuspended
	if err := k8s.Status().Update(c, s); err != nil {
		t.Fatal(err)
	}
	size := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"sizeResize":{"previous":"M","size":"L","homeUID":"claim-a","caller":"client/test","at":"2026-12-24T14:00:00Z"}}}`))
	if err := k8s.Patch(c, s, size); err != nil {
		t.Fatal(err)
	}
	s.Spec.HomeResize = record.DeepCopy()
	s.Spec.HomeResize.State = v1alpha1.HomeResizeRequested
	wantInvalid(t, k8s.Update(c, s), "a HOME resize starts Pending")
	s.Spec.HomeResize = record.DeepCopy()
	s.Spec.HomeResize.ClaimUID = "claim-b"
	wantInvalid(t, k8s.Update(c, s), "size and HOME resize records must refer to the same HOME")
	s.Spec.HomeResize = record
	if err := k8s.Update(c, s); err != nil {
		t.Fatal(err)
	}
	wantInvalid(t, k8s.Patch(c, s, client.RawPatch(types.MergePatchType, []byte(`{"spec":{"homeResize":{"claimUID":"replacement"}}}`))), "a pending HOME resize request cannot be replaced")
	s.Spec.OperatingMode = v1alpha1.OperatingModeRunning
	wantInvalid(t, k8s.Update(c, s), "a pending HOME resize requires a suspended session with no pod")
	cleared := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"homeResize":{"state":"Requested"}}}`))
	if err := k8s.Patch(c, s, cleared); err != nil {
		t.Fatal(err)
	}
	s.Spec.OperatingMode = v1alpha1.OperatingModeRunning
	if err := k8s.Update(c, s); err != nil {
		t.Fatalf("completed request blocked a resume: %v", err)
	}
}

func TestSessionResourceChoices(t *testing.T) {
	c := ctx(t)
	boundaries := v1alpha1.SessionResources{CPU: "8", Memory: "24Gi", Tmp: "64Gi", Home: "9223372036854775807"}
	session := taskSession()
	session.Spec.Resources = &boundaries
	if err := k8s.Create(c, session); err != nil {
		t.Fatalf("accept resource boundaries: %v", err)
	}
	if err := k8s.Update(c, session); err != nil {
		t.Fatalf("accept unchanged choices: %v", err)
	}
	changed := session.DeepCopy()
	changed.Spec.Resources.CPU = "7"
	wantInvalid(t, k8s.Update(c, changed), "immutable")
	removed := session.DeepCopy()
	removed.Spec.Resources = nil // An old whole-object writer omits this field.
	wantInvalid(t, k8s.Update(c, removed), "immutable")

	legacy := taskSession()
	if err := k8s.Create(c, legacy); err != nil {
		t.Fatal(err)
	}
	legacy.Spec.Resources = &boundaries
	wantInvalid(t, k8s.Update(c, legacy), "immutable")

	milli := taskSession()
	milli.Spec.Resources = &v1alpha1.SessionResources{CPU: "4500m", Memory: "1536Mi", Tmp: "10G", Home: "40Gi"}
	if err := k8s.Create(c, milli); err != nil {
		t.Fatalf("accept canonical millicores and bytes: %v", err)
	}

	for _, tc := range []struct {
		field   string
		choices v1alpha1.SessionResources
	}{
		{"resources", v1alpha1.SessionResources{}},
		{"cpu", v1alpha1.SessionResources{CPU: "8001m"}},
		{"memory", v1alpha1.SessionResources{Memory: "25769803777"}},
		{"tmp", v1alpha1.SessionResources{Tmp: "68719476737"}},
		{"home", v1alpha1.SessionResources{Home: "9223372036854775808"}},
		{"home", v1alpha1.SessionResources{Home: "9Ei"}},
		{"cpu", v1alpha1.SessionResources{CPU: "1500u"}},
		{"memory", v1alpha1.SessionResources{Memory: "1.5"}},
		{"tmp", v1alpha1.SessionResources{Tmp: "1.5"}},
		{"home", v1alpha1.SessionResources{Home: "1.5"}},
		{"memory", v1alpha1.SessionResources{Memory: "no"}},
		{"cpu", v1alpha1.SessionResources{CPU: strings.Repeat("0", 32) + "1"}},
	} {
		t.Run(fmt.Sprintf("%s/%+v", tc.field, tc.choices), func(t *testing.T) {
			s := taskSession()
			s.Spec.Resources = &tc.choices
			wantInvalid(t, k8s.Create(c, s), tc.field)
		})
	}
}

func TestSessionResourceChoicesRefuseFixedRoutes(t *testing.T) {
	workspace := taskSession()
	workspace.Spec.Workspace = &v1alpha1.WorkspaceSpec{ID: "projects-v2"}
	for _, tc := range []struct {
		name string
		s    *v1alpha1.AgentSession
	}{
		{"workspace", workspace},
		{"summoned", summonedTask()},
		{"canary", canaryfixture.New(t, "claude", "default/fixture").Session},
		{"sealed pilot", canaryfixture.NewPilot(t).Session(t, 0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := tc.s
			s.ObjectMeta = metav1.ObjectMeta{Name: name(), Namespace: ns}
			if err := k8s.Create(ctx(t), s.DeepCopy(), client.DryRunAll); err != nil {
				t.Fatalf("invalid fixed-resource fixture: %v", err)
			}
			s.Spec.Resources = &v1alpha1.SessionResources{CPU: "8"}
			wantInvalid(t, k8s.Create(ctx(t), s), "resource choices require an ordinary private session")
		})
	}
}

func TestResourceResizeSchema(t *testing.T) {
	c := ctx(t)
	record := &v1alpha1.SessionResourceResize{
		HomeUID: "claim-a", Caller: "client/test", At: metav1.Now(),
		Overrides: v1alpha1.SessionComputeResources{CPU: "8", Memory: "24Gi", Tmp: "64Gi"},
		Previous:  v1alpha1.SessionComputeResources{CPU: "4", Memory: "8Gi", Tmp: "8Gi"},
	}
	s := remoteSession()
	s.Spec.ResourceResize = record
	wantInvalid(t, k8s.Create(c, s), "resource resize records require an existing session")
	s.Spec.ResourceResize = nil
	if err := k8s.Create(c, s); err != nil {
		t.Fatal(err)
	}

	bad := s.DeepCopy()
	bad.Spec.ResourceResize = record
	wantInvalid(t, k8s.Update(c, bad), "resources may only increase on a suspended session")
	s.Spec.OperatingMode = v1alpha1.OperatingModeSuspended
	if err := k8s.Update(c, s); err != nil {
		t.Fatal(err)
	}
	s.Status.Phase, s.Status.PodName = v1alpha1.PhaseSuspended, s.Name
	if err := k8s.Status().Update(c, s); err != nil {
		t.Fatal(err)
	}
	bad = s.DeepCopy()
	bad.Spec.ResourceResize = record
	wantInvalid(t, k8s.Update(c, bad), "resources may only increase on a suspended session")
	s.Status.PodName = ""
	if err := k8s.Status().Update(c, s); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, message string
		edit          func(*v1alpha1.SessionResourceResize)
	}{
		{"CPU cap", "up to 8 CPU", func(r *v1alpha1.SessionResourceResize) { r.Overrides.CPU = "8001m" }},
		{"memory cap", "up to 24Gi", func(r *v1alpha1.SessionResourceResize) { r.Overrides.Memory = "25Gi" }},
		{"tmp cap", "up to 64Gi", func(r *v1alpha1.SessionResourceResize) { r.Overrides.Tmp = "65Gi" }},
		{"equal", "recorded tmp must be an increase", func(r *v1alpha1.SessionResourceResize) { r.Previous.Tmp = "64Gi" }},
		{"missing before", "must record every increase", func(r *v1alpha1.SessionResourceResize) { r.Previous.CPU = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := s.DeepCopy()
			bad.Spec.ResourceResize = record.DeepCopy()
			tc.edit(bad.Spec.ResourceResize)
			wantInvalid(t, k8s.Update(c, bad), tc.message)
		})
	}

	s.Spec.SizeResize = &v1alpha1.SessionSizeResize{
		Previous: "M", Size: "L", HomeUID: "claim-a", Caller: "client/test", At: metav1.Now(),
	}
	if err := k8s.Update(c, s); err != nil {
		t.Fatal(err)
	}
	bad = s.DeepCopy()
	bad.Spec.ResourceResize = record.DeepCopy()
	bad.Spec.ResourceResize.HomeUID = "other"
	wantInvalid(t, k8s.Update(c, bad), "resource and size resize records must refer to the same HOME")

	first := record.DeepCopy()
	first.Overrides = v1alpha1.SessionComputeResources{Tmp: "32Gi"}
	first.Previous = v1alpha1.SessionComputeResources{Tmp: "8Gi"}
	s.Spec.ResourceResize = first
	if err := k8s.Update(c, s); err != nil {
		t.Fatal(err)
	}
	bad = s.DeepCopy()
	bad.Spec.ResourceResize = nil
	wantInvalid(t, k8s.Update(c, bad), "a resource resize cannot be cleared")
	bad = s.DeepCopy()
	bad.Spec.ResourceResize.Overrides = v1alpha1.SessionComputeResources{Tmp: "16Gi"}
	wantInvalid(t, k8s.Update(c, bad), "must retain or increase tmp")
	bad = s.DeepCopy()
	bad.Spec.ResourceResize.Overrides = v1alpha1.SessionComputeResources{Memory: "24Gi"}
	bad.Spec.ResourceResize.Previous = v1alpha1.SessionComputeResources{Memory: "8Gi"}
	wantInvalid(t, k8s.Update(c, bad), "must retain or increase tmp")
	bad = s.DeepCopy()
	bad.Spec.ResourceResize.Caller = "another-client"
	wantInvalid(t, k8s.Update(c, bad), "must retain or increase tmp")

	next := first.DeepCopy()
	next.Overrides.Tmp, next.Previous.Tmp = "64Gi", "32Gi"
	s.Spec.ResourceResize = next
	if err := k8s.Update(c, s); err != nil {
		t.Fatal(err)
	}
	s.Spec.OperatingMode = v1alpha1.OperatingModeRunning
	if err := k8s.Update(c, s); err != nil {
		t.Fatalf("unchanged overrides prevented resume: %v", err)
	}
}

func TestConfinedMarkCannotBeCleared(t *testing.T) {
	c := ctx(t)
	plain := taskSession()
	if err := k8s.Create(c, plain); err != nil {
		t.Fatal(err)
	}
	raw := &unstructured.Unstructured{}
	raw.SetGroupVersionKind(v1alpha1.GroupVersion.WithKind("AgentSession"))
	if err := k8s.Get(c, client.ObjectKeyFromObject(plain), raw); err != nil {
		t.Fatal(err)
	}
	if _, present, err := unstructured.NestedBool(raw.Object, "spec", "confined"); err != nil || present {
		t.Fatalf("ordinary session has a confined field: present=%t, err=%v", present, err)
	}

	confined := taskSession()
	confined.Spec.Confined = true
	if err := k8s.Create(c, confined); err != nil {
		t.Fatal(err)
	}
	for _, patch := range []string{`{"spec":{"confined":false}}`, `{"spec":{"confined":null}}`} {
		wantInvalid(t, k8s.Patch(c, confined, client.RawPatch(types.MergePatchType, []byte(patch))), "the confined mark cannot be changed or removed")
	}
	confined.Spec.OperatingMode = v1alpha1.OperatingModeSuspended
	if err := k8s.Update(c, confined); err != nil || !confined.Spec.Confined {
		t.Fatalf("suspending did not retain the confined mark: %v", err)
	}
}

func TestSessionResourceReadingSchema(t *testing.T) {
	at := metav1.NowMicro()
	for _, tc := range []struct {
		name  string
		field string
		edit  func(*v1alpha1.AgentStatus)
	}{
		{name: "valid", edit: func(*v1alpha1.AgentStatus) {}},
		{"negative memory", "sessionMemory", func(a *v1alpha1.AgentStatus) { a.SessionMemory.CurrentBytes = -1 }},
		{"unlimited memory", "sessionMemory", func(a *v1alpha1.AgentStatus) { a.SessionMemory.LimitBytes = 0 }},
		{"huge memory", "sessionMemory", func(a *v1alpha1.AgentStatus) { a.SessionMemory.LimitBytes = v1alpha1.MaxSessionResourceReading + 1 }},
		{"empty HOME", "homeHeadroom", func(a *v1alpha1.AgentStatus) { a.HomeHeadroom.Bytes = nil }},
		{"invalid HOME", "homeHeadroom", func(a *v1alpha1.AgentStatus) { a.HomeHeadroom.Bytes.Available = 101 }},
		{"negative HOME", "homeHeadroom", func(a *v1alpha1.AgentStatus) { a.HomeHeadroom.Bytes.Available = -1 }},
		{"huge HOME", "homeHeadroom", func(a *v1alpha1.AgentStatus) { a.HomeHeadroom.Bytes.Total = v1alpha1.MaxSessionResourceReading + 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := remoteSession()
			if err := k8s.Create(ctx(t), s); err != nil {
				t.Fatal(err)
			}
			s.Status.Agent = &v1alpha1.AgentStatus{
				PodUID: "agent-pod", SessionMemory: &v1alpha1.SessionMemoryStatus{LimitBytes: 4 << 30, ObservedAt: at},
				HomeHeadroom: &v1alpha1.HomeHeadroomStatus{ObservedAt: at, Bytes: &v1alpha1.HomeHeadroomFigure{Total: 100, Available: 50}},
			}
			tc.edit(s.Status.Agent)
			err := k8s.Status().Update(ctx(t), s)
			if tc.field != "" {
				wantInvalid(t, err, tc.field)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			a := get(t, s).Status.Agent
			if a.SessionMemory == nil || a.HomeHeadroom == nil {
				t.Fatal("sample pruned")
			}
		})
	}
}
