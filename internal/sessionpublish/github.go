package sessionpublish

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const githubAPI = "https://api.github.com"

type github struct {
	fallbackNames map[string]bool
	client        *http.Client
	root          string
	repo          string
	token         string
}

type githubFailure struct {
	status int
}

func (e *githubFailure) Error() string {
	return fmt.Sprintf("GitHub refused the publish request (HTTP %d)", e.status)
}

func githubStatus(err error, codes ...int) bool {
	var failure *githubFailure
	if errors.As(err, &failure) {
		for _, code := range codes {
			if failure.status == code {
				return true
			}
		}
	}
	return false
}

// The only callers below build paths from validated repository names, refs,
// object IDs and PR numbers. A redirect is never followed, even on GitHub.
func (g github) request(ctx context.Context, method, path string, query url.Values, in, out any, visibleWrite bool) error {
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return errors.New("could not encode the publish request")
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, g.root+"/repos/"+g.repo+path, body)
	if err != nil {
		return errors.New("could not prepare the GitHub request")
	}
	req.URL.RawQuery = query.Encode()
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+g.token)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := g.client.Do(req)
	if err != nil {
		return githubUnconfirmed(visibleWrite)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if visibleWrite && resp.StatusCode >= 500 {
			return ErrUnknown
		}
		return &githubFailure{status: resp.StatusCode}
	}
	const maxResponse = 16 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil || len(data) > maxResponse || json.Unmarshal(data, out) != nil {
		return githubUnconfirmed(visibleWrite)
	}
	return nil
}

func githubUnconfirmed(visibleWrite bool) error {
	if visibleWrite {
		return ErrUnknown
	}
	return errors.New("could not confirm a GitHub response")
}

type gitObject struct {
	SHA  string `json:"sha"`
	Type string `json:"type"`
}

type gitRef struct {
	Ref    string    `json:"ref"`
	Object gitObject `json:"object"`
}

type repository struct {
	FullName      string `json:"full_name"`
	DefaultBranch string `json:"default_branch"`
}

func (g github) repository(ctx context.Context) (repository, error) {
	var repo repository
	err := g.request(ctx, http.MethodGet, "", nil, nil, &repo, false)
	if err == nil && (!strings.EqualFold(repo.FullName, g.repo) || !validRefName(repo.DefaultBranch)) {
		err = errors.New("GitHub returned a different repository or unsupported default branch")
	}
	return repo, err
}

func validRefName(name string) bool {
	// The ref is used as URL path segments. Keep the alphabet small and
	// reject every ambiguous or special ref component.
	if name == "" || len(name) > 255 || strings.Contains(name, "..") || strings.HasSuffix(name, ".") {
		return false
	}
	for component := range strings.SplitSeq(name, "/") {
		if component == "" || strings.HasPrefix(component, ".") || strings.HasSuffix(component, ".lock") ||
			strings.IndexFunc(component, func(r rune) bool {
				return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && !strings.ContainsRune("._-", r)
			}) >= 0 {
			return false
		}
	}
	return true
}

