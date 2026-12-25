package agentd

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode"

	"golang.org/x/sys/unix"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

const codexThreadTitleLock = "codex-thread-title.lock"

var (
	errCodexThreadNameUnsupported = errors.New("codex daemon has no thread/name/set")
	errCodexThreadTitleBusy       = errors.New("native title operation is busy or unavailable")
)

// codexTitleKey canonicalizes the same Unicode fold classes as EqualFold.
func codexTitleKey(title string) string {
	return "title:" + strings.Map(func(r rune) rune {
		first := r
		for next := unicode.SimpleFold(r); next != r; next = unicode.SimpleFold(next) {
			first = min(first, next)
		}
		return first
	}, title)
}

func codexBindingKey(cwd, handoff string) string {
	return "launch:" + cwd + "\x00" + normalizedText(handoff)
}

// The title, launch binding and exact ID each have their own key. OFD locks
// on distinct bytes are independent even within one process. Closing the
// private descriptor releases only its own lock.
// The zero-byte lock file holds no titles and needs no per-title cleanup.
func lockCodexThreadTitle(s Settings, key string) (func(), error) {
	f, err := openPrivateNativeLock(s, codexThreadTitleLock)
	if err != nil {
		return nil, errCodexThreadTitleBusy
	}
	hash := sha256.Sum256([]byte(key))
	offset := int64(binary.LittleEndian.Uint64(hash[:]) >> 2)
	lock := unix.Flock_t{Type: unix.F_WRLCK, Whence: unix.SEEK_SET, Start: offset, Len: 1}
	if unix.FcntlFlock(f.Fd(), unix.F_OFD_SETLK, &lock) != nil {
		_ = f.Close()
		return nil, errCodexThreadTitleBusy
	}
	return func() { _ = f.Close() }, nil
}

func defaultCodexThreadTitle(model, repo, name string) string {
	label := "GPT"
	switch model {
	case "gpt-6.3-astra":
		label = "Astra"
	case "gpt-6.2-sol":
		label = "Sol"
	}
	prefix, suffix := label+" | ", " "+name
	// Repository and tmux names are ASCII. Keep the one-use name intact.
	repo = repo[:min(len(repo), apiv1.ThreadTitleMaxRunes-len(prefix)-len(suffix))]
	return prefix + repo + suffix
}

type codexThreadNameMetadata struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func duplicateCodexThreadTitle(threads []codexThreadNameMetadata, id, title string) bool {
	for _, thread := range threads {
		if thread.ID != id && strings.EqualFold(strings.TrimSpace(thread.Name), title) {
			return true
		}
	}
	return false
}

// listCodexThreadNames lists interactive chats across repositories, accounts
// and providers. A partial listing cannot prove uniqueness.
func listCodexThreadNames(ctx context.Context, s Settings, pid int) ([]codexThreadNameMetadata, error) {
	const limit = 100 // thread/list's maximum in the pinned Codex daemon
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	r, err := openCodexThreadObserver(ctx, s, pid)
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.conn.Close() }()
	// ThreadSourceKind in rust-v0.177.3 lists cli and vscode as the two kinds
	// that filters.rs maps to interactive session sources.
	params := map[string]any{"limit": limit, "sourceKinds": []string{"cli", "vscode"}, "modelProviders": []string{}, "currentAccountOnly": false}
	seenIDs := make(map[string]bool)
	seenCursors := make(map[string]bool)
	var threads []codexThreadNameMetadata
	for range 20 {
		var page struct {
			Data *[]codexThreadNameMetadata `json:"data"`
			Next *string                    `json:"nextCursor"`
		}
		if r.call("thread/list", params, &page) != nil || page.Data == nil || len(*page.Data) > limit {
			return nil, errCodexHostUnknown
		}
		for _, thread := range *page.Data {
			if !apiv1.ValidThreadID(thread.ID) || seenIDs[thread.ID] {
				return nil, errCodexHostUnknown
			}
			seenIDs[thread.ID] = true
			threads = append(threads, thread)
		}
		if page.Next == nil {
			return threads, nil
		}
		if *page.Next == "" || seenCursors[*page.Next] {
			return nil, errCodexHostUnknown
		}
		seenCursors[*page.Next] = true
		params["cursor"] = *page.Next
	}
	return nil, errCodexHostUnknown
}

func (r *codexHostRPC) readThreadName(id, cwd string) (string, error) {
	var result struct {
		Thread struct {
			ID   string `json:"id"`
			Cwd  string `json:"cwd"`
			Name string `json:"name"`
		} `json:"thread"`
	}
	if r.call("thread/read", map[string]any{"threadId": id, "includeTurns": false}, &result) != nil ||
		result.Thread.ID != id || (cwd != "" && result.Thread.Cwd != cwd) {
		return "", errCodexHostUnknown
	}
	return result.Thread.Name, nil
}

