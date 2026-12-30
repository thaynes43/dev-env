package apiv1

import "testing"

func TestMemoryLimitMatchesCanonicalResourceQuantities(t *testing.T) {
	for _, tc := range []struct {
		quantity string
		limit    int64
		match    bool
	}{
		{"10G", 9999998976, true},
		{"10G", 9999994880, false},
		{"10e9", 9999998976, true},
		{"8Gi", 8 << 30, true},
		{"8192Mi", 8 << 30, true},
		{"10GiB", 10 << 30, false},
		{"1e10000000000", 1, false},
		{"NaN", 1, false},
		{"0", 1, false},
	} {
		reading := MemoryReading{LimitBytes: tc.limit}
		if got := reading.LimitMatches(tc.quantity); got != tc.match {
			t.Errorf("limit %d vs %q = %t, want %t", tc.limit, tc.quantity, got, tc.match)
		}
	}
}

func TestResourceSizingRowsShowCgroupLimitWhenItDiffers(t *testing.T) {
	for _, tc := range []struct {
		name, enacted string
		cgroup        int64
		want          string
	}{
		{"different", "12Gi", 8 << 30, "requested 8Gi, configured 24Gi, actual 12Gi, cgroup 8Gi"},
		{"same", "8Gi", 8 << 30, "requested 8Gi, configured 24Gi, actual 8Gi"},
		{"page-rounded", "10G", 9999998976, "requested 8Gi, configured 24Gi, actual 10G"},
		{"one page apart", "8192", 4096, "requested 8Gi, configured 24Gi, actual 8192, cgroup 4Ki"},
		{"no cgroup reading", "12Gi", 0, "requested 8Gi, configured 24Gi, actual 12Gi"},
		{"no kubelet limit", "", 8 << 30, "requested 8Gi, configured 24Gi, actual Unknown, cgroup 8Gi"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sizing := &ResourceSizing{
				Requested:  &RequestedResources{MemoryLimit: "8Gi"},
				Configured: &ConfiguredResources{Compute: ComputeResources{MemoryLimit: "24Gi"}},
				Actual:     &ActualResources{Compute: &ComputeResources{MemoryLimit: tc.enacted}},
			}
			if tc.cgroup != 0 {
				sizing.Actual.Memory = &MemoryReading{LimitBytes: tc.cgroup}
			}
			want := ResourceSizingRow{"Memory limit", tc.want}
			if got := sizing.Rows()[4]; got != want {
				t.Fatalf("row = %+v, want %+v", got, want)
			}
		})
	}
}
