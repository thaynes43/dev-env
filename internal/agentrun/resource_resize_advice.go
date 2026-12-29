package agentrun

import "github.com/thaynes43/dev-env/internal/apiserver/apiv1"

func (a *app) printResourceResizeAdvice(name string, sizing *apiv1.ResourceSizing) {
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
	if memory != nil && memory.NearLimit {
		if hint := advice.Memory; hint != nil && canonicalFleetQuantity(hint.Target) {
			a.printResourceResizeSteps(name, "--memory", hint.Target)
			shownResize = true
		} else {
			if hint != nil && hint.Reason != "" {
				a.outf("%s\n", hint.Reason)
			}
			a.outf("Inspect memory with agent-run show %s --resources -o json.\n", name)
		}
	}
	if home == nil {
		return
	}
	if home.Bytes != nil && home.Bytes.Pressure != "" {
		hint := advice.HomeBytes
		if !shownResize && hint != nil && canonicalFleetQuantity(hint.Target) {
			a.printResourceResizeSteps(name, "--home", hint.Target)
		} else {
			if hint != nil && hint.Reason != "" {
				a.outf("%s\n", hint.Reason)
			}
			a.outf("Inspect HOME bytes inside the session with df -h \"$HOME\".\n")
		}
	}
	if home.Inodes != nil && home.Inodes.Pressure != "" {
		a.outf("Inspect HOME inodes inside the session with df -i \"$HOME\". Find and reduce large file counts.\n")
	}
}

func (a *app) printResourceResizeSteps(name, flag, target string) {
	a.outf("Suspend the session and wait for show to confirm suspension before resizing.\n")
	a.outf("  agent-run suspend %s\n", name)
	a.outf("  agent-run show %s -o text\n", name)
	a.outf("  agent-run resize %s %s %s\n", name, flag, target)
	if flag == "--home" {
		a.outf("Wait for any pending HOME claim write before resuming.\n")
	}
	a.outf("  agent-run resume %s\n", name)
}
