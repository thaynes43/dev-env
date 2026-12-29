package agentd

import (
	"context"
	"os"
	"path/filepath"
	"time"
)

const (
	claudeHoldPoll         = 250 * time.Millisecond
	claudeHoldWaitLimit    = 200 * time.Second
	claudeHoldCommandLimit = 240 * time.Second
)

// Each event runs before a request to the model: after a tool batch, for a new
// prompt, and for a new subagent. Claude Code waits for the command each time.
var claudeHoldEvents = []string{"PostToolBatch", "UserPromptSubmit", "SubagentStart"}

func claudeHoldCommand(runtimeDir, self, launch string) claudeWakeCommand {
	invoke := shellQuote(self) + " claude-hold-hook --runtime-dir " + shellQuote(runtimeDir) +
		" --launch " + shellQuote(launch) + " --parent \"$$\""
	return claudeWakeCommand{
		Type:          "command",
		Command:       "if [ -f " + shellQuote(claudeHoldPath(runtimeDir)) + " ]; then " + invoke + " >/dev/null 2>&1 || :; fi; exit 0",
		Timeout:       int(claudeHoldCommandLimit / time.Second),
		StatusMessage: "Waiting for the Claude login to change",
	}
}

func readClaudeHold(runtimeDir string) claudeLoginHold {
	var h claudeLoginHold
	if readClaudeWakeJSON(runtimeDir, claudeHoldFile, &h) != nil || h.Version != 1 ||
		h.Boot == "" || h.Launch == "" || h.Generation == 0 || h.End <= 0 {
		return claudeLoginHold{}
	}
	return h
}

type claudeHoldWait struct {
	hold claudeLoginHold
	end  time.Duration
}

func newClaudeHoldWait(hold claudeLoginHold, launch, boot string, started time.Duration) claudeHoldWait {
	if boot == "" || hold.Boot != boot || hold.Launch != launch {
		return claudeHoldWait{}
	}
	return claudeHoldWait{hold, min(hold.End, started+claudeHoldWaitLimit)}
}

func (w claudeHoldWait) delay(current claudeLoginHold, now time.Duration) time.Duration {
	if current != w.hold || now >= w.end {
		return 0
	}
	return min(claudeHoldPoll, w.end-now)
}

// RunClaudeHold waits silently for one launch's current hold. It has no need
// for the hook payload, credentials, transcript or session volume.
func RunClaudeHold(ctx context.Context, args []string) {
	if len(args) != 6 || args[0] != "--runtime-dir" || args[2] != "--launch" || args[4] != "--parent" ||
		!filepath.IsAbs(args[1]) || !conversationIDPattern.MatchString(args[3]) {
		return
	}
	parent, ok := claudeHookParent(args[5])
	if !ok {
		return
	}
	started, err := claudeBootElapsed()
	if err != nil {
		return
	}
	current := readClaudeHold(args[1])
	wait := newClaudeHoldWait(current, args[3], claudeKernelBoot(), started)
	for ctx.Err() == nil && os.Getppid() == parent {
		now, err := claudeBootElapsed()
		if err != nil {
			return
		}
		delay := wait.delay(current, now)
		if delay <= 0 {
			return
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		current = readClaudeHold(args[1])
	}
}
