package apiv1

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

const (
	// The single-session view negotiates /tmp usage separately so older
	// clients, fleet and portal readers keep their original sizing response.
	SessionTmpQuery = "tmp-usage"
	SessionTmpV1    = "v1"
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
	TmpUsage     *TmpReading           `json:"tmpUsage,omitempty"`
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

type TmpReading struct {
	UsedBytes  int64     `json:"usedBytes"`
	LimitBytes int64     `json:"limitBytes"`
	Complete   bool      `json:"complete"`
	ObservedAt time.Time `json:"observedAt"`
}

func (r *TmpReading) InUseText() string {
	if r == nil {
		return "Unknown"
	}
	value := usageText(r.UsedBytes, r.LimitBytes, true, binarySize)
	if !r.Complete && value != "Unknown" {
		return "at least " + value
	}
	return value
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

// Rows groups requested, configured and actual values by resource.
func (s *ResourceSizing) Rows() []ResourceSizingRow {
	if s == nil {
		s = &ResourceSizing{}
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
	var bytes, inodes *HomeFigure
	mountSize := ""
	if actual.Home != nil {
		bytes, inodes = actual.Home.Bytes, actual.Home.Inodes
		if bytes != nil && bytes.Total > 0 {
			mountSize = binarySize(bytes.Total)
		}
	}
	memory := actual.Memory.InUseText(true)
	if actual.Memory != nil && actual.Memory.NearLimit && memory != "Unknown" {
		memory += " (near limit)"
	}
	pair := func(requested, configured, actual string) string {
		return fmt.Sprintf("requested %s, configured %s, actual %s", sizingValue(requested), sizingValue(configured), sizingValue(actual))
	}
	memoryLimit := pair(request.MemoryLimit, configured.Compute.MemoryLimit, enacted.MemoryLimit)
	if actual.Memory != nil && actual.Memory.LimitBytes > 0 && !actual.Memory.LimitMatches(enacted.MemoryLimit) {
		memoryLimit += ", cgroup " + actual.Memory.LimitText()
	}
	rows := []ResourceSizingRow{
		{"Memory in use", memory},
		{"HOME free", bytes.FreeBytesText(true) + homeMark(bytes)},
		{"HOME inodes free", inodes.freeInodesText() + homeMark(inodes)},
		{"Requested preset", sizingValue(request.Preset)},
		{"Memory limit", memoryLimit},
		{"Memory request", pair(request.MemoryRequest, configured.Compute.MemoryRequest, enacted.MemoryRequest)},
		{"CPU limit", pair(request.CPULimit, configured.Compute.CPULimit, enacted.CPULimit)},
		{"CPU request", pair(request.CPURequest, configured.Compute.CPURequest, enacted.CPURequest)},
		{"/tmp cap", fmt.Sprintf("requested %s, configured %s", sizingValue(request.TmpLimit), sizingValue(configured.TmpLimit))},
		{"HOME claim", pair(request.HomeRequest, claim.Request, mountSize) + ", claim capacity " + sizingValue(claim.Capacity)},
	}
	var differences []string
	if len(configured.Differences) != 0 {
		differences = append(differences, "configured "+strings.Join(configured.Differences, ", "))
	}
	if len(actual.Differences) != 0 {
		differences = append(differences, "actual "+strings.Join(actual.Differences, ", "))
	}
	if len(differences) != 0 {
		rows = append(rows, ResourceSizingRow{"Differs from request", strings.Join(differences, " · ")})
	}
	if configured.Pending != "" {
		rows = append(rows, ResourceSizingRow{"Scheduling", configured.Pending})
	}
	if s.PendingHome != "" {
		rows = append(rows, ResourceSizingRow{"Pending HOME target", s.PendingHome})
	}
	return rows
}

func sizingValue(value string) string {
	if value == "" {
		return "Unknown"
	}
	return value
}

// InUseText formats a working set and its share of the cgroup limit.
func (m *MemoryReading) InUseText(withLimit bool) string {
	if m == nil {
		return "Unknown"
	}
	return usageText(m.WorkingSetBytes, m.LimitBytes, withLimit, binarySize)
}

// LimitMatches compares the cgroup limit with a canonical, whole-byte resource
// quantity, allowing for rounding by less than one 4096-byte page.
func (m *MemoryReading) LimitMatches(quantity string) bool {
	if m == nil || m.LimitBytes <= 0 || len(quantity) == 0 || len(quantity) > 32 {
		return false
	}
	scale := 1.0
	if strings.HasSuffix(quantity, "i") {
		if len(quantity) < 3 {
			return false
		}
		unit := strings.IndexByte("KMGTPE", quantity[len(quantity)-2])
		if unit < 0 {
			return false
		}
		scale = math.Ldexp(1, 10*(unit+1))
		quantity = quantity[:len(quantity)-2]
	} else if unit := strings.IndexByte("kMGTPE", quantity[len(quantity)-1]); unit >= 0 {
		scale = math.Pow10(3 * (unit + 1))
		quantity = quantity[:len(quantity)-1]
	}
	// The operator bounds readings below the range where a float64 loses
	// whole-byte precision. Canonical quantities use integer mantissas.
	value, err := strconv.ParseFloat(quantity, 64)
	bytes := value * scale
	const pageBytes = 4096
	return err == nil && bytes > 0 && math.Trunc(bytes) == bytes && math.Abs(bytes-float64(m.LimitBytes)) < pageBytes
}

// LimitText uses a whole binary unit when that represents the limit exactly.
func (m *MemoryReading) LimitText() string {
	if m == nil || m.LimitBytes <= 0 {
		return "Unknown"
	}
	for _, unit := range binaryUnits {
		if m.LimitBytes >= unit.bytes && m.LimitBytes%unit.bytes == 0 {
			return fmt.Sprintf("%d%s", m.LimitBytes/unit.bytes, strings.TrimSuffix(unit.name, "B"))
		}
	}
	return binarySize(m.LimitBytes)
}

// FreeBytesText formats available HOME bytes and their share of the filesystem.
func (f *HomeFigure) FreeBytesText(withTotal bool) string {
	if f == nil || f.Available > f.Total {
		return "Unknown"
	}
	return usageText(f.Available, f.Total, withTotal, binarySize)
}

func (f *HomeFigure) freeInodesText() string {
	if f == nil || f.Available > f.Total {
		return "Unknown"
	}
	return usageText(f.Available, f.Total, true, func(n int64) string { return fmt.Sprint(n) })
}

func homeMark(f *HomeFigure) string {
	if f != nil && (f.Pressure == HomePressureLow || f.Pressure == HomePressureCritical) {
		return " (" + f.Pressure + ")"
	}
	return ""
}

func usageText(amount, total int64, withTotal bool, format func(int64) string) string {
	if amount < 0 || amount > math.MaxInt64/100 || total <= 0 {
		return "Unknown"
	}
	value := format(amount)
	if withTotal {
		value += " of " + format(total)
	}
	return fmt.Sprintf("%s (%d%%)", value, amount*100/total)
}

var binaryUnits = [...]struct {
	bytes int64
	name  string
}{{1 << 50, "PiB"}, {1 << 40, "TiB"}, {1 << 30, "GiB"}, {1 << 20, "MiB"}, {1 << 10, "KiB"}}

func binarySize(n int64) string {
	for _, unit := range binaryUnits {
		if n >= unit.bytes {
			return fmt.Sprintf("%.1f %s", float64(n)/float64(unit.bytes), unit.name)
		}
	}
	return fmt.Sprintf("%.1f B", float64(n))
}
