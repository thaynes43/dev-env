package keeper

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestDuetGitHubMintsExactScopes(t *testing.T) {
	app := &GitHubApp{Dir: writeAppDir(t, keys(t)[0]), Permissions: DefaultDevBotPermissions}
	o := Options{Namespace: keeperNS, GHTokenSecret: ghSecret, GitHubApp: app}
	if len(keeperJobs(o)) != 1 || ValidateDuetGitHub(o) != nil {
		t.Fatal("default keeper starts extra mint jobs")
	}
	o.DuetGitHub = DuetGitHubOptions{
		ReadEnabled: true, ReadRepositories: "example/a",
		PublishEnabled: true, PublishRepositories: "example/a,example/b",
	}
	if err := ValidateDuetGitHub(o); err != nil {
		t.Fatal(err)
	}
	for _, fixture := range []struct {
		kind string
		bad  string
	}{
		{"read", ""}, {"publish", ""}, {"publish", "permissions"}, {"read", "workflows"}, {"publish", "owner"},
	} {
		t.Run(fixture.kind+"/"+fixture.bad, func(t *testing.T) {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "POST" || !strings.HasSuffix(r.URL.Path, "/access_tokens") ||
					!strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
					t.Error("the keeper did not use the existing App installation mint endpoint")
				}
				var input struct {
					Permissions  map[string]string
					Repositories []string
				}
				if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
					t.Error(err)
				}
				want := duetGitHubRead
				count := 1
				if fixture.kind == "publish" {
					want, count = duetGitHubPublish, 2
				}
				if !maps.Equal(want, input.Permissions) || len(input.Repositories) != count {
					t.Error("the mint did not request the exact down-scoped grant")
				}
				repos := make([]map[string]string, 0, len(input.Repositories))
				for _, repo := range input.Repositories {
					name := "example/" + repo
					if fixture.bad == "owner" {
						name = "elsewhere/" + repo
					}
					repos = append(repos, map[string]string{"full_name": name})
				}
				input.Permissions["metadata"] = "read"
				if fixture.bad == "permissions" {
					delete(input.Permissions, "pull_requests")
				}
				if fixture.bad == "workflows" {
					input.Permissions["workflows"] = "write"
				}
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"token": "made-up-test-token", "expires_at": time.Now().Add(time.Hour).Format(time.RFC3339),
					"permissions": input.Permissions, "repositories": repos, "repository_selection": "selected",
				})
			}))
			defer srv.Close()
			app.APIURL, app.HTTP = srv.URL, srv.Client()
			jobs := keeperJobs(o)
			if len(jobs) != 3 || jobs[1].Secret != (types.NamespacedName{Namespace: ghSecret.Namespace, Name: DuetGitHubSecret}) ||
				jobs[2].Secret != (types.NamespacedName{Namespace: keeperNS, Name: SessionPublishSecret}) ||
				jobs[1].secretType != duetGitHubType || jobs[2].secretType != sessionPublishType {
				t.Fatal("the confined credentials do not have dedicated Secret destinations")
			}
			job := jobs[1]
			if fixture.kind == "publish" {
				job = jobs[2]
			}
			res, err := job.Refresh(t.Context())
			if fixture.bad == "" && (err != nil || res.Value.Empty()) {
				t.Fatalf("valid grant failed: %v", err)
			}
			if fixture.bad != "" && (err == nil || !res.Value.Empty()) {
				t.Fatal("keeper accepted a widened or unconfirmed token grant")
			}
		})
	}
}

func TestDuetGitHubRejectsSecretAndRepositoryCollisions(t *testing.T) {
	base := Options{
		Namespace: keeperNS, GHTokenSecret: ghSecret, GitHubApp: &GitHubApp{},
		DuetGitHub: DuetGitHubOptions{ReadEnabled: true, ReadRepositories: "example/a",
			PublishEnabled: true, PublishRepositories: "example/a"},
	}
	for _, change := range []func(*Options){
		func(o *Options) { o.GHTokenSecret.Name = DuetGitHubSecret },
		func(o *Options) {
			o.OpsGHTokenSecret = types.NamespacedName{Namespace: ghSecret.Namespace, Name: DuetGitHubSecret}
		},
		func(o *Options) { o.ClaudeAuth.LiveSecret = DuetGitHubSecret },
		func(o *Options) { o.CodexAuth.JournalSecret = SessionPublishSecret },
		func(o *Options) { o.DuetGitHub.PublishRepositories = "" },
		func(o *Options) { o.DuetGitHub.PublishRepositories = "example/a,other/b" },
		func(o *Options) { o.Namespace = ghSecret.Namespace },
	} {
		changed := base
		change(&changed)
		if ValidateDuetGitHub(changed) == nil {
			t.Fatal("keeper accepted an aliased destination or unbounded repository grant")
		}
	}
}

func TestDuetMintPatchRejectsAnExistingSecretOfAnotherType(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c, err := client.New(envConfig(t), client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "duet-mint-test-"}}
	if err := c.Create(t.Context(), ns); err != nil {
		t.Fatal(err)
	}
	writer := SecretWriter{Client: c}
	for _, mode := range []corev1.SecretType{corev1.SecretTypeOpaque, sessionPublishType} {
		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ns.Name, GenerateName: "fixture-"},
			Type: mode, Data: map[string][]byte{GHTokenKey: []byte("existing-test-value")}}
		if err := c.Create(t.Context(), secret); err != nil {
			t.Fatal(err)
		}
		key := client.ObjectKeyFromObject(secret)
		err := writer.write(t.Context(), key, sessionPublishType, GHTokenKey, []byte("replacement-test-value"), time.Now().Add(time.Hour), time.Now())
		if mode == corev1.SecretTypeOpaque && !apierrors.IsInvalid(err) || mode == sessionPublishType && err != nil {
			t.Fatalf("patch for Secret type %s: %v", mode, err)
		}
		if err := c.Get(t.Context(), key, secret); err != nil {
			t.Fatal(err)
		}
		want := "existing-test-value"
		if mode == sessionPublishType {
			want = "replacement-test-value"
		}
		if string(secret.Data[GHTokenKey]) != want {
			t.Fatal("the patch wrote to a Secret with the wrong purpose")
		}
	}
}
