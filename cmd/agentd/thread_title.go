package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"

	"github.com/thaynes43/dev-env/internal/agentd"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

func threadTitleCtl(ctx context.Context, args []string, stdout, stderr io.Writer, getenv func(string) string) int {
	fs := flag.NewFlagSet(binaryName+" ctl thread-title", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var req agentd.CodexThreadTitleRequest
	fs.StringVar(&req.ThreadID, "thread", "", "")
	fs.StringVar(&req.Title, "title", "", "")
	fs.StringVar(&req.Host, "host", "", "")
	fs.StringVar(&req.ExpectedSessionUID, "expected-session-uid", "", "")
	fs.StringVar(&req.ExpectedPodUID, "expected-pod-uid", "", "")
	fs.BoolVar(&req.Coordinator, "coordinator", false, "")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		_, _ = fmt.Fprintf(stderr, "%s: usage: ctl thread-title --host HOST --thread ID --title TITLE --expected-session-uid UID [--expected-pod-uid UID] [--coordinator]\n", binaryName)
		return exitUsage
	}
	result := apiv1.ThreadTitleResult{Host: req.Host, ThreadID: req.ThreadID}
	s, settingsErr := agentd.LoadSettings(getenv)
	sess, sessionErr := agentd.LoadSession(getenv)
	switch {
	case settingsErr != nil:
		result.Code = "observation_unavailable"
	case sessionErr != nil:
		result.Code = "not_codex_host"
	default:
		result = agentd.RenameCodexThread(ctx, s, sess, req)
	}
	if err := json.NewEncoder(stdout).Encode(result); err != nil {
		return exitFailure
	}
	return result.Exit()
}