func readCodexThreadName(ctx context.Context, s Settings, pid int, id, cwd string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	r, err := openCodexThreadObserver(ctx, s, pid)
	if err != nil {
		return "", err
	}
	defer func() { _ = r.conn.Close() }()
	return r.readThreadName(id, cwd)
}

// writeTitle runs after binding under the proposed title's lock. The ID lock
// also fences a concurrent rename to a different title for the same thread.
func (d codexThreadDeps) writeTitle(ctx context.Context, s Settings, pid int, id, cwd, title string) error {
	unlock, err := d.lockTitle(s, "thread:"+id)
	if err != nil {
		return errCodexThreadTitleBusy
	}
	defer unlock()
	return d.title(ctx, s, pid, id, cwd, title)
}

// setCodexThreadTitle makes a single metadata write and verifies it on that ID.
func setCodexThreadTitle(ctx context.Context, s Settings, pid int, id, cwd, title string) error {
	if !apiv1.ValidThreadID(id) {
		return errCodexHostUnknown
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	r, err := openCodexThreadObserver(ctx, s, pid)
	if err != nil {
		return err
	}
	defer func() { _ = r.conn.Close() }()
	r.widen(codexHostRPCBound)
	if _, err := r.readThreadName(id, cwd); err != nil {
		return err
	}
	raw, fault, _, err := r.callOutcome("thread/name/set", map[string]string{"threadId": id, "name": title})
	if fault != nil && fault.Code == -32601 {
		return errCodexThreadNameUnsupported
	}
	var ack map[string]json.RawMessage
	if err != nil || fault != nil || json.Unmarshal(raw, &ack) != nil || ack == nil {
		return errCodexHostUnknown
	}
	name, err := r.readThreadName(id, cwd)
	if err != nil || name != title {
		return errCodexHostUnknown
	}
	return nil
}

// CodexThreadTitleRequest targets an existing thread. Both UIDs are populated
// for operator exec. Ordinary direct exec pins the Session UID from its view.
type CodexThreadTitleRequest struct {
	Host, ExpectedSessionUID, ExpectedPodUID string
	ThreadID, Title                          string
	Coordinator                              bool
}

func RenameCodexThread(ctx context.Context, s Settings, sess protocol.Session, req CodexThreadTitleRequest) apiv1.ThreadTitleResult {
	return renameCodexThread(ctx, s, sess, req, codexThreadDepsFor())
}

func renameCodexThread(ctx context.Context, s Settings, sess protocol.Session, req CodexThreadTitleRequest, d codexThreadDeps) apiv1.ThreadTitleResult {
	result := apiv1.ThreadTitleResult{Host: req.Host, ThreadID: req.ThreadID}
	refuse := func(code string) apiv1.ThreadTitleResult {
		result.Code = code
		return result
	}
	title, valid := apiv1.NormalizeThreadTitle(req.Title)
	if !valid || !apiv1.ValidThreadID(req.ThreadID) {
		return refuse("invalid_input")
	}
	if !codexRemoteSession(sess) {
		return refuse("not_codex_host")
	}
	// Direct exec has independently enforced Kubernetes authorization and
	// pins only the Session UID. All coordinator calls need both fences.
	if req.Host == "" || req.ExpectedSessionUID == "" ||
		codexThreadTarget(s, sess, req.Coordinator, req.Host, req.ExpectedSessionUID, req.ExpectedPodUID) != nil {
		return refuse("thread_target_changed")
	}
	releaseLifecycle, err := codexRemoteLifecycle(s, false)
	if err != nil {
		return refuse("host_stopping")
	}
	defer releaseLifecycle()
	p, err := d.daemon(s)
	if err != nil || p.State != "Live" || p.PID <= 0 {
		return refuse("daemon_unavailable")
	}
	unlock, err := d.lockTitle(s, codexTitleKey(title))
	if err != nil {
		return refuse("title_busy")
	}
	defer unlock()
	threads, err := d.listNames(ctx, s, p.PID)
	if err != nil {
		return refuse("observation_unavailable")
	}
	found := false
	for _, thread := range threads {
		if thread.ID == req.ThreadID {
			found = true
			break
		}
	}
	if !found {
		return refuse("thread_not_found")
	}
	if duplicateCodexThreadTitle(threads, req.ThreadID, title) {
		return refuse("title_duplicate")
	}
	switch err := d.writeTitle(ctx, s, p.PID, req.ThreadID, "", title); {
	case errors.Is(err, errCodexThreadTitleBusy):
		return refuse("title_busy")
	case errors.Is(err, errCodexThreadNameUnsupported):
		return refuse("route_unsupported")
	case err != nil:
		return refuse("title_unconfirmed")
	}
	result.Title = title
	return result
}
