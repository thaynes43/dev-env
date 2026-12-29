package agentrun

import (
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

func (a *app) printSizedFleet(sessions []apiv1.FleetSession, legacyResources bool) error {
	a.outf("\n")
	tw := a.table()
	header := "NAME\tPHASE\tNODE\tMEMORY IN USE\tMEMORY LIMIT\tCPU LIMIT\tHOME FREE\tNOTE"
	if legacyResources {
		header += "\tPOD\tSPEC NODE\tRESOURCES"
	}
	_, _ = fmt.Fprintln(tw, header)
	withoutPod := 0
	for _, session := range sessions {
		sizing := session.ResourceSizing
		if sizing == nil || sizing.Configured == nil {
			withoutPod++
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
		notes := fleetSessionNotes(session)
		if session.Phase == "Pending" && session.Pending == "" && sizing.Configured.Pending != "" {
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
			session.Name, session.Phase, dash(session.Node), actual.Memory.InUseText(false),
			fleetMemoryLimitText(request.MemoryLimit, configured.MemoryLimit, enacted.MemoryLimit, actual.Memory),
			fleetLimitText(request.CPULimit, configured.CPULimit, enacted.CPULimit),
			homeFree, strings.Join(strings.Fields(strings.Join(notes, " · ")), " "),
		}
		if legacyResources {
			uid, node, resources := formatFleetResources(session.Resources)
			fields = append(fields, uid, node, resources)
		}
		_, _ = fmt.Fprintln(tw, strings.Join(fields, "\t"))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	a.outf("%d sessions without a bound pod. Details in agent-run show NAME.\n", withoutPod)
	return nil
}

func fleetMemoryLimitText(requested, configured, enacted string, reading *apiv1.MemoryReading) string {
	if reading != nil && reading.LimitBytes > 0 && !reading.LimitMatches(enacted) {
		switch {
		case reading.LimitMatches(configured):
			enacted = configured
		case reading.LimitMatches(requested):
			enacted = requested
		default:
			enacted = resource.NewQuantity(reading.LimitBytes, resource.BinarySI).String()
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
