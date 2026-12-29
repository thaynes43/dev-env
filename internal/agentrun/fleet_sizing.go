package agentrun

import (
	"fmt"
	"strings"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

func (a *app) printSizedFleet(sessions []apiv1.FleetSession) error {
	tw := a.table()
	_, _ = fmt.Fprintln(tw, "NAME\tMEMORY IN USE\tMEMORY LIMIT\tCPU LIMIT\tHOME FREE\tNOTE")
	for _, session := range sessions {
		sizing := session.ResourceSizing
		if sizing == nil || sizing.Configured == nil {
			continue
		}
		request, actual := apiv1.RequestedResources{}, apiv1.ActualResources{}
		if sizing.Requested != nil {
			request = *sizing.Requested
		}
		if sizing.Actual != nil {
			actual = *sizing.Actual
		}
		enacted := apiv1.ComputeResources{}
		if actual.Compute != nil {
			enacted = *actual.Compute
		}
		configured := sizing.Configured.Compute
		var notes []string
		if sizing.Configured.Pending != "" && (session.Phase != "Pending" || session.Pending == "") {
			notes = append(notes, sizing.Configured.Pending)
		}
		if actual.Memory != nil && actual.Memory.NearLimit {
			notes = append(notes, "memory near limit")
		}
		homeFree := "Unknown"
		if actual.Home != nil {
			homeFree = actual.Home.Bytes.FreeBytesText(false)
			for _, figure := range []struct {
				name  string
				value *apiv1.HomeFigure
			}{{"HOME bytes", actual.Home.Bytes}, {"HOME inodes", actual.Home.Inodes}} {
				if figure.value != nil && figure.value.Pressure != "" {
					notes = append(notes, figure.name+" "+figure.value.Pressure)
				}
			}
		}
		fields := []string{
			session.Name, actual.Memory.InUseText(false),
			fleetMemoryLimitText(request.MemoryLimit, configured.MemoryLimit, enacted.MemoryLimit, actual.Memory),
			fleetLimitText(request.CPULimit, configured.CPULimit, enacted.CPULimit),
			homeFree, strings.Join(strings.Fields(strings.Join(notes, " · ")), " "),
		}
		_, _ = fmt.Fprintln(tw, strings.Join(fields, "\t"))
	}
	return tw.Flush()
}

func fleetMemoryLimitText(requested, configured, enacted string, reading *apiv1.MemoryReading) string {
	if reading != nil && reading.LimitBytes > 0 && !reading.LimitMatches(enacted) {
		switch {
		case reading.LimitMatches(configured):
			enacted = configured
		case reading.LimitMatches(requested):
			enacted = requested
		default:
			enacted = reading.LimitText()
		}
	}
	return fleetLimitText(requested, configured, enacted)
}

func fleetLimitText(requested, configured, enacted string) string {
	value := firstOf(enacted, configured, "Unknown")
	var notes []string
	if requested != "" && requested != value {
		notes = append(notes, "requested "+requested)
	}
	switch {
	case enacted == "" && configured != "":
		notes = append(notes, "configured")
	case configured != "" && configured != value:
		notes = append(notes, "configured "+configured)
	}
	if len(notes) == 0 {
		return value
	}
	return value + " (" + strings.Join(notes, ", ") + ")"
}

func fleetSessionNotes(s apiv1.FleetSession) []string {
	var notes []string
	if s.Reaping {
		notes = append(notes, "reaping")
	}
	if s.Outdated {
		notes = append(notes, "outdated")
	}
	if s.TaskResult != nil {
		notes = append(notes, "task "+s.TaskResult.State)
	}
	if s.Phase == "Pending" && s.Pending != "" {
		notes = append(notes, s.Pending)
	}
	if n := raiseNote(s.Raise); n != "" {
		notes = append(notes, n)
	}
	return notes
}
