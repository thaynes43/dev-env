package agentrun

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/sessionpublish"
)

var publishedPRURL = regexp.MustCompile(`^https://github\.com/[A-Za-z0-9-]+/[A-Za-z0-9_.-]+/pull/[1-9][0-9]*$`)

func (a *app) publish(ctx context.Context, args []string) error {
	cmd := newCommand("publish", outputJSON)
	var req apiv1.PublishRequest
	var bodyFile string
	var statusOnly bool
	cmd.fs.StringVar(&req.Title, "title", "", "")
	cmd.fs.StringVar(&bodyFile, "body-file", "", "")
	cmd.fs.BoolVar(&statusOnly, "status", false, "")
	pos, err := cmd.parse(a, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 || statusOnly && (req.Title != "" || bodyFile != "") ||
		!statusOnly && (strings.TrimSpace(req.Title) == "" || bodyFile == "") {
		return usageError("use publish --status or publish --title with --body-file; see agent-run help publish")
	}
	name := a.env.Getenv("HOSTNAME")
	if !a.inSessionPod() || len(name) > 63 || !reportPodName.MatchString(name) {
		return fail(ExitAuth, "publish needs the calling session pod's identity")
	}
	if statusOnly {
		return a.publishStatus(ctx, cmd.c.conn, name)
	}
	req.Body, err = readPublishBody(bodyFile)
	if err != nil {
		return err
	}
	req.Base, req.Files, err = a.publishChanges(ctx)
	if err != nil {
		return err
	}
	req.Key = sessionpublish.IntentKey(req)
	if err := sessionpublish.Validate(req); err != nil {
		return fail(ExitFailed, "%s", err)
	}
	payload, err := json.Marshal(req)
	if err != nil || len(payload) > apiv1.MaxPublishRequest {
		return fail(ExitFailed, "publish exceeds the request size limit")
	}
	c, err := a.connect(ctx, cmd.c.conn)
	if err != nil {
		return err
	}
	a.publishPreview(req, name)
	client := *c.http
	client.Timeout = 55 * time.Second
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	one := *c
	one.http, one.rejectOversizeResponse = &client, true

	status, data, err := a.send(ctx, &one, http.MethodPost, c.url+apiv1.SessionPublishPath(name), payload)
	if err != nil {
		if nothingSent(err) {
			return fail(ExitRetry, "publish could not connect to the operator")
		}
		return unknownPublish()
	}
	if status != http.StatusOK {
		return publishRefusal(status, data)
	}
	var result apiv1.PublishResult
	if json.Unmarshal(data, &result) != nil || !sessionpublish.ValidHead(result.Head) || !publishedPRURL.MatchString(result.URL) {
		return unknownPublish()
	}
	if cmd.c.output == outputJSON {
		return a.printJSON(result)
	}
	_, err = fmt.Fprintf(a.env.Stdout, "%s\nHead %s\n", result.URL, result.Head)
	return err
}

// Return the bounded GitHub fields as JSON, including review comments
// as data. This path does not inspect the working directory.
func (a *app) publishStatus(ctx context.Context, cfg connOpts, name string) error {
	c, err := a.connect(ctx, cfg)
	if err != nil {
		return err
	}
	var result apiv1.PublishedPull
	if _, err := a.call(ctx, c, http.MethodGet, apiv1.SessionPublishPath(name), nil, nil, &result); err != nil {
		return err
	}
	if !sessionpublish.ValidHead(result.Head) || !publishedPRURL.MatchString(result.URL) {
		return fail(ExitFailed, "the operator returned an invalid publish status")
	}
	return a.printJSON(result)
}

func (a *app) publishPreview(req apiv1.PublishRequest, name string) {
	_, _ = fmt.Fprintf(a.env.Stderr, "Publishing %d committed file changes against %s to duet/%s with a title and body.\n",
		len(req.Files), req.Base, name)
	for _, file := range req.Files {
		if file.Delete {
			_, _ = fmt.Fprintf(a.env.Stderr, "  delete %q\n", file.Path)
		} else {
			_, _ = fmt.Fprintf(a.env.Stderr, "  %s %q (%d bytes)\n", file.Mode, file.Path, len(*file.Content))
		}
	}
}

func unknownPublish() error {
	return fail(ExitUnconfirmed, "publish outcome is unknown. Retry only with the same commits, title and body")
}

func publishRefusal(status int, raw []byte) error {
	var doc apiv1.ErrorResponse
	if json.Unmarshal(raw, &doc) == nil && len(doc.Error.Message) <= 1024 &&
		!strings.ContainsAny(doc.Error.Message, "\r\n\x00\x1b") {
		switch doc.Error.Code {
		case apiv1.CodePublishDisabled, apiv1.CodePublishRefused, apiv1.CodeLimitExceeded:
			return fail(ExitFailed, "%s", doc.Error.Message)
		case apiv1.CodePublishUnknown:
			return fail(ExitUnconfirmed, "%s", doc.Error.Message)
		case apiv1.CodeBadRequest, apiv1.CodeInvalid, apiv1.CodeTooLarge, apiv1.CodeConflict:
			if status >= 400 && status < 500 {
				return fail(ExitFailed, "%s", doc.Error.Message)
			}
		case apiv1.CodeForbidden:
			if status == http.StatusForbidden {
				return fail(ExitAuth, "%s", doc.Error.Message)
			}
		}
	}
	if status >= 300 && status < 500 {
		return fail(ExitFailed, "the operator refused publish (HTTP %d)", status)
	}
	return unknownPublish()
}

func readPublishBody(path string) (string, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", fail(ExitUsage, "publish needs a readable --body-file")
	}
	defer func() { _ = f.Close() }()
	stat, err := f.Stat()
	if err != nil || !stat.Mode().IsRegular() || stat.Size() > apiv1.MaxPublishBody {
		return "", fail(ExitUsage, "publish needs a bounded regular --body-file")
	}
	body, err := io.ReadAll(io.LimitReader(f, apiv1.MaxPublishBody+1))
	if err != nil || len(body) > apiv1.MaxPublishBody {
		return "", fail(ExitUsage, "could not read the complete publish body")
	}
	return string(body), nil
}

