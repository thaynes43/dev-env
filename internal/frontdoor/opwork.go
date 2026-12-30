package frontdoor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"
	"unicode"
)

const opworkTimeout = 90 * time.Second
const opworkOutputCap = 24_000

// opapiToken is the OpenProject token shape. It is stripped from tool text.
var opapiToken = regexp.MustCompile(`opapi-[0-9A-Za-z]{16,}`)

// Keep a plain opwork error line only when it has no address, host, URL or path.
var trackerLocation = regexp.MustCompile(`(?i)(?:\bhost\b\s*[:=]|[/\\]|\blocalhost\b|\b[[:alnum:]_-]+(?:\.[[:alnum:]_-]+)+\b|\b[[:alnum:]_-]+:[0-9]+\b|[0-9a-f]*::[0-9a-f:]*|\b[0-9a-f]{1,4}(?::[0-9a-f]{1,4}){2,7}\b)`)

// opwork runs the tracker CLI with a fixed argument vector. The credential
// stays in the file named by tokenFile; it is not an argument and not logged.
type opwork struct {
	path      string
	tokenFile string
	project   string
	caller    callerConfig
}

// Only complete --guard-json emits this document, from opwork's guard itself.
// Pointer fields distinguish missing proof from a false hold or lock zero.
type guardRefusal struct {
	Schema      string `json:"schema"`
	Reason      string `json:"reason"`
	Message     string `json:"message"`
	ID          int64  `json:"id"`
	LockVersion *int64 `json:"lockVersion"`
	Owner       string `json:"owner"`
	Status      string `json:"status"`
	Hold        *bool  `json:"hold"`
}

type opworkFailure struct {
	code  int
	guard *guardRefusal
}

func (e *opworkFailure) Error() string { return fmt.Sprintf("opwork exited %d", e.code) }

func (o opwork) call(ctx context.Context, args ...string) (string, error) {
	return o.run(ctx, opworkOutputCap, false, "", args...)
}

func (o opwork) callStdout(ctx context.Context, args ...string) (string, error) {
	return o.run(ctx, opworkOutputCap, true, "", args...)
}

func (o opwork) callWithInput(ctx context.Context, input string, args ...string) (string, error) {
	return o.run(ctx, opworkOutputCap, false, input, args...)
}

func (o opwork) run(ctx context.Context, stdoutLimit int, stdoutOnly bool, stdin string, args ...string) (string, error) {
	if o.path == "" {
		return "", errors.New("opwork is not configured")
	}
	// A cancelled or expired tool deadline starts no process. WithTimeout
	// below does not extend the tool call's deadline.
	if ctx.Err() != nil {
		return "", errors.New("opwork timed out")
	}
	ctx, cancel := context.WithTimeout(ctx, opworkTimeout)
	defer cancel()
	argv := append([]string{"--project=" + o.project}, args...)
	cmd := exec.CommandContext(ctx, o.path, argv...)
	cmd.Env = o.childEnv()
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stdout, stderr capBuffer
	stdout.max, stderr.max = stdoutLimit, opworkOutputCap
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if o.caller.name == duet {
		return duetOpworkOutput(ctx, err, stdout, stderr, stdoutOnly, args)
	}
	if err == nil && stdoutOnly {
		if stdout.truncated {
			return "", errors.New("opwork stdout was truncated")
		}
		return stdout.String(), nil
	}
	text := joinOutput(stdout.String(), stderr.String(), stdout.truncated || stderr.truncated)
	text = scrub(text, "")
	if err == nil {
		return text, nil
	}
	if ctx.Err() != nil {
		return text, errors.New("opwork timed out")
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		failure := &opworkFailure{code: exit.ExitCode()}
		if failure.code == 3 && hasGuardJSON(args) && stdout.n == 0 && !stderr.truncated {
			var guard guardRefusal
			if json.Unmarshal([]byte(stderr.String()), &guard) == nil && guard.Schema == "opwork.guard.v1" && guard.Message != "" &&
				(guard.Reason == "ownership" || guard.Reason == "hold") {
				failure.guard = &guard
				text = scrub(guard.Message, "")
			}
		}
		return text, failure
	}
	return text, errors.New("opwork could not be started")
}

