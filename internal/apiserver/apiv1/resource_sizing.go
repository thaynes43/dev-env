package apiv1

import (
	"fmt"
	"strings"
	"time"
)

// ResourceSizing is the opt-in projection used by show, fleet and the portal.
// Missing values are unknown. A measured zero is carried by a present reading.
type ResourceSizing struct {
	Unavailable  bool                  `json:"unavailable,omitempty"`
	Requested    *RequestedResources   `json:"requested,omitempty"`
	PendingHome  string                `json:"pendingHome,omitempty"`
	Configured   *ConfiguredResources  `json:"configured,omitempty"`
	HomeClaim    *HomeClaimResources   `json:"homeClaim,omitempty"`
	Actual       *ActualResources      `json:"actual,omitempty"`
	ResizeAdvice *ResourceResizeAdvice `json:"resizeAdvice,omitempty"`
}

// ResourceResizeAdvice is attached to a single-session view with pressure.
// The target is bounded by the enabled ceiling at the time of the read.
type ResourceResizeAdvice struct {
	Memory    *ResourceGrowthAdvice `json:"memory,omitempty"`
	HomeBytes *ResourceGrowthAdvice `json:"homeBytes,omitempty"`
}

type ResourceGrowthAdvice struct {
	Target string `json:"target,omitempty"`
	Reason string `json:"reason,omitempty"`
}

type ComputeResources struct {
	CPURequest    string `json:"cpuRequest,omitempty"`
	CPULimit      string `json:"cpuLimit,omitempty"`
	MemoryRequest string `json:"memoryRequest,omitempty"`
	MemoryLimit   string `json:"memoryLimit,omitempty"`
}

type ConfiguredResources struct {
	Compute     ComputeResources `json:"compute"`
	TmpLimit    string           `json:"tmpLimit,omitempty"`
	Pending     string           `json:"pending,omitempty"`
	Differences []string         `json:"differences,omitempty"`
}

type ActualResources struct {
	Compute     *ComputeResources `json:"compute,omitempty"`
	Memory      *MemoryReading    `json:"memory,omitempty"`
	Home        *HomeReading      `json:"home,omitempty"`
	Differences []string          `json:"differences,omitempty"`
}

type MemoryReading struct {
	WorkingSetBytes int64     `json:"workingSetBytes"`
	LimitBytes      int64     `json:"limitBytes"`
	ObservedAt      time.Time `json:"observedAt"`
	NearLimit       bool      `json:"nearLimit,omitempty"`
}

type HomeReading struct {
	ObservedAt time.Time   `json:"observedAt"`
	Bytes      *HomeFigure `json:"bytes,omitempty"`
	Inodes     *HomeFigure `json:"inodes,omitempty"`
}

type HomeFigure struct {
	Total     int64  `json:"total"`
	Available int64  `json:"available"`
	Pressure  string `json:"pressure,omitempty"`
}

const (
	HomePressureLow      = "low"
	HomePressureCritical = "critical"
	TmpCapNote           = "The /tmp cap shares node disk."
)

// ResourceSizingRow is a display value shared by the CLI and portal.
type ResourceSizingRow struct {
	Label string
	Value string
}

// Rows formats the same evidence and marks for both text readers. It can also
// show legacy request and claim fields supplied by an older operator.
func (s *ResourceSizing) Rows() []ResourceSizingRow {
	if s == nil {
		s = &ResourceSizing{}
	}
	known := func(v string) string {
		if v == "" {
			return "Unknown"
		}
		return v
	}
	compute := func(request, limit string) string {
		return fmt.Sprintf("%s request, %s limit", known(request), known(limit))
	}
	figure := func(f *HomeFigure, unit string) string {
		if f == nil {
			return "Unknown"
		}
		value := fmt.Sprintf("%d of %d %s available", f.Available, f.Total, unit)
		switch f.Pressure {
		case HomePressureLow:
			value += " (low)"
		case HomePressureCritical:
			value += " (critical)"
		}
		return value
	}

	request := RequestedResources{}
	if s.Requested != nil {
		request = *s.Requested
	}
	configured := ConfiguredResources{}
	if s.Configured != nil {
		configured = *s.Configured
	}
	claim := HomeClaimResources{}
	if s.HomeClaim != nil {
		claim = *s.HomeClaim
	}
	actual := ActualResources{}
	if s.Actual != nil {
		actual = *s.Actual
	}
	enacted := ComputeResources{}
	if actual.Compute != nil {
		enacted = *actual.Compute
	}
	var home HomeReading
	if actual.Home != nil {
		home = *actual.Home
	}
	memory := "Unknown"
	if m := actual.Memory; m != nil {
		memory = fmt.Sprintf("%d of %d bytes", m.WorkingSetBytes, m.LimitBytes)
		if m.NearLimit {
			memory += " (near limit)"
		}
	}

	rows := []ResourceSizingRow{
		{"Requested preset", known(request.Preset)},
		{"Requested CPU", compute(request.CPURequest, request.CPULimit)},
		{"Requested memory", compute(request.MemoryRequest, request.MemoryLimit)},
		{"Requested /tmp", known(request.TmpLimit)},
		{"Requested HOME", known(request.HomeRequest)},
	}
	if s.PendingHome != "" {
		rows = append(rows, ResourceSizingRow{"Pending HOME target", s.PendingHome})
	}
	rows = append(rows,
		ResourceSizingRow{"Configured CPU", compute(configured.Compute.CPURequest, configured.Compute.CPULimit)},
		ResourceSizingRow{"Configured memory", compute(configured.Compute.MemoryRequest, configured.Compute.MemoryLimit)},
		ResourceSizingRow{"Configured /tmp cap", known(configured.TmpLimit)},
		ResourceSizingRow{"Configured HOME request", known(claim.Request)},
		ResourceSizingRow{"HOME claim capacity", known(claim.Capacity)},
	)
	if configured.Pending != "" {
		rows = append(rows, ResourceSizingRow{"Scheduling", configured.Pending})
	}
	if len(configured.Differences) != 0 {
		rows = append(rows, ResourceSizingRow{"Configured differs from request", strings.Join(configured.Differences, ", ")})
	}
	rows = append(rows,
		ResourceSizingRow{"Actual CPU", compute(enacted.CPURequest, enacted.CPULimit)},
		ResourceSizingRow{"Actual memory", compute(enacted.MemoryRequest, enacted.MemoryLimit)},
		ResourceSizingRow{"Actual memory working set / cgroup limit", memory},
		ResourceSizingRow{"Actual HOME bytes", figure(home.Bytes, "bytes")},
		ResourceSizingRow{"Actual HOME inodes", figure(home.Inodes, "inodes")},
	)
	if len(actual.Differences) != 0 {
		rows = append(rows, ResourceSizingRow{"Actual differs from request", strings.Join(actual.Differences, ", ")})
	}
	return rows
}
