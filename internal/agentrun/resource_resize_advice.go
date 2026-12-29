package agentrun

import (
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

func (a *app) printResourceResizeAdvice(name, mode string, sizing *apiv1.ResourceSizing) {
	if sizing == nil || sizing.Actual == nil || !canaryName.MatchString(name) {
		return
	}
	advice := sizing.ResizeAdvice
	if advice == nil {
		advice = &apiv1.ResourceResizeAdvice{}
	}
	memory := sizing.Actual.Memory
	home := sizing.Actual.Home
	shownResize := false
	task := mode == protocol.ModeTask
	memoryReason := ""
	if memory != nil && memory.NearLimit {
		if task {
			a.outf("The memory limit is fixed for this task run.\n")
		}
		hint := advice.Memory
		hasTarget := hint != nil && canonicalFleetQuantity(hint.Target)
		switch {
		case task && hasTarget:
			a.outf("Start a new task with --memory %s.\n", hint.Target)
		case hasTarget:
			a.printResourceResizeSteps(name, "--memory", hint.Target)
			shownResize = true
		default:
			if hint != nil && hint.Reason != "" {
				memoryReason = hint.Reason
				a.outf("%s\n", hint.Reason)
			}
			a.outf("Inspect memory with agent-run show %s --resources -o json.\n", name)
		}
	}
	if home == nil {
		return
	}
	bytesLow := home.Bytes != nil && home.Bytes.Pressure != ""
	if bytesLow {
		hint := advice.HomeBytes
		if !task && !shownResize && hint != nil && canonicalFleetQuantity(hint.Target) {
			a.printResourceResizeSteps(name, "--home", hint.Target)
		} else {
			if hint != nil && hint.Reason != "" && hint.Reason != memoryReason {
				a.outf("%s\n", hint.Reason)
			}
			a.outf("Inspect HOME bytes inside the session with df -h \"$HOME\".\n")
		}
	}
	if home.Inodes != nil && home.Inodes.Pressure != "" {
		if !bytesLow && advice.HomeBytes != nil && advice.HomeBytes.Reason != "" && advice.HomeBytes.Reason != memoryReason {
			a.outf("%s\n", advice.HomeBytes.Reason)
		}
		a.outf("Inspect HOME inodes inside the session with df -i \"$HOME\". Find and reduce large file counts.\n")
	}
}

func (a *app) printResourceResizeSteps(name, flag, target string) {
	a.outf("Suspending ends everything running in this session, including every thread on a Codex host.\n")
	a.outf("Suspend the session and wait for show to confirm suspension before resizing.\n")
	a.outf("  agent-run suspend %s\n", name)
	a.outf("  agent-run show %s -o text\n", name)
	a.outf("  agent-run resize %s %s %s\n", name, flag, target)
	if flag == "--home" {
		a.outf("Wait for any pending HOME claim write before resuming.\n")
	}
	a.outf("  agent-run resume %s\n", name)
}