func duetOpworkOutput(ctx context.Context, err error, stdout, stderr capBuffer, stdoutOnly bool, args []string) (string, error) {
	if err == nil {
		if stdout.truncated {
			// The discarded bytes might contain the rest of a credential.
			if stdoutOnly {
				return "", errors.New("opwork stdout was truncated")
			}
			return "[truncated]", nil
		}
		if stdoutOnly {
			return stdout.String(), nil
		}
		return strings.TrimRight(stdout.String(), "\n"), nil
	}
	detail := stderr.String()
	if stderr.truncated {
		detail = "[truncated]"
	}
	reportDuetTrackerError(ctx, fmt.Errorf("%w\n%s", err, detail))
	if ctx.Err() != nil {
		return "", errors.New("opwork timed out")
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return "", errors.New("opwork could not be started")
	}
	failure := &opworkFailure{code: exit.ExitCode()}
	if failure.code == 3 && hasGuardJSON(args) && stdout.n == 0 && !stderr.truncated {
		var guard guardRefusal
		if json.Unmarshal([]byte(detail), &guard) == nil && guard.Schema == "opwork.guard.v1" && guard.Message != "" &&
			(guard.Reason == "ownership" || guard.Reason == "hold") {
			failure.guard = &guard
			return guard.Message, failure
		}
	}
	line := strings.TrimSpace(detail)
	if last := strings.LastIndexByte(line, '\n'); last >= 0 {
		line = strings.TrimSpace(line[last+1:])
	}
	if !stderr.truncated && strings.HasPrefix(line, "CONFLICT:") {
		line = "CONFLICT: the item changed"
	} else if stderr.truncated || len(line) > 512 || trackerLocation.MatchString(stripDuetZeroWidth(line)) || strings.IndexFunc(line, unicode.IsControl) >= 0 {
		line = ""
	}
	return line, failure
}

func hasGuardJSON(args []string) bool {
	if len(args) == 0 || args[0] != "complete" {
		return false
	}
	for _, arg := range args[1:] {
		if arg == "--guard-json" {
			return true
		}
	}
	return false
}

func (o opwork) childEnv() []string {
	path := os.Getenv("PATH")
	if path == "" {
		path = "/usr/local/bin:/usr/bin:/bin"
	}
	caller := o.caller
	if caller.name == "" {
		caller = callers[meatball]
	}
	env := []string{"PATH=" + path, "OPWORK_WRITE_ORIGIN=" + caller.writeOrigin, "OPWORK_SESSION=" + caller.sessionLabel,
		"OPWORK_AGENT=" + caller.sessionLabel, "OPWORK_TOKEN_FILE=" + o.tokenFile, "OPWORK_PROJECT=" + o.project}
	for _, key := range []string{"HOME", "LANG", "LC_ALL", "TMPDIR", "TZ"} {
		if value, ok := os.LookupEnv(key); ok && value != "" {
			env = append(env, key+"="+value)
		}
	}
	return env
}

func joinOutput(stdout, stderr string, truncated bool) string {
	stdout, stderr = strings.TrimRight(stdout, "\n"), strings.TrimRight(stderr, "\n")
	text := stdout
	if stderr != "" {
		if text != "" {
			text += "\n"
		}
		text += stderr
	}
	if truncated {
		text += "\n[truncated]"
	}
	return text
}

func scrub(text, bearer string) string {
	text = opapiToken.ReplaceAllString(text, "[redacted]")
	if bearer != "" && strings.Contains(text, bearer) {
		text = strings.ReplaceAll(text, bearer, "[redacted]")
	}
	return text
}

// capBuffer keeps the first max bytes and reports when later bytes were dropped.
type capBuffer struct {
	buf       bytes.Buffer
	max       int
	n         int
	truncated bool
}

func (w *capBuffer) Write(p []byte) (int, error) {
	w.n += len(p)
	if w.buf.Len() < w.max {
		room := w.max - w.buf.Len()
		chunk := p
		if len(chunk) > room {
			chunk = chunk[:room]
			w.truncated = true
		}
		_, _ = w.buf.Write(chunk)
	} else if len(p) > 0 {
		w.truncated = true
	}
	return len(p), nil
}

func (w *capBuffer) String() string { return w.buf.String() }
