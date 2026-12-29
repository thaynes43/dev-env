package keeper

import (
	"errors"
	"maps"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/thaynes43/dev-env/internal/sessionpublish"
)

const (
	DuetGitHubSecret     = "dev-env-duet-gh-token"
	SessionPublishSecret = "dev-env-session-publish-token"

	duetGitHubType     corev1.SecretType = "dev-env.haynesops.com/duet-github-token"
	sessionPublishType corev1.SecretType = "dev-env.haynesops.com/session-publish-token"
)

type DuetGitHubOptions struct {
	ReadEnabled         bool
	ReadRepositories    string
	PublishEnabled      bool
	PublishRepositories string
}

var (
	duetGitHubRead = map[string]string{
		"contents": "read", "pull_requests": "read", "issues": "read", "checks": "read", "actions": "read",
	}
	duetGitHubPublish = map[string]string{"contents": "write", "pull_requests": "write"}
)

type duetMint struct {
	name         string
	target       types.NamespacedName
	secretType   corev1.SecretType
	repositories string
	permissions  map[string]string
}

func duetMints(o Options) []duetMint {
	var mints []duetMint
	if o.DuetGitHub.ReadEnabled {
		mints = append(mints, duetMint{
			name: "duet-gh-token", target: types.NamespacedName{Namespace: o.GHTokenSecret.Namespace, Name: DuetGitHubSecret},
			secretType: duetGitHubType, repositories: o.DuetGitHub.ReadRepositories, permissions: duetGitHubRead,
		})
	}
	if o.DuetGitHub.PublishEnabled {
		mints = append(mints, duetMint{
			name: "session-publish-token", target: types.NamespacedName{Namespace: o.Namespace, Name: SessionPublishSecret},
			secretType: sessionPublishType, repositories: o.DuetGitHub.PublishRepositories, permissions: duetGitHubPublish,
		})
	}
	return mints
}

// ValidateDuetGitHub rejects collisions with existing configured Secret
// destinations. Kubernetes also checks the dedicated immutable Secret type
// on each patch, so an unrelated live Secret cannot be overwritten.
func ValidateDuetGitHub(o Options) error {
	mints := duetMints(o)
	if len(mints) == 0 {
		return nil
	}
	if o.GitHubApp == nil || o.Namespace == "" || o.GHTokenSecret.Namespace == "" ||
		o.DuetGitHub.PublishEnabled && o.Namespace == o.GHTokenSecret.Namespace {
		return errors.New("enabled Duet GitHub tokens require the dev GitHub App and a private namespace for publishing")
	}
	existing := []types.NamespacedName{
		o.GHTokenSecret, o.OpsGHTokenSecret,
		{Namespace: o.GHTokenSecret.Namespace, Name: DefaultGHTokenSecret},
		{Namespace: o.GHTokenSecret.Namespace, Name: DefaultOpsGHTokenSecret},
		{Namespace: o.GHTokenSecret.Namespace, Name: o.CodexAuth.LiveSecret},
		{Namespace: o.GHTokenSecret.Namespace, Name: o.ClaudeAuth.LiveSecret},
		{Namespace: o.GHTokenSecret.Namespace, Name: o.HWSSHGrants.KeySecret},
		{Namespace: o.Namespace, Name: o.CodexAuth.JournalSecret},
		{Namespace: o.Namespace, Name: o.ClaudeAuth.JournalSecret},
		{Namespace: o.Namespace, Name: o.ProxmoxGrants.JournalSecret},
		{Namespace: o.Namespace, Name: o.RaisePages.KeySecret},
	}
	for _, mint := range mints {
		if slices.Contains(existing, mint.target) {
			return errors.New("a Duet GitHub token would overwrite an existing Secret destination")
		}
		existing = append(existing, mint.target)
		full, err := sessionpublish.Repositories(mint.repositories)
		if err != nil || len(full) == 0 {
			return errors.New("each enabled Duet GitHub token needs a list of approved owner/repository names")
		}
		owner, _, _ := strings.Cut(full[0], "/")
		for _, repo := range full[1:] {
			next, _, _ := strings.Cut(repo, "/")
			if next != owner {
				return errors.New("a Duet GitHub token can scope repositories from only one installation owner")
			}
		}
	}
	return nil
}

func duetGitHubJobs(o Options) []Job {
	var jobs []Job
	for _, mint := range duetMints(o) {
		full, _ := sessionpublish.Repositories(mint.repositories)
		names := make([]string, 0, len(full))
		for _, repo := range full {
			_, name, _ := strings.Cut(repo, "/")
			names = append(names, name)
		}
		app := *o.GitHubApp
		app.Permissions = maps.Clone(mint.permissions)
		app.Repositories = names
		app.exactRepositories = full
		job := GitHubTokenJob(mint.name, &app, mint.target)
		job.secretType = mint.secretType
		jobs = append(jobs, job)
	}
	return jobs
}

func (a *GitHubApp) validateExactGitHubGrant(permissions map[string]string, names []string) error {
	if len(a.exactRepositories) == 0 {
		return nil
	}
	actual := make([]string, 0, len(names))
	for _, name := range names {
		actual = append(actual, strings.ToLower(name))
	}
	slices.Sort(actual)
	want := slices.Clone(a.exactRepositories)
	slices.Sort(want)
	if !slices.Equal(actual, want) {
		return errors.New("GitHub did not confirm the exact Duet token repository list")
	}
	allowed := maps.Clone(a.Permissions)
	allowed["metadata"] = "read" // GitHub adds mandatory repository metadata.
	if len(a.MissingPermissions(permissions)) != 0 {
		return errors.New("GitHub did not confirm all requested Duet token permissions")
	}
	for name, level := range permissions {
		if allowed[name] != level || level == "" {
			return errors.New("GitHub returned an unexpected Duet token permission")
		}
	}
	return nil
}