func (a *app) publishChanges(ctx context.Context) (string, []apiv1.PublishFile, error) {
	git := func(args ...string) ([]byte, error) {
		return a.env.Output(ctx, append([]string{"git", "-c", "core.fsmonitor=false"}, args...))
	}
	status, err := git("status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignore-submodules=none")
	if err != nil {
		return "", nil, fail(ExitFailed, "could not check the Git worktree")
	}
	if len(status) != 0 {
		return "", nil, fail(ExitFailed, "publish requires a clean worktree. Commit or remove pending changes")
	}
	head, err := git("rev-parse", "--verify", "HEAD")
	if err != nil || !sessionpublish.ValidHead(strings.TrimSpace(string(head))) {
		return "", nil, fail(ExitFailed, "could not resolve a Git commit at HEAD")
	}
	defaultRef, err := git("symbolic-ref", "--quiet", "refs/remotes/origin/HEAD")
	ref := strings.TrimSpace(string(defaultRef))
	if err != nil {
		ref = "refs/remotes/origin/main"
	}
	if !strings.HasPrefix(ref, "refs/remotes/origin/") || ref == "refs/remotes/origin/HEAD" {
		return "", nil, fail(ExitFailed, "could not determine origin's default branch")
	}
	baseRaw, err := git("merge-base", ref, strings.TrimSpace(string(head)))
	base := strings.TrimSpace(string(baseRaw))
	if err != nil || !sessionpublish.ValidHead(base) {
		return "", nil, fail(ExitFailed, "could not find the worktree's base on origin's default branch")
	}
	diff, err := git("diff-tree", "--no-commit-id", "-r", "--raw", "-z", "--no-abbrev", "--no-renames", base, strings.TrimSpace(string(head)), "--")
	if err != nil {
		return "", nil, fail(ExitFailed, "could not read the committed changes")
	}
	files, err := readPublishDiff(diff, git)
	return base, files, err
}

func readPublishDiff(diff []byte, git func(...string) ([]byte, error)) ([]apiv1.PublishFile, error) {
	if len(diff) == 0 {
		return nil, fail(ExitFailed, "there are no committed changes to publish")
	}
	fields := bytes.Split(diff, []byte{0})
	if len(fields)%2 != 1 || len(fields[len(fields)-1]) != 0 || len(fields)/2 > apiv1.MaxPublishFiles {
		return nil, fail(ExitFailed, "the committed diff is malformed or has too many files")
	}
	var files []apiv1.PublishFile
	remaining := apiv1.MaxPublishData
	for i := 0; i < len(fields)-1; i += 2 {
		meta := strings.Fields(string(fields[i]))
		if len(meta) != 5 || !strings.HasPrefix(meta[0], ":") || len(fields[i+1]) > apiv1.MaxPublishPath {
			return nil, fail(ExitFailed, "could not identify a committed file change")
		}
		file := apiv1.PublishFile{Path: string(fields[i+1])}
		switch meta[4] {
		case "D":
			file.Delete = true
		case "A", "M", "T":
			file.Mode = meta[1]
			switch file.Mode {
			case "100644", "100755", "120000":
			default:
				return nil, fail(ExitFailed, "publish refuses submodules and unsupported file modes")
			}
			content, err := readPublishBlob(git, meta[3], remaining)
			if err != nil {
				return nil, err
			}
			file.Content = &content
			remaining -= len(content)
		default:
			return nil, fail(ExitFailed, "could not identify a committed file change")
		}
		files = append(files, file)
	}
	return files, nil
}

func readPublishBlob(git func(...string) ([]byte, error), sha string, remaining int) ([]byte, error) {
	if !sessionpublish.ValidHead(sha) {
		return nil, fail(ExitFailed, "publish needs a Git blob for each changed file")
	}
	sizeRaw, err := git("cat-file", "-s", sha)
	if err != nil {
		return nil, fail(ExitFailed, "could not read a committed file size")
	}
	size, err := strconv.Atoi(strings.TrimSpace(string(sizeRaw)))
	if err != nil || size < 0 || size > remaining {
		return nil, fail(ExitFailed, "publish file content exceeds the total size limit")
	}
	content, err := git("cat-file", "blob", sha)
	if err != nil || len(content) != size {
		return nil, fail(ExitFailed, "could not read a complete committed file")
	}
	if content == nil {
		content = []byte{}
	}
	return content, nil
}
