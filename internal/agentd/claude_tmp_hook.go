package agentd

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
)

const (
	claudeTmpHookTimeout = 100 * time.Millisecond
	claudeTmpNoticeSize  = 16 << 10
)

var claudeTmpEvents = []string{"UserPromptSubmit", "PostToolBatch"}

type claudeTmpNotices struct {
	mu      sync.Mutex
	marked  [2]bool
	pending [2]string
}

func (n *claudeTmpNotices) observe(got tmpSnapshot, limit int64, at time.Time) {
	if limit <= 0 {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	below := func(percent int64) bool {
		return got.usedBytes < (percent*limit+99)/100
	}
	if got.complete && below(60) {
		n.marked, n.pending = [2]bool{}, [2]string{}
		return
	}
	for i, mark := range [...]int64{70, 90} {
		// Update an undelivered notice while the mark still holds. Keep the
		// last confirmed crossing queued through idle time or a partial read
		// below the mark. A delivered mark stays quiet until it is rearmed.
		if !below(mark) && (!n.marked[i] || n.pending[i] != "") {
			n.marked[i] = true
			n.pending[i] = formatClaudeTmpNotice(got, limit, mark, at)
		}
	}
}

func formatClaudeTmpNotice(got tmpSnapshot, limit, mark int64, at time.Time) string {
	quantity := ""
	head := "Largest direct subdirectories"
	if !got.complete {
		quantity = "at least "
		head = "Largest direct subdirectories seen so far (minimum sizes)"
	}
	var names []string
	for _, folder := range got.folders {
		if folder.name != "" {
			names = append(names, fmt.Sprintf("%s (%d bytes)", strconv.QuoteToASCII("/tmp/"+folder.name), folder.bytes))
		}
	}
	folders := strings.Join(names, ", ")
	if folders == "" {
		folders = "none seen"
	}
	return fmt.Sprintf("Session /tmp reached the %d%% warning mark. Allocated %s%d bytes of a %d byte EmptyDir limit at %s. %s: %s. Move scratch files to HOME if there is space, or delete files you own to free space before the pod is evicted.",
		mark, quantity, got.usedBytes, limit, at.UTC().Format(time.RFC3339), head, folders)
}

func (n *claudeTmpNotices) take() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	var notices []string
	for _, pending := range n.pending {
		if pending != "" {
			notices = append(notices, pending)
		}
	}
	n.pending = [2]string{}
	return strings.Join(notices, "\n")
}

// An abstract socket is confined to the session's network namespace and
// disappears when agentd exits. No notice content is written to a file.
func claudeTmpSocket(podUID string) string {
	return fmt.Sprintf("@dev-env-tmp-%x", sha256.Sum256([]byte(podUID)))
}

func (n *claudeTmpNotices) listen(ctx context.Context, podUID string) bool {
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: claudeTmpSocket(podUID), Net: "unix"})
	if err != nil {
		return false
	}
	go n.serve(ctx, l)
	return true
}

func (n *claudeTmpNotices) serve(ctx context.Context, l *net.UnixListener) {
	defer func() { _ = l.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = l.Close() })
	defer stop()
	for ctx.Err() == nil {
		conn, err := l.AcceptUnix()
		if err != nil {
			return
		}
		_ = conn.SetWriteDeadline(time.Now().Add(claudeTmpHookTimeout))
		_, _ = io.WriteString(conn, n.take())
		_ = conn.Close()
	}
}

func addClaudeTmpHooks(hooks map[string][]claudeWakeMatcher, self string) {
	if !filepath.IsAbs(self) || sessionTmpLimit(os.Getenv(protocol.TmpLimitEnv)) == 0 || os.Getenv(protocol.PodUIDEnv) == "" {
		return
	}
	for _, event := range claudeTmpEvents {
		h := claudeWakeCommand{
			Type:    "command",
			Command: shellQuote(self) + " claude-tmp-hook " + shellQuote(event) + " 2>/dev/null || :; exit 0",
			Timeout: 1,
		}
		hooks[event] = append(hooks[event], claudeWakeMatcher{Hooks: []claudeWakeCommand{h}})
	}
}

type claudeTmpHookOutput struct {
	Specific struct {
		Event string `json:"hookEventName"`
		Text  string `json:"additionalContext"`
	} `json:"hookSpecificOutput"`
}

// RunClaudeTmpHook returns context on the next Claude request. It never makes
// a decision or waits on the filesystem walk.
func RunClaudeTmpHook(ctx context.Context, args []string, stdout io.Writer, getenv func(string) string) {
	if len(args) != 1 || (args[0] != "UserPromptSubmit" && args[0] != "PostToolBatch") {
		return
	}
	podUID := getenv(protocol.PodUIDEnv)
	if podUID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, claudeTmpHookTimeout)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", claudeTmpSocket(podUID))
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()
	deadline, _ := ctx.Deadline()
	_ = conn.SetReadDeadline(deadline)
	data, err := io.ReadAll(io.LimitReader(conn, claudeTmpNoticeSize+1))
	if err != nil || len(data) == 0 || len(data) > claudeTmpNoticeSize {
		return
	}
	var output claudeTmpHookOutput
	output.Specific.Event, output.Specific.Text = args[0], string(data)
	_ = json.NewEncoder(stdout).Encode(output)
}