func (g github) head(ctx context.Context, branch string, optional bool) (string, error) {
	var result gitRef
	err := g.request(ctx, http.MethodGet, "/git/ref/heads/"+branch, nil, nil, &result, false)
	if optional && githubStatus(err, http.StatusNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if result.Ref != "refs/heads/"+branch || result.Object.Type != "commit" || !ValidHead(result.Object.SHA) {
		return "", errors.New("GitHub did not confirm the exact branch ref")
	}
	return result.Object.SHA, nil
}

func (g github) setHead(ctx context.Context, branch, sha string, create bool) error {
	var result gitRef
	var err error
	if create {
		input := map[string]string{"ref": "refs/heads/" + branch, "sha": sha}
		err = g.request(ctx, http.MethodPost, "/git/refs", nil, input, &result, true)
	} else {
		input := struct {
			SHA   string `json:"sha"`
			Force bool   `json:"force"`
		}{SHA: sha}
		err = g.request(ctx, http.MethodPatch, "/git/refs/heads/"+branch, nil, input, &result, true)
	}
	if githubStatus(err, http.StatusConflict, http.StatusUnprocessableEntity, http.StatusNotFound) {
		return fmt.Errorf("%w: GitHub did not accept the branch update", ErrConflict)
	}
	if err != nil {
		return err
	}
	if result.Ref != "refs/heads/"+branch || result.Object.Type != "commit" || result.Object.SHA != sha {
		return ErrUnknown
	}
	return nil
}

type gitCommit struct {
	SHA       string      `json:"sha"`
	Tree      gitObject   `json:"tree"`
	Parents   []gitObject `json:"parents"`
	Message   string      `json:"message"`
	Committer gitIdentity `json:"committer"`
}

type gitIdentity struct {
	Name  string    `json:"name"`
	Email string    `json:"email"`
	Date  time.Time `json:"date"`
}

func (g github) commit(ctx context.Context, sha string) (gitCommit, error) {
	var result gitCommit
	err := g.request(ctx, http.MethodGet, "/git/commits/"+sha, nil, nil, &result, false)
	if err == nil && (result.SHA != sha || !ValidHead(result.Tree.SHA) || result.Committer.Date.IsZero()) {
		err = errors.New("GitHub did not confirm the requested Git commit")
	}
	return result, err
}

func (g github) ancestor(ctx context.Context, ancestor, descendant string) (bool, error) {
	if ancestor == descendant {
		return true, nil
	}
	var result struct {
		Status string    `json:"status"`
		Base   gitObject `json:"merge_base_commit"`
	}
	err := g.request(ctx, http.MethodGet, "/compare/"+ancestor+"..."+descendant, url.Values{"per_page": {"1"}}, nil, &result, false)
	if err != nil {
		return false, err
	}
	if !ValidHead(result.Base.SHA) || result.Status == "" {
		return false, errors.New("GitHub did not confirm a merge base")
	}
	return result.Base.SHA == ancestor && result.Status == "ahead", nil
}

type gitTree struct {
	SHA       string      `json:"sha"`
	Entries   []treeEntry `json:"tree"`
	Truncated bool        `json:"truncated"`
}

type treeEntry struct {
	Path string `json:"path"`
	Mode string `json:"mode"`
	Type string `json:"type"`
	SHA  string `json:"sha"`
}

func (g github) tree(ctx context.Context, sha string, recursive bool) ([]treeEntry, error) {
	var result gitTree
	var query url.Values
	if recursive {
		query = url.Values{"recursive": {"1"}}
	}
	err := g.request(ctx, http.MethodGet, "/git/trees/"+sha, query, nil, &result, false)
	if err != nil {
		return nil, err
	}
	if result.SHA != sha || result.Truncated || result.Entries == nil || len(result.Entries) > maxTreeEntries {
		return nil, errors.New("could not verify the complete Git tree")
	}
	return result.Entries, nil
}

type treeChange struct {
	Path    string  `json:"path"`
	Mode    string  `json:"mode"`
	Type    string  `json:"type"`
	SHA     *string `json:"sha"`
	Content *string `json:"content,omitempty"`
}

// Inline text uses only content. A deletion requires an explicit null SHA.
func (c treeChange) MarshalJSON() ([]byte, error) {
	type wireChange treeChange
	if c.Content == nil {
		return json.Marshal(wireChange(c))
	}
	return json.Marshal(struct {
		Path    string `json:"path"`
		Mode    string `json:"mode"`
		Type    string `json:"type"`
		Content string `json:"content"`
	}{c.Path, c.Mode, c.Type, *c.Content})
}

func (g github) writeTree(ctx context.Context, base string, files []treeChange) (string, error) {
	input := struct {
		Base  string       `json:"base_tree"`
		Files []treeChange `json:"tree"`
	}{base, files}
	return g.writeObject(ctx, "/git/trees", input)
}

func (g github) writeBlob(ctx context.Context, data []byte) (string, error) {
	input := struct {
		Content  []byte `json:"content"`
		Encoding string `json:"encoding"`
	}{data, "base64"}
	if input.Content == nil {
		input.Content = []byte{}
	}
	return g.writeObject(ctx, "/git/blobs", input)
}

func (g github) linkTarget(ctx context.Context, sha string) (string, error) {
	var result struct {
		SHA      string `json:"sha"`
		Encoding string `json:"encoding"`
		Content  []byte `json:"content"`
	}
	err := g.request(ctx, http.MethodGet, "/git/blobs/"+sha, nil, nil, &result, false)
	if err == nil && (result.SHA != sha || result.Encoding != "base64") {
		err = errors.New("GitHub did not confirm the symlink blob")
	}
	return string(result.Content), err
}

func (g github) writeCommit(ctx context.Context, tree, message string, parents []string, date time.Time) (string, error) {
	identity := gitIdentity{
		Name: "dev-env publisher", Email: "dev-env-publisher@users.noreply.github.com", Date: date.UTC(),
	}
	input := struct {
		Tree      string      `json:"tree"`
		Message   string      `json:"message"`
		Parents   []string    `json:"parents"`
		Author    gitIdentity `json:"author"`
		Committer gitIdentity `json:"committer"`
	}{tree, message, parents, identity, identity}
	return g.writeObject(ctx, "/git/commits", input)
}

func (g github) writeObject(ctx context.Context, path string, in any) (string, error) {
	var result gitObject
	err := g.request(ctx, http.MethodPost, path, nil, in, &result, false)
	if err == nil && !ValidHead(result.SHA) {
		err = errors.New("GitHub did not confirm the written Git object")
	}
	return result.SHA, err
}

type prRef struct {
	Ref  string     `json:"ref"`
	SHA  string     `json:"sha"`
	Repo repository `json:"repo"`
}

type pullRequest struct {
	Number   int        `json:"number"`
	State    string     `json:"state"`
	MergedAt *time.Time `json:"merged_at"`
	Title    string     `json:"title"`
	Body     string     `json:"body"`
	Head     prRef      `json:"head"`
	Base     prRef      `json:"base"`
}

func (g github) pulls(ctx context.Context, branch string) ([]pullRequest, error) {
	owner, _, _ := strings.Cut(g.repo, "/")
	query := url.Values{"head": {owner + ":" + branch}, "state": {"all"}, "per_page": {"2"}}
	var result []pullRequest
	err := g.request(ctx, http.MethodGet, "/pulls", query, nil, &result, false)
	if err == nil && result == nil {
		err = errors.New("GitHub did not confirm the branch pull request list")
	}
	return result, err
}

func (g github) writePull(ctx context.Context, number int, branch, base, title, body string) (pullRequest, error) {
	var result pullRequest
	var err error
	if number == 0 {
		input := map[string]string{"head": branch, "base": base, "title": title, "body": body}
		err = g.request(ctx, http.MethodPost, "/pulls", nil, input, &result, true)
	} else {
		input := map[string]string{"title": title, "body": body}
		err = g.request(ctx, http.MethodPatch, "/pulls/"+strconv.Itoa(number), nil, input, &result, true)
	}
	return result, err
}

func (g github) ownsPull(pr pullRequest, branch, base string) bool {
	return pr.Number > 0 && pr.State == "open" && pr.Head.Ref == branch && pr.Base.Ref == base &&
		strings.EqualFold(pr.Head.Repo.FullName, g.repo) && strings.EqualFold(pr.Base.Repo.FullName, g.repo)
}

func readToken(file string) (string, error) {
	f, err := os.OpenFile(file, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", errors.New("the publish token file is unavailable")
	}
	defer func() { _ = f.Close() }()
	const maxToken = 4096
	stat, err := f.Stat()
	if err != nil || !stat.Mode().IsRegular() || stat.Size() > maxToken {
		return "", errors.New("the publish token file must be a bounded regular file")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxToken+1))
	token := strings.TrimSpace(string(data))
	if err != nil || len(data) > maxToken || token == "" ||
		strings.IndexFunc(token, func(r rune) bool { return r < 33 || r > 126 }) >= 0 {
		return "", errors.New("the publish token file is invalid")
	}
	return token, nil
}
