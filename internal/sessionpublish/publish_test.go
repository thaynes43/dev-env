package sessionpublish

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

const (
	testRepo    = "example/publish"
	testSession = "duet-fixture"
	testBranch  = "duet/" + testSession
	testPrefix  = "/repos/" + testRepo
)

var (
	testOld       = strings.Repeat("a", 40)
	testMain      = strings.Repeat("b", 40)
	testOldTree   = strings.Repeat("c", 40)
	testMainTree  = strings.Repeat("d", 40)
	testWorkflows = strings.Repeat("e", 40)
	testBlob      = strings.Repeat("f", 40)
	testMoved     = strings.Repeat("9", 40)
	testDate      = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
)

type fakeGitHub struct {
	t                *testing.T
	mu               sync.Mutex
	calls            []string
	commits          map[string]gitCommit
	trees            map[string][]treeEntry
	blobs            map[string][]byte
	main, head       string
	pr               pullRequest
	moveOnPatch      bool
	unknownAfterRef  bool
	unknownAfterPull bool
}

func newFakeGitHub(t *testing.T) (*fakeGitHub, *Publisher) {
	t.Helper()
	f := &fakeGitHub{
		t: t, main: testMain,
		commits: map[string]gitCommit{
			testOld:  {SHA: testOld, Tree: gitObject{SHA: testOldTree}, Committer: gitIdentity{Date: testDate}},
			testMain: {SHA: testMain, Tree: gitObject{SHA: testMainTree}, Committer: gitIdentity{Date: testDate}, Parents: []gitObject{{SHA: testOld}}},
		},
		trees: make(map[string][]treeEntry),
		blobs: map[string][]byte{testBlob: []byte("base data")},
	}
	f.trees[testOldTree] = []treeEntry{
		{Path: ".github", Mode: modeTree, Type: "tree", SHA: testWorkflows},
		{Path: "old.txt", Mode: modeFile, Type: "blob", SHA: testBlob},
	}
	f.trees[testMainTree] = append(slices.Clone(f.trees[testOldTree]), treeEntry{Path: "new-main.txt", Mode: modeFile, Type: "blob", SHA: testBlob})
	server := httptest.NewServer(http.HandlerFunc(f.serveHTTP))
	t.Cleanup(server.Close)
	credential := filepath.Join(t.TempDir(), "install-token")
	if err := os.WriteFile(credential, []byte("made-up-credential\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(t.TempDir(), "codex.toml")
	if err := os.WriteFile(config, []byte("project_doc_fallback_filenames = ['CLAUDE.md']"), 0o600); err != nil {
		t.Fatal(err)
	}
	publisher, err := New(credential, testRepo, config)
	if err != nil {
		t.Fatal(err)
	}
	publisher.root = server.URL
	return f, publisher
}

func (f *fakeGitHub) ancestor(base, head string) bool {
	if base == head {
		return true
	}
	for _, parent := range f.commits[head].Parents {
		if f.ancestor(base, parent.SHA) {
			return true
		}
	}
	return false
}

func (f *fakeGitHub) serveHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path, ok := strings.CutPrefix(r.URL.Path, testPrefix)
	f.calls = append(f.calls, r.Method+" "+r.URL.RequestURI())
	if !ok || r.Header.Get("Authorization") != "Bearer made-up-credential" ||
		r.Header.Get("X-GitHub-Api-Version") != "2022-11-28" {
		f.t.Error("publisher left the configured GitHub repository or sent an unbound request")
		w.WriteHeader(http.StatusForbidden)
		return
	}
	query := r.URL.Query()
	answer := func(data any) { _ = json.NewEncoder(w).Encode(data) }
	read := func(out any) string {
		raw, err := io.ReadAll(r.Body)
		if err != nil || json.Unmarshal(raw, out) != nil {
			f.t.Errorf("could not read fake GitHub request for %s", path)
		}
		return digest(raw)[:40]
	}
	ref := func(branch, sha string) gitRef {
		return gitRef{Ref: "refs/heads/" + branch, Object: gitObject{Type: "commit", SHA: sha}}
	}
	switch {
	case r.Method == "GET" && path == "":
		answer(repository{FullName: testRepo, DefaultBranch: "main"})
	case r.Method == "GET" && path == "/git/ref/heads/main":
		answer(ref("main", f.main))
	case r.Method == "GET" && path == "/git/ref/heads/"+testBranch:
		if f.head == "" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		answer(ref(testBranch, f.head))
	case r.Method == "GET" && strings.HasPrefix(path, "/compare/"):
		left, right, ok := strings.Cut(strings.TrimPrefix(path, "/compare/"), "...")
		if !ok || !ValidHead(left) || !ValidHead(right) || query.Encode() != "per_page=1" {
			f.t.Errorf("unexpected compare URL %s", r.URL.RequestURI())
		}
		base, status := testOld, "diverged"
		if f.ancestor(left, right) {
			base, status = left, "ahead"
		}
		answer(map[string]any{"status": status, "merge_base_commit": gitObject{SHA: base}})
	case r.Method == "GET" && strings.HasPrefix(path, "/git/commits/"):
		sha := strings.TrimPrefix(path, "/git/commits/")
		if !ValidHead(sha) || f.commits[sha].SHA != sha {
			f.t.Errorf("unexpected commit URL %s", path)
		}
		answer(f.commits[sha])
	case r.Method == "GET" && strings.HasPrefix(path, "/git/trees/"):
		sha := strings.TrimPrefix(path, "/git/trees/")
		if !ValidHead(sha) || f.trees[sha] == nil || query.Encode() != "" && query.Encode() != "recursive=1" {
			f.t.Errorf("unexpected tree URL %s", path)
		}
		entries := f.trees[sha]
		if query.Get("recursive") == "" {
			entries = slices.DeleteFunc(slices.Clone(entries), func(e treeEntry) bool { return strings.Contains(e.Path, "/") })
		}
		answer(gitTree{SHA: sha, Entries: entries})
	case r.Method == "GET" && strings.HasPrefix(path, "/git/blobs/"):
		sha := strings.TrimPrefix(path, "/git/blobs/")
		if !ValidHead(sha) || f.blobs[sha] == nil {
			f.t.Errorf("unexpected blob URL %s", path)
		}
		answer(map[string]any{"sha": sha, "content": f.blobs[sha], "encoding": "base64"})
	case r.Method == "POST" && path == "/git/blobs":
		var input struct {
			Content  []byte
			Encoding string
		}
		sha := read(&input)
		if input.Content == nil || input.Encoding != "base64" {
			f.t.Error("expected an explicit base64 blob")
		}
		f.blobs[sha] = input.Content
		answer(gitObject{SHA: sha})
	case r.Method == "POST" && path == "/git/trees":
		var input struct {
			Base    string       `json:"base_tree"`
			Changes []treeChange `json:"tree"`
		}
		sha := read(&input)
		if f.trees[input.Base] == nil {
			f.t.Error("missing base tree")
		}
		entries := slices.Clone(f.trees[input.Base])
		for _, change := range input.Changes {
			entries = slices.DeleteFunc(entries, func(e treeEntry) bool { return e.Path == change.Path })
			switch {
			case change.Content != nil:
				if change.SHA != nil {
					f.t.Error("inline tree entry also sent a blob SHA")
				}
				sha := digest([]byte(*change.Content))[:40]
				f.blobs[sha] = []byte(*change.Content)
				entries = append(entries, treeEntry{Path: change.Path, Mode: change.Mode, Type: change.Type, SHA: sha})
			case change.SHA != nil:
				entries = append(entries, treeEntry{Path: change.Path, Mode: change.Mode, Type: change.Type, SHA: *change.SHA})
			}
		}
		f.trees[sha] = entries
		answer(gitObject{SHA: sha})
	case r.Method == "POST" && path == "/git/commits":
		var input struct {
			Tree, Message     string
			Parents           []string
			Author, Committer gitIdentity
		}
		sha := read(&input)
		if f.trees[input.Tree] == nil || input.Author != input.Committer || input.Committer.Date.IsZero() {
			f.t.Error("missing commit tree or stable author and committer")
		}
		commit := gitCommit{SHA: sha, Tree: gitObject{SHA: input.Tree}, Message: input.Message, Committer: input.Committer}
		for _, parent := range input.Parents {
			commit.Parents = append(commit.Parents, gitObject{SHA: parent})
		}
		f.commits[sha] = commit
		answer(gitObject{SHA: sha})
	case r.Method == "POST" && path == "/git/refs":
		var input struct{ Ref, SHA string }
		read(&input)
		if input.Ref != "refs/heads/"+testBranch || f.commits[input.SHA].SHA == "" || f.head != "" {
			f.t.Error("invalid branch creation")
			w.WriteHeader(http.StatusConflict)
			return
		}
		f.head = input.SHA
		if f.unknownAfterRef {
			f.unknownAfterRef = false
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		answer(ref(testBranch, f.head))
	case r.Method == "PATCH" && path == "/git/refs/heads/"+testBranch:
		var input struct {
			SHA   string
			Force *bool
		}
		read(&input)
		if input.Force == nil || *input.Force || f.commits[input.SHA].SHA == "" {
			f.t.Error("ref update was not an explicit non-force update to a published commit")
		}
		if f.moveOnPatch {
			f.head = testMoved
		}
		if !f.ancestor(f.head, input.SHA) {
			w.WriteHeader(http.StatusConflict)
			return
		}
		f.head = input.SHA
		answer(ref(testBranch, f.head))
	case r.Method == "GET" && path == "/pulls":
		if query.Get("head") != "example:"+testBranch || query.Get("state") != "all" || query.Get("per_page") != "2" || len(query) != 3 {
			f.t.Errorf("unexpected pull request list query %s", r.URL.RawQuery)
		}
		if f.pr.Number == 0 {
			answer([]pullRequest{})
			return
		}
		if f.head != "" {
			f.pr.Head.SHA = f.head
		}
		answer([]pullRequest{f.pr})
	case r.Method == "GET" && strings.HasSuffix(path, "/check-runs"):
		if path != "/commits/"+f.head+"/check-runs" || query.Get("per_page") != "100" {
			f.t.Error("status used the wrong check head or bound")
		}
		answer(map[string]any{"total_count": 1, "check_runs": []apiv1.PublishedCheck{
			{Name: "CI - Success", Status: "completed", Conclusion: "success"},
		}})
	case r.Method == "GET" && path == "/pulls/7/comments":
		if query.Get("per_page") != "25" || query.Get("sort") != "updated" {
			f.t.Error("status did not request bounded recent review comments")
		}
		answer([]map[string]any{{"id": 3, "body": "Review.\x1b " + "ghs_" + strings.Repeat("fictional", 5),
			"path": "example.go", "line": 4, "user": map[string]string{"login": "reviewer"}}})
	case r.Method == "POST" && path == "/pulls", r.Method == "PATCH" && path == "/pulls/7":
		var input map[string]string
		read(&input)
		if r.Method == "POST" {
			if f.pr.Number != 0 || len(input) != 4 || input["head"] != testBranch || input["base"] != "main" {
				f.t.Error("invalid pull request creation")
			}
			f.pr = pullRequest{Number: 7, State: "open",
				Head: prRef{Ref: testBranch, Repo: repository{FullName: testRepo}},
				Base: prRef{Ref: "main", Repo: repository{FullName: testRepo}}}
		} else if len(input) != 2 || f.pr.Number != 7 {
			f.t.Error("pull request update must change only the existing title and body")
		}
		f.pr.Head.SHA, f.pr.Title, f.pr.Body = f.head, input["title"], input["body"]
		if f.unknownAfterPull {
			f.unknownAfterPull = false
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		answer(f.pr)
	default:
		f.t.Errorf("publish used a non-allowlisted GitHub call: %s %s", r.Method, r.URL.RequestURI())
		w.WriteHeader(http.StatusForbidden)
	}
}

func (f *fakeGitHub) mutations() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var writes []string
	for _, call := range f.calls {
		if !strings.HasPrefix(call, "GET ") {
			writes = append(writes, strings.Replace(call, testPrefix, "", 1))
		}
	}
	return writes
}

func intent(base, title string, files ...apiv1.PublishFile) apiv1.PublishRequest {
	req := apiv1.PublishRequest{Base: base, Title: title, Body: "Fixes #42. Thanks @example.", Files: files}
	req.Key = IntentKey(req)
	return req
}

func content(path, mode, value string) apiv1.PublishFile {
	body := []byte(value)
	return apiv1.PublishFile{Path: path, Mode: mode, Content: &body}
}

func allow(context.Context) error { return nil }

func TestPublishOnlyGitHubDataAndPullRequestCalls(t *testing.T) {
	f, publisher := newFakeGitHub(t)
	first := intent(testOld, "A change from @someone", content("first.txt", modeFile, "\x00"), apiv1.PublishFile{Path: "old.txt", Delete: true})
	allowed := 0
	authorize := func(context.Context) error { allowed++; return nil }
	result, err := publisher.Publish(t.Context(), "Example/Publish", testSession, "session-uid", first, allow, allow, authorize)
	if err != nil || result.URL != "https://github.com/example/publish/pull/7" || !ValidHead(result.Head) || allowed != 2 {
		t.Fatalf("first publish = %+v, %v, authorization checks = %d", result, err, allowed)
	}
	again, err := publisher.Publish(t.Context(), testRepo, testSession, "session-uid", first, allow, allow, authorize)
	if err != nil || again != result || allowed != 2 {
		t.Fatalf("repeated publish = %+v, %v, authorization checks = %d", again, err, allowed)
	}
	second := intent(testMain, "Another change", content("second.txt", modeExec, ""))
	next, err := publisher.Publish(t.Context(), testRepo, testSession, "session-uid", second, allow, allow, authorize)
	if err != nil || next.URL != result.URL || next.Head == result.Head || allowed != 4 {
		t.Fatalf("update = %+v, %v, authorization checks = %d", next, err, allowed)
	}
	if _, err := publisher.Publish(t.Context(), testRepo, testSession, "session-uid", first, allow, allow, authorize); !errors.Is(err, ErrConflict) {
		t.Fatalf("earlier intent = %v", err)
	}
	if _, err := publisher.Publish(t.Context(), testRepo, testSession, "replacement-uid", second, allow, allow, authorize); !errors.Is(err, ErrConflict) {
		t.Fatalf("reused session name = %v", err)
	}

	want := []string{
		"POST /git/blobs", "POST /git/trees", "POST /git/commits", "POST /git/refs", "POST /pulls",
		"POST /git/trees", "POST /git/commits", "PATCH /git/refs/heads/" + testBranch, "PATCH /pulls/7",
	}
	if got := f.mutations(); !reflect.DeepEqual(got, want) {
		t.Errorf("GitHub mutations = %v, want %v", got, want)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	old, newest := f.commits[result.Head], f.commits[next.Head]
	if len(old.Parents) != 1 || old.Parents[0].SHA != testOld || len(newest.Parents) != 2 ||
		newest.Parents[0].SHA != result.Head || newest.Parents[1].SHA != testMain {
		t.Errorf("commit parents = %+v, %+v", old.Parents, newest.Parents)
	}
	if strings.Contains(old.Message, "@") || !strings.Contains(old.Message, "＠someone") ||
		strings.Contains(f.pr.Title+f.pr.Body, "@") || !strings.HasPrefix(f.pr.Body, pullReviewNotice+"\n\n") || !strings.Contains(f.pr.Body, "Fixes #42") {
		t.Error("mentions or closing keywords were handled incorrectly")
	}
	var paths []string
	for _, entry := range f.trees[newest.Tree.SHA] {
		paths = append(paths, entry.Path)
	}
	if !slices.Equal(paths, []string{".github", "old.txt", "new-main.txt", "second.txt"}) {
		t.Errorf("new work must replace the previous patch with the complete new patch, paths = %v", paths)
	}
}

func TestPublishConflictsAndUnknownOutcomes(t *testing.T) {
	for _, scenario := range []string{"outside default", "workflows changed", "moved at write", "unknown ref", "unknown PR", "policy removed before ref", "policy removed before PR"} {
		t.Run(scenario, func(t *testing.T) {
			f, publisher := newFakeGitHub(t)
			base := testOld
			want := ErrConflict
			authCount, stopAt := 0, 0
			denied := errors.New("policy removed")
			file := content("change.txt", modeFile, "example")
			f.mu.Lock()
			switch scenario {
			case "outside default":
				base = testMoved
			case "workflows changed":
				f.trees[testMainTree][0].SHA = testMoved
			case "moved at write":
				// Install a previous publication and move the branch between
				// the publisher's last read and GitHub's fast-forward check.
				f.head = testMain
				previous := f.commits[testMain]
				previous.Message = publishMessage("previous", digest([]byte("session-uid")), testMain, []string{digest([]byte("old-intent"))})
				f.commits[testMain] = previous
				base, f.moveOnPatch = testMain, true
			case "unknown ref":
				want, f.unknownAfterRef = ErrUnknown, true
			case "unknown PR":
				want, f.unknownAfterPull = ErrUnknown, true
			case "policy removed before ref":
				want, stopAt = denied, 1
			case "policy removed before PR":
				want, stopAt = denied, 2
			}
			f.mu.Unlock()
			req := intent(base, "Publish update", file)
			auth := func(context.Context) error {
				authCount++
				if authCount == stopAt {
					return denied
				}
				return nil
			}
			if _, err := publisher.Publish(t.Context(), testRepo, testSession, "session-uid", req, allow, allow, auth); !errors.Is(err, want) {
				t.Fatalf("publish error = %v, want %v", err, want)
			}
			mutations := f.mutations()
			switch scenario {
			case "outside default", "workflows changed":
				if len(mutations) != 0 {
					t.Fatalf("invalid base wrote %v", mutations)
				}
			case "moved at write":
				f.mu.Lock()
				defer f.mu.Unlock()
				if f.head != testMoved || f.pr.Number != 0 {
					t.Fatal("publish overwrote a moved branch or wrote its pull request")
				}
			case "unknown ref", "unknown PR":
				out, err := publisher.Publish(t.Context(), testRepo, testSession, "session-uid", req, allow, allow, allow)
				if err != nil || out.URL == "" || len(f.mutations()) != 4 {
					t.Fatalf("retry wrote a second ref, commit or PR: %+v, %v, %v", out, err, f.mutations())
				}
			case "policy removed before ref":
				if slices.Contains(mutations, "POST /git/refs") || slices.Contains(mutations, "POST /pulls") {
					t.Fatal("publish wrote after authorization was revoked")
				}
			case "policy removed before PR":
				if !slices.Contains(mutations, "POST /git/refs") || slices.Contains(mutations, "POST /pulls") {
					t.Fatal("publish did not independently authorize the PR write")
				}
			}
		})
	}
}

func TestPublishStatusReportsOwnPullAndCachesGitHubReads(t *testing.T) {
	f, publisher := newFakeGitHub(t)
	if _, err := publisher.Publish(t.Context(), testRepo, testSession, "session-uid",
		intent(testMain, "Status fixture", content("example.go", modeFile, "package example")), allow, allow, allow); err != nil {
		t.Fatal(err)
	}
	before := len(f.calls)
	first, err := publisher.Status(t.Context(), testRepo, testSession, "session-uid")
	if err != nil || first.Head != f.head || first.State != "open" || len(first.Checks) != 1 ||
		first.Checks[0].Conclusion != "success" || len(first.ReviewComments) != 1 ||
		first.ReviewComments[0].Body != "Review. [redacted]" {
		t.Fatalf("incomplete or unsafe publish status: %+v, %v", first, err)
	}
	if len(f.calls)-before != 4 {
		t.Fatalf("unexpected GitHub read count: %v", f.calls[before:])
	}
	again, err := publisher.Status(t.Context(), testRepo, testSession, "session-uid")
	if err != nil || again.Head != first.Head || len(f.calls)-before != 4 {
		t.Fatalf("repeat status did not use the cached result: %+v, %v", again, err)
	}
	if _, err := publisher.Status(t.Context(), testRepo, testSession, "different-uid"); !errors.Is(err, ErrPullNotFound) {
		t.Fatalf("a replacement UID read the old pull request: %v", err)
	}
}

func TestPublishWritesInlineTextAndOnlyCreatesBlobForBinary(t *testing.T) {
	f, publisher := newFakeGitHub(t)
	req := intent(testMain, "Inline fixture",
		content("empty.txt", modeFile, ""), content("regular.txt", modeFile, "regular text"),
		content("binary.dat", modeFile, "\x00\xff"))
	req.Body = ""
	req.Key = IntentKey(req)
	if _, err := publisher.Publish(t.Context(), testRepo, testSession, "session-uid", req, allow, allow, allow); err != nil {
		t.Fatal(err)
	}
	writes := f.mutations()
	if slices.Index(writes, "POST /git/blobs") != 0 ||
		slices.Index(writes[1:], "POST /git/blobs") != -1 || f.pr.Body != pullReviewNotice {
		t.Fatalf("publish did not use inline contents and the fixed notice: %v", writes)
	}
}
