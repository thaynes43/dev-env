// Package sessionpublish confines GitHub publishing to one session's branch
// and pull request. It never executes Git or caller-provided code.
package sessionpublish

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

var (
	ErrConflict = errors.New("publish conflict")
	ErrUnknown  = errors.New("publish outcome is unknown")
	ErrInput    = errors.New("invalid publish input")
	ErrRepo     = errors.New("the session repository is outside the publish list")
)

type Publisher struct {
	tokenFile       string
	codexConfigFile string
	repos           []string
	root            string
	client          *http.Client
	status          publishStatusCache
}

// New returns nil unless both operator flags are set. The credential is read on
// each publish so a mounted Secret can rotate without an operator restart.
func New(tokenFile, repositories, codexConfigFile string) (*Publisher, error) {
	if tokenFile == "" || repositories == "" {
		return nil, nil
	}
	if codexConfigFile == "" {
		return nil, errors.New("publishing needs the path of the mounted agentd Codex configuration")
	}
	repos, err := Repositories(repositories)
	if err != nil {
		return nil, err
	}
	return &Publisher{
		tokenFile:       tokenFile,
		codexConfigFile: codexConfigFile,
		repos:           repos,
		root:            githubAPI,
		client: &http.Client{
			Timeout: 10 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

// ConfigError says why publishing is refused for now. The file belongs to one
// optional feature, so a bad one refuses each publish and never stops the operator.
func (p *Publisher) ConfigError() error {
	_, err := publishFallbackNames(p.codexConfigFile)
	return err
}

func (p *Publisher) Allows(repo string) bool {
	return slices.Contains(p.repos, strings.ToLower(repo))
}

// Publish receives the repository and identity from the operator, never from
// the request. beforeGitHub is called after local validation and before the
// first GitHub request. admit is called after the read-only checks and before any
// write. authorize is called again immediately before each visible write.
func (p *Publisher) Publish(ctx context.Context, repo, session, uid string, req apiv1.PublishRequest, beforeGitHub, admit, authorize func(context.Context) error) (apiv1.PublishResult, error) {
	repo = strings.ToLower(repo)
	if !p.Allows(repo) || !sessionName.MatchString(session) || uid == "" || beforeGitHub == nil || admit == nil || authorize == nil {
		return apiv1.PublishResult{}, ErrRepo
	}
	token, err := readToken(p.tokenFile)
	if err != nil {
		return apiv1.PublishResult{}, err
	}
	var fallbacks map[string]bool
	if p.codexConfigFile != "" {
		fallbacks, err = publishFallbackNames(p.codexConfigFile)
		if err != nil {
			return apiv1.PublishResult{}, err
		}
	}
	if err := validate(req, fallbacks); err != nil {
		return apiv1.PublishResult{}, fmt.Errorf("%w: %w", ErrInput, err)
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()

	if err := beforeGitHub(ctx); err != nil {
		return apiv1.PublishResult{}, err
	}
	g := github{client: p.client, root: p.root, repo: repo, token: token, fallbackNames: fallbacks}
	return g.publish(ctx, "duet/"+session, digest([]byte(uid)), req, admit, authorize)
}

func publishFallbackNames(path string) (map[string]bool, error) {
	fallbacks, err := protocol.CodexPublishingFallbacks(path)
	if err != nil || len(fallbacks) > 128 {
		return nil, errors.New("publishing needs a valid mounted agentd Codex configuration")
	}
	names := make(map[string]bool, len(fallbacks))
	for _, name := range fallbacks {
		if strings.ContainsRune(name, '/') || !validPath(name) {
			return nil, errors.New("publishing cannot verify a configured repository instruction file name")
		}
		names[fold(name)] = true
	}
	return names, nil
}

// RefUpdated reports a confirmed branch write followed by a failure to
// confirm the pull request. The operator can include the safe branch head.
type RefUpdated struct {
	Head string
	Err  error
}

func (e *RefUpdated) Error() string { return e.Err.Error() }
func (e *RefUpdated) Unwrap() error { return e.Err }

func (g github) publish(ctx context.Context, branch, owner string, req apiv1.PublishRequest, admit, authorize func(context.Context) error) (result apiv1.PublishResult, failure error) {
	var zero apiv1.PublishResult
	repo, err := g.repository(ctx)
	if err != nil {
		return zero, err
	}
	if strings.HasPrefix(strings.ToLower(repo.DefaultBranch), "duet/") {
		return zero, errors.New("the repository default branch cannot be in the duet namespace")
	}
	defaultTip, err := g.head(ctx, repo.DefaultBranch, false)
	if err != nil {
		return zero, err
	}
	ok, err := g.ancestor(ctx, req.Base, defaultTip)
	if err != nil {
		return zero, err
	}
	if !ok {
		return zero, fmt.Errorf("%w: the base commit is outside the default branch history", ErrConflict)
	}

	head, err := g.head(ctx, branch, true)
	if err != nil {
		return zero, err
	}
	parents := []string{req.Base}
	var keys []string
	repeat := false
	if head != "" {
		previous, err := g.commit(ctx, head)
		if err != nil {
			return zero, err
		}
		var previousBase string
		keys, previousBase = publishedIntents(previous.Message, owner)
		if len(keys) == 0 {
			return zero, fmt.Errorf("%w: the existing branch belongs to another publish history", ErrConflict)
		}
		repeat = keys[len(keys)-1] == req.Key
		if !repeat {
			if slices.Contains(keys, req.Key) {
				return zero, fmt.Errorf("%w: this intent was published on an earlier head", ErrConflict)
			}
			advancesBase, err := g.ancestor(ctx, previousBase, req.Base)
			if err != nil {
				return zero, err
			}
			if !advancesBase {
				return zero, fmt.Errorf("%w: the base is older than the branch's previous published base", ErrConflict)
			}
			parents = []string{head}
			hasBase, err := g.ancestor(ctx, req.Base, head)
			if err != nil {
				return zero, err
			}
			if !hasBase {
				parents = append(parents, req.Base)
			}
		}
	}

	base, err := g.commit(ctx, req.Base)
	if err != nil {
		return zero, err
	}
	entries, err := g.tree(ctx, base.Tree.SHA, true)
	if err != nil {
		return zero, err
	}
	index, err := indexTree(entries)
	if err != nil {
		return zero, err
	}
	workflows, err := index.workflows()
	if err != nil {
		return zero, err
	}
	if err := g.checkWorkflows(ctx, req.Base, defaultTip, workflows); err != nil {
		return zero, err
	}
	pr, err := g.currentPull(ctx, branch, repo.DefaultBranch)
	if err != nil {
		return zero, err
	}
	title, body := defuse(req.Title), pullReviewNotice
	if req.Body != "" {
		body += "\n\n" + defuse(req.Body)
	}
	if !repeat {
		changes, err := index.plan(ctx, g, req.Files)
		if err != nil {
			return zero, fmt.Errorf("%w: %w", ErrInput, err)
		}
		if err := admit(ctx); err != nil {
			return zero, err
		}
		message := publishMessage(title, owner, req.Base, append(keys, req.Key))
		commit, err := g.build(ctx, base, message, parents, changes, req.Files)
		if err != nil {
			return zero, err
		}

		latestDefault, err := g.head(ctx, repo.DefaultBranch, false)
		if err != nil {
			return zero, err
		}
		if latestDefault != defaultTip {
			ok, err := g.ancestor(ctx, req.Base, latestDefault)
			if err != nil {
				return zero, err
			}
			if !ok {
				return zero, fmt.Errorf("%w: the default branch moved during publish", ErrConflict)
			}
			if err := g.checkWorkflows(ctx, req.Base, latestDefault, workflows); err != nil {
				return zero, err
			}
		}
		if err := g.requireHead(ctx, branch, head); err != nil {
			return zero, err
		}
		if err := authorize(ctx); err != nil {
			return zero, err
		}
		if err := g.setHead(ctx, branch, commit, head == ""); err != nil {
			return zero, err
		}
		head = commit
		defer func() {
			if failure != nil {
				failure = &RefUpdated{Head: head, Err: failure}
			}
		}()
	}

	if pr.Number > 0 && pr.Title == title && pr.Body == body && pr.Head.SHA == head {
		if err := g.requireHead(ctx, branch, head); err != nil {
			return zero, err
		}
		return g.receipt(pr, head), nil
	}

	// Keep the last external read and fresh authorization next to the write.
	// GitHub checks a fast-forward on refs, but a PR update has no head
	// precondition. Confirm the reported head and read it again after writing.
	if err := g.requireHead(ctx, branch, head); err != nil {
		return zero, err
	}
	if repeat {
		if err := admit(ctx); err != nil {
			return zero, err
		}
	}
	if err := authorize(ctx); err != nil {
		return zero, err
	}
	saved, err := g.writePull(ctx, pr.Number, branch, repo.DefaultBranch, title, body)
	if err != nil {
		return zero, err
	}
	if !g.ownsPull(saved, branch, repo.DefaultBranch) || saved.Head.SHA != head ||
		(pr.Number != 0 && saved.Number != pr.Number) || g.requireHead(ctx, branch, head) != nil {
		return zero, ErrUnknown
	}
	return g.receipt(saved, head), nil
}

func (g github) checkWorkflows(ctx context.Context, base, tip, baseWorkflows string) error {
	if tip == base {
		return nil
	}
	commit, err := g.commit(ctx, tip)
	if err != nil {
		return err
	}
	latestWorkflows, err := g.workflowTree(ctx, commit)
	if err != nil {
		return err
	}
	if latestWorkflows != baseWorkflows {
		return fmt.Errorf("%w: workflow files changed on the default branch. Update the worktree from the default branch", ErrConflict)
	}
	return nil
}

func (g github) currentPull(ctx context.Context, branch, base string) (pullRequest, error) {
	pulls, err := g.pulls(ctx, branch)
	if err != nil {
		return pullRequest{}, err
	}
	if len(pulls) == 0 {
		return pullRequest{}, nil
	}
	if len(pulls) != 1 || !g.ownsPull(pulls[0], branch, base) {
		return pullRequest{}, fmt.Errorf("%w: the branch already has a closed or differently targeted pull request", ErrConflict)
	}
	return pulls[0], nil
}

func (g github) receipt(pr pullRequest, head string) apiv1.PublishResult {
	return apiv1.PublishResult{URL: "https://github.com/" + g.repo + "/pull/" + strconv.Itoa(pr.Number), Head: head}
}

func (g github) requireHead(ctx context.Context, branch, expected string) error {
	actual, err := g.head(ctx, branch, true)
	if err != nil {
		return err
	}
	if actual != expected {
		return fmt.Errorf("%w: the branch moved during publish", ErrConflict)
	}
	return nil
}

func (g github) build(ctx context.Context, base gitCommit, message string, parents []string, changes []treeChange, files []apiv1.PublishFile) (string, error) {
	for i := range changes {
		if files[i].Delete {
			continue
		}
		data := *files[i].Content
		if utf8.Valid(data) && !slices.Contains(data, byte(0)) {
			content := string(data)
			changes[i].Content = &content
			continue
		}
		sha, err := g.writeBlob(ctx, data)
		if err != nil {
			return "", err
		}
		changes[i].SHA = &sha
	}
	slices.SortFunc(changes, func(a, b treeChange) int { return strings.Compare(a.Path, b.Path) })
	tree, err := g.writeTree(ctx, base.Tree.SHA, changes)
	if err != nil {
		return "", err
	}
	// A stable date and tree give identical concurrent intents the same Git
	// commit ID, even when two operator replicas submit the objects.
	return g.writeCommit(ctx, tree, message, parents, base.Committer.Date)
}

const (
	pullReviewNotice = "From a Claude Duet session. Review this change by reading it. Run it only in CI."
	sessionTrailer   = "Dev-Env-Publish-Session: "
	baseTrailer      = "Dev-Env-Publish-Base: "
	intentsTrailer   = "Dev-Env-Publish-Intents: "
)

func publishMessage(title, owner, base string, keys []string) string {
	return title + "\n\n" + sessionTrailer + owner + "\n" + baseTrailer + base + "\n" + intentsTrailer + strings.Join(keys, ",")
}

func publishedIntents(message, owner string) ([]string, string) {
	lines := strings.Split(message, "\n")
	if len(lines) != 5 || lines[1] != "" || lines[2] != sessionTrailer+owner {
		return nil, ""
	}
	base, found := strings.CutPrefix(lines[3], baseTrailer)
	intents, ok := strings.CutPrefix(lines[4], intentsTrailer)
	if !found || !ok || !ValidHead(base) {
		return nil, ""
	}
	keys := strings.Split(intents, ",")
	for _, key := range keys {
		if !intentID.MatchString(key) {
			return nil, ""
		}
	}
	return keys, base
}
